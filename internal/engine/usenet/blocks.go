package usenet

import (
	"crypto/md5"
	"path"
	"strings"
	"sync"

	"github.com/getnabbed/agent/internal/par2"
)

// recoverySliceOverhead is what a recovery slice takes in a PAR2 file
// beyond the slice itself: its packet header and exponent.
const recoverySliceOverhead = 68

// blockTally counts, while a release downloads, the PAR2 slices that
// articles missing from every provider have damaged, against the most
// recovery slices the release's PAR2 files can hold. Repair restores whole
// slices: a release can be beyond repair while the bytes it lacks are far
// fewer than its PAR2 files hold, when slices are larger than articles or
// do not line up with them. See beyondRepairBlocks.
//
// The count is a lower bound on what verification will find, and the
// recovery figure an upper bound on what repair can obtain:
//
//   - A file counts only when it is the file of the recovery set that the
//     download's PAR2 index describes: by its first 16 KiB and size, or by
//     its name where the first article is missing. Two files that claim the
//     same set file leave it out.
//   - A slice counts only when a run of missing articles is known to cover
//     part of it: from the end of the written article before the run to
//     the start of the written article after it, or to the file's ends.
//     Where an article would have been is never guessed from its number.
//   - A file whose written articles are not in the order of their numbers,
//     or do not fit the size the set gives it, stops counting.
//   - Every PAR2 file counts as recovery data for its full size in the
//     NZB: a recovery slice cannot take less room than its size and its
//     packet header. The NZB's sizes are of encoded articles, never smaller
//     than what they hold; should the written articles show otherwise,
//     nothing is concluded.
//   - Nothing is counted for a release with more than one recovery set, or
//     with a PAR2 index that could not be read whole, or where
//     recoveryCapacity does not trust the names.
type blockTally struct {
	mu        sync.Mutex
	sliceSize int64
	recovery  int64
	files     map[int]*tallyFile
	lost      int64
	// encoded and decoded add up the articles written: their sizes in the
	// NZB and the bytes they held.
	encoded, decoded int64
}

const (
	segPending uint8 = iota
	segWritten
	segMissing
)

type tallySeg struct {
	off, n int64
	state  uint8
}

type tallyFile struct {
	// size is the file's size in the recovery set.
	size int64
	segs []tallySeg
	// bad marks the slices counted, one bit each.
	bad  []uint64
	lost int64
	// out is set once the file is found not to be laid out as assumed.
	out bool
}

