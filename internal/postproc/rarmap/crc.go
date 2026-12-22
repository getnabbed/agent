package rarmap

import (
	"hash/crc32"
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
type Tally struct {
	m      *Mapping
	file   int
	pieces []tallyPiece // sorted by offset, never overlapping
	bad    bool
}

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
	if k < len(t.pieces) && t.pieces[k].off == off+n && t.pieces[k].off < ext.FileOff+ext.Len {
		next := t.pieces[k]
		p.crc = CombineCRC(p.crc, next.crc, next.n)
		p.n += next.n
		t.pieces = append(t.pieces[:k], t.pieces[k+1:]...)
	}

	if k > 0 && t.pieces[k-1].off+t.pieces[k-1].n == off && off > ext.FileOff {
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
	if !f.Complete || len(t.pieces) != len(f.Extents) {
		return nil, false
	}

	var (
		whole          uint32
		unchecked, all []int
	)

	for i, e := range f.Extents {
		p := t.pieces[i]
		if p.off != e.FileOff || p.n != e.Len {
			return nil, false
		}

		whole = CombineCRC(whole, p.crc, p.n)
		all = append(all, e.Volume)

		switch {
		case !e.HasCRC32:
			unchecked = append(unchecked, e.Volume)
		case p.crc != e.CRC32:
			damaged = append(damaged, e.Volume)
		}
	}

	if len(damaged) > 0 || f.Size == 0 || whole == f.CRC32 {
		return damaged, true
	}

	if len(unchecked) == 0 {
		return all, true
	}

	return unchecked, true
}
