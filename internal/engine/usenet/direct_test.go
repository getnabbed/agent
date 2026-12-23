package usenet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/postproc/rarmap"
)

// fixtureVolumes parses the volumes of one of rarmap's RAR sets.
func fixtureVolumes(t *testing.T, name string) []*rarmap.Volume {
	t.Helper()

	dir := filepath.Join("../../postproc/rarmap/testdata/sets", name)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	var out []*rarmap.Volume

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".rar") {
			continue
		}

		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		fi, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}

		v, err := rarmap.Parse(f, fi.Size())
		_ = f.Close()

		if err != nil {
			t.Fatal(err)
		}

		out = append(out, v)
	}

	return out
}

// mappings returns the mapping of a fixture set without the volumes in
// unread, and the mapping of the whole set.
func mappings(t *testing.T, name string, unread ...int) (partial, full *rarmap.Mapping) {
	t.Helper()

	some, all := rarmap.NewLayout(), rarmap.NewLayout()

	for _, v := range fixtureVolumes(t, name) {
		if err := all.Add(v); err != nil {
			t.Fatal(err)
		}

		skip := false
		for _, n := range unread {
			skip = skip || n == v.Number
		}

		if skip {
			continue
		}

		if err := some.Add(v); err != nil {
			t.Fatal(err)
		}
	}

	partial, err := some.ResolvePartial()
	if err != nil {
		t.Fatal(err)
	}

	if full, err = all.Resolve(); err != nil {
		t.Fatal(err)
	}

	return partial, full
}

