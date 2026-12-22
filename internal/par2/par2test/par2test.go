// Package par2test makes small PAR2 recovery sets for tests of the code
// that verifies and repairs with them. It shares nothing with package
// par2: the packets and the Reed-Solomon arithmetic are written out again
// from the PAR 2.0 specification, so a test that repairs with a set made
// here checks one implementation against another.
package par2test

import (
	"bytes"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"slices"
)

// File is one file a recovery set protects.
type File struct {
	Name string
	Data []byte
}

// Set is a recovery set over some files.
type Set struct {
	sliceSize int
	id        [16]byte
	critical  []byte
	// inputs are the files' slices, padded with zeros, in the order of the
	// main packet.
	inputs [][]byte
}

var (
	magic    = []byte("PAR2\x00PKT")
	typeMain = []byte("PAR 2.0\x00Main\x00\x00\x00\x00")
	typeDesc = []byte("PAR 2.0\x00FileDesc")
	typeIFSC = []byte("PAR 2.0\x00IFSC\x00\x00\x00\x00")
	typeRecv = []byte("PAR 2.0\x00RecvSlic")
)

// New describes files, none of them empty, in slices of sliceSize bytes,
// which must be a multiple of four.
func New(sliceSize int, files []File) *Set {
	if sliceSize <= 0 || sliceSize%4 != 0 {
		panic("par2test: slice size must be a positive multiple of 4")
	}

	type entry struct {
		id         [16]byte
		desc, ifsc []byte
		slices     [][]byte
	}

	entries := make([]entry, 0, len(files))

	for _, f := range files {
		if len(f.Data) == 0 {
			panic("par2test: empty file " + f.Name)
		}

		head := md5.Sum(f.Data[:min(len(f.Data), 16<<10)]) //nolint:gosec // see import
		whole := md5.Sum(f.Data)                           //nolint:gosec // see import
		size := binary.LittleEndian.AppendUint64(nil, uint64(len(f.Data)))

		e := entry{id: md5.Sum(slices.Concat(head[:], size, []byte(f.Name)))} //nolint:gosec // see import

		name := []byte(f.Name)
		for len(name)%4 != 0 {
			name = append(name, 0)
		}

		e.desc = slices.Concat(e.id[:], whole[:], head[:], size, name)
		e.ifsc = bytes.Clone(e.id[:])

		for off := 0; off < len(f.Data); off += sliceSize {
			block := make([]byte, sliceSize)
			copy(block, f.Data[off:])

			sum := md5.Sum(block) //nolint:gosec // see import
			e.ifsc = append(e.ifsc, sum[:]...)
			e.ifsc = binary.LittleEndian.AppendUint32(e.ifsc, crc32.ChecksumIEEE(block))
			e.slices = append(e.slices, block)
		}

		entries = append(entries, e)
	}

	// File ids are listed as numbers, least significant byte first.
	slices.SortFunc(entries, func(a, b entry) int {
		for i := 15; i >= 0; i-- {
			if a.id[i] != b.id[i] {
				return int(a.id[i]) - int(b.id[i])
			}
		}

		return 0
	})

	main := binary.LittleEndian.AppendUint64(nil, uint64(sliceSize))
	main = binary.LittleEndian.AppendUint32(main, uint32(len(entries)))

	for _, e := range entries {
		main = append(main, e.id[:]...)
	}

	s := &Set{sliceSize: sliceSize, id: md5.Sum(main)} //nolint:gosec // see import
	s.critical = s.packet(typeMain, main)

	for _, e := range entries {
		s.critical = append(s.critical, s.packet(typeDesc, e.desc)...)
		s.critical = append(s.critical, s.packet(typeIFSC, e.ifsc)...)
		s.inputs = append(s.inputs, e.slices...)
	}

	return s
}

func (s *Set) packet(typ, body []byte) []byte {
	sum := md5.Sum(slices.Concat(s.id[:], typ, body)) //nolint:gosec // see import

	out := bytes.Clone(magic)
	out = binary.LittleEndian.AppendUint64(out, uint64(64+len(body)))
	out = append(out, sum[:]...)
	out = append(out, s.id[:]...)
	out = append(out, typ...)

	return append(out, body...)
}

// Slices returns how many slices the set's files have.
func (s *Set) Slices() int { return len(s.inputs) }

// Index returns the set's index file: the packets that describe the
// files, with no recovery slices.
func (s *Set) Index() []byte { return bytes.Clone(s.critical) }

// Volume returns a recovery volume holding count recovery slices with the
// exponents from first on. Like volumes made by other programs it starts
// with a recovery slice and repeats the packets that describe the files.
func (s *Set) Volume(first, count int) []byte {
	var out []byte

	for e := first; e < first+count; e++ {
		body := binary.LittleEndian.AppendUint32(nil, uint32(e))
		out = append(out, s.packet(typeRecv, append(body, s.recovery(e)...))...)
	}

	return append(out, s.critical...)
}

// VolumeName returns the name programs give the volume of base.par2 that
// Volume(first, count) returns.
func VolumeName(base string, first, count int) string {
	return fmt.Sprintf("%s.vol%02d+%02d.par2", base, first, count)
}

// recovery computes the recovery slice with the given exponent: over
// GF(2^16), the sum of every input slice times its constant to that power.
func (s *Set) recovery(exponent int) []byte {
	field.init()

	out := make([]byte, s.sliceSize)
	n := 0

	for _, in := range s.inputs {
		// The constant of each input slice is 2 to the next power that has
		// no factor in common with 65535.
		n++
		for n%3 == 0 || n%5 == 0 || n%17 == 0 || n%257 == 0 {
			n++
		}

		c := field.exp[(n*exponent)%65535]

		for w := 0; w < len(in); w += 2 {
			v := field.mul(binary.LittleEndian.Uint16(in[w:]), c)
			out[w] ^= byte(v)
			out[w+1] ^= byte(v >> 8)
		}
	}

	return out
}

// gf is GF(2^16) with the generator polynomial 0x1100B.
type gf struct {
	exp  []uint16
	log  []int
	done bool
}

var field gf

func (g *gf) init() {
	if g.done {
		return
	}

	g.exp = make([]uint16, 65535)
	g.log = make([]int, 65536)

	x := 1
	for i := range 65535 {
		g.exp[i] = uint16(x)
		g.log[x] = i

		if x <<= 1; x&0x10000 != 0 {
			x ^= 0x1100B
		}
	}

	g.done = true
}

func (g *gf) mul(a, b uint16) uint16 {
	if a == 0 || b == 0 {
		return 0
	}

	return g.exp[(g.log[a]+g.log[b])%65535]
}
