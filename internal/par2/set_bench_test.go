package par2

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBenchSet times this package on a recovery set on disk, for comparison
// with par2cmdline on the same files. It runs only when PAR2_BENCH_DIR names
// a directory holding one set's .par2 files and data; PAR2_BENCH_OP is
// "verify" (the default) or "repair", which verifies and then repairs in
// place as `par2 repair` does. PAR2_BENCH_KERNEL picks a kernel by name and
// PAR2_BENCH_WORKERS the number of goroutines.
func TestBenchSet(t *testing.T) {
	dir := os.Getenv("PAR2_BENCH_DIR")
	if dir == "" {
		t.Skip("PAR2_BENCH_DIR is not set")
	}

	if name := os.Getenv("PAR2_BENCH_KERNEL"); name != "" {
		for _, k := range kernels {
			if k.name == name {
				useKernel(t, k)
			}
		}

		if active.name != name {
			t.Fatalf("got no kernel called %q on this CPU", name)
		}
	}

	workers := 0
	if w := os.Getenv("PAR2_BENCH_WORKERS"); w != "" {
		for _, c := range w {
			workers = workers*10 + int(c-'0')
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	p := NewParser()

	var names []string

	for _, e := range entries {
		if !strings.HasSuffix(strings.ToLower(e.Name()), ".par2") {
			names = append(names, e.Name())
			continue
		}

		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		err = p.ReadFile(e.Name(), f)
		_ = f.Close()

		if err != nil {
			t.Fatal(err)
		}
	}

	set, err := p.Set()
	if err != nil {
		t.Fatal(err)
	}

	parsed := time.Now()

	rep, err := Verify(context.Background(), os.DirFS(dir), set, names, VerifyOptions{Target: byName, Workers: workers})
	if err != nil {
		t.Fatal(err)
	}

	verified := time.Now()

	t.Logf("kernel %s: %d files, %d-byte slices, %d recovery slices; parse %.3fs, verify %.3fs, %d slices to rebuild",
		active.name, len(set.Files), set.SliceSize, len(set.Recovery),
		parsed.Sub(start).Seconds(), verified.Sub(parsed).Seconds(), rep.Needed)

	if os.Getenv("PAR2_BENCH_OP") != "repair" {
		if !rep.Complete() {
			t.Fatalf("got %d slices to rebuild, want a complete set", rep.Needed)
		}

		return
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	if err := Repair(context.Background(), root, set, rep, RepairOptions{Target: byName, Workers: workers}); err != nil {
		t.Fatal(err)
	}

	t.Logf("repair %.3fs, total %.3fs", time.Since(verified).Seconds(), time.Since(start).Seconds())
}
