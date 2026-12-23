package gen

import (
	"bufio"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
)

// A built-in PAR 2.0 encoder, so releases can be generated where
// par2cmdline is not installed, and several times faster than it makes
// them. It is written from the specification ("Parity Volume Set
// Specification 2.0", 2003) and shares no code with the agent's own PAR2
// package, which the generated sets are then verified and repaired by.
//
// A recovery set is a list of packets. The main packet gives the slice
// size and the files, each identified by an MD5 over its first 16 KiB,
// its length and its name. A file description packet and a slice checksum
// packet per file give its hashes. Recovery slice e is, over GF(2^16) with
// the polynomial 0x1100B and 16-bit little-endian words,
//
//	the sum over every input slice i of (c_i ^ e) * slice i
//
// where the input slices are the files' slices in the main packet's order,
// each file's last padded with zeros, and c_i is 2 to the i-th power that
// has no factor in common with 65535.

const (
	// par2Batch is how many input slices are multiplied into the recovery
	// slices at a time, and par2Tile how many bytes of each are worked on
	// before moving along: a tile of every input in a batch, and the
	// tables that multiply them, stay in a small core's cache while every
	// recovery slice takes its turn.
	par2Batch = 4
	par2Tile  = 16 << 10
	// par2Memory bounds the recovery slices held at once. A set with more
	// is encoded in several passes over the files.
	par2Memory = 768 << 20

	par2Head16k = 16 << 10
	gfPoly      = 0x1100B
	gfOrder     = 65535
)

var (
	par2Magic   = []byte("PAR2\x00PKT")
	par2Main    = []byte("PAR 2.0\x00Main\x00\x00\x00\x00")
	par2Desc    = []byte("PAR 2.0\x00FileDesc")
	par2IFSC    = []byte("PAR 2.0\x00IFSC\x00\x00\x00\x00")
	par2Recv    = []byte("PAR 2.0\x00RecvSlic")
	par2Creator = []byte("PAR 2.0\x00Creator\x00")
)

// gfExp is 2 to every power below 65535.
var gfExp = sync.OnceValue(func() *[gfOrder]uint16 {
	var t [gfOrder]uint16

	x := uint32(1)
	for i := range t {
		t[i] = uint16(x)

		if x <<= 1; x&0x10000 != 0 {
			x ^= gfPoly
		}
	}

	return &t
})

// gfTable multiplies by one constant: the product of a word is lo of its
// low byte plus hi of its high byte.
type gfTable struct {
	lo, hi [256]uint16
}

// set fills t for the constant c.
func (t *gfTable) set(c uint16) {
	// basis[j] is c times 2^j, by repeated doubling.
	var basis [16]uint16

	x := uint32(c)
	for j := range basis {
		basis[j] = uint16(x)

		if x <<= 1; x&0x10000 != 0 {
			x ^= gfPoly
		}
	}

	// Multiplication is linear, so each entry is an earlier one plus the
	// basis element of its lowest set bit.
	for b := 1; b < 256; b++ {
		k := bits.TrailingZeros(uint(b))
		rest := b & (b - 1)
		t.lo[b] = t.lo[rest] ^ basis[k]
		t.hi[b] = t.hi[rest] ^ basis[8+k]
	}
}

// mulAdd adds t's constant times src to dst. Both hold little-endian
// words and have the same even length.
func (t *gfTable) mulAdd(dst, src []byte) {
	dst = dst[:len(src)]
	n := len(src) &^ 7

	for i := 0; i < n; i += 8 {
		s := binary.LittleEndian.Uint64(src[i:])
		p := uint64(t.lo[byte(s)]^t.hi[byte(s>>8)]) |
			uint64(t.lo[byte(s>>16)]^t.hi[byte(s>>24)])<<16 |
			uint64(t.lo[byte(s>>32)]^t.hi[byte(s>>40)])<<32 |
			uint64(t.lo[byte(s>>48)]^t.hi[byte(s>>56)])<<48

		binary.LittleEndian.PutUint64(dst[i:], binary.LittleEndian.Uint64(dst[i:])^p)
	}

	for i := n; i+1 < len(src); i += 2 {
		p := t.lo[src[i]] ^ t.hi[src[i+1]]
		dst[i] ^= byte(p)
		dst[i+1] ^= byte(p >> 8)
	}
}

