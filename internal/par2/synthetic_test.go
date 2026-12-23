package par2

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"testing/iotest"

	"github.com/getnabbed/agent/internal/testsize"
)

// synthetic is a recovery set built in the test: random files and the PAR2
// packets for them, with recovery slices from the scalar reference encoder
// (encode in repair_test.go), which is checked against par2cmdline.
type synthetic struct {
	sliceSize int64
	names     []string
	files     map[string][]byte
	exponents []uint32
}

// newSynthetic makes count files of random sizes up to maxSize.
func newSynthetic(rng *rand.Rand, sliceSize int64, count, maxSize int, exponents []uint32) synthetic {
	s := synthetic{sliceSize: sliceSize, files: map[string][]byte{}, exponents: exponents}

	for i := range count {
		name := fmt.Sprintf("file%03d.bin", i)
		data := make([]byte, 1+rng.IntN(maxSize))
		fill(rng, data)

		// Some all-zero slices: a missing piece of one reads back correct.
		if i%5 == 4 {
			clear(data[len(data)/2:])
		}

		s.names = append(s.names, name)
		s.files[name] = data
	}

	return s
}

// write lays the set out in dir: the data files, an index and one volume
// holding every recovery slice.
func (s synthetic) write(t *testing.T, dir string) *Set {
	t.Helper()

	var (
		ids   []ID
		descs [][]byte
		ifscs [][]byte
		main  []byte
	)

	main = binary.LittleEndian.AppendUint64(main, uint64(s.sliceSize))
	main = binary.LittleEndian.AppendUint32(main, uint32(len(s.names)))

	for _, name := range s.names {
		data := s.files[name]
		write(t, dir, name, data)

		h16k := md5.Sum(data[:min(len(data), hash16k)]) //nolint:gosec // see import
		whole := md5.Sum(data)                          //nolint:gosec // see import
		size := binary.LittleEndian.AppendUint64(nil, uint64(len(data)))

		padded := []byte(name)
		for len(padded)%4 != 0 {
			padded = append(padded, 0)
		}

		id := ID(md5.Sum(slicesConcat(h16k[:], size, []byte(name)))) //nolint:gosec // see import
		ids = append(ids, id)
		descs = append(descs, slicesConcat(id[:], whole[:], h16k[:], size, padded))

		ifsc := bytes.Clone(id[:])
		block := make([]byte, s.sliceSize)

		for off := int64(0); off < int64(len(data)); off += s.sliceSize {
			clear(block)
			copy(block, data[off:])

			sum := md5.Sum(block) //nolint:gosec // see import
			ifsc = append(ifsc, sum[:]...)
			ifsc = binary.LittleEndian.AppendUint32(ifsc, crc32.ChecksumIEEE(block))
		}

		ifscs = append(ifscs, ifsc)
	}

	for _, id := range ids {
		main = append(main, id[:]...)
	}

	setID := ID(md5.Sum(main)) //nolint:gosec // see import

	index := packet(setID, typeMain, main)
	for i := range ids {
		index = append(index, packet(setID, typeFileDesc, descs[i])...)
		index = append(index, packet(setID, typeIFSC, ifscs[i])...)
	}

	write(t, dir, "set.par2", index)

	// The encoder needs the parsed set for the file order.
	p := NewParser()
	if err := p.Read(bytes.NewReader(index)); err != nil {
		t.Fatal(err)
	}

	set, err := p.Set()
	if err != nil {
		t.Fatal(err)
	}

	volume := bytes.Clone(index)
	for _, e := range s.exponents {
		body := binary.LittleEndian.AppendUint32(nil, e)
		volume = append(volume, packet(setID, typeRecv, append(body, encode(set, s.files, e)...))...)
	}

	write(t, dir, "set.vol.par2", volume)

	p = NewParser()

	for _, name := range []string{"set.par2", "set.vol.par2"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}

		err = p.ReadFile(name, f)
		_ = f.Close()

		if err != nil {
			t.Fatal(err)
		}
	}

	set, err = p.Set()
	if err != nil {
		t.Fatal(err)
	}

	return set
}

