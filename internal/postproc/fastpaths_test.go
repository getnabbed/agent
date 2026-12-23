package postproc

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
)

// assembled downloads and assembles the compressed RAR set of earlySet
// with exactly the fast paths in on, and returns the release and what the
// assembly's fast.paths note says was used, "" for no note.
func assembled(t *testing.T, on fast.Set, drop map[string][]int) (r *earlyRelease, used, gaveUp string) {
	t.Helper()

	r = postEarlyWith(t, on, everything, asPosted, drop)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := r.eng.Download(ctx, r.job, func(engine.Progress) {})
	if err != nil {
		t.Fatal(err)
	}

	// The download's own note is not the one looked at here.
	r.job.Notes.Drain()

	out, err := r.asm.Assemble(ctx, r.job, res)
	if err != nil {
		t.Fatal(err)
	}

	r.check(t, out)

	if n := noted(r.job)[engine.CodeFastPaths]; n != nil {
		used, gaveUp = n.GetAttrs()["used"], n.GetAttrs()["gave_up"]
	}

	return r, used, gaveUp
}

// With extraction while downloading off, extraction starts where it
// always did, after verification: nothing follows the download, and
// extracted.early is never made.
func TestEarlyExtractOffExtractsAfterVerification(t *testing.T) {
	for _, on := range []fast.Set{fast.None, fast.All &^ fast.EarlyExtract} {
		r, used, _ := assembled(t, on, nil)

		if r.log.has(msgEarly) || r.log.has(msgNotUsed) || r.log.has(msgGivenUp) {
			t.Fatalf("fast paths %v: the set was extracted while it was downloaded: %q", on, r.log.seen)
		}

		if r.asm.follow.runs != nil {
			t.Fatalf("fast paths %v: an extraction followed the download", on)
		}

		if strings.Contains(used, "early-extract") {
			t.Fatalf("fast paths %v: got paths used %q", on, used)
		}
	}

	r, used, _ := assembled(t, fast.EarlyExtract, nil)
	if !r.log.has(msgEarly) || used != "early-extract" {
		t.Fatalf("with early-extract alone: extracted while downloading %v, paths used %q", r.log.has(msgEarly), used)
	}
}

// An extraction made while downloading that cannot be used is given up
// with its reason on the timeline, and the set is extracted afterwards.
func TestEarlyExtractGivenUpIsNoted(t *testing.T) {
	_, used, gaveUp := assembled(t, fast.EarlyExtract, map[string][]int{"set.part03.rar": {2}})
	if gaveUp != "early-extract" || used != "" {
		t.Fatalf("got paths used %q and given up %q, want early-extract given up", used, gaveUp)
	}
}

// The decoder that reads a RAR archive is the upstream one unless the
// rar-fast fast path is on, and the output is the same either way.
func TestRARFastChoosesTheDecoder(t *testing.T) {
	entries, err := os.ReadDir(earlySet)
	if err != nil {
		t.Fatal(err)
	}

	var files []string

	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".rar") {
			files = append(files, e.Name())
		}
	}

	slices.Sort(files)

	for _, on := range []bool{false, true} {
		x := &extractor{fsys: os.DirFS(earlySet), files: files, fastRAR: on}

		vols, err := newRARVolumes(x.fsys, files, files[0])
		if err != nil {
			t.Fatal(err)
		}

		rc, err := x.openRAR(files[0], vols)
		if err != nil {
			t.Fatal(err)
		}

		_, isFast := rc.(fastRAR)
		_, isPlain := rc.(plainRAR)
		_ = rc.Close()

		if isFast != on || isPlain == on {
			t.Fatalf("rar-fast %v: got the in-tree decoder %v and the upstream one %v", on, isFast, isPlain)
		}
	}

	for _, c := range []struct {
		on   fast.Set
		used string
	}{
		{fast.None, ""},
		{fast.RARFast, "rar-fast"},
		{fast.All &^ (fast.RARFast | fast.PAR2 | fast.HashWhileWriting | fast.WriteOnce), "early-extract"},
		{fast.RARFast | fast.EarlyExtract, "early-extract,rar-fast"},
	} {
		if _, used, _ := assembled(t, c.on, nil); !sameNames(used, c.used) {
			t.Fatalf("fast paths %v: got paths used %q, want %q", c.on, used, c.used)
		}
	}
}

// sameNames reports whether two comma lists hold the same names.
func sameNames(a, b string) bool {
	x, y := strings.Split(a, ","), strings.Split(b, ",")
	slices.Sort(x)
	slices.Sort(y)

	return slices.Equal(x, y)
}

// A RAR set written once that reaches an Assembler with writing once off
// is covered where the fixtures for it are: internal/engine/usenet,
// TestFastPathsOffFinishWhatWriteOnceLeft.
