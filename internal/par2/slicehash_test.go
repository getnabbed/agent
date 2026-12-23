package par2

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
)

// handOver is how a test gives pieces to a hasher by slice.
type handOver int

const (
	// copied: Wrote, which keeps a copy.
	copied handOver = iota
	// owned: WroteOwned, with memory that is scribbled over the moment the
	// hasher releases it, as a pool's next user would.
	owned
	// storedFirst: every third piece is in the file before the hasher
	// hears of it, and read back.
	storedFirst
)

// releases counts what WroteOwned was given and gave back.
type releases struct {
	given, back atomic.Int64
}

// give hands data to fh as memory it owns.
func (r *releases) give(fh *FileHasher, off int64, data []byte) {
	p := bytes.Clone(data)
	r.given.Add(1)

	var once atomic.Bool

	fh.WroteOwned(off, p, func() {
		if once.Swap(true) {
			panic("released twice")
		}

		// Whoever reads p from here on hashes something else.
		for i := range p {
			p[i] = ^p[i]
		}

		r.back.Add(1)
	})
}

// downloadSliced is download for a hasher by slice, handing pieces over
// as how says.
func downloadSliced(t *testing.T, dir, name string, content []byte, ps [][2]int64, fh *FileHasher, how handOver, r *releases) {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = f.Close() })

	if how == storedFirst {
		fh.ReadBack(f)
	}

	for k, p := range ps {
		data := content[p[0] : p[0]+p[1]]
		if _, err := f.WriteAt(data, p[0]); err != nil {
			t.Fatal(err)
		}

		switch {
		case how == owned:
			r.give(fh, p[0], data)
		case how == storedFirst && k%3 == 0:
			fh.Stored(p[0], p[1], func([]byte) error {
				t.Error("load called for a file with ReadBack")
				return nil
			})
		default:
			fh.Wrote(p[0], data)
		}
	}
}