// hurt damages n slices of the set at random, deleting a whole file now
// and then, and returns how many slices repair must rebuild.
func (s synthetic) hurt(t *testing.T, rng *rand.Rand, dir string, n int) int {
	t.Helper()

	type at struct {
		name  string
		index int
	}

	var all []at

	for _, name := range s.names {
		for i := range (int64(len(s.files[name])) + s.sliceSize - 1) / s.sliceSize {
			all = append(all, at{name, int(i)})
		}
	}

	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })

	hit := map[at]bool{}
	gone := map[string]bool{}

	// A file small enough to lose whole is deleted instead of damaged.
	for _, a := range all {
		if len(hit) >= n {
			break
		}

		count := int((int64(len(s.files[a.name])) + s.sliceSize - 1) / s.sliceSize)
		if rng.IntN(8) == 0 && !gone[a.name] && len(hit)+count <= n {
			gone[a.name] = true

			for i := range count {
				hit[at{a.name, i}] = true
			}

			continue
		}

		hit[a] = true
	}

	for _, name := range s.names {
		if gone[name] {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}

			continue
		}

		data := bytes.Clone(s.files[name])
		for a := range hit {
			if a.name == name {
				// Flip a byte that is not zero padding, so the slice is
				// really different.
				off := int64(a.index)*s.sliceSize + rng.Int64N(min(s.sliceSize, int64(len(data))-int64(a.index)*s.sliceSize))
				data[off] ^= 1 + byte(rng.IntN(255))
			}
		}

		write(t, dir, name, data)
	}

	return len(hit)
}

func (s synthetic) intact(t *testing.T, dir string) {
	t.Helper()

	for _, name := range s.names {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, s.files[name]) {
			t.Fatalf("got %s with %d bytes differing from the original (%d vs %d long)", name, diff(got, s.files[name]), len(got), len(s.files[name]))
		}
	}
}

// heavyWork is how many bytes of multiplication (lost slices times the
// set) make a shape too slow for the race detector, which multiplies the
// cost of the scalar reference these tests lean on. The same code runs on
// smaller shapes, and without the detector the large ones run too.
const heavyWork = 100 << 20

// tooHeavy says whether a shape with so many bytes of multiplication is
// left out: over heavyWork under the race detector, and over a fifth of
// it when coverage is counted there as well (testsize), where the scalar
// and portable kernels, which are Go, pay for every word a second time.
// What the larger shapes do, several passes under a memory limit, slices
// of whole blocks and not, more files than handles, the smaller ones do
// too.
func tooHeavy(work int) bool {
	switch {
	case testsize.Reduced():
		return work > heavyWork/5
	case raceBuild:
		return work > heavyWork
	}

	return false
}

func exponentRange(first, n int) []uint32 {
	out := make([]uint32, n)
	for i := range out {
		out[i] = uint32(first + i)
	}

	return out
}

