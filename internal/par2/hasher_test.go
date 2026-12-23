package par2

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
)

// countingFS counts the bytes read from the files of an fs.FS.
type countingFS struct {
	fs.FS
	read atomic.Int64
}

func (c *countingFS) Open(name string) (fs.File, error) {
	f, err := c.FS.Open(name)
	if err != nil {
		return nil, err
	}

	return &countingFile{File: f, c: c}, nil
}

func (c *countingFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(c.FS, name) }

type countingFile struct {
	fs.File
	c *countingFS
}

func (f *countingFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.c.read.Add(int64(n))

	return n, err
}

func (f *countingFile) Seek(off int64, whence int) (int64, error) {
	return f.File.(io.Seeker).Seek(off, whence)
}

// pieces cuts [0, size) into runs of up to maxLen bytes.
func pieces(rng *rand.Rand, size int64, maxLen int) [][2]int64 {
	var out [][2]int64

	for off := int64(0); off < size; {
		n := min(size-off, 1+rng.Int64N(int64(maxLen)))
		out = append(out, [2]int64{off, n})
		off += n
	}

	return out
}

// jumble reorders ps so that each piece moves at most window places, as
// articles from several connections arrive.
func jumble(rng *rand.Rand, ps [][2]int64, window int) {
	for i := range ps {
		j := i + rng.IntN(window+1)
		if j < len(ps) {
			ps[i], ps[j] = ps[j], ps[i]
		}
	}
}

// download writes content to dir/name piece by piece as ps orders, telling
// fh about each.
func download(t *testing.T, dir, name string, content []byte, ps [][2]int64, fh *FileHasher) {
	t.Helper()

	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	for _, p := range ps {
		data := content[p[0] : p[0]+p[1]]
		if _, err := f.WriteAt(data, p[0]); err != nil {
			t.Fatal(err)
		}

		fh.Wrote(p[0], data)
	}
}

// bothWays verifies dir with and without h, expects the same report, and
// returns it with the bytes the verification with h read.
func bothWays(t *testing.T, dir string, set *Set, names []string, h *Hasher) (*Report, int64) {
	t.Helper()

	plain, err := Verify(context.Background(), os.DirFS(dir), set, names, VerifyOptions{Target: byName})
	if err != nil {
		t.Fatal(err)
	}

	counted := &countingFS{FS: os.DirFS(dir)}

	// Twice: verifying must leave the Hasher as it found it.
	for range 2 {
		got, err := Verify(context.Background(), counted, set, names, VerifyOptions{Target: byName, Hasher: h})
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(got, plain) {
			t.Fatalf("got %+v with the Hasher, want %+v as without", got.Files, plain.Files)
		}
	}

	return plain, counted.read.Load() / 2
}

// A download hashed as it is written verifies exactly as one read back,
// whatever order the pieces came in, and without reading the files when
// every piece was seen.
func TestVerifyWithHasherMatchesVerifyWithout(t *testing.T) {
	type scenario struct {
		name string
		// window is how far out of order pieces arrive; buffer is the
		// Hasher's limit.
		window int
		buffer int64
		// spoil changes what is downloaded for file i, given its true
		// content; it returns the content to write and the pieces to skip.
		spoil func(rng *rand.Rand, i int, data []byte, ps [][2]int64) ([]byte, [][2]int64)
		// reads says whether Verify may read file contents (beyond the
		// 16 KiB that finds each candidate).
		reads    bool
		complete bool
	}

	same := func(_ *rand.Rand, _ int, data []byte, ps [][2]int64) ([]byte, [][2]int64) { return data, ps }

	scenarios := []scenario{
		{name: "in order", spoil: same, complete: true},
		{name: "out of order", window: 12, spoil: same, complete: true},
		{name: "wildly out of order", window: 1 << 20, spoil: same, complete: true},
		{name: "more out of order than the buffer holds", window: 1 << 20, buffer: 3000, spoil: same, reads: true, complete: true},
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
		{name: "cut short", window: 3, spoil: func(rng *rand.Rand, i int, data []byte, ps [][2]int64) ([]byte, [][2]int64) {
			if i == 0 {
				data = data[:rng.IntN(len(data))]
				ps = pieces(rng, int64(len(data)), 700)
			}

			return data, ps
		}},
		{name: "too long", window: 3, reads: true, spoil: func(rng *rand.Rand, i int, data []byte, _ [][2]int64) ([]byte, [][2]int64) {
			if i == 0 {
				data = append(bytes.Clone(data), "more than the set says"...)
			}

			return data, pieces(rng, int64(len(data)), 700)
		}},
		{name: "pieces written twice", window: 4, reads: true, complete: true, spoil: func(rng *rand.Rand, _ int, data []byte, ps [][2]int64) ([]byte, [][2]int64) {
			k := rng.IntN(len(ps))

			return data, append(ps, ps[k])
		}},
	}

	for n, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			for _, sliceSize := range []int64{64, 1000, 4096} {
				rng := rand.New(rand.NewPCG(uint64(n), uint64(sliceSize)))
				s := newSynthetic(rng, sliceSize, 6, 40000, exponentRange(0, 2))
				set := s.write(t, t.TempDir())

				dir := t.TempDir()
				h := NewHasher(sliceSize, sc.buffer)

				for i, name := range s.names {
					ps := pieces(rng, int64(len(s.files[name])), 700)
					content, ps := sc.spoil(rng, i, s.files[name], ps)
					jumble(rng, ps, sc.window)
					download(t, dir, name, content, ps, h.File(name))
				}

				rep, read := bothWays(t, dir, set, s.names, h)

				if rep.Complete() != sc.complete {
					t.Fatalf("slices of %d: got complete = %v, want %v: %+v", sliceSize, rep.Complete(), sc.complete, rep.Files)
				}

				// Finding the candidates reads the first 16 KiB of each.
				if find := int64(len(s.names)) * hash16k; !sc.reads && read > find {
					t.Fatalf("slices of %d: got %d bytes read back, want at most the %d that find the files", sliceSize, read, find)
				}

				if held := h.held.Load(); held != 0 && !sc.reads {
					t.Fatalf("slices of %d: got %d bytes still held after the download", sliceSize, held)
				}
			}
		})
	}
}