// A download hashed by slice as it is written verifies exactly as one read
// back, whatever order the pieces came in and however they were handed
// over, and reads back only the slices that never became whole.
func TestVerifyWithSliceHasherMatchesVerifyWithout(t *testing.T) {
	type scenario struct {
		name   string
		window int
		buffer int64
		spoil  func(rng *rand.Rand, i int, data []byte, ps [][2]int64) ([]byte, [][2]int64)
		// reads says whether Verify may read more than the 16 KiB that
		// finds each candidate and the last slice of each file.
		reads    bool
		complete bool
	}

	same := func(_ *rand.Rand, _ int, data []byte, ps [][2]int64) ([]byte, [][2]int64) { return data, ps }

	scenarios := []scenario{
		{name: "in order", spoil: same, complete: true},
		{name: "out of order", window: 12, spoil: same, complete: true},
		{name: "wildly out of order", window: 1 << 20, spoil: same, complete: true},
		{name: "more than the buffer holds", window: 1 << 20, buffer: 3000, spoil: same, reads: true, complete: true},
		{name: "missing pieces", window: 6, reads: true, spoil: func(rng *rand.Rand, i int, data []byte, ps [][2]int64) ([]byte, [][2]int64) {
			if i%2 == 0 && len(ps) > 2 {
				k := rng.IntN(len(ps))
				ps = append(ps[:k:k], ps[k+1:]...)
			}

			return data, ps
		}},
		{name: "damaged pieces", window: 6, spoil: func(rng *rand.Rand, i int, data []byte, ps [][2]int64) ([]byte, [][2]int64) {
			data = bytes.Clone(data)
			if i%2 == 1 {
				data[rng.IntN(len(data))] ^= 0x10
			}

			return data, ps
		}},
		{name: "cut short", window: 3, reads: true, spoil: func(rng *rand.Rand, i int, data []byte, _ [][2]int64) ([]byte, [][2]int64) {
			if i == 0 {
				data = data[:rng.IntN(len(data))]
			}

			return data, pieces(rng, int64(len(data)), 700)
		}},
		{name: "cut short by zeros", window: 3, reads: true, spoil: func(rng *rand.Rand, i int, data []byte, _ [][2]int64) ([]byte, [][2]int64) {
			if i == 0 {
				data = bytes.TrimRight(data, "\x00")
			}

			return data, pieces(rng, int64(len(data)), 700)
		}},
		{name: "too long", window: 3, reads: true, spoil: func(rng *rand.Rand, i int, data []byte, _ [][2]int64) ([]byte, [][2]int64) {
			if i == 0 {
				data = append(bytes.Clone(data), "more than the set says"...)
			}

			return data, pieces(rng, int64(len(data)), 700)
		}},
		{name: "too long by zeros", window: 3, reads: true, spoil: func(rng *rand.Rand, i int, data []byte, _ [][2]int64) ([]byte, [][2]int64) {
			if i == 0 {
				data = append(bytes.Clone(data), 0, 0, 0)
			}

			return data, pieces(rng, int64(len(data)), 700)
		}},
		{name: "pieces written twice", window: 4, reads: true, complete: true, spoil: func(rng *rand.Rand, _ int, data []byte, ps [][2]int64) ([]byte, [][2]int64) {
			k := rng.IntN(len(ps))

			return data, append(ps, ps[k])
		}},
	}

	for n, sc := range scenarios {
		for how, way := range []string{"copied", "owned", "stored first"} {
			t.Run(sc.name+"/"+way, func(t *testing.T) {
				for _, sliceSize := range []int64{64, 1000, 4096} {
					rng := rand.New(rand.NewPCG(uint64(n), uint64(sliceSize)))
					s := newSynthetic(rng, sliceSize, 6, 40000, exponentRange(0, 2))

					// One file ends in zeros, and one is all in one slice.
					clear(s.files[s.names[0]][len(s.files[s.names[0]])/2:])
					s.files[s.names[1]] = s.files[s.names[1]][:min(int64(len(s.files[s.names[1]])), sliceSize-1)]

					set := s.write(t, t.TempDir())
					dir := t.TempDir()
					h := NewSliceHasher(sliceSize, sc.buffer)

					// Batches of the kernel's width, of one, and of a width
					// only a wider kernel has.
					if lanes := []int{0, 1, 5}[(n+how+int(sliceSize))%3]; lanes > 0 {
						h.lanes = lanes
					}

					var (
						r     releases
						tails int64
					)

					for i, name := range s.names {
						ps := pieces(rng, int64(len(s.files[name])), 700)
						content, ps := sc.spoil(rng, i, s.files[name], ps)
						jumble(rng, ps, sc.window)
						downloadSliced(t, dir, name, content, ps, h.File(name), handOver(how), &r)

						tails += min(int64(len(s.files[name])), sliceSize)
					}

					h.Wait()

					if r.given.Load() != r.back.Load() {
						t.Fatalf("slices of %d: got %d of %d pieces released after Wait", sliceSize, r.back.Load(), r.given.Load())
					}

					if held := h.held.Load(); held != 0 {
						t.Fatalf("slices of %d: got %d bytes still held after Wait", sliceSize, held)
					}

					rep, read := bothWays(t, dir, set, s.names, h)

					if rep.Complete() != sc.complete {
						t.Fatalf("slices of %d: got complete = %v, want %v: %+v", sliceSize, rep.Complete(), sc.complete, rep.Files)
					}

					// Finding the candidates reads the first 16 KiB of each,
					// and a file's last slice is hashed with its padding.
					if most := int64(len(s.names))*hash16k + tails; !sc.reads && read > most {
						t.Fatalf("slices of %d: got %d bytes read back, want at most %d", sliceSize, read, most)
					}
				}
			})
		}
	}
}