// Sets of many shapes, damaged at random and repaired by every kernel with
// different numbers of workers and memory limits, come back byte for byte.
// The recovery data comes from the scalar reference encoder, so this checks
// the whole fast path against the reference arithmetic.
func TestRepairSyntheticSets(t *testing.T) {
	shapes := []struct {
		sliceSize    int64
		files, size  int
		recovery     int
		lose         int
		memory       int64
		workers      int
		firstExp     int
		pairedHashes bool
	}{
		{sliceSize: 4, files: 3, size: 300, recovery: 40, lose: 37, workers: 1},
		{sliceSize: 60, files: 5, size: 2000, recovery: 20, lose: 20, workers: 2, pairedHashes: true},
		{sliceSize: 64, files: 2, size: 5000, recovery: 9, lose: 1, workers: 3},
		{sliceSize: 68, files: 70, size: 700, recovery: 50, lose: 45, workers: 4, pairedHashes: true}, // more files than handles
		{sliceSize: 1000, files: 9, size: 30000, recovery: 60, lose: 55, workers: 4, firstExp: 100},
		{sliceSize: 4096, files: 4, size: 200000, recovery: 30, lose: 17, workers: 2, pairedHashes: true},
		{sliceSize: 6000, files: 6, size: 90000, recovery: 40, lose: 33, memory: 20000, workers: 3}, // several passes, batches of one
		{sliceSize: 16384, files: 3, size: 400000, recovery: 12, lose: 12, memory: 400000, workers: 4, pairedHashes: true},
		{sliceSize: 70000, files: 2, size: 500000, recovery: 5, lose: 3, workers: 5, firstExp: 65000},
		{sliceSize: 100, files: 12, size: 4000, recovery: 300, lose: 290, workers: 4, pairedHashes: true}, // most of the set
		// One, two, 31, 120 and 500 lost slices, in slices of whole blocks
		// of the packed kernels and not, some with every recovery slice
		// needed. 500 accumulators take the smallest tiles.
		{sliceSize: 2048, files: 4, size: 100000, recovery: 3, lose: 1, workers: 4},
		{sliceSize: 716, files: 5, size: 30000, recovery: 2, lose: 2, workers: 3, pairedHashes: true},
		{sliceSize: 1280, files: 8, size: 60000, recovery: 40, lose: 31, workers: 4},
		{sliceSize: 4228, files: 10, size: 200000, recovery: 120, lose: 120, workers: 4, pairedHashes: true},
		{sliceSize: 2176, files: 30, size: 80000, recovery: 500, lose: 500, workers: 4},
		{sliceSize: 2180, files: 30, size: 80000, recovery: 510, lose: 500, memory: 2 << 20, workers: 2, pairedHashes: true}, // batches of one
	}

	// Most of a set lost costs by the square of what is lost, not by its
	// bytes. Under the race detector with coverage (testsize) it loses as
	// many slices of as many, and the slices are a fifth of the size: the
	// reference encoder, which makes every recovery slice from every
	// input slice, and the repair have a fifth of the bytes to multiply,
	// and the equations to solve are the same.
	for i := range shapes {
		if sh := &shapes[i]; testsize.Reduced() && sh.lose == 290 {
			sh.sliceSize, sh.size = sh.sliceSize/5, sh.size/5
		}
	}

	for n, sh := range shapes {
		if tooHeavy(sh.lose * sh.files * sh.size) {
			continue
		}

		// The reference encoder is slow; its recovery slices are made once
		// for a shape and every kernel repairs a copy.
		s := newSynthetic(rand.New(rand.NewPCG(uint64(n), 99)), sh.sliceSize, sh.files, sh.size, exponentRange(sh.firstExp, sh.recovery))
		pristine := t.TempDir()
		set := s.write(t, pristine)

		eachKernel(t, func(t *testing.T, k *kernel) {
			useKernel(t, k)

			old, wide := md5Paired, md5Wide
			md5Paired = sh.pairedHashes

			// Repaired files are proven in step where the processor can,
			// and two at a time or singly in every third shape.
			md5Wide = wide && n%3 != 0

			t.Cleanup(func() { md5Paired, md5Wide = old, wide })

			dir := t.TempDir()
			if err := os.CopyFS(dir, os.DirFS(pristine)); err != nil {
				t.Fatal(err)
			}

			if rep := verify(t, dir, set, s.names...); !rep.Complete() {
				t.Fatalf("shape %d: got an undamaged set verifying as %+v", n, rep.Files)
			}

			lost := s.hurt(t, rand.New(rand.NewPCG(uint64(n), 98)), dir, sh.lose)

			rep, err := repairDir(t, dir, set, s.names, RepairOptions{Memory: sh.memory, Workers: sh.workers})
			if err != nil {
				t.Fatalf("shape %d: got %v, want a repair of %d slices", n, err, lost)
			}

			if rep.Needed != lost {
				t.Fatalf("shape %d: got Needed = %d, want %d", n, rep.Needed, lost)
			}

			s.intact(t, dir)
		})
	}
}

