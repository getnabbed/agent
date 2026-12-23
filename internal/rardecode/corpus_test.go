package rardecode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// corpusResult is what the decoders made of one set of a corpus.
type corpusResult struct {
	Set      string `json:"set"`
	Fast     string `json:"fast"`
	Slow     string `json:"slow"`
	Upstream string `json:"upstream"`
}

// verdict compares a decoder's trace of a set with what the set holds.
// It returns "ok" or what went wrong.
func verdict(got trace, files map[string]string) string {
	seen := map[string]bool{}

	for _, e := range got.Entries {
		if e.Err != "" {
			return fmt.Sprintf("%s: %s after %d bytes", e.Name, e.Err, e.Size)
		}

		if e.Dir {
			continue
		}

		sum, ok := files[e.Name]
		if !ok {
			return e.Name + ": not a file of the set"
		}

		if sum != e.Sum {
			return fmt.Sprintf("%s: wrong bytes (%d of them)", e.Name, e.Size)
		}

		seen[e.Name] = true
	}

	if got.Err != "" {
		return "archive: " + got.Err
	}

	if len(seen) != len(files) {
		return fmt.Sprintf("%d of %d files found", len(seen), len(files))
	}

	return "ok"
}

// TestCorpus decodes a directory of sets made outside the tests, each a
// directory with the volumes and a want.json as under testdata/sets, and
// fails for every set that this package does not decode to the recorded
// checksums with its fast loops on and off. RARDECODE_CORPUS names the
// directory; RARDECODE_CORPUS_OUT, if set, receives one JSON line a set,
// with what upstream made of it as well. The sets are ones unrar tests
// without complaint, so a failure here is a fault of the decoder.
func TestCorpus(t *testing.T) {
	root := os.Getenv("RARDECODE_CORPUS")
	if root == "" {
		t.Skip("RARDECODE_CORPUS is not set")
	}

	dirs, err := filepath.Glob(filepath.Join(root, "*", "want.json"))
	if err != nil {
		t.Fatal(err)
	}

	sort.Strings(dirs)

	var out *json.Encoder

	if name := os.Getenv("RARDECODE_CORPUS_OUT"); name != "" {
		f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = f.Close() }()

		out = json.NewEncoder(f)
	}

	withUpstream := os.Getenv("RARDECODE_CORPUS_UPSTREAM") != ""

	for _, wantFile := range dirs {
		dir := filepath.Dir(wantFile)
		w := readWant(t, dir)
		first := firstVolume(t, dir)
		pass := password(w.Args)
		res := corpusResult{Set: filepath.Base(dir)}

		open := func(im impl) func() (*archive, error) {
			return func() (*archive, error) { return im.open(first, pass) }
		}

		res.Fast = verdict(run(implFast, open(implFast), byWriteTo, 1<<40, nil), w.Files)
		res.Slow = verdict(run(implSlow, open(implSlow), byRead, 1<<40, nil), w.Files)

		if withUpstream {
			res.Upstream = verdict(run(implUpstream, open(implUpstream), byWriteTo, 1<<40, nil), w.Files)
		}

		if out != nil {
			if err := out.Encode(res); err != nil {
				t.Fatal(err)
			}
		}

		if res.Fast != "ok" || res.Slow != "ok" {
			t.Errorf("%s (%s %s): fast: %s; slow: %s", res.Set, w.Program, w.Args, res.Fast, res.Slow)
		}
	}

	t.Logf("%d sets", len(dirs))
}
