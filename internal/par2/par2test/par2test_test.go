package par2test

import (
	"bytes"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The sets made here are only as good as their agreement with the program
// everyone else uses: par2cmdline must repair with them.
func TestPar2cmdlineRepairsWithTheSet(t *testing.T) {
	bin, err := exec.LookPath("par2")
	if err != nil {
		t.Skip("par2 is not installed")
	}

	rng := rand.New(rand.NewPCG(7, 11))
	files := []File{{Name: "a.bin", Data: make([]byte, 5000)}, {Name: "b.bin", Data: make([]byte, 1234)}, {Name: "c.bin", Data: make([]byte, 64)}}

	for _, f := range files {
		for i := range f.Data {
			f.Data[i] = byte(rng.IntN(256))
		}
	}

	set := New(256, files)
	dir := t.TempDir()

	write := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write("set.par2", set.Index())
	write(VolumeName("set", 0, 3), set.Volume(0, 3))
	write(VolumeName("set", 3, 4), set.Volume(3, 4))

	// Damage five slices of one file and lose another file of one slice.
	hurt := bytes.Clone(files[0].Data)
	for _, off := range []int{0, 300, 1000, 2600, 4999} {
		hurt[off] ^= 0x55
	}

	write("a.bin", hurt)
	write("b.bin", files[1].Data)

	out, err := exec.Command(bin, "repair", filepath.Join(dir, "set.par2")).CombinedOutput()
	if err != nil {
		t.Fatalf("par2 repair: %v\n%s", err, out)
	}

	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(dir, f.Name))
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, f.Data) {
			t.Fatalf("par2 did not restore %s", f.Name)
		}
	}
}