// A gap is read from where it starts, not from the beginning of the file.
func TestVerifyWithHasherReadsOnlyFromTheGap(t *testing.T) {
	rng := rand.New(rand.NewPCG(31, 32))
	s := newSynthetic(rng, 4096, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 1<<20)
	fill(rng, s.files[s.names[0]])
	set := s.write(t, t.TempDir())

	dir := t.TempDir()
	h := NewHasher(4096, 0)
	data := s.files[s.names[0]]

	// Everything but 1000 bytes three quarters of the way in.
	gap := int64(3 << 18)
	ps := [][2]int64{{0, gap}, {gap + 1000, int64(len(data)) - gap - 1000}}
	download(t, dir, s.names[0], data, ps, h.File(s.names[0]))

	// The piece after the gap is held until the file is done.
	if held := h.held.Load(); held != ps[1][1] {
		t.Fatalf("got %d bytes held, want the %d after the gap", held, ps[1][1])
	}

	h.File(s.names[0]).Done()

	if held := h.held.Load(); held != 0 {
		t.Fatalf("got %d bytes held after Done, want none", held)
	}

	rep, read := bothWays(t, dir, set, s.names, h)
	if rep.Needed != 1 {
		t.Fatalf("got %d slices to rebuild, want the one with the gap", rep.Needed)
	}

	if want := int64(len(data)) - gap + hash16k; read != want {
		t.Fatalf("got %d bytes read back, want %d: the file from the gap on, and the 16 KiB that find it", read, want)
	}
}

// Pieces from many goroutines at once.
func TestHasherConcurrentWriters(t *testing.T) {
	rng := rand.New(rand.NewPCG(33, 34))
	s := newSynthetic(rng, 1000, 4, 300000, exponentRange(0, 1))
	set := s.write(t, t.TempDir())

	dir := t.TempDir()
	h := NewHasher(1000, 0)

	var wg sync.WaitGroup

	for _, name := range s.names {
		data := s.files[name]
		ps := pieces(rng, int64(len(data)), 5000)
		jumble(rng, ps, 8)

		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = f.Close() }()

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

					h.File(name).Wrote(ps[i][0], p)
				}
			})
		}
	}

	wg.Wait()

	if rep, _ := bothWays(t, dir, set, s.names, h); !rep.Complete() {
		t.Fatalf("got %+v, want every file OK", rep.Files)
	}
}

// What the Hasher does not prove: bytes that changed on disk after they
// were written and hashed. Verify without it reads them back and sees.
func TestHasherVouchesForWhatWasWrittenNotWhatIsOnDisk(t *testing.T) {
	rng := rand.New(rand.NewPCG(35, 36))
	s := newSynthetic(rng, 1000, 1, 50000, exponentRange(0, 1))
	set := s.write(t, t.TempDir())

	dir := t.TempDir()
	h := NewHasher(1000, 0)
	name := s.names[0]
	data := s.files[name]

	download(t, dir, name, data, pieces(rng, int64(len(data)), 900), h.File(name))

	rotted := bytes.Clone(data)
	rotted[len(rotted)/2] ^= 1
	write(t, dir, name, rotted)

	with, err := Verify(context.Background(), os.DirFS(dir), set, s.names, VerifyOptions{Target: byName, Hasher: h})
	if err != nil {
		t.Fatal(err)
	}

	without := verify(t, dir, set, s.names...)

	if !with.Complete() || without.Complete() || without.Needed != 1 {
		t.Fatalf("got complete = %v with the Hasher and %v without (%d slices); want true, and false with 1 slice", with.Complete(), without.Complete(), without.Needed)
	}

	// Forgetting the file, as a caller must once something else writes to
	// it, makes Verify read it again.
	h.Forget(name)

	with, err = Verify(context.Background(), os.DirFS(dir), set, s.names, VerifyOptions{Target: byName, Hasher: h})
	if err != nil || with.Complete() {
		t.Fatalf("got %v and complete = %v after Forget, want the damage found", err, with.Complete())
	}
}