// par2File is one file of a recovery set being made.
type par2File struct {
	path string
	name string
	size int64
	id   [16]byte
	// head and whole are the MD5 of the first 16 KiB and of the file.
	head, whole [16]byte
	// sums holds each slice's MD5 and CRC32, as the checksum packet lists
	// them.
	sums []byte
	// first is the number of the file's first slice among the set's.
	first int
}

func (f *par2File) slices(slice int64) int { return int((f.size + slice - 1) / slice) }

// par2Set is a recovery set being made.
type par2Set struct {
	slice int64
	files []*par2File
	// logs holds, for every input slice, the power of two that is its
	// constant.
	logs []int
	id   [16]byte
	// critical is the main packet and every file's two packets, which
	// each file of the set carries.
	critical []byte
}

// writePAR2 makes a recovery set for the files at paths in dir, with
// slices of slice bytes and recovery recovery slices: stem.par2 and
// volumes stem.volNNN+NN.par2 holding 1, 2, 4, ... slices as par2cmdline
// lays them out. It returns the index file followed by the volumes.
func writePAR2(ctx context.Context, dir, stem string, paths []string, slice int64, recovery int) ([]string, error) {
	if slice <= 0 || slice%4 != 0 {
		return nil, fmt.Errorf("slice size %d is not a positive multiple of four", slice)
	}

	if recovery < 1 || recovery > gfOrder {
		return nil, fmt.Errorf("cannot make %d recovery slices", recovery)
	}

	set := &par2Set{slice: slice}
	if err := set.describe(paths); err != nil {
		return nil, err
	}

	vols := par2Volumes(stem, recovery)
	out := &par2Writer{set: set, dir: dir, vols: vols}

	// As many recovery slices at a time as the memory bound allows, each
	// set of them in one pass over the files. The first pass hashes too.
	per := int(max(par2Memory/slice, 1))

	for first := 0; first < recovery; first += per {
		rows := min(per, recovery-first)

		acc, err := set.encode(ctx, first, rows, first == 0)
		if err != nil {
			return nil, err
		}

		if first == 0 {
			set.seal()
		}

		for r := range rows {
			if err := out.recovery(first+r, acc[int64(r)*slice:int64(r+1)*slice]); err != nil {
				return nil, err
			}
		}
	}

	index := filepath.Join(dir, stem+".par2")
	if err := os.WriteFile(index, append(slices.Clone(set.critical), set.creator()...), 0o644); err != nil {
		return nil, err
	}

	files := []string{index}
	for _, v := range vols {
		files = append(files, filepath.Join(dir, v.name))
	}

	return files, nil
}

// describe reads what identifies each file and puts the files in the main
// packet's order, which numbers their slices.
func (s *par2Set) describe(paths []string) error {
	for _, p := range paths {
		f := &par2File{path: p, name: filepath.Base(p)}

		in, err := os.Open(p)
		if err != nil {
			return err
		}

		fi, err := in.Stat()
		if err != nil {
			_ = in.Close()
			return err
		}

		head := make([]byte, min(fi.Size(), par2Head16k))
		_, err = io.ReadFull(in, head)
		_ = in.Close()

		if err != nil {
			return fmt.Errorf("read %s: %w", f.name, err)
		}

		if fi.Size() == 0 {
			return fmt.Errorf("%s is empty", f.name)
		}

		f.size = fi.Size()
		f.head = md5.Sum(head) //nolint:gosec // see import

		size := binary.LittleEndian.AppendUint64(nil, uint64(f.size))
		f.id = md5.Sum(slices.Concat(f.head[:], size, []byte(f.name))) //nolint:gosec // see import
		s.files = append(s.files, f)
	}

	// File ids are listed as numbers, least significant byte first.
	slices.SortFunc(s.files, func(a, b *par2File) int {
		for i := 15; i >= 0; i-- {
			if a.id[i] != b.id[i] {
				return int(a.id[i]) - int(b.id[i])
			}
		}

		return 0
	})

	total := 0

	for _, f := range s.files {
		f.first = total
		total += f.slices(s.slice)
	}

	if total > maxSlices {
		return fmt.Errorf("%d slices are more than the %d a PAR2 set may have", total, maxSlices)
	}

	// The constant of each input slice is 2 to the next power that has no
	// factor in common with 65535 = 3 * 5 * 17 * 257.
	s.logs = make([]int, 0, total)

	for n := 1; len(s.logs) < total; n++ {
		if n%3 != 0 && n%5 != 0 && n%17 != 0 && n%257 != 0 {
			s.logs = append(s.logs, n)
		}
	}

	return nil
}

