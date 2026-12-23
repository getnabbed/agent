package rarmap

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// realShaped are sets made the way posters make them: stored, split into
// volumes of the usual sizes, now and then with a recovery record.
var realShaped = []struct {
	name   string
	bin    string // rar program label
	args   []string
	files  []int64 // sizes; the first is the feature, the rest ride along
	rarOld bool    // old volume naming, .rar .r00 .r01
}{
	{name: "scene-sd-15mb-old-naming", bin: "rar393", args: []string{"-v15000000b", "-vn"}, files: []int64{350 << 20}},
	{name: "scene-hd-50mb-old-naming", bin: "rar420", args: []string{"-v50000000b", "-vn"}, files: []int64{1200 << 20}},
	{name: "scene-hd-100mb", bin: "rar420", args: []string{"-v100000000b"}, files: []int64{1500 << 20, 4000, 30 << 20}},
	{name: "p2p-rar4-50mb-rr", bin: "rar550", args: []string{"-ma4", "-v50m", "-rr3p"}, files: []int64{700 << 20}},
	{name: "p2p-rar4-200mb", bin: "rar624", args: []string{"-ma4", "-v200m"}, files: []int64{1100 << 20}},
	{name: "p2p-rar5-100mb", bin: "rar550", args: []string{"-ma5", "-v100m"}, files: []int64{1300 << 20, 5000}},
	{name: "p2p-rar5-100mb-rr", bin: "rar624", args: []string{"-ma5", "-v100m", "-rr3p"}, files: []int64{900 << 20}},
	{name: "p2p-rar5-50mb-rr1", bin: "rar700", args: []string{"-v50m", "-rr1p"}, files: []int64{600 << 20, 3000, 20 << 20}},
	{name: "p2p-rar5-1gb", bin: "rar700", args: []string{"-v1g"}, files: []int64{2300 << 20}},
	{name: "p2p-rar5-1gb-exact", bin: "rar700", args: []string{"-v1000000000b"}, files: []int64{2100 << 20}},
}

// recorder notes which ranges of a volume were read.
type recorder struct {
	f      *os.File
	ranges []Range
}

func (r *recorder) ReadAt(p []byte, off int64) (int, error) {
	r.ranges = append(r.ranges, Range{Off: off, Len: int64(len(p))})

	return r.f.ReadAt(p, off)
}

