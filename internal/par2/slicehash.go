package par2

import (
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"io"
	"io/fs"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Hashing by slice.
//
// A file's own MD5 can only be computed in file order, by one goroutine.
// Its slices' MD5s have no such order among them: a slice can be hashed as
// soon as its bytes are there, whatever the rest of the file is doing, on
// any core, and several slices side by side on one. A Hasher made by
// NewSliceHasher hashes that way and leaves the file's own MD5 out; see
// sliced.check for why the slices are enough.
//
// A piece handed over is cut where slices end. A slice whose bytes have
// all arrived goes on a queue. When as many are queued as one goroutine
// hashes side by side, a goroutine is started to hash them, and it goes on
// for as long as the queue holds that many. Fewer wait for more to come,
// so that the kernel always runs full; Wait, and pieces held taking up
// half the room there is, send what is queued on as it is. The goroutine
// that hands a piece over never hashes and never waits for one that does.

const (
	// sliceLanes is how many slices one goroutine hashes side by side: as
	// many as md5WriteEach hashes in about the time of one.
	sliceLanes = 2
	// readBackChunk is how much of a slice is read back at a time when
	// its bytes were not kept.
	readBackChunk = 256 << 10
)

// Slice states.
const (
	sliceUnknown = iota
	sliceKnown
	// sliceDead is a slice that cannot be hashed here: a piece of it will
	// not come, or could not be kept or read back.
	sliceDead
)

// md5WriteEach appends ps[i] to ms[i] for every i, side by side where
// that is faster. It is the one call to change for a kernel that hashes
// more than two streams at once.
func md5WriteEach(ms []*md5Stream, ps [][]byte) {
	for i := 0; i < len(ms); i += 2 {
		if i+1 == len(ms) {
			ms[i].write(ps[i])
			break
		}

		md5Write2(ms[i], ps[i], ms[i+1], ps[i+1])
	}
}

// NewSliceHasher returns a Hasher that hashes each file slice by slice, on
// goroutines of its own, and not in file order. It keeps up to buffer
// bytes of pieces whose slices are not hashed yet (0 means 32 MiB); a
// piece beyond that is read back from the file when its slice is hashed
// (FileHasher.ReadBack), or its slices are left to Verify. Call Wait once
// the last piece has been handed over and before Verify.
//
// Verify takes from it the slices it hashed, reads only the others, and
// does not compute the file's own MD5 where the slices prove it.
func NewSliceHasher(sliceSize, buffer int64) *Hasher {
	h := NewHasher(sliceSize, buffer)
	h.bySlice = true
	h.workers = max(1, runtime.GOMAXPROCS(0))

	h.lanes = 1
	if hasMD5Block2 {
		h.lanes = sliceLanes
	}

	return h
}

// pin is a piece's memory, kept until every slice it reaches into is
// hashed or given up.
type pin struct {
	h       *Hasher
	refs    atomic.Int32
	size    int64
	release func()
}

func (p *pin) drop() {
	if p != nil && p.refs.Add(-1) == 0 {
		p.h.held.Add(-p.size)

		if p.release != nil {
			p.release()
		}
	}
}

// segment is n bytes of a slice at file offset off: data, held by pin, or
// bytes to read back from the file.
type segment struct {
	off, n int64
	data   []byte
	pin    *pin
}

// sliceJob is one slice of a file and the segments of it that have
// arrived.
type sliceJob struct {
	f     *sliceFile
	index int64
	segs  []segment
	have  int64
}

func (j *sliceJob) drop() {
	for _, s := range j.segs {
		s.pin.drop()
	}

	j.segs = nil
}

// span is a range of a file.
type span struct{ off, end int64 }

// sliceFile is the hashing of one file by slice.
type sliceFile struct {
	h *Hasher

	mu  sync.Mutex
	src io.ReaderAt
	// tainted means some byte was handed over twice; nothing is trusted.
	tainted bool
	// covered are the ranges handed over, sorted and merged.
	covered []span
	// open are the slices some but not all bytes of have arrived.
	open map[int64]*sliceJob
	// state and sums are indexed by slice.
	state []uint8
	sums  [][16]byte
	// flying counts the slices queued or being hashed.
	flying int
}

func newSliceFile(h *Hasher) *sliceFile {
	return &sliceFile{h: h, open: map[int64]*sliceJob{}}
}

// cover notes [off, end) as handed over, or reports false when any of it
// was before.
func (f *sliceFile) cover(off, end int64) bool {
	// f.covered[i] is the first range that ends after off.
	i, _ := slices.BinarySearchFunc(f.covered, off, func(s span, off int64) int {
		if s.end <= off {
			return -1
		}

		return 1
	})

	if i < len(f.covered) && f.covered[i].off < end {
		return false
	}

	left := i > 0 && f.covered[i-1].end == off
	right := i < len(f.covered) && f.covered[i].off == end

	switch {
	case left && right:
		f.covered[i-1].end = f.covered[i].end
		f.covered = slices.Delete(f.covered, i, i+1)
	case left:
		f.covered[i-1].end = end
	case right:
		f.covered[i].off = off
	default:
		f.covered = slices.Insert(f.covered, i, span{off, end})
	}

	return true
}

// grow makes room for the state of slice i.
func (f *sliceFile) grow(i int64) {
	if int64(len(f.state)) <= i {
		f.state = append(f.state, make([]uint8, i+1-int64(len(f.state)))...)
		f.sums = append(f.sums, make([][16]byte, i+1-int64(len(f.sums)))...)
	}
}

// kill gives slice i up. The caller holds mu.
func (f *sliceFile) kill(i int64) {
	f.grow(i)

	if f.state[i] == sliceUnknown {
		f.state[i] = sliceDead
	}

	if j, ok := f.open[i]; ok {
		j.drop()
		delete(f.open, i)
	}
}

// taint gives the whole file up. The caller holds mu.
func (f *sliceFile) taint() {
	f.settle()
	f.tainted = true
}

// settle lets go of every slice that is not whole. The caller holds mu.
func (f *sliceFile) settle() {
	for i, j := range f.open {
		j.drop()
		delete(f.open, i)
	}
}

// wrote takes the n bytes at off: p, which the hasher owns until it calls
// release, or, when p is nil, bytes to read back from the file.
func (f *sliceFile) wrote(off, n int64, p []byte, release func()) {
	size := f.h.sliceSize

	f.mu.Lock()

	if f.tainted || !f.cover(off, off+n) {
		if !f.tainted {
			f.taint()
		}

		f.mu.Unlock()

		if release != nil {
			release()
		}

		return
	}

	// The piece is kept if there is room, read back later if it can be,
	// and otherwise its slices are given up.
	var held *pin

	if p != nil {
		if f.h.held.Add(n) > f.h.limit {
			f.h.held.Add(-n)

			p = nil
		} else {
			held = &pin{h: f.h, size: n, release: release}
			held.refs.Store(1)
		}
	}

	var ready []*sliceJob

	for at := off; at < off+n; {
		i := at / size
		end := min(off+n, (i+1)*size)

		f.grow(i)

		switch {
		case f.state[i] != sliceUnknown:
		case p == nil && f.src == nil:
			f.kill(i)
		default:
			j, ok := f.open[i]
			if !ok {
				j = &sliceJob{f: f, index: i}
				f.open[i] = j
			}

			s := segment{off: at, n: end - at}
			if p != nil {
				s.data, s.pin = p[at-off:end-off], held
				held.refs.Add(1)
			}

			j.segs = append(j.segs, s)
			j.have += s.n

			if j.have == size {
				delete(f.open, i)
				f.flying++
				ready = append(ready, j)
			}
		}

		at = end
	}

	f.mu.Unlock()

	if held != nil {
		held.drop()
	} else if release != nil {
		release()
	}

	f.h.enqueue(ready)
}

// wroteCopy is wrote for bytes the caller keeps: a copy of them is held
// when there is room for one.
func (f *sliceFile) wroteCopy(off int64, p []byte) {
	n := int64(len(p))

	if f.h.held.Load()+n > f.h.limit {
		f.wrote(off, n, nil, nil)
		return
	}

	buf := f.h.buffer(len(p))
	copy(*buf, p)

	f.wrote(off, n, *buf, func() { f.h.spare.Put(buf) })
}

// stored takes n bytes at off that are in the file already. They are read
// back when their slice is hashed, through the file's ReadBack if it has
// one and otherwise by load, now.
func (f *sliceFile) stored(off, n int64, load func(p []byte) error) {
	f.mu.Lock()
	src := f.src
	f.mu.Unlock()

	if src != nil {
		f.wrote(off, n, nil, nil)
		return
	}

	buf := make([]byte, n)
	if load == nil || load(buf) != nil {
		buf = nil
	}

	f.wrote(off, n, buf, nil)
}

// ripe reports whether what is queued should be hashed now: a full batch,
// or anything at all when no more is coming or the pieces held are in the
// way of new ones. The caller holds qmu.
func (h *Hasher) ripe() bool {
	return len(h.queue) >= h.lanes || (len(h.queue) > 0 && (h.flushing || h.held.Load() >= h.limit/2))
}

// enqueue hands whole slices to the goroutines that hash, starting one
// when there is a batch for it.
func (h *Hasher) enqueue(jobs []*sliceJob) {
	if len(jobs) == 0 {
		return
	}

	h.qmu.Lock()
	h.queue = append(h.queue, jobs...)
	h.startQueued()
	h.qmu.Unlock()
}

// startQueued starts a goroutine if there is work for one more. A batch
// that is not full is left to a goroutine that is running, if any. The
// caller holds qmu.
func (h *Hasher) startQueued() {
	if h.running < h.workers && h.ripe() && (h.running == 0 || len(h.queue) >= h.lanes) {
		h.running++
		h.wg.Add(1)

		go h.hashQueued()
	}
}

// flush has everything queued hashed, full batch or not, and returns when
// it is.
func (h *Hasher) flush() {
	h.qmu.Lock()
	h.flushing = true
	h.startQueued()
	h.qmu.Unlock()

	h.wg.Wait()

	h.qmu.Lock()
	h.flushing = false
	h.qmu.Unlock()
}

// hashQueued hashes batches from the queue until none is ripe.
func (h *Hasher) hashQueued() {
	defer h.wg.Done()

	w := sliceWorker{lanes: make([]lane, h.lanes)}

	for {
		h.qmu.Lock()

		if !h.ripe() {
			if len(h.queue) == 0 {
				h.queue = nil
			}

			h.running--
			h.qmu.Unlock()

			return
		}

		n := min(len(h.queue), h.lanes)
		w.batch = append(w.batch[:0], h.queue[:n]...)
		clear(h.queue[:n])
		h.queue = h.queue[n:]
		h.qmu.Unlock()

		w.hash()
	}
}

// sliceWorker is the working memory of one goroutine that hashes slices.
type sliceWorker struct {
	batch []*sliceJob
	lanes []lane
	ms    []*md5Stream
	ps    [][]byte
}

// lane is one slice being hashed: its segments in file order and how far
// into them hashing is.
type lane struct {
	job *sliceJob
	md5 md5Stream
	// seg and at are the segment being hashed and the bytes of it done.
	seg int
	at  int64
	// cur is what is in hand of the segment; buf holds it when it was
	// read back.
	cur []byte
	buf []byte
	bad bool
}

// next puts the next bytes of the slice in cur, or reports false at its
// end or when they cannot be read back.
func (l *lane) next() bool {
	for l.seg < len(l.job.segs) && l.at == l.job.segs[l.seg].n {
		l.seg, l.at = l.seg+1, 0
	}

	if l.seg == len(l.job.segs) {
		return false
	}

	s := l.job.segs[l.seg]

	if s.data != nil {
		l.cur, l.at = s.data, s.n

		return true
	}

	n := min(s.n-l.at, readBackChunk)
	if int64(cap(l.buf)) < n {
		l.buf = make([]byte, n)
	}

	l.cur = l.buf[:n]

	if _, err := l.job.f.src.ReadAt(l.cur, s.off+l.at); err != nil {
		l.bad = true

		return false
	}

	l.at += n

	return true
}

// hash hashes the slices of w.batch side by side and records their MD5s.
func (w *sliceWorker) hash() {
	for i, j := range w.batch {
		slices.SortFunc(j.segs, func(a, b segment) int {
			if a.off < b.off {
				return -1
			}

			return 1
		})

		l := &w.lanes[i]
		l.job, l.seg, l.at, l.cur, l.bad = j, 0, 0, nil, false
		l.md5.reset()
	}

	for {
		w.ms, w.ps = w.ms[:0], w.ps[:0]
		step := int64(-1)

		for i := range w.batch {
			l := &w.lanes[i]
			if l.bad || (len(l.cur) == 0 && !l.next()) {
				continue
			}

			if step < 0 || int64(len(l.cur)) < step {
				step = int64(len(l.cur))
			}

			w.ms = append(w.ms, &l.md5)
		}

		if len(w.ms) == 0 {
			break
		}

		// Every lane gives as many bytes as the one with the fewest in
		// hand, so that the lanes stay in step and are hashed together.
		for i := range w.batch {
			if l := &w.lanes[i]; !l.bad && len(l.cur) > 0 {
				w.ps = append(w.ps, l.cur[:step])
				l.cur = l.cur[step:]
			}
		}

		md5WriteEach(w.ms, w.ps)
	}

	for i, j := range w.batch {
		l := &w.lanes[i]
		f := j.f

		f.mu.Lock()

		if f.state[j.index] == sliceUnknown && !f.tainted {
			if l.bad {
				f.state[j.index] = sliceDead
			} else {
				f.state[j.index], f.sums[j.index] = sliceKnown, l.md5.sum()
			}
		}

		f.flying--
		f.mu.Unlock()

		j.drop()
		l.job, l.cur = nil, nil
	}

	clear(w.ps)
}

// settle lets go of the pieces of every slice that is not whole, once no
// more will come. Verify reads those slices.
func (h *Hasher) settle() {
	h.mu.Lock()
	defer h.mu.Unlock()

	for _, f := range h.files {
		if f.sl != nil {
			f.sl.mu.Lock()
			f.sl.settle()
			f.sl.mu.Unlock()
		}
	}
}

// sliced is what a Hasher knows of a file's slices.
type sliced struct {
	state []uint8
	sums  [][16]byte
	// extent is the end of the last byte handed over.
	extent int64
}

// sliced returns a copy of what was hashed of the file called name, slice
// by slice, or false when there is nothing that can be trusted.
func (h *Hasher) sliced(name string, sliceSize int64) (*sliced, bool) {
	if h == nil || !h.bySlice || h.sliceSize != sliceSize {
		return nil, false
	}

	h.mu.Lock()
	fh, ok := h.files[name]
	h.mu.Unlock()

	if !ok || fh.sl == nil {
		return nil, false
	}

	f := fh.sl

	f.mu.Lock()
	defer f.mu.Unlock()

	// A slice being hashed right now means the download is not over;
	// Verify reads such a file like any other.
	if f.tainted || f.flying > 0 {
		return nil, false
	}

	out := &sliced{state: slices.Clone(f.state), sums: slices.Clone(f.sums)}
	if len(f.covered) > 0 {
		out.extent = f.covered[len(f.covered)-1].end
	}

	return out, true
}

// check compares the file at p with f slice by slice: the slices hashed
// while the file was written by their MD5s, the others by reading them. It
// reports false when it has not judged the file and the caller must hash
// it whole.
//
// When it finds no bad slice it has not computed the file's own MD5, and
// the file counts as having it. That holds because of what was checked:
// the recovery set gives an MD5 for every slice of the file, each of them
// matched, and the file is exactly as long as the set says. A file is its
// slices end to end, the last one padded with zeros to the slice size
// before it is hashed. The padding is why the length matters: slices alone
// cannot tell a file from one that is longer or shorter by zeros at the
// end, so a file of another length is not judged here. With the length
// equal, two files with the same slice MD5s differ only if two slices
// collide under MD5, and the file's own MD5 stands on nothing stronger. A
// file no longer than one slice is not judged here either: its one MD5
// over padded bytes is no more than half of what the two together say.
//
// The one thing this accepts that hashing the whole file would not is a
// recovery set that contradicts itself, giving a file MD5 that is not the
// MD5 of the bytes its own slice checksums describe.
func (s *sliced) check(ctx context.Context, fsys fs.FS, p string, f *File, sliceSize int64) (bad []int, judged bool, err error) {
	total := (f.Size + sliceSize - 1) / sliceSize

	// Hashing that ran past the declared size took in bytes that are not
	// the file's.
	if total < 2 || int64(len(f.Slices)) != total || s.extent > f.Size || !sameSize(fsys, p, f.Size) {
		return nil, false, nil
	}

	var (
		file fs.File
		buf  []byte
	)

	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()

	for i := range total {
		if i < int64(len(s.state)) && s.state[i] == sliceKnown {
			if s.sums[i] != f.Slices[i].MD5 {
				bad = append(bad, int(i))
			}

			continue
		}

		if err := ctx.Err(); err != nil {
			return nil, false, err
		}

		if file == nil {
			if file, err = fsys.Open(p); err != nil {
				return nil, false, err
			}

			buf = make([]byte, sliceSize)
		}

		if err := readSlice(file, buf, i*sliceSize, min(sliceSize, f.Size-i*sliceSize)); err != nil {
			if errors.Is(err, errors.ErrUnsupported) {
				return nil, false, nil
			}

			return nil, false, err
		}

		if md5.Sum(buf) != f.Slices[i].MD5 { //nolint:gosec // see import
			bad = append(bad, int(i))
		}
	}

	return bad, true, nil
}

// readSlice fills buf with the n bytes of file at off and zeros after
// them. A file that ends early reads as zeros from there, as hashFile has
// it.
func readSlice(file fs.File, buf []byte, off, n int64) error {
	var (
		got int
		err error
	)

	switch r := file.(type) {
	case io.ReaderAt:
		got, err = r.ReadAt(buf[:n], off)
	case io.Seeker:
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			return err
		}

		got, err = io.ReadFull(file, buf[:n])
	default:
		return errors.ErrUnsupported
	}

	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}

	clear(buf[got:])

	return nil
}