// referenceCheck is the verification loop the package started with: one
// slice at a time, each hashed twice with crypto/md5.
func referenceCheck(r io.Reader, size, sliceSize int64, want []Slice) (bad []int, whole [16]byte, wholeOK bool) {
	sum := md5.New() //nolint:gosec // see import
	total := int((size + sliceSize - 1) / sliceSize)
	buf := make([]byte, sliceSize)

	var read int64

	for i := range total {
		n, _ := io.ReadFull(r, buf)

		inFile := min(sliceSize, size-read)
		valid := min(int64(n), inFile)
		sum.Write(buf[:valid])
		clear(buf[valid:])
		read += inFile

		if want != nil && md5.Sum(buf) != want[i].MD5 { //nolint:gosec // see import
			bad = append(bad, i)
		}
	}

	if len(bad) > 0 {
		return bad, whole, false
	}

	copy(whole[:], sum.Sum(nil))

	return nil, whole, true
}

// hashFile agrees with the reference loop for files shorter and longer
// than declared, slices of every kind of size, damaged slices anywhere and
// readers that return a byte at a time, with paired and unpaired hashing.
func TestHashFileMatchesReference(t *testing.T) {
	for _, paired := range []bool{true, false} {
		old := md5Paired
		md5Paired = paired

		rng := rand.New(rand.NewPCG(21, 22))

		for round := range rounds(150) {
			sliceSize := 4 * (1 + rng.Int64N(40))
			if round%4 == 0 {
				sliceSize = 4 * (1 + rng.Int64N(100000))
			}

			size := rng.Int64N(20 * sliceSize)
			if round%7 == 0 {
				size = rng.Int64N(3 << 20)
			}

			data := make([]byte, size)
			fill(rng, data)

			// The slice checksums of the true content, then damage.
			var want []Slice

			if round%5 != 0 {
				block := make([]byte, sliceSize)

				for off := int64(0); off < size; off += sliceSize {
					clear(block)
					copy(block, data[off:])
					want = append(want, Slice{MD5: md5.Sum(block)}) //nolint:gosec // see import
				}
			}

			onDisk := bytes.Clone(data)

			switch round % 6 {
			case 1:
				onDisk = onDisk[:rng.Int64N(size+1)]
			case 2:
				onDisk = append(onDisk, "trailing junk"...)
			case 3, 4:
				for range 1 + rng.IntN(3) {
					if size > 0 {
						onDisk[rng.Int64N(size)] ^= 0x40
					}
				}
			}

			wantBad, wantWhole, wantOK := referenceCheck(bytes.NewReader(onDisk), size, sliceSize, want)

			var r io.Reader = bytes.NewReader(onDisk)
			if round%9 == 0 && len(onDisk) < 100000 {
				r = iotest.OneByteReader(r)
			}

			bad, whole, ok, err := hashFile(context.Background(), r, size, sliceSize, want)
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(bad, wantBad) || ok != wantOK || whole != wantWhole {
				t.Fatalf("paired=%v round %d (size %d, slices of %d, %d on disk): got bad %v, whole %x (%v); want %v, %x (%v)",
					paired, round, size, sliceSize, len(onDisk), bad, whole, ok, wantBad, wantWhole, wantOK)
			}
		}

		md5Paired = old
	}
}