// TestRealShaped builds full-size sets and checks that they are eligible
// and map correctly. It runs only with RARMAP_BIG set to a directory with
// some 6 GB free, and needs the rar programs TestRarMatrix uses.
func TestRealShaped(t *testing.T) {
	work := os.Getenv("RARMAP_BIG")
	if work == "" {
		t.Skip("RARMAP_BIG not set")
	}

	bins := map[string]rarBin{}
	for _, b := range rarBins(t) {
		bins[b.label] = b
	}

	// The decoded size of a usual article: 5600 lines of 128 bytes.
	const article = 716800

	for _, c := range realShaped {
		t.Run(c.name, func(t *testing.T) {
			bin, ok := bins[c.bin]
			if !ok {
				t.Skipf("%s not found", c.bin)
			}

			dir, err := os.MkdirTemp(work, "set-")
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = os.RemoveAll(dir) }()

			var names []string
			sums := map[string][32]byte{}

			for i, size := range c.files {
				name := fmt.Sprintf("file%d.bin", i)
				names = append(names, name)
				sums[name] = writeRandom(t, filepath.Join(dir, name), size, uint64(i))
			}

			args := append([]string{"a", "-m0", "-idq", "-y"}, c.args...)
			args = append(append(args, "--", "set.rar"), names...)
			cmd := exec.Command(bin.path, args...)
			cmd.Dir = dir

			if msg, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s %v: %v\n%s", c.bin, args, err, msg)
			}

			for _, name := range names {
				_ = os.Remove(filepath.Join(dir, name))
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}

			l := NewLayout()
			open := map[int]*os.File{}
			maxArticles, maxRounds := 0, 0

			var sidecar, total int64

			for _, e := range entries {
				f, err := os.Open(filepath.Join(dir, e.Name()))
				if err != nil {
					t.Fatal(err)
				}

				defer func() { _ = f.Close() }()

				fi, _ := f.Stat()
				total += fi.Size()

				// Parse as a downloader would: from the first article,
				// fetching the article of each range asked for.
				rec := &recorder{f: f}
				fr := &Fragments{}
				have := map[int64]bool{}
				rounds := 0

				fetch := func(off, n int64) {
					for a := off / article; a*article < off+n; a++ {
						if !have[a] {
							have[a] = true
							buf := make([]byte, min(article, fi.Size()-a*article))
							_, _ = rec.ReadAt(buf, a*article)
							fr.Add(a*article, buf)
						}
					}
				}

				fetch(0, 1)

				var v *Volume

				for {
					var need *NeedError

					v, err = Parse(fr, fi.Size())
					if errors.As(err, &need) {
						rounds++
						fetch(need.Off, need.Len)

						continue
					}

					if err != nil || !v.Eligible() {
						t.Fatalf("%s: not eligible: %v %v", e.Name(), err, v.Reason())
					}

					break
				}

				maxArticles = max(maxArticles, len(have))
				maxRounds = max(maxRounds, rounds)

				if err := l.Add(v); err != nil {
					t.Fatalf("%s: %v", e.Name(), err)
				}

				open[v.Number] = f
			}

			m, err := l.Resolve()
			if err != nil {
				t.Fatalf("resolve: %v (complete %v, missing %v)", err, l.Complete(), l.Missing())
			}

			for _, vm := range m.Volumes {
				sidecar += vm.SidecarSize
			}

			if len(m.Files) != len(names) {
				t.Fatalf("got %d files, want %d", len(m.Files), len(names))
			}

			buf := make([]byte, 4<<20)

			for _, f := range m.Files {
				h := sha256.New()
				crc := crc32.NewIEEE()

				for _, e := range f.Extents {
					part := crc32.NewIEEE()
					sr := io.NewSectionReader(open[e.Volume], e.VolOff, e.Len)

					if _, err := io.CopyBuffer(io.MultiWriter(h, crc, part), sr, buf); err != nil {
						t.Fatal(err)
					}

					if e.HasCRC32 && part.Sum32() != e.CRC32 {
						t.Fatalf("%s: part in volume %d fails its CRC", f.Name, e.Volume)
					}
				}

				if [32]byte(h.Sum(nil)) != sums[f.Name] {
					t.Fatalf("%s rebuilt through the mapping differs from the original", f.Name)
				}

				if !f.HasCRC32 || crc.Sum32() != f.CRC32 {
					t.Fatalf("%s: header CRC %08x, data CRC %08x", f.Name, f.CRC32, crc.Sum32())
				}
			}

			sizes := make([]string, 0, len(c.files))
			for _, s := range c.files {
				sizes = append(sizes, fmt.Sprintf("%dM", s>>20))
			}

			slices.Sort(sizes)
			t.Logf("ELIGIBLE %s: %s %s, files %s: %v, %d volumes, %d bytes, sidecar %d bytes (%.4f%%), "+
				"at most %d articles and %d extra rounds to read one volume's headers",
				c.name, c.bin, strings.Join(c.args, " "), strings.Join(sizes, "+"), m.Format, len(m.Volumes), total,
				sidecar, 100*float64(sidecar)/float64(total), maxArticles, maxRounds)
		})
	}
}

// writeRandom writes size incompressible bytes and returns their sha256.
func writeRandom(t *testing.T, path string, size int64, seed uint64) [32]byte {
	t.Helper()

	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	var key [32]byte
	key[0] = byte(seed)
	rng := rand.NewChaCha8(key)
	h := sha256.New()
	buf := make([]byte, 4<<20)

	for size > 0 {
		p := buf[:min(size, int64(len(buf)))]
		_, _ = rng.Read(p)
		_, _ = h.Write(p)

		if _, err := f.Write(p); err != nil {
			t.Fatal(err)
		}

		size -= int64(len(p))
	}

	return [32]byte(h.Sum(nil))
}
