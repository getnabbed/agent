package par2

import (
	"io"
	"slices"
	"sync"
	"sync/atomic"
)

// defaultHasherBuffer bounds the out-of-order data a Hasher holds when
// NewHasher is given no limit: room for a few dozen articles.
const defaultHasherBuffer = 32 << 20

// A Hasher hashes a download's files while they are being written, so that
// Verify need not read back what it has already seen.
//
// The downloader calls FileHasher.Wrote with each piece it has written, in
// any order and from any goroutine. MD5 can only be computed in file order,
// so a piece that arrives ahead of its turn is copied and held until the
// pieces before it arrive, within the Hasher's buffer limit. Verify, given
// the Hasher in VerifyOptions, continues each file from where its hashing
// got to: a file whose pieces all arrived is not opened at all, one with a
// gap (a missing article, or more out-of-order data than the limit) is read
// from the gap on.
//
// What this proves, for a file Verify then reports as OK: the pieces passed
// to Wrote tiled the file exactly once, and those bytes, in file order,
// have the MD5 the recovery set gives for the file and for each of its
// slices; any part not passed to Wrote was read from disk by Verify and
// hashed as before. That is the proof Verify gives without a Hasher, with
// one difference: it is about the bytes handed to the file system rather
// than the bytes read back from it after the download. Damage between the
// two (a failing disk or memory, another program writing to the file) is
// not seen. A caller that needs that too verifies without a Hasher.
//
// A Hasher describes the files as downloaded. Once anything else writes to
// one (repair, a rename over it), Forget the file or drop the Hasher.
type Hasher struct {
	sliceSize int64
	limit     int64
	held      atomic.Int64
	spare     sync.Pool

	// detached makes Wrote leave held pieces to a goroutine; see Detach.
	detached atomic.Bool
	wg       sync.WaitGroup

	mu    sync.Mutex
	files map[string]*FileHasher

	// bySlice makes the Hasher hash slices as they fill, on up to workers
	// goroutines of its own, instead of files in order; see
	// NewSliceHasher. queue holds the slices that are whole and not yet
	// taken by one of the running goroutines.
	bySlice bool
	workers int
	// lanes is how many slices a goroutine hashes side by side.
	lanes int
	qmu   sync.Mutex
	queue []*sliceJob
	// running counts the goroutines hashing; flushing is set while Wait
	// has them hash what is queued without waiting for a full batch.
	running  int
	flushing bool
}

// Detach makes Wrote return as soon as it has hashed its own piece. The
// held pieces that follow it are then hashed by a goroutine of the Hasher,
// one per file at most, instead of by the caller. A downloader needs this
// when the goroutine that calls Wrote is the one that reads a connection:
// while it works through one file's backlog, the pieces other files wait
// for sit unread behind it.
//
// After Detach, call Wait once the last piece has been handed over and
// before Verify: a file still being hashed is read by Verify in full.
func (h *Hasher) Detach() { h.detached.Store(true) }

// Wait returns once every piece handed to the Hasher so far is hashed or
// held behind a gap. It must not run alongside Wrote or Stored. A Hasher
// that hashes by slice then lets go of the pieces of slices that never
// became whole.
func (h *Hasher) Wait() {
	if !h.bySlice {
		h.wg.Wait()
		return
	}

	h.flush()
	h.settle()
}

// NewHasher returns a Hasher for files of a recovery set with the given
// slice size (Set.SliceSize). It holds up to buffer bytes of pieces that
// arrived out of order; 0 means 32 MiB.
func NewHasher(sliceSize, buffer int64) *Hasher {
	if buffer <= 0 {
		buffer = defaultHasherBuffer
	}

	return &Hasher{sliceSize: sliceSize, limit: buffer, files: map[string]*FileHasher{}}
}

// File returns the hasher of the file called name, the path Verify will be
// given for it, creating it at first use.
func (h *Hasher) File(name string) *FileHasher {
	h.mu.Lock()
	defer h.mu.Unlock()

	f, ok := h.files[name]
	if !ok {
		f = &FileHasher{h: h, st: newHashState()}
		if h.bySlice {
			f.sl = newSliceFile(h)
		}

		h.files[name] = f
	}

	return f
}

// Rename moves what is known about the file called from to the name to,
// replacing anything known about to.
func (h *Hasher) Rename(from, to string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if f, ok := h.files[from]; ok {
		h.forget(to)
		delete(h.files, from)
		h.files[to] = f
	}
}

// Forget drops what is known about the file called name, so Verify reads
// it in full.
func (h *Hasher) Forget(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.forget(name)
}

func (h *Hasher) forget(name string) {
	if f, ok := h.files[name]; ok {
		f.mu.Lock()
		f.taint()
		f.mu.Unlock()

		if f.sl != nil {
			f.sl.mu.Lock()
			f.sl.taint()
			f.sl.mu.Unlock()
		}

		delete(h.files, name)
	}
}