// With a piece missing, Verify reads the slices it reached into and the
// file's last one, not the rest of the file.
func TestVerifyWithSliceHasherReadsOnlyTheSlicesNotHashed(t *testing.T) {
	const sliceSize = 1000

	rng := rand.New(rand.NewPCG(71, 72))
	s := newSynthetic(rng, sliceSize, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 400*sliceSize+123)
	fill(rng, s.files[s.names[0]])

	set := s.write(t, t.TempDir())
	dir := t.TempDir()
	name := s.names[0]

	ps := pieces(rng, int64(len(s.files[name])), 700)

	// Two pieces far apart never come; the hasher is told of one of them.
	a, b := len(ps)/4, 3*len(ps)/4
	lost := [][2]int64{ps[a], ps[b]}
	ps = append(append(ps[:a:a], ps[a+1:b]...), ps[b+1:]...)
	jumble(rng, ps, 10)

	h := NewSliceHasher(sliceSize, 0)
	fh := h.File(name)
	fh.Gap(lost[0][0])
	downloadSliced(t, dir, name, s.files[name], ps, fh, owned, &releases{})
	h.Wait()

	rep, read := bothWays(t, dir, set, s.names, h)

	want := 0
	for _, p := range lost {
		want += int((p[0]+p[1]-1)/sliceSize - p[0]/sliceSize + 1)
	}

	if got := rep.Files[0].Bad; len(got) != want {
		t.Fatalf("got bad slices %v, want the %d the lost pieces %v reach into", got, want, lost)
	}

	if most := int64(hash16k + (want+1)*sliceSize); read > most {
		t.Fatalf("got %d bytes read back, want at most %d: the slices not hashed", read, most)
	}
}

// Pieces of several files handed over from several goroutines at once, as
// connections do, with less room than the pieces in flight need.
func TestSliceHasherConcurrentWriters(t *testing.T) {
	for _, buffer := range []int64{0, 20000} {
		rng := rand.New(rand.NewPCG(33, 34))
		s := newSynthetic(rng, 1000, 4, 300000, exponentRange(0, 1))
		set := s.write(t, t.TempDir())

		dir := t.TempDir()
		h := NewSliceHasher(1000, buffer)
		h.lanes = 16

		var (
			wg sync.WaitGroup
			r  releases
		)

		for _, name := range s.names {
			data := s.files[name]
			ps := pieces(rng, int64(len(data)), 5000)
			jumble(rng, ps, 8)

			f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = f.Close() }()

			h.File(name).ReadBack(f)

			var next atomic.Int64

			for range 6 {
				wg.Go(func() {
					for {
						i := int(next.Add(1)) - 1
						if i >= len(ps) {
							return
						}

						p := data[ps[i][0] : ps[i][0]+ps[i][1]]
						if _, err := f.WriteAt(p, ps[i][0]); err != nil {
							t.Error(err)
						}

						r.give(h.File(name), ps[i][0], p)
					}
				})
			}
		}

		wg.Wait()
		h.Wait()

		if r.given.Load() != r.back.Load() || h.held.Load() != 0 {
			t.Fatalf("got %d of %d pieces released and %d bytes held after Wait", r.back.Load(), r.given.Load(), h.held.Load())
		}

		rep, read := bothWays(t, dir, set, s.names, h)

		if !rep.Complete() {
			t.Fatalf("got %+v, want every file whole", rep.Files)
		}

		if most := int64(len(s.names)) * (hash16k + 1000); read > most {
			t.Fatalf("buffer %d: got %d bytes read back, want at most %d", buffer, read, most)
		}
	}
}