// encode computes recovery slices first to first+rows in one pass over
// the files and returns them one after another. With hash set it also
// fills in the files' hashes.
func (s *par2Set) encode(ctx context.Context, first, rows int, hash bool) ([]byte, error) {
	acc := make([]byte, int64(rows)*s.slice)
	batch := make([]byte, par2Batch*s.slice)
	workers := min(runtime.GOMAXPROCS(0), rows)
	exp := gfExp()

	// tables[w] holds worker w's tables for one batch: one per input for
	// each of its rows.
	tables := make([][]gfTable, workers)
	for w := range tables {
		tables[w] = make([]gfTable, ((rows+workers-1)/workers)*par2Batch)
	}

	// flush multiplies the n input slices in batch, the first of them
	// input slice number at, into every row.
	flush := func(at, n int) {
		var wg sync.WaitGroup

		for w := range workers {
			wg.Go(func() {
				tab := tables[w]
				k := 0

				for r := w; r < rows; r += workers {
					for j := range n {
						tab[k].set(exp[s.logs[at+j]*(first+r)%gfOrder])
						k++
					}
				}

				for off := int64(0); off < s.slice; off += par2Tile {
					end := min(off+par2Tile, s.slice)
					k = 0

					for r := w; r < rows; r += workers {
						dst := acc[int64(r)*s.slice+off : int64(r)*s.slice+end]

						for j := range n {
							tab[k].mulAdd(dst, batch[int64(j)*s.slice+off:int64(j)*s.slice+end])
							k++
						}
					}
				}
			})
		}

		wg.Wait()
	}

	for _, f := range s.files {
		if err := s.encodeFile(ctx, f, batch, hash, flush); err != nil {
			return nil, fmt.Errorf("read %s: %w", f.name, err)
		}
	}

	return acc, nil
}

// encodeFile reads f a batch of slices at a time and hands each batch to
// flush.
func (s *par2Set) encodeFile(ctx context.Context, f *par2File, batch []byte, hash bool, flush func(at, n int)) error {
	in, err := os.Open(f.path)
	if err != nil {
		return err
	}

	defer func() { _ = in.Close() }()

	src := bufio.NewReaderSize(in, 1<<20)
	whole := md5.New() //nolint:gosec // see import
	count := f.slices(s.slice)

	for done := 0; done < count; {
		if err := ctx.Err(); err != nil {
			return err
		}

		n := min(par2Batch, count-done)

		for j := range n {
			buf := batch[int64(j)*s.slice : int64(j+1)*s.slice]
			got := min(s.slice, f.size-int64(done+j)*s.slice)

			if _, err := io.ReadFull(src, buf[:got]); err != nil {
				return err
			}

			clear(buf[got:])

			if hash {
				_, _ = whole.Write(buf[:got])
				sum := md5.Sum(buf) //nolint:gosec // see import
				f.sums = append(f.sums, sum[:]...)
				f.sums = binary.LittleEndian.AppendUint32(f.sums, crc32.ChecksumIEEE(buf))
			}
		}

		flush(f.first+done, n)
		done += n
	}

	if hash {
		copy(f.whole[:], whole.Sum(nil))
	}

	return nil
}

