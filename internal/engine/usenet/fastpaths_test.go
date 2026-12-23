package usenet

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2/par2test"
)

// pathsRun is what one download with a given set of fast paths did, as
// the fake server and the work directory saw it.
type pathsRun struct {
	// order lists the articles in the order they were asked for, and
	// nzbOrder in the order of the NZB, without the recovery volume.
	order, nzbOrder []string
	// ahead is the most requests the server saw waiting behind another.
	ahead    int
	deferred []string
	hashed   bool
	direct   bool
	used     string
	kernel   string
}

// downloadWith downloads a small release over one connection with the
// fast paths in on, and nothing else: not what the suite runs with.
func downloadWith(t *testing.T, on fast.Set) pathsRun {
	t.Helper()

	movie := make([]byte, 150_000)
	for i := range movie {
		movie[i] = byte(i * 7)
	}

	set := par2test.New(4096, []par2test.File{{Name: "movie.mkv", Data: movie}})
	volume := par2test.VolumeName("movie", 0, 3)

	s := newFakeNNTP(t, "", "")
	// A round trip long enough that a second request, if one is sent
	// ahead, is waiting when the first is answered.
	s.rtt = 4 * time.Millisecond

	job, _ := buildJob(t, s, map[string][]byte{
		"movie.mkv": movie, "movie.nfo": []byte("about the movie"), "movie.par2": set.Index(), volume: set.Volume(0, 3),
	}, 10_000, nil)
	job.Notes = &engine.Notes{}

	e := New(slog.New(slog.DiscardHandler), WithFast(on))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", s.provider("", "", 1))

	res, err := e.Download(context.Background(), job, func(engine.Progress) {})
	if err != nil {
		t.Fatalf("fast paths %v: %v", on, err)
	}

	got, err := os.ReadFile(filepath.Join(job.Dir, "data", "movie.mkv"))
	if err != nil || string(got) != string(movie) {
		t.Fatalf("fast paths %v: the downloaded file differs (%v)", on, err)
	}

	f, err := os.Open(job.PayloadPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	nzb, err := ParseNZB(f)
	if err != nil {
		t.Fatal(err)
	}

	out := pathsRun{ahead: s.maxAhead(), deferred: res.Deferred}

	for _, nf := range nzb.Files {
		if nf.Name == volume {
			continue
		}

		for _, seg := range nf.Segments {
			out.nzbOrder = append(out.nzbOrder, seg.MessageID)
		}
	}

	s.mu.Lock()
	out.order = slices.Clone(s.order)
	s.mu.Unlock()

	proof := e.TakeProof(job.Dir)
	out.hashed = proof != nil && proof.Hasher != nil

	if _, err := os.Lstat(filepath.Join(job.Dir, directDir)); err == nil {
		out.direct = true
	}

	if n := pathsNote(t, job.Notes.Drain()); n != nil {
		out.used = n.GetAttrs()["used"]
	}

	out.kernel, _ = e.YEncKernel()

	return out
}

// With no fast path on, a download is what it was in v0.2.2: the articles
// are asked for in the NZB's order, one request at a time, the recovery
// volume is told by its name and left for repair, nothing is hashed while
// it is written, no set is laid out, articles are decoded by the portable
// kernel, and the timeline says nothing of fast paths.
func TestNoFastPathIsTheOldPath(t *testing.T) {
	for _, on := range []fast.Set{fast.None, fast.PAR2 | fast.EarlyExtract | fast.RARFast | fast.Import} {
		r := downloadWith(t, on)

		if !slices.Equal(r.order, r.nzbOrder) {
			t.Fatalf("fast paths %v: got the articles asked for in the order\n%v\nwant the order of the NZB\n%v", on, r.order, r.nzbOrder)
		}

		if r.ahead != 0 {
			t.Fatalf("fast paths %v: got %d requests sent ahead of a reply, want one request at a time", on, r.ahead)
		}

		if len(r.deferred) != 1 || !strings.Contains(r.deferred[0], ".vol") {
			t.Fatalf("fast paths %v: got deferred %v, want the recovery volume, by its name", on, r.deferred)
		}

		if r.hashed || r.direct || r.used != "" || r.kernel != "scalar" {
			t.Fatalf("fast paths %v: got hashing %v, a direct layout %v, paths noted %q and kernel %s; want none of them and the byte-wise reader", on, r.hashed, r.direct, r.used, r.kernel)
		}
	}
}

// Each of the engine's fast paths changes what it is said to change and
// nothing else.
func TestEachFastPathAlone(t *testing.T) {
	probed := func(r pathsRun) bool {
		// The probe asks for the first and the last article of every
		// file before anything else.
		return !slices.Equal(r.order, r.nzbOrder) && len(r.order) == len(r.nzbOrder)
	}

	for _, c := range []struct {
		on                    fast.Set
		ahead, probe, hashing bool
		kernel, used          string
	}{
		{on: fast.YEnc, kernel: kernels[0].name, used: "yenc"},
		{on: fast.Pipelining, ahead: true, kernel: "scalar", used: "pipelining"},
		{on: fast.HashWhileWriting, probe: true, hashing: true, kernel: "scalar", used: "hash-while-writing"},
		{on: fast.StopEarly, probe: true, kernel: "scalar", used: "stop-early"},
		// No RAR set in the release: writing once has nothing to do, and
		// brings the hashing it needs.
		{on: fast.WriteOnce, probe: true, hashing: true, kernel: "scalar", used: "hash-while-writing"},
		{on: fast.All, ahead: true, probe: true, hashing: true, kernel: kernels[0].name, used: "yenc,pipelining,hash-while-writing,stop-early"},
	} {
		r := downloadWith(t, c.on)

		if got := r.ahead > 0; got != c.ahead {
			t.Fatalf("%v: got %d requests sent ahead, want some: %v", c.on, r.ahead, c.ahead)
		}

		if got := probed(r); got != c.probe {
			t.Fatalf("%v: got the probe run %v, want %v; order %v", c.on, got, c.probe, r.order)
		}

		if r.hashed != c.hashing || r.direct {
			t.Fatalf("%v: got hashing %v and a direct layout %v, want %v and none", c.on, r.hashed, r.direct, c.hashing)
		}

		if r.kernel != c.kernel || r.used != c.used {
			t.Fatalf("%v: got kernel %s and paths noted %q, want %s and %q", c.on, r.kernel, r.used, c.kernel, c.used)
		}

		if len(r.deferred) != 1 {
			t.Fatalf("%v: got deferred %v, want the recovery volume", c.on, r.deferred)
		}
	}
}

// A depth the provider's own settings name stands whether pipelining is
// on or off, and pipeline=1 turns it off for that provider.
func TestProviderPipelineSettingWins(t *testing.T) {
	for _, c := range []struct {
		on    fast.Set
		named int
		want  int
		auto  bool
	}{
		{fast.None, 0, 1, false},
		{fast.Pipelining, 0, defaultPipeline, true},
		{fast.None, 6, 6, false},
		{fast.Pipelining, 6, 6, false},
		{fast.Pipelining, 1, 1, false},
		{fast.All &^ fast.Pipelining, 0, 1, false},
	} {
		e := New(slog.New(slog.DiscardHandler), WithFast(c.on))
		e.SetProvider("p", Provider{Host: "news.invalid", Port: 563, Connections: 2, Pipeline: c.named})

		if ps := e.pool("p").pipe; ps.depth != c.want || ps.auto != c.auto {
			t.Fatalf("fast paths %v, pipeline=%d: got depth %d (auto %v), want %d (auto %v)", c.on, c.named, ps.depth, ps.auto, c.want, c.auto)
		}

		_ = e.Close()
	}
}

// Without the MD5 routine that hashing while writing runs on, neither it
// nor writing once is taken, and the timeline says why.
func TestWithoutHashingGivesUpWhatNeedsIt(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	job, _ := buildJob(t, s, map[string][]byte{"a.bin": randBytes(30_000)}, 10_000, nil)
	job.Notes = &engine.Notes{}

	e := New(slog.New(slog.DiscardHandler), WithFast(fast.WriteOnce), WithoutHashing())
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", s.provider("", "", 2))

	if e.probes() || e.on(fast.WriteOnce) || e.on(fast.HashWhileWriting) {
		t.Fatal("got the single pass on without the hashing it needs")
	}

	if _, err := e.Download(context.Background(), job, nil); err != nil {
		t.Fatal(err)
	}

	n := pathsNote(t, job.Notes.Drain())
	if n == nil || n.GetAttrs()["gave_up"] != "hash-while-writing,write-once" || !strings.Contains(n.GetAttrs()["reasons"], "md5 kernel failed its self-test") {
		t.Fatalf("got note %v, want both paths given up for the failed md5 kernel", n)
	}
}