// A byte written twice may hold either write, so the file is read back: a
// good piece overwritten by a bad one is damage, a bad piece overwritten by
// a good one is not, whether the piece had been hashed yet or was waiting.
func TestHasherReadsBackFilesWrittenTwice(t *testing.T) {
	for _, c := range []struct {
		name string
		// first and second say whether each write of the piece is correct.
		first, second bool
		// ahead writes the piece before the ones in front of it, so it is
		// held rather than hashed when it is written again.
		ahead bool
	}{
		{name: "good then bad", first: true},
		{name: "bad then good", second: true},
		{name: "good then bad while held", first: true, ahead: true},
		{name: "bad then good while held", second: true, ahead: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(39, 40))
			s := newSynthetic(rng, 1000, 1, 50000, exponentRange(0, 1))
			set := s.write(t, t.TempDir())

			dir := t.TempDir()
			h := NewHasher(1000, 0)
			name := s.names[0]
			data := s.files[name]

			ps := pieces(rng, int64(len(data)), 900)
			k := len(ps) / 2
			bad := bytes.Clone(data)
			bad[ps[k][0]] ^= 0xff

			version := func(good bool) []byte {
				if good {
					return data
				}

				return bad
			}

			if c.ahead {
				download(t, dir, name, version(c.first), ps[k:k+1], h.File(name))
				download(t, dir, name, version(c.second), ps[k:k+1], h.File(name))
				download(t, dir, name, data, append(ps[:k:k], ps[k+1:]...), h.File(name))
			} else {
				download(t, dir, name, version(c.first), ps, h.File(name))
				download(t, dir, name, version(c.second), ps[k:k+1], h.File(name))
			}

			rep, read := bothWays(t, dir, set, s.names, h)

			if rep.Complete() != c.second {
				t.Fatalf("got complete = %v, want %v", rep.Complete(), c.second)
			}

			if read < int64(len(data)) {
				t.Fatalf("got %d bytes read back, want the whole file", read)
			}
		})
	}
}

func TestHasherRenameAndMismatchedSliceSize(t *testing.T) {
	rng := rand.New(rand.NewPCG(37, 38))
	s := newSynthetic(rng, 1000, 2, 50000, exponentRange(0, 1))
	set := s.write(t, t.TempDir())

	dir := t.TempDir()
	h := NewHasher(1000, 0)

	for i, name := range s.names {
		data := s.files[name]
		obfuscated := []string{"a8f3", "b1c2"}[i]
		download(t, dir, obfuscated, data, pieces(rng, int64(len(data)), 900), h.File(obfuscated))

		if err := os.Rename(filepath.Join(dir, obfuscated), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}

		h.Rename(obfuscated, name)
	}

	rep, read := bothWays(t, dir, set, s.names, h)
	if !rep.Complete() || read > 2*hash16k {
		t.Fatalf("got complete = %v after %d bytes read, want the renamed files OK without reading them", rep.Complete(), read)
	}

	// A Hasher for another slice size knows nothing of use.
	other := NewHasher(2000, 0)
	for _, name := range s.names {
		other.File(name).Wrote(0, s.files[name])
	}

	rep, read = bothWays(t, dir, set, s.names, other)
	if !rep.Complete() || read < int64(len(s.files[s.names[0]])) {
		t.Fatalf("got complete = %v after %d bytes read, want the files read in full", rep.Complete(), read)
	}
}

// FuzzHasher writes a file in pieces the input chooses (any order, with
// repeats, overlaps and gaps), applying each write to the disk copy as it
// goes, and expects Verify with the Hasher to report what Verify without it
// does.
func FuzzHasher(f *testing.F) {
	f.Add([]byte{0, 10, 10, 10, 20, 10, 30, 200}, uint8(0), uint16(8))
	f.Add([]byte{50, 10, 0, 50, 60, 100, 0, 5, 200, 55}, uint8(1), uint16(100))
	f.Add([]byte{9, 9, 9, 9, 1, 1, 255, 255, 0, 255}, uint8(2), uint16(3))

	rng := rand.New(rand.NewPCG(41, 42))
	s := newSynthetic(rng, 400, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 20000)
	fill(rng, s.files[s.names[0]])

	var set *Set

	f.Fuzz(func(t *testing.T, ops []byte, flip uint8, buffer uint16) {
		if set == nil {
			set = s.write(t, t.TempDir())
		}

		name := s.names[0]
		truth := s.files[name]
		dir := t.TempDir()
		h := NewHasher(400, int64(buffer)+1)
		fh := h.File(name)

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
			fh.Wrote(int64(off), data)
		}

		write(t, dir, name, disk)
		bothWays(t, dir, set, s.names, h)
	})
}