// seal builds the packets that describe the files, once their hashes are
// known.
func (s *par2Set) seal() {
	main := binary.LittleEndian.AppendUint64(nil, uint64(s.slice))
	main = binary.LittleEndian.AppendUint32(main, uint32(len(s.files)))

	for _, f := range s.files {
		main = append(main, f.id[:]...)
	}

	s.id = md5.Sum(main) //nolint:gosec // see import
	s.critical = s.packet(par2Main, main)

	for _, f := range s.files {
		name := []byte(f.name)
		for len(name)%4 != 0 {
			name = append(name, 0)
		}

		size := binary.LittleEndian.AppendUint64(nil, uint64(f.size))
		s.critical = append(s.critical, s.packet(par2Desc, f.id[:], f.whole[:], f.head[:], size, name)...)
		s.critical = append(s.critical, s.packet(par2IFSC, f.id[:], f.sums)...)
	}
}

// packet returns one packet: the magic, the length, the MD5 of what
// follows it, the set id, the type and the body.
func (s *par2Set) packet(typ []byte, body ...[]byte) []byte {
	n := 0
	for _, b := range body {
		n += len(b)
	}

	h := md5.New() //nolint:gosec // see import
	_, _ = h.Write(s.id[:])
	_, _ = h.Write(typ)

	for _, b := range body {
		_, _ = h.Write(b)
	}

	out := make([]byte, 0, 64+n)
	out = append(out, par2Magic...)
	out = binary.LittleEndian.AppendUint64(out, uint64(64+n))
	out = h.Sum(out)
	out = append(out, s.id[:]...)
	out = append(out, typ...)

	for _, b := range body {
		out = append(out, b...)
	}

	return out
}

func (s *par2Set) creator() []byte {
	return s.packet(par2Creator, []byte("benchgen (getnabbed/agent bench rig)\x00\x00\x00\x00"))
}

// par2Volume is one recovery volume: count recovery slices from first.
type par2Volume struct {
	name         string
	first, count int
}

// par2Volumes lays recovery slices out as par2cmdline does by default:
// volumes of 1, 2, 4, ... slices, the last taking what is left.
func par2Volumes(stem string, recovery int) []par2Volume {
	var vols []par2Volume

	for first, count := 0, 1; first < recovery; count *= 2 {
		count = min(count, recovery-first)
		vols = append(vols, par2Volume{first: first, count: count})
		first += count
	}

	width := len(strconv.Itoa(recovery))
	countWidth := 2

	for _, v := range vols {
		countWidth = max(countWidth, len(strconv.Itoa(v.count)))
	}

	for i, v := range vols {
		vols[i].name = fmt.Sprintf("%s.vol%0*d+%0*d.par2", stem, max(width, 2), v.first, countWidth, v.count)
	}

	return vols
}

// par2Writer writes recovery slices to their volumes as they are handed
// to it, in order.
type par2Writer struct {
	set  *par2Set
	dir  string
	vols []par2Volume
	next int
	f    *os.File
}

// recovery appends recovery slice e, which must follow the one before.
func (w *par2Writer) recovery(e int, data []byte) error {
	v := w.vols[w.next]

	if e == v.first {
		f, err := os.Create(filepath.Join(w.dir, v.name))
		if err != nil {
			return err
		}

		w.f = f
	}

	exponent := binary.LittleEndian.AppendUint32(nil, uint32(e))
	if _, err := w.f.Write(w.set.packet(par2Recv, exponent, data)); err != nil {
		_ = w.f.Close()
		return err
	}

	if e < v.first+v.count-1 {
		return nil
	}

	// Like volumes made by other programs, each ends with the packets
	// that describe the files, so any one volume can stand in for the
	// index.
	if _, err := w.f.Write(append(slices.Clone(w.set.critical), w.set.creator()...)); err != nil {
		_ = w.f.Close()
		return err
	}

	w.next++

	return w.f.Close()
}