// What a hasher by slice vouches for is what it was handed. Bytes that
// differ on disk afterwards are not seen, as with a Hasher in file order;
// wrong bytes handed over are found without reading.
func TestSliceHasherVouchesForWhatWasWritten(t *testing.T) {
	const sliceSize = 1000

	rng := rand.New(rand.NewPCG(81, 82))
	s := newSynthetic(rng, sliceSize, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 50*sliceSize)
	fill(rng, s.files[s.names[0]])

	set := s.write(t, t.TempDir())
	name := s.names[0]
	truth := s.files[name]

	wrong := bytes.Clone(truth)
	wrong[7*sliceSize+5] ^= 1

	for _, c := range []struct {
		handed, disk []byte
		bad          []int
	}{
		{handed: truth, disk: wrong, bad: nil},
		{handed: wrong, disk: truth, bad: []int{7}},
	} {
		dir := t.TempDir()
		h := NewSliceHasher(sliceSize, 0)

		for _, p := range pieces(rng, int64(len(truth)), 700) {
			h.File(name).Wrote(p[0], c.handed[p[0]:p[0]+p[1]])
		}

		h.Wait()
		write(t, dir, name, c.disk)

		rep, err := Verify(context.Background(), os.DirFS(dir), set, s.names, VerifyOptions{Target: byName, Hasher: h})
		if err != nil {
			t.Fatal(err)
		}

		if got := rep.Files[0].Bad; !reflect.DeepEqual(got, c.bad) {
			t.Fatalf("got bad slices %v, want %v", got, c.bad)
		}

		// Forgotten, the file is read like any other.
		h.Forget(name)
		bothWays(t, dir, set, s.names, h)
	}
}

// The one difference from hashing the whole file: a recovery set whose
// file MD5 is not that of the bytes its own slice checksums describe.
// Slice by slice the file matches and is accepted; hashed whole, every
// slice of it is called bad.
func TestSliceHasherTakesTheSlicesWordOverTheFileMD5(t *testing.T) {
	const sliceSize = 1000

	rng := rand.New(rand.NewPCG(91, 92))
	s := newSynthetic(rng, sliceSize, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 20*sliceSize+1)
	fill(rng, s.files[s.names[0]])

	set := s.write(t, t.TempDir())
	name := s.names[0]
	dir := t.TempDir()
	h := NewSliceHasher(sliceSize, 0)

	downloadSliced(t, dir, name, s.files[name], pieces(rng, int64(len(s.files[name])), 700), h.File(name), copied, nil)
	h.Wait()

	set.Files[0].MD5[0] ^= 1

	plain, err := Verify(context.Background(), os.DirFS(dir), set, s.names, VerifyOptions{Target: byName})
	if err != nil {
		t.Fatal(err)
	}

	sliced, err := Verify(context.Background(), os.DirFS(dir), set, s.names, VerifyOptions{Target: byName, Hasher: h})
	if err != nil {
		t.Fatal(err)
	}

	if plain.Files[0].BadSlices != 21 || sliced.Files[0].BadSlices != 0 {
		t.Fatalf("got %d bad slices hashed whole and %d by slice, want 21 and 0", plain.Files[0].BadSlices, sliced.Files[0].BadSlices)
	}
}

// A file no longer than a slice is hashed whole, MD5 of its own and all,
// whatever the Hasher saw of it.
func TestSliceHasherHashesAFileOfOneSliceWhole(t *testing.T) {
	const sliceSize = 1000

	for _, size := range []int{1, sliceSize - 1, sliceSize} {
		rng := rand.New(rand.NewPCG(97, uint64(size)))
		s := newSynthetic(rng, sliceSize, 1, 1, exponentRange(0, 1))
		s.files[s.names[0]] = make([]byte, size)
		fill(rng, s.files[s.names[0]])

		set := s.write(t, t.TempDir())
		name := s.names[0]
		dir := t.TempDir()
		h := NewSliceHasher(sliceSize, 0)

		downloadSliced(t, dir, name, s.files[name], pieces(rng, int64(size), 300), h.File(name), copied, nil)
		h.Wait()

		if rep, _ := bothWays(t, dir, set, s.names, h); !rep.Complete() {
			t.Fatalf("size %d: got %+v, want the file whole", size, rep.Files)
		}

		set.Files[0].MD5[0] ^= 1

		if rep, _ := bothWays(t, dir, set, s.names, h); rep.Complete() {
			t.Fatalf("size %d: got the file accepted against another MD5 of the whole of it", size)
		}
	}
}