// Once a slice of a file has been found damaged, the file's own MD5 is no
// longer wanted, and hashFile hashes the whole slices it reads after that
// on their own: two side by side, and one alone where their number is
// odd. It names the same damaged slices as the reference loop whichever
// way a slice went, in the last slice too, full or short.
//
// TestHashFileMatchesReference reaches this only when one of its random
// files is longer than a block, is damaged in its first block and again
// later, which a run of few rounds may not have.
func TestHashFileHashesWholeSlicesAfterDamage(t *testing.T) {
	// 16 slices are read at a time, so the damage in slice 0 is known
	// from the second read on.
	const sliceSize = hashBlock / 16

	rng := rand.New(rand.NewPCG(23, 24))
	content := make([]byte, 19*sliceSize)
	fill(rng, content)

	for _, paired := range []bool{true, false} {
		old := md5Paired
		md5Paired = paired

		// Two, then three, slices in the second read, the last of them
		// full and short.
		for _, size := range []int64{18 * sliceSize, 19 * sliceSize, 18*sliceSize + 100, 17*sliceSize + 1} {
			data := content[:size]
			block := make([]byte, sliceSize)

			var want []Slice

			for off := int64(0); off < size; off += sliceSize {
				clear(block)
				copy(block, data[off:])
				want = append(want, Slice{MD5: md5.Sum(block)}) //nolint:gosec // see import
			}

			last := len(want) - 1

			for _, damaged := range [][]int{{0}, {0, 16}, {0, 17}, {0, last}, {0, 16, 17, last}} {
				// The last slice may be one of the others.
				damaged = slices.Compact(slices.Sorted(slices.Values(damaged)))

				onDisk := bytes.Clone(data)
				for _, i := range damaged {
					onDisk[min(int64(i)*sliceSize+7, size-1)] ^= 0x40
				}

				wantBad, wantWhole, wantOK := referenceCheck(bytes.NewReader(onDisk), size, sliceSize, want)
				if !slices.Equal(wantBad, damaged) {
					t.Fatalf("size %d, damage in %v: the reference names %v", size, damaged, wantBad)
				}

				bad, whole, ok, err := hashFile(context.Background(), bytes.NewReader(onDisk), size, sliceSize, want)
				if err != nil {
					t.Fatal(err)
				}

				if !slices.Equal(bad, wantBad) || ok != wantOK || whole != wantWhole {
					t.Fatalf("paired=%v, size %d, damage in %v: got bad %v, whole %x (%v); want %v, %x (%v)",
						paired, size, damaged, bad, whole, ok, wantBad, wantWhole, wantOK)
				}
			}
		}

		md5Paired = old
	}
}