// partialSet lays the partial mapping of a set of the given number of
// volumes out in a new directory, as a download does, with one staged
// file per volume it does not place, and returns the directory open.
func partialSet(t *testing.T, m *rarmap.Mapping, volumes int) (*os.Root, *directState) {
	t.Helper()

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = root.Close() })

	st := newDirectState(m)

	for n := range volumes {
		name := filepath.ToSlash(filepath.Join(dataDir, "volume"+string(rune('a'+n))))

		if n < len(m.Volumes) && st.placed(n) {
			st.Volumes[n], st.Names[n] = n, name
		} else {
			st.Staged, st.StagedNames = append(st.Staged, n), append(st.StagedNames, name)
		}
	}

	if err := st.valid(); err != nil {
		t.Fatal(err)
	}

	if err := root.Mkdir(directDir, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := resize(root, storePath(sidecarKey), st.SideSize, true); err != nil {
		t.Fatal(err)
	}

	for k, f := range m.Files {
		if err := resize(root, storePath(storeKey(st.Stores[k])), f.Size, true); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := json.Marshal(&checkpoint{Files: map[int]*fileState{}, Direct: st})
	if err != nil {
		t.Fatal(err)
	}

	if err := writeCheckpoint(root, checkpointName, raw); err != nil {
		t.Fatal(err)
	}

	return root, st
}

// A description of a set written once is only relied on when every part
// of it holds together. Each of these is one field of a good description
// changed.
func TestDirectStateRefusesWhatDoesNotHoldTogether(t *testing.T) {
	partial, whole := mappings(t, "several-files-rar700-rar5", 1)

	for name, breakIt := range map[string]func(st *directState){
		"another version":                 func(st *directState) { st.Version++ },
		"no mapping":                      func(st *directState) { st.Mapping = nil },
		"a volume too few":                func(st *directState) { st.Volumes = st.Volumes[1:] },
		"a name too few":                  func(st *directState) { st.Names = st.Names[1:] },
		"a sidecar offset too few":        func(st *directState) { st.Side = st.Side[1:] },
		"a store too few":                 func(st *directState) { st.Stores = st.Stores[1:] },
		"one store for two files":         func(st *directState) { st.Stores[1] = st.Stores[0] },
		"a negative store":                func(st *directState) { st.Stores[0] = -3 },
		"a placed volume without a file":  func(st *directState) { st.Volumes[0] = -1 },
		"a placed volume without a name":  func(st *directState) { st.Names[0] = "" },
		"a file for an unplaced volume":   func(st *directState) { st.Volumes[1] = 7 },
		"one file for two volumes":        func(st *directState) { st.Volumes[2] = st.Volumes[0] },
		"sidecar parts that overlap":      func(st *directState) { st.Side[2] = st.Side[0] },
		"a sidecar part past the end":     func(st *directState) { st.Side[0] = st.SideSize },
		"a sidecar smaller than its part": func(st *directState) { st.SideSize = 1 },
		"a staged file without a name":    func(st *directState) { st.StagedNames = nil },
	} {
		t.Run(name, func(t *testing.T) {
			_, st := partialSet(t, partial, len(whole.Volumes))

			if err := st.valid(); err != nil {
				t.Fatalf("got %v for the description as made, want it valid", err)
			}

			breakIt(st)

			if err := st.valid(); err == nil {
				t.Fatal("got the description accepted, want it refused")
			}
		})
	}

	t.Run("staged files in a whole set", func(t *testing.T) {
		st := newDirectState(whole)
		for n := range st.Volumes {
			st.Volumes[n], st.Names[n] = n, "data/v"+string(rune('a'+n))
		}

		if err := st.valid(); err != nil {
			t.Fatal(err)
		}

		st.Staged, st.StagedNames = []int{9}, []string{"data/x"}

		if err := st.valid(); err == nil {
			t.Fatal("got a whole set with staged files accepted, want it refused")
		}
	})
}

// Extend lays out the whole set over the partial one without moving what
// the partial one holds, and refuses anything else. Commit replaces the
// partial set in the checkpoint, and only that.
func TestExtendAndCommit(t *testing.T) {
	for _, name := range []string{"one-file-rar700-rar5", "one-file-rar420-rar4", "several-files-rar700-rar5", "several-files-rar420-rar4"} {
		for unread := range 4 {
			t.Run(name+"/volume "+string(rune('0'+unread)), func(t *testing.T) {
				partial, full := mappings(t, name, unread)
				root, st := partialSet(t, partial, len(full.Volumes))

				set, ok, err := LoadDirect(root)
				if err != nil || !ok || !set.Mapping.Partial {
					t.Fatalf("got set %v, %v from the checkpoint, want the partial one", ok, err)
				}

				volumes := map[int]string{}

				for n := range full.Volumes {
					if n >= len(partial.Volumes) || !st.placed(n) {
						volumes[n] = st.StagedNames[len(volumes)]
					}
				}

				// The partial set cannot be recorded as the whole one, and a
				// set cannot be extended to a mapping that keeps less.
				if err := set.Commit(root); err == nil {
					t.Fatal("got a partial set committed")
				}

				if _, err := set.Extend(root, partial, volumes); err == nil {
					t.Fatal("got the set extended to a partial mapping")
				}

				if _, err := set.Extend(root, full, nil); err == nil {
					t.Fatal("got the set extended without the files that are its volumes")
				}

				other, _ := mappings(t, "one-file-rar624-rar5")
				if _, err := set.Extend(root, other, volumes); err == nil {
					t.Fatal("got the set extended to the mapping of another set")
				}

				next, err := set.Extend(root, full, volumes)
				if err != nil {
					t.Fatal(err)
				}

				// Again, as after a crash: the same layout.
				again, err := set.Extend(root, full, volumes)
				if err != nil || strings.Join(again.Files, " ") != strings.Join(next.Files, " ") {
					t.Fatalf("got %v, %v from extending again, want %v", again, err, next.Files)
				}

				// What the partial set placed stays where it is.
				for n := range partial.Volumes {
					if st.placed(n) && (next.Volumes[n] != set.Volumes[n] || next.SidecarOff[n] != set.SidecarOff[n]) {
						t.Fatalf("got volume %d at %s+%d, want %s+%d as before", n, next.Volumes[n], next.SidecarOff[n], set.Volumes[n], set.SidecarOff[n])
					}
				}

				for k, f := range partial.Files {
					if at := full.FileIndex(f.Name); next.Files[at] != set.Files[k] {
						t.Fatalf("got %q stored in %s, want %s as before", f.Name, next.Files[at], set.Files[k])
					}
				}

				// Until Commit the checkpoint describes the partial set, grown
				// sidecar and all.
				if got, ok, err := LoadDirect(root); err != nil || !ok || !got.Mapping.Partial {
					t.Fatalf("got set %v, %v before the commit, want the partial one still", ok, err)
				}

				if err := next.Commit(root); err != nil {
					t.Fatal(err)
				}

				got, ok, err := LoadDirect(root)
				if err != nil || !ok || got.Mapping.Partial || len(got.Staged) != 0 || len(got.Volumes) != len(full.Volumes) {
					t.Fatalf("got set %+v, %v, %v after the commit, want the whole one", got, ok, err)
				}

				for n, name := range got.Volumes {
					if name == "" {
						t.Fatalf("got no name for volume %d of the whole set", n)
					}
				}

				// Once whole, there is nothing to extend or to commit over.
				if _, err := got.Extend(root, full, volumes); err == nil {
					t.Fatal("got a whole set extended")
				}

				if err := next.Commit(root); err == nil {
					t.Fatal("got a set committed over a whole one")
				}
			})
		}
	}
}