// Bytes handed over past the end the set gives the file are not the
// file's: nothing hashed with them is used.
func TestSliceHasherIgnoresWhatRanPastTheEnd(t *testing.T) {
	const sliceSize = 1000

	rng := rand.New(rand.NewPCG(98, 99))
	s := newSynthetic(rng, sliceSize, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 20*sliceSize+500)
	fill(rng, s.files[s.names[0]])

	set := s.write(t, t.TempDir())
	name := s.names[0]
	dir := t.TempDir()
	h := NewSliceHasher(sliceSize, 0)

	long := append(bytes.Clone(s.files[name]), bytes.Repeat([]byte{7}, 500)...)
	for _, p := range pieces(rng, int64(len(long)), 700) {
		h.File(name).Wrote(p[0], long[p[0]:p[0]+p[1]])
	}

	h.Wait()
	write(t, dir, name, s.files[name])

	if rep, _ := bothWays(t, dir, set, s.names, h); !rep.Complete() {
		t.Fatalf("got %+v, want the file on disk whole", rep.Files)
	}
}

// A byte handed over twice may have been two things, and only the file
// says which it is now: the file is read, whichever came first.
func TestSliceHasherReadsBackFilesWrittenTwice(t *testing.T) {
	const sliceSize = 1000

	rng := rand.New(rand.NewPCG(101, 102))
	s := newSynthetic(rng, sliceSize, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 30*sliceSize+77)
	fill(rng, s.files[s.names[0]])

	set := s.write(t, t.TempDir())
	name := s.names[0]
	truth := s.files[name]

	wrong := bytes.Clone(truth)
	wrong[4*sliceSize+10] ^= 1

	for _, order := range [][2][]byte{{truth, wrong}, {wrong, truth}} {
		for _, how := range []handOver{copied, owned} {
			dir := t.TempDir()
			h := NewSliceHasher(sliceSize, 0)

			var r releases

			ps := pieces(rng, int64(len(truth)), 700)
			downloadSliced(t, dir, name, order[0], ps, h.File(name), how, &r)

			// The piece over the byte that differs comes again.
			for _, p := range ps {
				if p[0] <= 4*sliceSize+10 && 4*sliceSize+10 < p[0]+p[1] {
					downloadSliced(t, dir, name, order[1], [][2]int64{p}, h.File(name), how, &r)
				}
			}

			h.Wait()

			if r.given.Load() != r.back.Load() {
				t.Fatalf("got %d of %d pieces released", r.back.Load(), r.given.Load())
			}

			rep, read := bothWays(t, dir, set, s.names, h)

			if want := bytes.Equal(order[1], truth); rep.Complete() != want {
				t.Fatalf("got complete = %v, want %v: the file holds what was written last", rep.Complete(), want)
			}

			if read < int64(len(truth)) {
				t.Fatalf("got %d bytes read back, want the whole file", read)
			}
		}
	}
}

// Renaming carries what was hashed to the new name, and a Hasher made for
// another slice size is not used.
func TestSliceHasherRenameAndMismatchedSliceSize(t *testing.T) {
	const sliceSize = 1000

	rng := rand.New(rand.NewPCG(93, 94))
	s := newSynthetic(rng, sliceSize, 2, 30000, exponentRange(0, 1))
	set := s.write(t, t.TempDir())
	dir := t.TempDir()

	h, other := NewSliceHasher(sliceSize, 0), NewSliceHasher(sliceSize+1, 0)

	for _, name := range s.names {
		ps := pieces(rng, int64(len(s.files[name])), 700)
		downloadSliced(t, dir, name, s.files[name], ps, h.File("as-"+name), copied, nil)

		for _, p := range ps {
			other.File(name).Wrote(p[0], s.files[name][p[0]:p[0]+p[1]])
		}

		h.Rename("as-"+name, name)
	}

	h.Wait()
	other.Wait()

	if _, read := bothWays(t, dir, set, s.names, h); read > 2*(hash16k+sliceSize) {
		t.Fatalf("got %d bytes read back after the rename, want the files not read", read)
	}

	total := int64(len(s.files[s.names[0]]) + len(s.files[s.names[1]]))

	if _, read := bothWays(t, dir, set, s.names, other); read < total {
		t.Fatalf("got %d bytes read with a Hasher of another slice size, want all %d", read, total)
	}
}