func TestHashFileReportsReadErrors(t *testing.T) {
	boom := errors.New("boom")

	for _, paired := range []bool{true, false} {
		old := md5Paired
		md5Paired = paired

		r := io.MultiReader(bytes.NewReader(make([]byte, 5000)), iotest.ErrReader(boom))
		want := make([]Slice, 10)

		if _, _, _, err := hashFile(context.Background(), r, 10000, 1000, want); !errors.Is(err, boom) {
			t.Fatalf("paired=%v: got %v, want the read error", paired, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, _, _, err := hashFile(ctx, bytes.NewReader(make([]byte, 10000)), 10000, 1000, want); !errors.Is(err, context.Canceled) {
			t.Fatalf("paired=%v: got %v, want context.Canceled", paired, err)
		}

		md5Paired = old
	}
}

// par2cmdline finds the installed par2 or skips the test.
func par2cmdline(t *testing.T) string {
	t.Helper()

	bin, err := exec.LookPath("par2")
	if err != nil {
		t.Skip("par2 is not installed (apt-get install par2)")
	}

	return bin
}

// Sets created by the installed par2: this package verifies them, repairs
// random damage with every kernel, and par2 agrees the result is correct.
func TestRepairAgainstPar2cmdline(t *testing.T) {
	bin := par2cmdline(t)

	shapes := []struct {
		sliceSize   int64
		files, size int
		recovery    int
		lose        int
		memory      int64
	}{
		{sliceSize: 4, files: 2, size: 400, recovery: 30, lose: 30},
		{sliceSize: 500, files: 7, size: 9000, recovery: 40, lose: 35},
		{sliceSize: 4096, files: 3, size: 300000, recovery: 25, lose: 20},
		{sliceSize: 32768, files: 5, size: 900000, recovery: 20, lose: 20, memory: 300000},
		{sliceSize: 262144, files: 2, size: 3 << 20, recovery: 6, lose: 4},
		{sliceSize: 8192, files: 3, size: 500000, recovery: 1, lose: 1},
		{sliceSize: 1028, files: 4, size: 90000, recovery: 3, lose: 2},
		{sliceSize: 3072, files: 9, size: 150000, recovery: 31, lose: 31},
		{sliceSize: 4100, files: 12, size: 250000, recovery: 130, lose: 120},
		{sliceSize: 2048, files: 30, size: 120000, recovery: 500, lose: 500},
		{sliceSize: 8192, files: 30, size: 300000, recovery: 500, lose: 500, memory: 3500000}, // two passes
	}

	for n, sh := range shapes {
		if tooHeavy(sh.lose * sh.files * sh.size) {
			continue
		}

		rng := rand.New(rand.NewPCG(uint64(n), 7))
		s := newSynthetic(rng, sh.sliceSize, sh.files, sh.size, nil)
		pristine := t.TempDir()

		for _, name := range s.names {
			write(t, pristine, name, s.files[name])
		}

		args := []string{"create", "-q", "-q", fmt.Sprintf("-s%d", sh.sliceSize), fmt.Sprintf("-c%d", sh.recovery), "-n1", "set.par2"}
		cmd := exec.Command(bin, append(args, s.names...)...)
		cmd.Dir = pristine

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("par2 create: %v: %s", err, out)
		}

		entries, err := os.ReadDir(pristine)
		if err != nil {
			t.Fatal(err)
		}

		eachKernel(t, func(t *testing.T, k *kernel) {
			useKernel(t, k)

			dir := t.TempDir()
			p := NewParser()

			for _, e := range entries {
				raw, err := os.ReadFile(filepath.Join(pristine, e.Name()))
				if err != nil {
					t.Fatal(err)
				}

				write(t, dir, e.Name(), raw)

				if filepath.Ext(e.Name()) == ".par2" {
					if err := p.ReadFile(e.Name(), bytes.NewReader(raw)); err != nil {
						t.Fatal(err)
					}
				}
			}

			set, err := p.Set()
			if err != nil {
				t.Fatal(err)
			}

			if len(set.Recovery) != sh.recovery {
				t.Fatalf("shape %d: got %d recovery slices, want %d", n, len(set.Recovery), sh.recovery)
			}

			// The reference encoder reproduces par2's recovery slices.
			for _, r := range set.Recovery[:min(3, len(set.Recovery))] {
				raw, err := os.ReadFile(filepath.Join(dir, r.Source))
				if err != nil {
					t.Fatal(err)
				}

				if got := raw[r.Offset : r.Offset+set.SliceSize]; !bytes.Equal(encode(set, s.files, r.Exponent), got) {
					t.Fatalf("shape %d: got recovery slice %d differing from par2's", n, r.Exponent)
				}
			}

			if rep := verify(t, dir, set, s.names...); !rep.Complete() {
				t.Fatalf("shape %d: got par2's set verifying as %+v", n, rep.Files)
			}

			lost := s.hurt(t, rand.New(rand.NewPCG(uint64(n), 8)), dir, sh.lose)

			rep, err := repairDir(t, dir, set, s.names, RepairOptions{Memory: sh.memory})
			if err != nil {
				t.Fatalf("shape %d: got %v, want a repair of %d slices", n, err, lost)
			}

			if rep.Needed != lost {
				t.Fatalf("shape %d: got Needed = %d, want %d", n, rep.Needed, lost)
			}

			s.intact(t, dir)

			check := exec.Command(bin, "verify", "-q", "-q", "set.par2")
			check.Dir = dir

			if out, err := check.CombinedOutput(); err != nil {
				t.Fatalf("shape %d: par2 verify of the repaired set: %v: %s", n, err, out)
			}
		})
	}
}