// state returns a copy of the hashing of the file called name, or false
// when there is none that can be trusted.
func (h *Hasher) state(name string, sliceSize int64) (*hashState, bool) {
	if h == nil || h.bySlice || h.sliceSize != sliceSize {
		return nil, false
	}

	h.mu.Lock()
	f, ok := h.files[name]
	h.mu.Unlock()

	if !ok {
		return nil, false
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	// A piece being hashed right now means the download is not over;
	// Verify reads such a file like any other.
	if f.tainted || f.busy {
		return nil, false
	}

	return f.st.clone(), true
}

// piece is n bytes written at off, waiting for the pieces before it: a
// copy of them in data, or, for a piece that was already in the file when
// the hasher heard of it, load to read them back when their turn comes.
type piece struct {
	off, n int64
	data   *[]byte
	load   func(p []byte) error
}

func (p piece) end() int64 { return p.off + p.n }

// FileHasher hashes one file of a download as it is written.
type FileHasher struct {
	h *Hasher

	mu sync.Mutex
	// st is touched only by the goroutine that set busy, or under mu while
	// busy is false.
	st   *hashState
	busy bool
	// next is the end of the bytes hashed or being hashed.
	next int64
	// pending are the pieces held, sorted by offset, all at or after next
	// and none overlapping.
	pending []piece
	// stalled means a piece was let go, so hashing stops at the gap it
	// left and Verify reads on from there.
	stalled bool
	// tainted means some bytes were written twice, so what was hashed may
	// not be what the file holds, and Verify reads all of it.
	tainted bool
	// gapped means a piece at gap will never come; see Gap.
	gapped bool
	gap    int64
	// src, if set, reads the file back; see ReadBack.
	src io.ReaderAt
	// sl is the file's hashing by slice, in a Hasher that works that way.
	sl *sliceFile
}

// ReadBack gives the hasher a way to read the file that is being written.
// With it, a piece that arrives ahead of its turn when the Hasher's buffer
// is full is not copied: it is read back from src when its turn comes,
// instead of the file's hashing stopping there. Hashing then falls behind
// a fast download without losing what it has done, and holds no more
// memory. src must return the bytes of every piece Wrote was given.
func (f *FileHasher) ReadBack(src io.ReaderAt) {
	if f.sl != nil {
		f.sl.mu.Lock()
		f.sl.src = src
		f.sl.mu.Unlock()

		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.src = src
}

// WroteOwned is Wrote for a caller that gives p up: the hasher keeps p,
// without copying it, until it has hashed it, and then calls release,
// once, from any goroutine. A Hasher that hashes in file order copies
// what it needs as Wrote does and calls release before it returns.
func (f *FileHasher) WroteOwned(off int64, p []byte, release func()) {
	if f.sl != nil && len(p) > 0 {
		f.sl.wrote(off, int64(len(p)), p, release)
		return
	}

	f.Wrote(off, p)
	release()
}

// Wrote records that p has been written to the file at off. It hashes p,
// and any held pieces that follow it, when p is next in file order, and
// holds a copy otherwise; p is not kept after it returns. Pieces must not
// overlap: a second write to any byte makes Verify read the whole file.
func (f *FileHasher) Wrote(off int64, p []byte) {
	if len(p) == 0 {
		return
	}

	if f.sl != nil {
		f.sl.wroteCopy(off, p)
		return
	}

	f.mu.Lock()

	switch {
	case f.tainted, f.beyond(off):
		f.mu.Unlock()
		return
	case off < f.next || f.overlaps(off, off+int64(len(p))):
		f.taint()
		f.mu.Unlock()

		return
	case f.stalled:
		f.mu.Unlock()
		return
	case f.busy || off != f.next:
		f.hold(off, p)
		f.mu.Unlock()

		return
	}

	// p is next and nobody is hashing: this goroutine hashes it, outside
	// the lock, and then whatever is held that follows on.
	f.busy = true
	f.next = off + int64(len(p))
	f.mu.Unlock()

	f.st.absorb(p, len(p), f.h.sliceSize, false)

	f.mu.Lock()

	// The pieces that follow on: here, or handed over with the file still
	// marked busy.
	if f.h.detached.Load() && len(f.pending) > 0 && f.pending[0].off == f.next {
		f.h.wg.Add(1)
		f.mu.Unlock()

		go func() {
			defer f.h.wg.Done()

			f.mu.Lock()
			f.drain()
			f.busy = false
			f.mu.Unlock()
		}()

		return
	}

	f.drain()
	f.busy = false
	f.mu.Unlock()
}

// Stored records that the n bytes at off are already in the file, written
// before the hasher was watching, and that load reads them back. They are
// read and hashed when their turn comes in file order, so a piece far
// ahead, such as a file's last article fetched first, costs no memory
// while it waits. load is called once at most, from whichever goroutine
// hashes the bytes before it, and may be called long after Stored returns.
// If it fails, hashing stops there and Verify reads the file from that
// point. The same rule on overlaps applies as for Wrote.
func (f *FileHasher) Stored(off, n int64, load func(p []byte) error) {
	if n <= 0 {
		return
	}

	if f.sl != nil {
		f.sl.stored(off, n, load)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case f.tainted, f.stalled, f.beyond(off):
		return
	case off < f.next || f.overlaps(off, off+n):
		f.taint()
		return
	}

	f.insert(piece{off: off, n: n, load: load})

	if f.busy || off != f.next {
		return
	}

	f.busy = true
	f.drain()
	f.busy = false
}

// Gap tells the hasher that the piece at off will never come, as when no
// provider has an article. Pieces before off are hashed as they arrive;
// those held from off on are let go and no more of them are taken, so one
// file's gap cannot fill the buffer the other files share. Verify reads
// the file from where hashing got to, which is off at the latest. An off
// that is only a guess costs nothing but reading: too low and Verify reads
// more of the file, too high and some pieces are held that are no use.
func (f *FileHasher) Gap(off int64) {
	// By slice, only the slice the piece would have reached is lost.
	if f.sl != nil {
		f.sl.mu.Lock()
		f.sl.kill(off / f.h.sliceSize)
		f.sl.mu.Unlock()

		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.gapped && f.gap <= off {
		return
	}

	f.gapped, f.gap = true, off

	keep := f.pending[:0]

	for _, p := range f.pending {
		if p.off < off {
			keep = append(keep, p)
			continue
		}

		if p.data != nil {
			f.h.release(p.data)
		}
	}

	clear(f.pending[len(keep):])
	f.pending = keep
}

// beyond reports whether a piece at off lies at or after a gap, where
// hashing can never reach it.
func (f *FileHasher) beyond(off int64) bool { return f.gapped && off >= f.gap }

// drain hashes the pieces held that follow on from next. The caller holds
// mu and has set busy; drain gives the lock up while it hashes.
func (f *FileHasher) drain() {
	for !f.stalled && !f.tainted && len(f.pending) > 0 && f.pending[0].off == f.next {
		q := f.pending[0]
		f.pending = f.pending[1:]
		f.next = q.end()
		f.mu.Unlock()

		if q.data != nil {
			f.st.absorb(*q.data, len(*q.data), f.h.sliceSize, false)
			f.h.release(q.data)

			f.mu.Lock()

			continue
		}

		buf := f.h.buffer(int(q.n))

		err := q.load(*buf)
		if err == nil {
			f.st.absorb(*buf, len(*buf), f.h.sliceSize, false)
		}

		f.h.spare.Put(buf)
		f.mu.Lock()

		if err != nil {
			f.next = q.off
			f.drop()
			f.stalled = true
		}
	}
}

// Done tells the hasher that no more pieces of the file will come, so the
// pieces it holds behind a gap can be let go. Verify reads the file from
// the gap on. Calling it is optional; it frees buffer for other files.
func (f *FileHasher) Done() {
	if f.sl != nil {
		f.sl.mu.Lock()
		f.sl.settle()
		f.sl.mu.Unlock()

		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(f.pending) > 0 {
		f.drop()
		f.stalled = true
	}
}

// overlaps reports whether [off, end) shares a byte with a held piece.
func (f *FileHasher) overlaps(off, end int64) bool {
	i, _ := slices.BinarySearchFunc(f.pending, off, func(p piece, off int64) int {
		if p.end() <= off {
			return -1
		}

		return 1
	})

	return i < len(f.pending) && f.pending[i].off < end
}

// hold keeps a copy of p for later. When the Hasher's buffer is full it
// notes p as a piece to read back, or, with nothing to read from, stalls
// the file.
func (f *FileHasher) hold(off int64, p []byte) {
	n := int64(len(p))

	if f.h.held.Add(n) > f.h.limit {
		f.h.held.Add(-n)

		if src := f.src; src != nil {
			f.insert(piece{off: off, n: n, load: func(p []byte) error {
				_, err := src.ReadAt(p, off)
				return err
			}})

			return
		}

		f.drop()
		f.stalled = true

		return
	}

	data := f.h.buffer(len(p))
	copy(*data, p)

	f.insert(piece{off: off, n: n, data: data})
}

// insert puts q among the held pieces, which stay sorted by offset.
func (f *FileHasher) insert(q piece) {
	i, _ := slices.BinarySearchFunc(f.pending, q.off, func(p piece, off int64) int {
		if p.off < off {
			return -1
		}

		return 1
	})

	f.pending = slices.Insert(f.pending, i, q)
}

// drop lets go of every held piece.
func (f *FileHasher) drop() {
	for _, p := range f.pending {
		if p.data != nil {
			f.h.release(p.data)
		}
	}

	f.pending = nil
}

func (f *FileHasher) taint() {
	f.drop()
	f.tainted = true
}

// buffer returns n bytes from the spare buffers or a new one.
func (h *Hasher) buffer(n int) *[]byte {
	if b, ok := h.spare.Get().(*[]byte); ok && cap(*b) >= n {
		*b = (*b)[:n]
		return b
	}

	b := make([]byte, n)

	return &b
}

// release returns a held piece's buffer.
func (h *Hasher) release(b *[]byte) {
	h.held.Add(-int64(len(*b)))
	h.spare.Put(b)
}