// The ranges handed over are told apart from those handed over twice,
// whatever order they come in.
func TestSliceFileCover(t *testing.T) {
	rng := rand.New(rand.NewPCG(95, 96))

	for range 200 {
		f := newSliceFile(NewSliceHasher(10, 0))
		seen := make([]bool, 300)

		for range 60 {
			off := rng.IntN(280)
			end := off + 1 + rng.IntN(20)

			fresh := true
			for _, b := range seen[off:end] {
				fresh = fresh && !b
			}

			if got := f.cover(int64(off), int64(end)); got != fresh {
				t.Fatalf("got cover(%d, %d) = %v with %v covered, want %v", off, end, got, f.covered, fresh)
			}

			if fresh {
				for i := off; i < end; i++ {
					seen[i] = true
				}
			}

			// Sorted, apart, and exactly what was seen.
			at := 0

			for i, s := range f.covered {
				if s.off >= s.end || (i > 0 && s.off <= f.covered[i-1].end) {
					t.Fatalf("got ranges %v, want them sorted and apart", f.covered)
				}

				for ; at < int(s.end); at++ {
					if seen[at] != (at >= int(s.off)) {
						t.Fatalf("got ranges %v, which differ from what was handed over at %d", f.covered, at)
					}
				}
			}
		}
	}
}

func FuzzSliceHasher(f *testing.F) {
	f.Add([]byte{0, 10, 10, 10, 20, 10, 30, 200}, uint8(0), uint16(8), uint8(0))
	f.Add([]byte{50, 10, 0, 50, 60, 100, 0, 5, 200, 55}, uint8(1), uint16(100), uint8(1))
	f.Add([]byte{9, 9, 9, 9, 1, 1, 255, 255, 0, 255}, uint8(2), uint16(3), uint8(2))
	f.Add([]byte{0, 26, 1, 26, 2, 26, 3, 26, 4, 26, 5, 26, 6, 26, 7, 26}, uint8(0), uint16(60000), uint8(1))

	rng := rand.New(rand.NewPCG(41, 42))
	s := newSynthetic(rng, 400, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 20000)
	fill(rng, s.files[s.names[0]])

	var set *Set

	f.Fuzz(func(t *testing.T, ops []byte, flip uint8, buffer uint16, how uint8) {
		if set == nil {
			set = s.write(t, t.TempDir())
		}

		name := s.names[0]
		truth := s.files[name]
		dir := t.TempDir()
		h := NewSliceHasher(400, int64(buffer)+1)
		fh := h.File(name)

		var r releases

		// Each pair of bytes is a write: where (in 80-byte steps) and how
		// much. Some writes carry wrong data.
		disk := make([]byte, 0, len(truth)+1000)

		for i := 0; i+1 < len(ops); i += 2 {
			off := int(ops[i]) * 80
			n := 1 + int(ops[i+1])*3

			data := make([]byte, n)
			copy(data, truth[min(off, len(truth)):])

			if flip != 0 && i%(2*int(flip)) == 0 {
				data[0] ^= 0x80
			}

			if off+n > len(disk) {
				disk = append(disk, make([]byte, off+n-len(disk))...)
			}

			copy(disk[off:], data)

			if how%3 == 1 {
				r.give(fh, int64(off), data)
			} else {
				fh.Wrote(int64(off), data)
			}
		}

		h.Wait()

		if r.given.Load() != r.back.Load() || h.held.Load() != 0 {
			t.Fatalf("got %d of %d pieces released and %d bytes held after Wait", r.back.Load(), r.given.Load(), h.held.Load())
		}

		write(t, dir, name, disk)
		bothWays(t, dir, set, s.names, h)
	})
}
