package par2

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// A PAR2 file is known by its first packets, whatever it is called.
func TestSniff(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	s := newSynthetic(rng, 64, 2, 400, exponentRange(0, 2))
	dir := t.TempDir()
	s.write(t, dir)

	index, err := os.ReadFile(filepath.Join(dir, "set.par2"))
	if err != nil {
		t.Fatal(err)
	}

	// A volume as other programs write them: recovery slices first.
	var id ID

	copy(id[:], index[32:48])

	volume := append(packet(id, typeRecv, make([]byte, 4+64)), index...)

	// The synthetic volume repeats the index first; its slices follow.
	late, err := os.ReadFile(filepath.Join(dir, "set.vol.par2"))
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name string
		head []byte
		want Kind
	}{
		{"empty", nil, NotPAR2},
		{"rar", []byte("Rar!\x1a\x07\x01\x00 and so on, for a while longer than a packet header is long......."), NotPAR2},
		{"index", index, Index},
		{"index, first bytes only", index[:20], Index},
		{"volume", volume, Volume},
		{"volume, header only", volume[:64], Volume},
		{"volume, slices after the index", late, Volume},
		{"volume, cut before its slices", late[:len(index)], Index},
		{"magic then rubbish", append(bytes.Clone(magic), make([]byte, 100)...), Index},
	} {
		if got := Sniff(c.head); got != c.want {
			t.Errorf("%s: got kind %d, want %d", c.name, got, c.want)
		}

		if got, want := IsPAR2(c.head), c.want != NotPAR2; got != want {
			t.Errorf("%s: got IsPAR2 %v, want %v", c.name, got, want)
		}
	}
}

// one megabyte protected in 4 KiB slices, on disk in dir.
func oneFile(t *testing.T, seed uint64) (s synthetic, set *Set, dir string, data []byte) {
	t.Helper()

	rng := rand.New(rand.NewPCG(seed, 99))
	s = newSynthetic(rng, 4096, 1, 1, exponentRange(0, 1))
	s.files[s.names[0]] = make([]byte, 1<<20)
	fill(rng, s.files[s.names[0]])
	set = s.write(t, t.TempDir())

	return s, set, t.TempDir(), s.files[s.names[0]]
}

// Pieces that were in the file before the hasher watched it, such as a
// file's first and last article fetched ahead of the rest, are read back
// when their turn comes and hold no memory while they wait.
func TestHasherStoredPiecesAreReadBackInTurn(t *testing.T) {
	s, set, dir, data := oneFile(t, 41)
	name := s.names[0]
	size := int64(len(data))

	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}

	h := NewHasher(4096, 0)
	fh := h.File(name)

	var loads atomic.Int32

	load := func(off int64) func(p []byte) error {
		return func(p []byte) error {
			loads.Add(1)
			copy(p, data[off:])

			return nil
		}
	}

	fh.Stored(size-5000, 5000, load(size-5000))
	fh.Stored(0, 3000, load(0))

	if got := loads.Load(); got != 1 {
		t.Fatalf("got %d pieces read back before the rest arrived, want only the first", got)
	}

	if held := h.held.Load(); held != 0 {
		t.Fatalf("got %d bytes held for a piece on disk, want none", held)
	}

	fh.Wrote(3000, data[3000:size-5000])

	if got := loads.Load(); got != 2 {
		t.Fatalf("got %d pieces read back, want both", got)
	}

	rep, read := bothWays(t, dir, set, s.names, h)
	if !rep.Complete() || read != hash16k {
		t.Fatalf("got complete %v after reading %d bytes, want a complete file and only the 16 KiB that find it read", rep.Complete(), read)
	}
}

// A stored piece that cannot be read back leaves a gap, not a wrong hash.
func TestHasherStoredPieceThatFailsToLoad(t *testing.T) {
	s, set, dir, data := oneFile(t, 42)
	name := s.names[0]

	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}

	h := NewHasher(4096, 0)
	fh := h.File(name)

	fh.Stored(8192, 4096, func([]byte) error { return errors.New("gone") })
	fh.Wrote(0, data[:8192])
	fh.Wrote(12288, data[12288:])

	rep, read := bothWays(t, dir, set, s.names, h)
	if !rep.Complete() {
		t.Fatal("got an incomplete file, want it verified by reading")
	}

	if want := int64(len(data)) - 8192 + hash16k; read != want {
		t.Fatalf("got %d bytes read back, want %d: the file from the failed piece on", read, want)
	}
}

