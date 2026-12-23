package gen

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/par2/par2test"
)

// parCase is a recovery set to make: file sizes, slice size and recovery
// slices.
type parCase struct {
	name     string
	sizes    []int
	slice    int64
	recovery int
}

func parCases() []parCase {
	return []parCase{
		{name: "one file", sizes: []int{10_000}, slice: 1000, recovery: 3},
		{name: "uneven files", sizes: []int{1, 4095, 4096, 4097, 20_001, 65_537}, slice: 4096, recovery: 11},
		{name: "slice of four bytes", sizes: []int{333, 7}, slice: 4, recovery: 5},
		// More than one tile per slice, an odd tail, and more rows than
		// goroutines.
		{name: "large slices", sizes: []int{200_000, 123_457, 99_999}, slice: 3*par2Tile + 20, recovery: 37},
		{name: "one recovery slice", sizes: []int{50_000, 50_000}, slice: 10_000, recovery: 1},
	}
}

// writeFiles makes the case's files in a new directory.
func (c parCase) writeFiles(t *testing.T) (dir string, paths []string, files []par2test.File) {
	t.Helper()

	dir = t.TempDir()
	rng := rand.NewChaCha8([32]byte{byte(len(c.sizes)), byte(c.slice)})

	for i, size := range c.sizes {
		data := make([]byte, size)
		_, _ = rng.Read(data)

		name := fmt.Sprintf("file%02d.bin", i)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}

		paths = append(paths, filepath.Join(dir, name))
		files = append(files, par2test.File{Name: name, Data: data})
	}

	return dir, paths, files
}

// TestPAR2MatchesIndependentEncoder checks every byte of the built-in
// encoder's files against par2test, the other encoder in this module,
// which was written from the specification on its own and works a slice
// at a time with logarithm tables.
func TestPAR2MatchesIndependentEncoder(t *testing.T) {
	for _, c := range parCases() {
		t.Run(c.name, func(t *testing.T) {
			dir, paths, files := c.writeFiles(t)

			made, err := writePAR2(context.Background(), dir, "set", paths, c.slice, c.recovery)
			if err != nil {
				t.Fatal(err)
			}

			ref := par2test.New(int(c.slice), files)
			vols := par2Volumes("set", c.recovery)

			if len(made) != 1+len(vols) {
				t.Fatalf("got %d files, want an index and %d volumes", len(made), len(vols))
			}

			index, err := os.ReadFile(made[0])
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.HasPrefix(index, ref.Index()) {
				t.Fatalf("the index does not start with the reference's %d bytes of packets", len(ref.Index()))
			}

			total := 0

			for i, v := range vols {
				got, err := os.ReadFile(made[1+i])
				if err != nil {
					t.Fatal(err)
				}

				want := ref.Volume(v.first, v.count)
				if !bytes.HasPrefix(got, want) {
					t.Fatalf("volume %s differs from the reference in its first %d bytes", v.name, len(want))
				}

				if n, ok := par2.VolumeBlocks(v.name); !ok || n != v.count {
					t.Fatalf("the agent reads %d blocks from the name %s, want %d", n, v.name, v.count)
				}

				total += v.count
			}

			if total != c.recovery {
				t.Fatalf("volumes hold %d recovery slices, want %d", total, c.recovery)
			}
		})
	}
}

// TestPAR2SeveralPasses encodes a set with a memory bound so small that
// every recovery slice takes its own pass, and expects the same files.
func TestPAR2SeveralPasses(t *testing.T) {
	c := parCases()[1]
	dir, paths, _ := c.writeFiles(t)

	if _, err := writePAR2(context.Background(), dir, "once", paths, c.slice, c.recovery); err != nil {
		t.Fatal(err)
	}

	set := &par2Set{slice: c.slice}
	if err := set.describe(paths); err != nil {
		t.Fatal(err)
	}

	whole, err := set.encode(context.Background(), 0, c.recovery, true)
	if err != nil {
		t.Fatal(err)
	}

	for e := range c.recovery {
		one, err := set.encode(context.Background(), e, 1, false)
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(one, whole[int64(e)*c.slice:int64(e+1)*c.slice]) {
			t.Fatalf("recovery slice %d computed alone differs from the one computed with the others", e)
		}
	}
}

// TestPAR2AcceptedByPar2cmdline has par2cmdline verify a set and then
// repair it after two files are damaged and one is deleted. It runs where
// par2 is installed.
func TestPAR2AcceptedByPar2cmdline(t *testing.T) {
	bin, err := exec.LookPath("par2")
	if err != nil {
		t.Skip("par2 is not installed")
	}

	c := parCase{sizes: []int{300_000, 150_000, 4096, 77}, slice: 4096, recovery: 60}
	dir, paths, files := c.writeFiles(t)

	if _, err := writePAR2(context.Background(), dir, "set", paths, c.slice, c.recovery); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) ([]byte, error) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir

		return cmd.CombinedOutput()
	}

	if out, err := run("verify", "-q", "set.par2"); err != nil {
		t.Fatalf("par2 verify: %v: %s", err, out)
	}

	// 20 slices of the first file, 5 of the second and all of the third:
	// fewer than the 60 recovery slices.
	damaged := bytes.Clone(files[0].Data)
	for i := 100_000; i < 100_000+20*4096; i += 4096 {
		damaged[i] ^= 0xff
	}

	if err := os.WriteFile(paths[0], damaged, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(paths[1], files[1].Data[:150_000-5*4096], 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(paths[2]); err != nil {
		t.Fatal(err)
	}

	if out, err := run("verify", "-q", "set.par2"); err == nil {
		t.Fatalf("par2 verify passed damaged files: %s", out)
	}

	if out, err := run("repair", "-q", "set.par2"); err != nil {
		t.Fatalf("par2 repair: %v: %s", err, out)
	}

	for i, f := range files {
		got, err := os.ReadFile(paths[i])
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, f.Data) {
			t.Fatalf("%s differs from the original after par2 repair", f.Name)
		}
	}
}

func BenchmarkPAR2MulAdd(b *testing.B) {
	var tab gfTable
	tab.set(0x1234)

	src := make([]byte, par2Tile)
	dst := make([]byte, par2Tile)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(src)

	b.SetBytes(int64(len(src)))

	for b.Loop() {
		tab.mulAdd(dst, src)
	}
}
