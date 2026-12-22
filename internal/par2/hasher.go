package par2

import (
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

	mu    sync.Mutex
	files map[string]*FileHasher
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

		delete(h.files, name)
	}
}

// state returns a copy of the hashing of the file called name, or false
// when there is none that can be trusted.
func (h *Hasher) state(name string, sliceSize int64) (*hashState, bool) {
	if h == nil || h.sliceSize != sliceSize {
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

// piece is data written at off, waiting for the pieces before it.
type piece struct {
	off  int64
	data *[]byte
}

func (p piece) end() int64 { return p.off + int64(len(*p.data)) }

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
}

// Wrote records that p has been written to the file at off. It hashes p,
// and any held pieces that follow it, when p is next in file order, and
// holds a copy otherwise; p is not kept after it returns. Pieces must not
// overlap: a second write to any byte makes Verify read the whole file.
func (f *FileHasher) Wrote(off int64, p []byte) {
	if len(p) == 0 {
		return
	}

	f.mu.Lock()

	switch {
	case f.tainted:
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

	for len(f.pending) > 0 && f.pending[0].off == f.next {
		q := f.pending[0]
		f.pending = f.pending[1:]
		f.next = q.end()
		f.mu.Unlock()

		f.st.absorb(*q.data, len(*q.data), f.h.sliceSize, false)
		f.h.release(q.data)

		f.mu.Lock()
	}

	f.busy = false
	f.mu.Unlock()
}

// Done tells the hasher that no more pieces of the file will come, so the
// pieces it holds behind a gap can be let go. Verify reads the file from
// the gap on. Calling it is optional; it frees buffer for other files.
func (f *FileHasher) Done() {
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

// hold keeps a copy of p for later, or stalls the file when the Hasher's
// buffer is full.
func (f *FileHasher) hold(off int64, p []byte) {
	n := int64(len(p))

	if f.h.held.Add(n) > f.h.limit {
		f.h.held.Add(-n)
		f.drop()
		f.stalled = true

		return
	}

	data := f.h.buffer(len(p))
	copy(*data, p)

	i, _ := slices.BinarySearchFunc(f.pending, off, func(p piece, off int64) int {
		if p.off < off {
			return -1
		}

		return 1
	})

	f.pending = slices.Insert(f.pending, i, piece{off: off, data: data})
}

// drop lets go of every held piece.
func (f *FileHasher) drop() {
	for _, p := range f.pending {
		f.h.release(p.data)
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