// wrote records that article s of file i went to [off, off+n) of a file
// whose articles say it is fileSize long; encoded is its size in the NZB.
// It reports whether that added to the count: the article closed a run of
// missing ones.
func (t *blockTally) wrote(i, s int, off, n, fileSize, encoded int64) bool {
	if t == nil {
		return false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	t.encoded += encoded
	t.decoded += n

	f := t.files[i]
	if f == nil || f.out || s < 0 || s >= len(f.segs) || f.segs[s].state != segPending {
		return false
	}

	before := t.lost
	t.place(f, s, off, n, fileSize)

	return t.lost > before
}

// place puts a written article in its file and counts what it settles.
func (t *blockTally) place(f *tallyFile, s int, off, n, fileSize int64) {
	f.segs[s] = tallySeg{off: off, n: n, state: segWritten}

	if fileSize != f.size || off < 0 || off+n > f.size {
		t.drop(f)
		return
	}

	if s > 0 {
		switch prev := f.segs[s-1]; {
		case prev.state == segWritten && prev.off+prev.n > off:
			t.drop(f)
			return
		case prev.state == segMissing:
			t.settle(f, s-1)
		}
	}

	if s+1 < len(f.segs) && !f.out {
		switch next := f.segs[s+1]; {
		case next.state == segWritten && off+n > next.off:
			t.drop(f)
		case next.state == segMissing:
			t.settle(f, s+1)
		}
	}
}

// missing records that no provider has article s of file i.
func (t *blockTally) missing(i, s int) {
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	f := t.files[i]
	if f == nil || f.out || s < 0 || s >= len(f.segs) || f.segs[s].state != segPending {
		return
	}

	f.segs[s].state = segMissing
	t.settle(f, s)
}

// settle counts the slices the run of missing articles around s covers,
// once the articles on both sides of the run say where it begins and ends.
func (t *blockTally) settle(f *tallyFile, s int) {
	a, b := s, s
	for a > 0 && f.segs[a-1].state == segMissing {
		a--
	}

	for b+1 < len(f.segs) && f.segs[b+1].state == segMissing {
		b++
	}

	var start, end int64

	switch {
	case a == 0:
	case f.segs[a-1].state == segWritten:
		start = f.segs[a-1].off + f.segs[a-1].n
	default:
		return
	}

	switch {
	case b+1 == len(f.segs):
		end = f.size
	case f.segs[b+1].state == segWritten:
		end = f.segs[b+1].off
	default:
		return
	}

	if start > end {
		t.drop(f)
		return
	}

	for k := start / t.sliceSize; k*t.sliceSize < end; k++ {
		if w, bit := k/64, uint64(1)<<(k%64); f.bad[w]&bit == 0 {
			f.bad[w] |= bit
			f.lost++
			t.lost++
		}
	}
}

// drop takes a file out of the count.
func (t *blockTally) drop(f *tallyFile) {
	t.lost -= f.lost
	f.lost, f.out, f.bad, f.segs = 0, true, nil, nil
}

// beyond reports whether more slices are damaged than the release's PAR2
// files can hold recovery slices, and both figures.
func (t *blockTally) beyond() (lost, recovery int64, beyond bool) {
	if t == nil {
		return 0, 0, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	return t.lost, t.recovery, t.encoded >= t.decoded && t.lost > t.recovery
}

// startTally starts counting damaged slices against the recovery set the
// probe read, for the early stop of beyondRepairBlocks. It runs before any
// file is moved, with only the probed articles written.
func (p *probe) startTally(set *par2.Set) {
	d := p.d

	if set == nil || set.SliceSize <= 0 || !d.main || !d.repairKnown {
		return
	}

	t := &blockTally{sliceSize: set.SliceSize, files: map[int]*tallyFile{}}

	// Which NZB file is which file of the set. A claim by content beats
	// one by name; a set file claimed twice the same way is left out, and
	// so is an NZB file that claims two.
	type claim struct {
		file    int
		content bool
		twice   bool
	}

	claims := map[*par2.File]*claim{}
	claimed := map[int]int{}

	note := func(f *par2.File, i int, content bool) {
		claimed[i]++

		switch c := claims[f]; {
		case c == nil:
			claims[f] = &claim{file: i, content: content}
		case content && !c.content:
			*c = claim{file: i, content: true}
		case content == c.content:
			c.twice = true
		}
	}

	for _, i := range p.included {
		if c := p.files[i].class; c == classIndex || c == classVolume {
			continue
		}

		name := d.nzb.Files[i].Name
		size := d.ckpt.size(i)
		head, whole := p.head16k(i, size)

		for k, f := range set.Files {
			switch {
			case whole && size == f.Size && head == f.MD5_16k:
				note(f, i, true)
			case !whole && (size == 0 || size == f.Size) && (name == f.Name || name == SafeName(f.Name, k)):
				note(f, i, false)
			}
		}
	}

	for f, c := range claims {
		if c.twice || claimed[c.file] != 1 || f.Size <= 0 {
			continue
		}

		slices := f.SliceCount(set.SliceSize)
		t.files[c.file] = &tallyFile{
			size: f.Size,
			segs: make([]tallySeg, len(d.nzb.Files[c.file].Segments)),
			bad:  make([]uint64, (slices+63)/64),
		}
	}

	// What can hold recovery slices: every file named as a PAR2 file and
	// every file the probe found to be one. beyondRepair's figure is of the
	// same files, and the count is only kept where that one is trusted.
	for i := range d.nzb.Files {
		f := &d.nzb.Files[i]

		hold := strings.EqualFold(path.Ext(f.Name), ".par2")
		if pf := p.files[i]; pf != nil && !hold {
			hold = pf.class == classIndex || pf.class == classVolume
		}

		if hold {
			t.recovery += f.Bytes() / (set.SliceSize + recoverySliceOverhead)
		}
	}

	// The probed articles are already written or known to be missing.
	for i := range t.files {
		segs := d.nzb.Files[i].Segments

		for _, s := range d.spansOf(i) {
			t.wrote(i, s.seg, s.off, s.n, d.ckpt.size(i), segs[s.seg].Bytes)
		}
	}

	d.spansMu.Lock()
	lost := d.probeLost
	d.spansMu.Unlock()

	for _, l := range lost {
		t.missing(l[0], l[1])
	}

	d.blocks = t
}

// head16k returns the MD5 of the first 16 KiB of file i, as PAR2 hashes
// it, when the probe's first article of the file holds all of it.
func (p *probe) head16k(i int, size int64) ([16]byte, bool) {
	const head = 16 << 10

	want := min(int64(head), size)
	if want <= 0 {
		return [16]byte{}, false
	}

	for _, s := range p.d.spansOf(i) {
		if s.seg != 0 || s.off != 0 || s.n < want {
			continue
		}

		buf, err := p.read(i, s)
		if err != nil {
			return [16]byte{}, false
		}

		return md5.Sum(buf[:want]), true
	}

	return [16]byte{}, false
}