// With a way to read the file back, pieces beyond the buffer are not
// lost: the file is hashed to its end and nothing is held for them.
func TestHasherReadsBackBeyondItsBuffer(t *testing.T) {
	s, set, dir, data := oneFile(t, 43)
	name := s.names[0]

	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	const part = 10_000

	// Room for three parts; the file arrives back to front, from several
	// goroutines.
	h := NewHasher(4096, 3*part)
	fh := h.File(name)
	fh.ReadBack(f)

	var offs []int64
	for off := int64(len(data)) / part * part; off >= 0; off -= part {
		offs = append(offs, off)
	}

	var (
		wg   sync.WaitGroup
		next atomic.Int32
	)

	for range 4 {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= len(offs) {
					return
				}

				p := data[offs[i]:min(offs[i]+part, int64(len(data)))]
				if _, err := f.WriteAt(p, offs[i]); err != nil {
					t.Error(err)
					return
				}

				fh.Wrote(offs[i], p)

				// Each writer may be counted for a moment before it
				// finds the buffer full.
				if held := h.held.Load(); held > (3+4)*part {
					t.Errorf("got %d bytes held, want at most %d", held, (3+4)*part)
				}
			}
		})
	}

	wg.Wait()

	if held := h.held.Load(); held != 0 {
		t.Fatalf("got %d bytes held at the end, want none", held)
	}

	rep, read := bothWays(t, dir, set, s.names, h)
	if !rep.Complete() || read != hash16k {
		t.Fatalf("got complete %v after reading %d bytes, want a complete file and only the 16 KiB that find it read", rep.Complete(), read)
	}
}

// Gap lets go of what a file holds behind a piece that will never come,
// and goes on hashing what comes before it.
func TestHasherGap(t *testing.T) {
	s, set, dir, data := oneFile(t, 44)
	name := s.names[0]

	h := NewHasher(4096, 0)
	fh := h.File(name)

	// Everything but 4 KiB at 64 KiB. The gap is known while the pieces
	// before it are still on their way.
	gap := int64(64 << 10)
	download(t, dir, name, data, [][2]int64{{0, 10_000}, {20_000, gap - 20_000}, {gap + 4096, 100_000}}, fh)
	fh.Gap(gap)

	if held := h.held.Load(); held != gap-20_000 {
		t.Fatalf("got %d bytes held after Gap, want the %d before the gap", held, gap-20_000)
	}

	// Later pieces are not taken up; earlier ones are.
	download(t, dir, name, data, [][2]int64{{gap + 4096 + 100_000, int64(len(data)) - gap - 4096 - 100_000}, {10_000, 10_000}}, fh)

	if held := h.held.Load(); held != 0 {
		t.Fatalf("got %d bytes held once the pieces before the gap are in, want none", held)
	}

	rep, read := bothWays(t, dir, set, s.names, h)
	if rep.Needed != 1 {
		t.Fatalf("got %d slices to rebuild, want the one never written", rep.Needed)
	}

	if want := int64(len(data)) - gap + hash16k; read != want {
		t.Fatalf("got %d bytes read back, want %d: the file from the gap on", read, want)
	}
}

// memFile is a RepairFile over memory that records how it was used.
type memFile struct {
	mu     sync.Mutex
	data   []byte
	writes int
	synced bool
}

func (m *memFile) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	return bytes.NewReader(m.data).ReadAt(p, off)
}

func (m *memFile) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if need := int(off) + len(p); need > len(m.data) {
		m.data = append(m.data, make([]byte, need-len(m.data))...)
	}

	m.writes++

	return copy(m.data[off:], p), nil
}

func (m *memFile) Truncate(size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if int(size) <= len(m.data) {
		m.data = m.data[:size]
	} else {
		m.data = append(m.data, make([]byte, int(size)-len(m.data))...)
	}

	return nil
}

func (m *memFile) Sync() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.synced = true

	return nil
}

func (m *memFile) Close() error { return nil }

// Repair reads and rebuilds the protected files through RepairOptions.Open
// when it is set, so they need not be files in the root at all.
func TestRepairThroughOpen(t *testing.T) {
	rng := rand.New(rand.NewPCG(51, 52))
	s := newSynthetic(rng, 256, 3, 5000, exponentRange(0, 24))
	dir := t.TempDir()
	set := s.write(t, dir)

	// The protected files live in memory only; one is damaged and one is
	// missing altogether.
	mem := map[string]*memFile{}

	for i, name := range s.names {
		data := bytes.Clone(s.files[name])

		switch i {
		case 0:
			data[len(data)/2] ^= 0xff
		case 1:
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}

			continue
		}

		mem[name] = &memFile{data: data}

		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := Verify(context.Background(), os.DirFS(dir), set, s.names, VerifyOptions{Target: byName})
	if err != nil {
		t.Fatal(err)
	}

	// From here on the copies on disk must not be touched.
	for name := range mem {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	var mu sync.Mutex

	err = Repair(context.Background(), root, set, rep, RepairOptions{
		Target: byName,
		Open: func(name string, flag int, perm os.FileMode) (RepairFile, error) {
			mu.Lock()
			defer mu.Unlock()

			if _, ok := s.files[name]; !ok {
				return root.OpenFile(name, flag, perm)
			}

			m, ok := mem[name]
			if !ok {
				if flag&os.O_CREATE == 0 {
					return nil, os.ErrNotExist
				}

				m = &memFile{}
				mem[name] = m
			}

			return m, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range s.names {
		m := mem[name]
		if m == nil || !bytes.Equal(m.data, s.files[name]) {
			t.Fatalf("%s was not rebuilt in memory", name)
		}

		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			t.Fatalf("%s was written to the directory, want it only where Open put it", name)
		}
	}

	for _, name := range s.names[:2] {
		if m := mem[name]; m.writes == 0 || !m.synced {
			t.Fatalf("%s: got %d writes, synced %v; want the rebuilt slices written and synced", name, m.writes, m.synced)
		}
	}
}
