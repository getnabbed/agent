package rarmap

import (
	"fmt"
	"hash/crc32"
	"io"
	"sort"
)

// mulCRC multiplies two polynomials modulo the CRC-32 polynomial, both in
// the reflected form CRC-32 uses, where the top bit is x^0.
func mulCRC(a, b uint32) uint32 {
	var p uint32

	for bit := uint32(1) << 31; bit != 0 && a != 0; bit >>= 1 {
		if a&bit != 0 {
			p ^= b
			a &^= bit
		}

		// b = b * x
		if b&1 != 0 {
			b = b>>1 ^ crc32.IEEE
		} else {
			b >>= 1
		}
	}

	return p
}

// shiftCRC returns x^(8n) modulo the CRC-32 polynomial: the factor that
// carries a CRC past n more bytes.
func shiftCRC(n int64) uint32 {
	p := uint32(1) << 31 // x^0
	q := uint32(1) << 23 // x^8

	for ; n > 0; n >>= 1 {
		if n&1 != 0 {
			p = mulCRC(p, q)
		}

		q = mulCRC(q, q)
	}

	return p
}

// CombineCRC returns the IEEE CRC32 of A followed by B, given the CRC32
// of A, the CRC32 of B and the length of B. It lets the checksum of a
// file be put together from the checksums of pieces written in any order,
// such as the CRC every decoded article already has, without reading the
// file back.
func CombineCRC(a, b uint32, lenB int64) uint32 {
	return mulCRC(shiftCRC(lenB), a) ^ b
}

// Tally collects the CRC32 of the pieces of one final file as they are
// written, in any order, so the file can be checked against the checksums
// in the RAR headers with no pass over it. Get one from Mapping.NewTally.
//
// Adjacent pieces are merged as they arrive, so a download that writes
// roughly in order keeps only a few entries. A Tally is not safe for
// concurrent use.
//
// A tally made Fine keeps its pieces apart instead, up to a size, so that
// it survives a repair: Drop takes out the pieces a repair wrote over,
// Fill reads those parts of the file again, and the rest of the file is
// still vouched for by what was tallied when it was written.
type Tally struct {
	m      *Mapping
	file   int
	pieces []tallyPiece // sorted by offset, never overlapping
	bad    bool
	// grain, when not zero, is the most bytes a merged piece may hold.
	grain int64
}

// Fine makes the tally keep pieces apart rather than merge all that touch:
// a merged piece holds at most a megabyte, or a two-thousandth of the
// file if that is more, so that a file of any size keeps a few thousand.
// It returns the tally.
func (t *Tally) Fine() *Tally {
	if !t.bad {
		t.grain = max(1<<20, t.m.Files[t.file].Size/2048)
	}

	return t
}

// merges reports whether pieces of a and b bytes may become one.
func (t *Tally) merges(a, b int64) bool { return t.grain == 0 || a+b <= t.grain }

type tallyPiece struct {
	off, n int64
	crc    uint32
}

// NewTally returns an empty tally for the file numbered file.
func (m *Mapping) NewTally(file int) *Tally {
	return &Tally{m: m, file: file, bad: file < 0 || file >= len(m.Files)}
}

// Add records that the n bytes written at offset off of the file have the
// given IEEE CRC32. Pass the pieces exactly as Mapping.Split hands them
// out: a piece never crosses from one part of the file to the next. A
// piece that overlaps one already added, as when an article is written
// twice or a slice is repaired, spoils the tally: Check then reports it
// incomplete and the file must be read with Mapping.CheckFile instead.
func (t *Tally) Add(off, n int64, crc uint32) {
	if t.bad || n <= 0 {
		t.bad = t.bad || n < 0
		return
	}

	e := t.extent(off)
	if off < 0 || e < 0 {
		t.bad = true
		return
	}

	ext := t.m.Files[t.file].Extents[e]
	if n > ext.FileOff+ext.Len-off {
		t.bad = true
		return
	}

	k := sort.Search(len(t.pieces), func(i int) bool { return t.pieces[i].off >= off })

	if (k > 0 && t.pieces[k-1].off+t.pieces[k-1].n > off) || (k < len(t.pieces) && off+n > t.pieces[k].off) {
		t.bad = true
		return
	}

	p := tallyPiece{off: off, n: n, crc: crc}

	// Merge with the piece after and the piece before, when they touch
	// and lie in the same part of the file.
	if k < len(t.pieces) && t.pieces[k].off == off+n && t.pieces[k].off < ext.FileOff+ext.Len && t.merges(n, t.pieces[k].n) {
		next := t.pieces[k]
		p.crc = CombineCRC(p.crc, next.crc, next.n)
		p.n += next.n
		t.pieces = append(t.pieces[:k], t.pieces[k+1:]...)
	}

	if k > 0 && t.pieces[k-1].off+t.pieces[k-1].n == off && off > ext.FileOff && t.merges(t.pieces[k-1].n, p.n) {
		prev := &t.pieces[k-1]
		prev.crc = CombineCRC(prev.crc, p.crc, p.n)
		prev.n += p.n

		return
	}

	t.pieces = append(t.pieces, tallyPiece{})
	copy(t.pieces[k+1:], t.pieces[k:])
	t.pieces[k] = p
}

