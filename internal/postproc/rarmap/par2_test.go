package rarmap

import (
	"bytes"
	"context"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/getnabbed/agent/internal/par2"
)

// TestPAR2OverVirtualVolumes runs the agent's PAR2 verification, as it
// is, over virtual volumes: no volume file exists, only the final files
// and the sidecars. It then damages a final file, lets verification name
// the bad slices, writes the right slices back through the virtual
// volumes, as repair would, and expects the final file whole again.
func TestPAR2OverVirtualVolumes(t *testing.T) {
	for _, name := range []string{"several-files-rar420-rar4", "recovery-record-rar700-rar5"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("testdata", "sets", name)
			rng := rand.New(rand.NewPCG(4, 2))

			p, m, err := resolveSet(fixture(t, name), rng)
			if err != nil {
				t.Fatal(err)
			}

			st := newStores(m)
			overlay := &OverlayFS{Volumes: map[string]*VirtualVolume{}}

			for vol, data := range p.data {
				if err := m.Split(vol, 0, data, st.write(vol)); err != nil {
					t.Fatal(err)
				}

				vv, err := m.Open(vol, st.sidecars[vol], st.files)
				if err != nil {
					t.Fatal(err)
				}

				overlay.Volumes[p.names[vol]] = vv
			}

			f, err := os.Open(filepath.Join(dir, "set.par2"))
			if err != nil {
				t.Fatal(err)
			}

			parser := par2.NewParser()
			err = parser.ReadFile("set.par2", f)
			_ = f.Close()

			if err != nil {
				t.Fatal(err)
			}

			set, err := parser.Set()
			if err != nil {
				t.Fatal(err)
			}

			verify := func() *par2.Report {
				rep, err := par2.Verify(context.Background(), overlay, set, p.names, par2.VerifyOptions{
					Target: func(f *par2.File) string { return f.Name },
				})
				if err != nil {
					t.Fatal(err)
				}

				return rep
			}

			if rep := verify(); !rep.Complete() || len(rep.Files) != len(p.vols) {
				t.Fatalf("verification over virtual volumes: complete %v, %d files, want %d", rep.Complete(), len(rep.Files), len(p.vols))
			}

			// Damage the largest final file in a few places.
			big := 0
			for i, f := range m.Files {
				if f.Size > m.Files[big].Size {
					big = i
				}
			}

			final := st.files[big].(memStore)
			good := bytes.Clone(final)

			for range 3 {
				final[rng.IntN(len(final))] ^= 0xff
			}

			rep := verify()
			if rep.Complete() {
				t.Fatal("verification did not notice the damaged final file")
			}

			// Repair, standing in for the Reed-Solomon arithmetic with
			// the original bytes: each bad slice is written back through
			// its virtual volume at the slice's place.
			number := map[string]int{}
			for n, name := range p.names {
				number[name] = n
			}

			rebuilt := 0

			for _, res := range rep.Files {
				vol := number[res.Found]

				for _, slice := range res.Bad {
					off := int64(slice) * set.SliceSize
					end := min(off+set.SliceSize, int64(len(p.data[vol])))

					if _, err := overlay.Volumes[res.Found].WriteAt(p.data[vol][off:end], off); err != nil {
						t.Fatal(err)
					}

					rebuilt++
				}
			}

			if rebuilt == 0 || rebuilt > 3 {
				t.Fatalf("%d slices rebuilt for 3 damaged bytes", rebuilt)
			}

			if !verify().Complete() || !bytes.Equal(final, good) {
				t.Fatal("the final file is not whole after writing the repaired slices through the virtual volumes")
			}
		})
	}
}

func TestOverlayFS(t *testing.T) {
	p, m, err := resolveSet(fixture(t, "one-file-rar700-rar5"), rand.New(rand.NewPCG(1, 1)))
	if err != nil {
		t.Fatal(err)
	}

	st := newStores(m)
	if err := m.Split(0, 0, p.data[0], st.write(0)); err != nil {
		t.Fatal(err)
	}

	vv, err := m.Open(0, st.sidecars[0], st.files)
	if err != nil {
		t.Fatal(err)
	}

	overlay := &OverlayFS{
		Base:    os.DirFS(filepath.Join("testdata", "sets", "one-file-rar700-rar5")),
		Volumes: map[string]*VirtualVolume{"data/set.part1.rar": vv},
	}

	got, err := fs.ReadFile(overlay, "data/set.part1.rar")
	if err != nil || !bytes.Equal(got, p.data[0]) {
		t.Fatalf("virtual volume through the overlay differs (err %v)", err)
	}

	fi, err := fs.Stat(overlay, "data/set.part1.rar")
	if err != nil || fi.Size() != int64(len(p.data[0])) || !fi.Mode().IsRegular() || fi.Name() != "set.part1.rar" {
		t.Fatalf("Stat of a virtual volume = %+v, %v", fi, err)
	}

	if _, err := fs.ReadFile(overlay, "want.json"); err != nil {
		t.Fatalf("a file of the base file system: %v", err)
	}

	if _, err := (&OverlayFS{}).Open("nothing"); err == nil {
		t.Fatal("opening a missing file with no base succeeded")
	}
}
