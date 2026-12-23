package rarmap_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast/fasttest"
	"github.com/getnabbed/agent/internal/postproc"
	"github.com/getnabbed/agent/internal/postproc/rarmap"
)

// memFile is a fixed-size in-memory rarmap.Store.
type memFile []byte

func (m memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(m)) {
		return 0, io.EOF
	}

	n := copy(p, m[off:])
	if n < len(p) {
		return n, io.EOF
	}

	return n, nil
}

func (m memFile) WriteAt(p []byte, off int64) (int, error) {
	return copy(m[off:off+int64(len(p))], p), nil
}

// TestMatchesTheAgentsExtractor runs every eligible committed set through
// the agent's own assembly stage, which extracts with rardecode into
// extracted/, and through the mapping, using only this package's exported
// API as the engine would, and expects the same files.
func TestMatchesTheAgentsExtractor(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "sets", "*"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no fixtures (err %v)", err)
	}

	compared := 0

	for _, dir := range dirs {
		raw, err := os.ReadFile(filepath.Join(dir, "want.json"))
		if err != nil {
			t.Fatal(err)
		}

		var want struct {
			Eligible       bool `json:"eligible"`
			RardecodeFails bool `json:"rardecode_fails"`
		}
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}

		if !want.Eligible || want.RardecodeFails {
			continue
		}

		compared++

		t.Run(filepath.Base(dir), func(t *testing.T) {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}

			// The work directory as the engine leaves it: volumes in data/.
			job := engine.Job{ID: "d1", Dir: t.TempDir(), Notes: &engine.Notes{}}
			res := &engine.Result{}
			layout := rarmap.NewLayout()
			volumes := map[int][]byte{}

			if err := os.Mkdir(filepath.Join(job.Dir, "data"), 0o750); err != nil {
				t.Fatal(err)
			}

			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".json") || strings.HasSuffix(e.Name(), ".par2") {
					continue
				}

				data, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(job.Dir, "data", e.Name()), data, 0o600); err != nil {
					t.Fatal(err)
				}

				res.Files = append(res.Files, engine.File{Path: "data/" + e.Name(), Size: int64(len(data))})

				v, err := rarmap.Parse(bytes.NewReader(data), int64(len(data)))
				if err != nil {
					t.Fatal(err)
				}

				if err := layout.Add(v); err != nil {
					t.Fatal(err)
				}

				volumes[v.Number] = data
			}

			if !layout.Complete() {
				t.Fatalf("layout not complete, missing %v", layout.Missing())
			}

			m, err := layout.Resolve()
			if err != nil {
				t.Fatal(err)
			}

			files := make([]memFile, len(m.Files))
			for i, f := range m.Files {
				files[i] = make(memFile, f.Size)
			}

			for vol, data := range volumes {
				err := m.Split(vol, 0, data, func(file int, at int64, p []byte) error {
					if file != rarmap.Sidecar {
						copy(files[file][at:], p)
					}

					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

			out, err := (&postproc.Assembler{Fast: fasttest.Set(), Log: quiet}).Assemble(context.Background(), job, res)
			if err != nil {
				t.Fatalf("the agent's assembly stage: %v", err)
			}

			if len(out.Files) != len(m.Files) {
				t.Fatalf("the extractor wrote %d files, the mapping holds %d", len(out.Files), len(m.Files))
			}

			for i, f := range m.Files {
				got, err := os.ReadFile(filepath.Join(job.Dir, "extracted", filepath.FromSlash(f.Name)))
				if err != nil {
					t.Fatalf("the extractor's copy of %q: %v", f.Name, err)
				}

				if !bytes.Equal(got, files[i]) {
					t.Fatalf("%q through the mapping differs from the extractor's", f.Name)
				}
			}

			for _, d := range m.Dirs {
				if fi, err := os.Stat(filepath.Join(job.Dir, "extracted", filepath.FromSlash(d))); err != nil || !fi.IsDir() {
					t.Fatalf("the extractor made no directory %q (err %v)", d, err)
				}
			}
		})
	}

	if compared == 0 {
		t.Fatal("no eligible fixture was compared")
	}
}