// extent returns the index of the file's extent holding offset off.
func (t *Tally) extent(off int64) int {
	exts := t.m.Files[t.file].Extents

	k := sort.Search(len(exts), func(i int) bool { return exts[i].FileOff+exts[i].Len > off })
	if k == len(exts) || exts[k].FileOff > off {
		return -1
	}

	return k
}

// Check holds the tally against the checksums in the RAR headers, as
// Mapping.CheckFile does by reading the file. complete is false while
// pieces are missing or the tally was spoiled; damaged is then
// meaningless. Otherwise damaged lists the volumes whose parts of the
// file are damaged, nil when the file is good.
func (t *Tally) Check() (damaged []int, complete bool) {
	if t.bad {
		return nil, false
	}

	f := &t.m.Files[t.file]
	if !f.Complete {
		return nil, false
	}

	var (
		whole          uint32
		unchecked, all []int
		k              int
	)

	for _, e := range f.Extents {
		// The pieces that tile this part of the file, end to end.
		var (
			part uint32
			at   = e.FileOff
		)

		for ; k < len(t.pieces) && t.pieces[k].off == at && at < e.FileOff+e.Len; k++ {
			part = CombineCRC(part, t.pieces[k].crc, t.pieces[k].n)
			at += t.pieces[k].n
		}

		if at != e.FileOff+e.Len {
			return nil, false
		}

		whole = CombineCRC(whole, part, e.Len)
		all = append(all, e.Volume)

		switch {
		case !e.HasCRC32:
			unchecked = append(unchecked, e.Volume)
		case part != e.CRC32:
			damaged = append(damaged, e.Volume)
		}
	}

	if k != len(t.pieces) {
		return nil, false
	}

	if len(damaged) > 0 || f.Size == 0 || whole == f.CRC32 {
		return damaged, true
	}

	if len(unchecked) == 0 {
		return all, true
	}

	return unchecked, true
}

// Drop takes out of the tally every piece that shares a byte with the n
// bytes at off, as after something else wrote there: a repair. What it
// takes out is no longer vouched for until it is added again; see Fill.
func (t *Tally) Drop(off, n int64) {
	if t.bad || n <= 0 {
		return
	}

	lo := sort.Search(len(t.pieces), func(i int) bool { return t.pieces[i].off+t.pieces[i].n > off })
	hi := sort.Search(len(t.pieces), func(i int) bool { return t.pieces[i].off >= off+n })

	if lo < hi {
		t.pieces = append(t.pieces[:lo], t.pieces[hi:]...)
	}
}

// Fill reads from r, the file, every part of it the tally does not cover
// and adds it, and returns how many bytes that was. After it, Check finds
// the tally complete: of bytes as they were written where the tally had
// them, and as they are in the file now everywhere else.
func (t *Tally) Fill(r io.ReaderAt) (int64, error) {
	if t.bad {
		return 0, nil
	}

	f := &t.m.Files[t.file]

	var (
		gaps []Range
		k    int
	)

	for _, e := range f.Extents {
		for at, end := e.FileOff, e.FileOff+e.Len; at < end; {
			if k < len(t.pieces) && t.pieces[k].off == at {
				at += t.pieces[k].n
				k++

				continue
			}

			next := end
			if k < len(t.pieces) && t.pieces[k].off < end {
				next = t.pieces[k].off
			}

			gaps = append(gaps, Range{Off: at, Len: next - at})
			at = next
		}
	}

	var (
		buf  []byte
		read int64
	)

	for _, g := range gaps {
		if buf == nil {
			buf = make([]byte, copyBuffer)
		}

		sum := crc32.NewIEEE()

		n, err := io.CopyBuffer(sum, io.NewSectionReader(r, g.Off, g.Len), buf)
		if err == nil && n != g.Len {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return read, fmt.Errorf("read %q at %d: %w", f.Name, g.Off+n, err)
		}

		t.Add(g.Off, g.Len, sum.Sum32())
		read += g.Len
	}

	return read, nil
}

// MoveTo returns a tally of the file numbered file of m that holds what
// this one holds, for a mapping that extends the one this was made for:
// the same file, with more of its parts known. Pieces that do not fit the
// file there spoil the result.
func (t *Tally) MoveTo(m *Mapping, file int) *Tally {
	out := m.NewTally(file)
	out.bad = out.bad || t.bad

	if t.grain != 0 {
		out.Fine()
	}

	for _, p := range t.pieces {
		out.Add(p.off, p.n, p.crc)
	}

	return out
}

// Locate calls fn for each run of payload in the range [off, off+n) of
// the mapped volume vol: the file it belongs to, by its index in Files,
// and where in that file it lies.
func (m *Mapping) Locate(vol int, off, n int64, fn func(file int, at, n int64)) error {
	vm, err := m.volume(vol)
	if err != nil {
		return err
	}

	return vm.each(off, n, func(file int, at, lo, hi int64) error {
		if file != Sidecar {
			fn(file, at, hi-lo)
		}

		return nil
	})
}
