package usenet

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
	"github.com/getnabbed/agent/internal/testsize"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// pipeEngine returns an engine with the given read timeout (zero keeps the
// default) and providers p0, p1, ... Pipelining is on, whatever the suite
// runs with: it is what these tests are about.
func pipeEngine(t *testing.T, timeout time.Duration, providers ...Provider) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), append(SuiteOptions(), WithFast(fasttest.Set()|fast.Pipelining))...)
	t.Cleanup(func() { _ = e.Close() })

	if timeout > 0 {
		e.timeout = timeout
	}

	for i, p := range providers {
		e.SetProvider(fmt.Sprintf("p%d", i), p)
	}

	return e
}

// piped returns the server's provider with conns connections and depth
// requests in flight on each.
func piped(s *fakeNNTP, conns, depth int) Provider {
	p := s.provider("", "", conns)
	p.Pipeline = depth

	return p
}

// pipeArticle is the size of the articles most of these tests post. What an
// article holds matters to none of them: they are about how many requests
// are in flight, in which order they are answered and what becomes of the
// ones a connection loses. Under the race detector with coverage
// (testsize) the articles are an eighth the size, two lines of yEnc
// instead of sixteen, and there are as many of them: the byte-wise reader
// takes several microseconds a byte there, and every request, reply,
// connection and fault is the same. TestMain sets it: the coverage mode is
// not known before.
var pipeArticle = 2_000

// partID is the message id buildJob gives part n of a.bin, from 1.
func partID(n int) string { return fmt.Sprintf("a.bin-%d@test", n) }

// checkOnce fails unless the download wrote every article exactly once,
// but for the missing ones, which it must have reported: the files match
// their source, and the bytes the run counted are those of the articles
// written, each counted once.
func checkOnce(t *testing.T, job engine.Job, res *engine.Result, files map[string][]byte, missing ...string) {
	t.Helper()

	if res.MissingArticles != len(missing) {
		t.Fatalf("got MissingArticles = %d, want %d", res.MissingArticles, len(missing))
	}

	if len(missing) == 0 {
		checkFiles(t, job, res, files)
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

	var want int64

	for _, file := range nzb.Files {
		for _, seg := range file.Segments {
			if !strings.Contains(" "+strings.Join(missing, " ")+" ", " "+seg.MessageID+" ") {
				want += seg.Bytes
			}
		}
	}

	if res.Stats == nil || res.Stats.RunBytes != want {
		t.Fatalf("got stats %+v, want %d bytes written: an article was lost or written twice", res.Stats, want)
	}
}

// A connection keeps up to its depth of requests in flight, and no more.
func TestPipelineSendsRequestsAhead(t *testing.T) {
	for _, depth := range []int{1, 2, 3, 4, 8, maxPipeline} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			s := newFakeNNTP(t, "", "")
			job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(60 * pipeArticle)}, pipeArticle, nil)

			res, err := pipeEngine(t, 0, piped(s, 1, depth)).Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files)

			for n := 1; n <= 60; n++ {
				if asked, served := s.counts(partID(n)); asked != 1 || served != 1 {
					t.Fatalf("got part %d asked for %d times and served %d times, want once", n, asked, served)
				}
			}

			if _, accepted := s.stats(); accepted != 1 {
				t.Fatalf("got %d connections, want 1", accepted)
			}

			// The server sees at most depth-1 commands behind the one it
			// answers. Over loopback, with 60 articles, it sees at least one
			// whenever the client sends any ahead.
			if ahead := s.maxAhead(); ahead > depth-1 || (depth > 1 && ahead == 0) {
				t.Fatalf("got %d commands waiting behind another at depth %d", ahead, depth)
			}
		})
	}
}

// An article the provider lacks does not disturb the requests around it,
// wherever it is in the pipeline.
func TestPipelineMissingArticleAtEachPosition(t *testing.T) {
	const parts = 9

	for _, depth := range []int{2, 3, 4} {
		for pos := 1; pos <= parts; pos++ {
			t.Run(fmt.Sprintf("depth=%d/part=%d", depth, pos), func(t *testing.T) {
				s := newFakeNNTP(t, "", "")
				job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, map[string]bool{partID(pos): true})

				res, err := pipeEngine(t, 0, piped(s, 1, depth)).Download(context.Background(), job, nil)
				if err != nil {
					t.Fatal(err)
				}

				checkOnce(t, job, res, files, partID(pos))

				for n := 1; n <= parts; n++ {
					if asked, _ := s.counts(partID(n)); asked != 1 {
						t.Fatalf("got part %d asked for %d times, want once", n, asked)
					}
				}

				if _, accepted := s.stats(); accepted != 1 {
					t.Fatalf("got %d connections, want the one to survive a 430", accepted)
				}
			})
		}
	}
}

// Articles the primary lacks go to the backup, and only those.
func TestPipelineFailoverAtEachPosition(t *testing.T) {
	const parts = 8

	for _, lacking := range [][]int{{1}, {2}, {3}, {4}, {parts}, {1, 2}, {2, 3, 4}, {1, 3, 5, 7}, {1, 2, 3, 4, 5, 6, 7, 8}} {
		t.Run(fmt.Sprint(lacking), func(t *testing.T) {
			full := newFakeNNTP(t, "", "")
			job, files := buildJob(t, full, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)

			skip := map[string]bool{}
			for _, n := range lacking {
				skip[partID(n)] = true
			}

			primary := newFakeNNTP(t, "", "")
			copyArticles(primary, full, skip)

			backup := piped(full, 1, 4)
			backup.Backup = true

			res, err := pipeEngine(t, 0, piped(primary, 1, 4), backup).Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files)

			for n := 1; n <= parts; n++ {
				asked, _ := primary.counts(partID(n))
				fromBackup, _ := full.counts(partID(n))

				want := 0
				if skip[partID(n)] {
					want = 1
				}

				if asked != 1 || fromBackup != want {
					t.Fatalf("got part %d asked of the primary %d times and of the backup %d times, want 1 and %d", n, asked, fromBackup, want)
				}
			}
		})
	}
}

// A connection that ends with requests unanswered has exactly those asked
// for again: nothing is lost and nothing is written twice.
func TestPipelineConnectionLostAtEachPosition(t *testing.T) {
	const parts = 9

	for _, f := range []struct {
		name  string
		fault fault
		// clean faults deliver every reply sent before them, so the client
		// must not ask again for anything it was served.
		clean bool
	}{
		{"hang up", faultHangUp, true},
		{"hang up mid-body", faultHangUpMidBody, true},
		{"abort", faultAbort, false},
		{"error reply", faultError, false},
		{"garbage", faultGarbage, false},
	} {
		for _, depth := range []int{1, 2, 3, 4} {
			for pos := 1; pos <= parts; pos++ {
				t.Run(fmt.Sprintf("%s/depth=%d/part=%d", f.name, depth, pos), func(t *testing.T) {
					s := newFakeNNTP(t, "", "")
					job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)
					s.inject(partID(pos), f.fault)

					res, err := pipeEngine(t, 0, piped(s, 1, depth)).Download(context.Background(), job, nil)
					if err != nil {
						t.Fatal(err)
					}

					checkOnce(t, job, res, files)

					for n := 1; n <= parts; n++ {
						asked, served := s.counts(partID(n))

						switch {
						case n == pos && asked != 2:
							t.Fatalf("got part %d, which failed once, asked for %d times, want 2", n, asked)
						case asked < 1 || asked > 2:
							t.Fatalf("got part %d asked for %d times, want 1 or 2", n, asked)
						case f.clean && served != 1:
							t.Fatalf("got part %d served %d times, want once: the client asked again for an article it had", n, served)
						case f.clean && n < pos && asked != 1:
							t.Fatalf("got part %d asked for %d times, want once: it was answered before the connection ended", n, asked)
						}
					}

					if _, accepted := s.stats(); accepted != 2 {
						t.Fatalf("got %d connections, want 2", accepted)
					}
				})
			}
		}
	}
}

// A reply that never comes times out, and the unanswered requests are
// asked again on a new connection.
func TestPipelineStalledReply(t *testing.T) {
	const parts = 6

	for _, depth := range []int{1, 2, 4} {
		for _, pos := range []int{1, 2, 3, parts} {
			t.Run(fmt.Sprintf("depth=%d/part=%d", depth, pos), func(t *testing.T) {
				t.Parallel()

				s := newFakeNNTP(t, "", "")
				job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)
				s.inject(partID(pos), faultStall)

				res, err := pipeEngine(t, 500*time.Millisecond, piped(s, 1, depth)).Download(context.Background(), job, nil)
				if err != nil {
					t.Fatal(err)
				}

				checkOnce(t, job, res, files)

				if asked, _ := s.counts(partID(pos)); asked != 2 {
					t.Fatalf("got the stalled part asked for %d times, want 2", asked)
				}
			})
		}
	}
}

// An article whose request keeps breaking the connection is given up on
// that provider after segmentAttempts, and the others are unharmed.
func TestPipelineArticleThatKeepsFailing(t *testing.T) {
	for _, depth := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			s := newFakeNNTP(t, "", "")
			job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(8 * pipeArticle)}, pipeArticle, nil)
			s.inject(partID(4), faultHangUp, faultHangUp, faultHangUp)

			res, err := pipeEngine(t, 0, piped(s, 1, depth)).Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files, partID(4))

			if asked, _ := s.counts(partID(4)); asked != segmentAttempts {
				t.Fatalf("got the failing part asked for %d times, want %d", asked, segmentAttempts)
			}
		})
	}

	t.Run("backup", func(t *testing.T) {
		s := newFakeNNTP(t, "", "")
		job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(8 * pipeArticle)}, pipeArticle, nil)

		good := newFakeNNTP(t, "", "")
		copyArticles(good, s, nil)
		s.inject(partID(4), faultHangUp, faultHangUp, faultHangUp)

		backup := piped(good, 1, 4)
		backup.Backup = true

		res, err := pipeEngine(t, 0, piped(s, 1, 4), backup).Download(context.Background(), job, nil)
		if err != nil {
			t.Fatal(err)
		}

		checkOnce(t, job, res, files)

		if n := good.bodies.Load(); n != 1 {
			t.Fatalf("got %d articles from the backup, want the 1 the primary kept failing on", n)
		}
	})
}

// A provider that drops or refuses requests sent ahead is found out by one
// connection, and from then on gets one request at a time.
func TestPipelineFallsBackWhenProviderCannotPipeline(t *testing.T) {
	const parts = 30

	for _, mode := range []struct {
		name   string
		noPipe int
	}{
		{"discards", pipeDiscard},
		{"closes", pipeClose},
	} {
		for _, conns := range []int{1, 4} {
			t.Run(fmt.Sprintf("%s/conns=%d", mode.name, conns), func(t *testing.T) {
				s := newFakeNNTP(t, "", "")
				s.noPipe = mode.noPipe

				job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)

				e := pipeEngine(t, 0, piped(s, conns, 8))
				pl := e.pool("p0")
				pl.probeWait = 300 * time.Millisecond

				res, err := e.Download(context.Background(), job, nil)
				if err != nil {
					t.Fatal(err)
				}

				checkOnce(t, job, res, files)

				// The probe's requests that the server dropped or hung up on
				// never reached its handler, so it handled each article once.
				if n := s.bodies.Load(); n != parts {
					t.Fatalf("got %d requests handled, want %d: only the probe may be repeated", n, parts)
				}

				if _, accepted := s.stats(); accepted > conns+1 {
					t.Fatalf("got %d connections, want at most %d: one more for the failed probe", accepted, conns+1)
				}

				if ahead := s.maxAhead(); ahead != 1 {
					t.Fatalf("got %d commands sent ahead at most, want the probe's 1", ahead)
				}

				if depth, _ := pl.pipeDepth(nil); depth != 1 {
					t.Fatalf("got depth %d after the provider failed the probe, want 1", depth)
				}

				// A second download on the same pool does not try again.
				before := s.bodies.Load()
				job2, files2 := buildJob(t, s, map[string][]byte{"b.bin": randBytes(10 * pipeArticle)}, pipeArticle, nil)

				res, err = e.Download(context.Background(), job2, nil)
				if err != nil {
					t.Fatal(err)
				}

				checkOnce(t, job2, res, files2)

				if n := s.bodies.Load() - before; n != 10 {
					t.Fatalf("got %d requests for 10 articles after falling back, want 10", n)
				}
			})
		}
	}
}

// A provider that drops a request sent ahead answers the request behind it
// in its place. The reply names its article, so the client notices, gives
// the connection up and asks again, instead of taking one article for
// another.
func TestPipelineDetectsRepliesOutOfStep(t *testing.T) {
	const parts = 40

	// Far enough apart that no two are in flight together, and none is the
	// last article: each has a request behind it when the provider takes it,
	// whose reply gives the dropped one away. Three failures are also as
	// many as a provider gets before it is sent one request at a time.
	dropped := []int{5, 14, 23}

	for _, depth := range []int{2, 4, 8} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			t.Parallel()

			s := newFakeNNTP(t, "", "")
			job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)

			for _, n := range dropped {
				s.inject(partID(n), faultSkip)
			}

			// The read timeout stays at its default of a minute: nothing here
			// is found out by waiting.
			res, err := pipeEngine(t, 0, piped(s, 1, depth)).Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files)

			for _, n := range dropped {
				if asked, served := s.counts(partID(n)); asked != 2 || served != 1 {
					t.Fatalf("got part %d asked for %d times and served %d times, want it dropped once and then served", n, asked, served)
				}
			}

			if _, accepted := s.stats(); accepted != 1+len(dropped) {
				t.Fatalf("got %d connections, want %d: each one that fell out of step replaced", accepted, 1+len(dropped))
			}
		})
	}
}

// A provider that starts throwing away whatever arrives behind the request
// it is answering, part of the way through a download, loses no article
// and delivers none twice.
//
// How many requests such a provider drops depends on which of them reach
// it before each reply leaves, so the test says nothing of how many
// connections fell out of step: TestPipelineDetectsRepliesOutOfStep drops
// requests it names and counts those.
func TestPipelineProviderStartsDiscardingRequests(t *testing.T) {
	// Most of its seconds are spent waiting for requests to time out:
	// it waits beside the tests of whole releases.
	t.Parallel()

	const parts = 40

	for _, depth := range []int{2, 4, 8} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			t.Parallel()

			s := newFakeNNTP(t, "", "")
			s.noPipe, s.noPipeAfter = pipeDiscard, 10

			job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)

			// The last requests the provider drops have nothing behind them
			// to give it away: those time out.
			res, err := pipeEngine(t, 400*time.Millisecond, piped(s, 1, depth)).Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files)
		})
	}
}

// The probe is a single pair of requests, so a provider that drops the
// second is found out even when its replies do not name their article.
func TestPipelineProbeNeedsNoArticleNames(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	s.noPipe, s.noEcho = pipeDiscard, true

	job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(10 * pipeArticle)}, pipeArticle, nil)

	e := pipeEngine(t, 0, piped(s, 1, 8))
	e.pool("p0").probeWait = 300 * time.Millisecond

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	if n := s.bodies.Load(); n != 10 {
		t.Fatalf("got %d requests handled, want 10", n)
	}
}

// On a link with a long round trip and articles that arrive fast, the pool
// deepens the pipeline by itself, and its connections then keep that many
// requests in flight.
func TestPipelineDeepensOnALongRoundTrip(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	s.rtt = 30 * time.Millisecond

	job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(200 * pipeArticle)}, pipeArticle, nil)

	e := pipeEngine(t, 0, s.provider("", "", 2))

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	depth, _ := e.pool("p0").pipeDepth(nil)
	if depth <= defaultPipeline || depth > maxAutoPipeline {
		t.Fatalf("got depth %d after 200 articles at a 30 ms round trip, want it raised, to at most %d", depth, maxAutoPipeline)
	}

	// What the server finds buffered behind a command during that download
	// depends on when it reads. A second download shows the depth in use
	// whenever it reads: the server keeps back the reply to an article in
	// the middle of the file until the rest of a full pipeline is waiting
	// behind the request, and nothing but having been sent ahead brings
	// those requests there.
	const parts = 8 * maxAutoPipeline

	job, files = buildJob(t, s, map[string][]byte{"b.bin": randBytes(parts * pipeArticle)}, pipeArticle, nil)
	s.hold(fmt.Sprintf("b.bin-%d@test", parts/2), depth-1)

	res, err = e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	if ahead := s.maxAhead(); ahead < depth-1 {
		t.Fatalf("got %d commands waiting behind another at most, want %d at a depth of %d", ahead, depth-1, depth)
	}
}

// The pool's view of the provider: one connection probes, a proven
// provider gets the full depth, and repeated failures turn it off for a
// while.
func TestPipeStateMachine(t *testing.T) {
	p := Provider{Host: "h", Connections: 4, Pipeline: 6}
	pl := newPool(p, time.Minute, slog.New(slog.DiscardHandler))
	a, b := &conn{}, &conn{}

	if d, wait := pl.pipeDepth(a); d != 2 || wait != probeTimeout {
		t.Fatalf("got depth %d and wait %v for the first connection, want the probe: 2 and %v", d, wait, probeTimeout)
	}

	if d, _ := pl.pipeDepth(b); d != 1 {
		t.Fatalf("got depth %d for a second connection during the probe, want 1", d)
	}

	// The prober goes back to the pool: another connection takes over.
	pl.open = 1
	pl.put(a, true)

	if d, _ := pl.pipeDepth(b); d != 2 {
		t.Fatalf("got depth %d after the prober left, want 2", d)
	}

	pl.pipeOK(0, 0)

	for _, c := range []*conn{a, b} {
		if d, wait := pl.pipeDepth(c); d != 6 || wait != 0 {
			t.Fatalf("got depth %d and wait %v once proven, want 6 and 0", d, wait)
		}
	}

	// Failures at the same moment count once; three apart turn it off.
	failure := errors.New("connection reset")

	pl.pipeFailed(a, failure)
	pl.pipeFailed(b, failure)

	if pl.pipe.strikes != 1 {
		t.Fatalf("got %d strikes for two failures together, want 1", pl.pipe.strikes)
	}

	for range 2 {
		pl.pipe.lastStrike = time.Now().Add(-time.Minute)
		pl.pipeFailed(a, failure)
	}

	if d, _ := pl.pipeDepth(a); d != 1 || pl.pipe.offFor != pipeOffMin {
		t.Fatalf("got depth %d, off for %v after three failures, want 1 and %v", d, pl.pipe.offFor, pipeOffMin)
	}

	// When the time is up one connection probes again; failing again
	// doubles the time.
	pl.pipe.offUntil = time.Now().Add(-time.Second)

	if d, _ := pl.pipeDepth(a); d != 2 {
		t.Fatalf("got depth %d after the off time, want a probe of 2", d)
	}

	pl.pipeFailed(a, failure)

	if d, _ := pl.pipeDepth(a); d != 1 || pl.pipe.offFor != 2*pipeOffMin {
		t.Fatalf("got depth %d, off for %v after a failed second probe, want 1 and %v", d, pl.pipe.offFor, 2*pipeOffMin)
	}

	// A long run of good replies forgives earlier strikes.
	pl.pipe = pipeState{depth: 6, proven: true, strikes: 2, offFor: pipeOffMin}
	for range pipeCleanRun {
		pl.pipeOK(0, 0)
	}

	if pl.pipe.strikes != 0 || pl.pipe.offFor != 0 {
		t.Fatalf("got %d strikes, off for %v after %d good replies, want both cleared", pl.pipe.strikes, pl.pipe.offFor, pipeCleanRun)
	}

	// Left to choose, the pool deepens the pipeline while replies keep the
	// connections waiting, and no further than maxAutoPipeline.
	p.Pipeline = 0
	pl = newPool(p, time.Minute, slog.New(slog.DiscardHandler))

	for range pipeSample {
		pl.pipeOK(time.Millisecond, 10*time.Millisecond)
	}

	if pl.pipe.depth != defaultPipeline {
		t.Fatalf("got depth %d after replies that came at once, want %d", pl.pipe.depth, defaultPipeline)
	}

	// A wait that is short against the time the article takes is no reason
	// either: on a slow link the round trip hardly matters.
	for range pipeSample {
		pl.pipeOK(40*time.Millisecond, time.Second)
	}

	if pl.pipe.depth != defaultPipeline {
		t.Fatalf("got depth %d on a slow link, want %d", pl.pipe.depth, defaultPipeline)
	}

	for i := range 20 * pipeSample {
		wait := time.Millisecond
		if i%3 == 0 {
			wait = 40 * time.Millisecond
		}

		pl.pipeOK(wait, 10*time.Millisecond)
	}

	if d, _ := pl.pipeDepth(a); d != maxAutoPipeline {
		t.Fatalf("got depth %d after many replies that kept connections waiting, want %d", d, maxAutoPipeline)
	}

	// A depth the user set stays.
	p.Pipeline = 3
	pl = newPool(p, time.Minute, slog.New(slog.DiscardHandler))

	for range 4 * pipeSample {
		pl.pipeOK(40*time.Millisecond, 10*time.Millisecond)
	}

	if pl.pipe.depth != 3 {
		t.Fatalf("got depth %d with pipeline=3, want it kept", pl.pipe.depth)
	}

	// Depth 1 never pipelines.
	p.Pipeline = 1
	if d, _ := newPool(p, time.Minute, slog.New(slog.DiscardHandler)).pipeDepth(a); d != 1 {
		t.Fatalf("got depth %d with pipeline=1, want 1", d)
	}
}

// A provider that answers only so many commands per connection costs
// reconnects, never articles.
func TestPipelineProviderErrorsAfterSeveralCommands(t *testing.T) {
	for _, depth := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			s := newFakeNNTP(t, "", "")
			s.errAfter = 5

			job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(200 * pipeArticle)}, pipeArticle, nil)

			res, err := pipeEngine(t, 0, piped(s, 2, depth)).Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files)
		})
	}
}

// The article whose reply was due when a connection failed stays with the
// driver, to be asked for first on its next connection, and only it is
// charged. The others go back on the queue in their order.
func TestBrokenConnectionKeepsTheArticleThatWasDue(t *testing.T) {
	srv := newFakeNNTP(t, "", "")
	e := pipeEngine(t, 0, piped(srv, 1, 4), piped(srv, 1, 4))
	route := e.route("")

	// closed keeps the scheduler from starting drivers for what is queued.
	s := &sched{d: &download{e: e, route: route}, queue: make([][]*task, len(route)), drivers: make([]int, len(route)), closed: true}

	flight := []*task{
		{it: workItem{segment: Segment{MessageID: partID(1)}}},
		{it: workItem{segment: Segment{MessageID: partID(2)}}, ahead: true},
		{it: workItem{segment: Segment{MessageID: partID(3)}}, ahead: true},
	}
	lost := errors.New("connection lost")

	again := s.broken(route[0], 0, &conn{}, flight, 0, lost)
	if again != flight[0] || again.attempts != 1 {
		t.Fatalf("got %+v kept, want the oldest article with one attempt used", again)
	}

	if q := s.queue[0]; len(q) != 2 || q[0] != flight[1] || q[1] != flight[2] || q[0].attempts+q[1].attempts != 0 || q[0].ahead || q[1].ahead {
		t.Fatalf("got queue %+v, want the two articles behind it, in order and with no attempt used", q)
	}

	// An idle connection that fails on its first use is held against
	// nothing.
	if again = s.broken(route[0], 0, &conn{reused: true}, []*task{again}, 0, lost); again != flight[0] || again.attempts != 1 {
		t.Fatalf("got %+v kept after a stale connection, want the article with still one attempt used", again)
	}

	for n := 2; n < segmentAttempts; n++ {
		if again = s.broken(route[0], 0, &conn{}, []*task{again}, 0, lost); again != flight[0] || again.attempts != n {
			t.Fatalf("got %+v kept, want the article with %d attempts used", again, n)
		}
	}

	// The last attempt moves it to the next provider.
	if again = s.broken(route[0], 0, &conn{}, []*task{again}, 0, lost); again != nil {
		t.Fatalf("got %+v kept after %d attempts, want none", again, segmentAttempts)
	}

	if q := s.queue[1]; len(q) != 1 || q[0] != flight[0] || q[0].at != 1 || q[0].attempts != 0 {
		t.Fatalf("got next provider's queue %+v, want the article that used up its attempts", q)
	}

	if len(s.queue[0]) != 2 {
		t.Fatalf("got %d articles queued for the first provider, want the same 2", len(s.queue[0]))
	}
}

// Many connections, deep pipelines and faults all over: every article is
// still written exactly once.
func TestPipelineRandomFaults(t *testing.T) {
	faults := []fault{faultHangUp, faultHangUpMidBody, faultAbort, faultError, faultGarbage, faultNotFound}

	// Four seeds under the race detector with coverage (testsize), one
	// for each processor a hosted runner has: there the downloads wait on
	// each other's coverage counters, and two more seeds take as long
	// again.
	for seed := range uint64(testsize.Pick(6, 4)) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()

			rnd := rand.New(rand.NewPCG(seed, 11))

			const parts = 400

			primary := newFakeNNTP(t, "", "")
			job, files := buildJob(t, primary, map[string][]byte{"a.bin": randBytes(parts * 3 * pipeArticle / 2)}, 3*pipeArticle/2, nil)

			good := newFakeNNTP(t, "", "")
			copyArticles(good, primary, nil)

			// Each fault hits at most twice, so no article runs out of
			// attempts on the primary; 430s go to the backup.
			for range 80 {
				n := 1 + rnd.IntN(parts)
				if asked, _ := primary.counts(partID(n)); asked == 0 && len(primary.faults[partID(n)]) < 2 {
					primary.inject(partID(n), faults[rnd.IntN(len(faults))])
				}
			}

			backup := piped(good, 2, 1+rnd.IntN(4))
			backup.Backup = true

			e := pipeEngine(t, 0, piped(primary, 1+rnd.IntN(8), 1+rnd.IntN(8)), backup)

			res, err := e.Download(context.Background(), job, nil)
			if err != nil {
				t.Fatal(err)
			}

			checkOnce(t, job, res, files)
		})
	}
}

// Cancelling with requests in flight returns at once and closes the
// connections; a later run fetches what is left.
func TestPipelineCancelWithRequestsInFlight(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	s.rtt = 10 * time.Millisecond

	job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(300 * pipeArticle)}, pipeArticle, nil)
	e := pipeEngine(t, 0, piped(s, 2, 4))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := e.Download(ctx, job, nil)
		done <- err
	}()

	waitUntil(t, "the download to be under way", func() bool { return s.bodies.Load() >= 20 })
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the download did not stop when cancelled")
	}

	// Connections with replies still due cannot be reused: they are closed.
	waitUntil(t, "the connections to close", func() bool { return s.activeConns() == 0 })

	first := s.bodies.Load()

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	if res.MissingArticles != 0 {
		t.Fatalf("got MissingArticles = %d, want 0", res.MissingArticles)
	}

	checkFiles(t, job, res, files)

	if again := s.bodies.Load() - first; again >= 300 {
		t.Fatalf("got %d articles fetched after the cancel, want fewer than all 300: the first run's are kept", again)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()

	for deadline := time.Now().Add(10 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(time.Millisecond)
	}
}

// The stop-early rule holds with requests sent ahead: the run ends at the
// loss that puts the release beyond repair, having asked for no more than
// was in flight by then.
func TestPipelineStopsEarlyBeyondRepair(t *testing.T) {
	for _, depth := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			s := newFakeNNTP(t, "", "")
			job, _ := buildJob(t, s, map[string][]byte{
				"movie.mkv":           randBytes(400_000),
				"movie.par2":          randBytes(1_000),
				"movie.vol00+01.par2": randBytes(3_000),
			}, 8_000, dropAll("movie.mkv", 400_000, 8_000))

			_, err := pipeEngine(t, 0, piped(s, 1, depth)).Download(context.Background(), job, nil)

			var f *engine.Failure
			if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_INCOMPLETE || f.Retryable {
				t.Fatalf("got %v, want a permanent INCOMPLETE failure", err)
			}

			// The index, the first missing article, and what was sent ahead
			// of its reply.
			if n := s.bodies.Load(); n > int64(1+depth) {
				t.Fatalf("got %d articles requested at depth %d, want at most %d", n, depth, 1+depth)
			}
		})
	}
}

// An idle connection the provider has closed fails on first use. That is
// not held against the article or against pipelining.
func TestStaleIdleConnectionIsNotHeldAgainstAnything(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	e := pipeEngine(t, 0, piped(s, 1, 4))

	// One article: nothing is sent ahead, so pipelining stays unproven.
	job, files := buildJob(t, s, map[string][]byte{"first.bin": randBytes(pipeArticle / 2)}, pipeArticle, nil)

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	s.dropConns()
	waitUntil(t, "the server to drop the idle connection", func() bool { return s.activeConns() == 0 })

	job, files = buildJob(t, s, map[string][]byte{"a.bin": randBytes(20 * pipeArticle)}, pipeArticle, nil)

	res, err = e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	pl := e.pool("p0")
	if d, _ := pl.pipeDepth(nil); d != 4 || !pl.pipe.proven || pl.pipe.strikes != 0 {
		t.Fatalf("got depth %d, state %+v after a stale connection, want pipelining proven with no strike", d, pl.pipe)
	}

	if _, accepted := s.stats(); accepted != 2 {
		t.Fatalf("got %d connections, want 2", accepted)
	}
}

// A connection that sat idle does not try requests sent ahead on its first
// request. If the provider then hung up, that would be put down to the
// idle time, the provider would not be found out, and the next connection
// would try again and lose its connection too.
func TestIdleConnectionAnswersARequestBeforeItProbes(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	s.noPipe = pipeClose

	e := pipeEngine(t, 0, piped(s, 1, 8))

	// One article: nothing is sent ahead, pipelining stays untried, and the
	// connection goes back to the pool.
	job, files := buildJob(t, s, map[string][]byte{"first.bin": randBytes(pipeArticle / 2)}, pipeArticle, nil)

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	job, files = buildJob(t, s, map[string][]byte{"a.bin": randBytes(20 * pipeArticle)}, pipeArticle, nil)

	res, err = e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	if depth, _ := e.pool("p0").pipeDepth(nil); depth != 1 {
		t.Fatalf("got depth %d after the provider hung up on the pair, want 1", depth)
	}

	if _, accepted := s.stats(); accepted != 2 {
		t.Fatalf("got %d connections, want 2: the first and the one that replaced it after the pair", accepted)
	}
}

// A download that holds every connection gives them up in turn when
// another download waits, so both make progress.
func TestPipelineYieldsConnectionToAnotherDownload(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	s.rtt = 2 * time.Millisecond

	e := pipeEngine(t, 0, piped(s, 1, 4))

	jobA, filesA := buildJob(t, s, map[string][]byte{"a.bin": randBytes(300 * pipeArticle)}, pipeArticle, nil)
	jobB, filesB := buildJob(t, s, map[string][]byte{"b.bin": randBytes(50 * pipeArticle)}, pipeArticle, nil)

	var (
		wg         sync.WaitGroup
		resA, resB *engine.Result
		errA, errB error
	)

	wg.Add(2)

	go func() {
		defer wg.Done()
		resA, errA = e.Download(context.Background(), jobA, nil)
	}()

	waitUntil(t, "the first download to be under way", func() bool { return s.bodies.Load() >= 10 })

	go func() {
		defer wg.Done()
		resB, errB = e.Download(context.Background(), jobB, nil)
	}()

	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("got errors %v and %v", errA, errB)
	}

	checkOnce(t, jobA, resA, filesA)
	checkOnce(t, jobB, resB, filesB)

	if peak, _ := s.stats(); peak != 1 {
		t.Fatalf("got %d connections at once, want the 1 configured", peak)
	}

	order := s.asked()
	firstB, lastA := -1, -1

	for i, id := range order {
		if strings.HasPrefix(id, "b.bin") && firstB < 0 {
			firstB = i
		}

		if strings.HasPrefix(id, "a.bin") {
			lastA = i
		}
	}

	if firstB < 0 || firstB > lastA-yieldAfter {
		t.Fatalf("got the second download's first article at request %d of %d, the first download's last at %d: the first download did not yield", firstB, len(order), lastA)
	}
}

// Commands sent ahead are answered in order, and no other command may be
// issued while replies are due.
func TestConnRepliesMatchRequestsInOrder(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()

	c := newConn(client, 5*time.Second)

	lines := make(chan string, 4)
	go func() {
		r := bufio.NewReader(server)

		for range 2 {
			line, _ := r.ReadString('\n')
			lines <- line
		}

		_, _ = server.Write(append(append([]byte("222 0 <a@x>\r\n"), dotStuff(EncodeYEnc("a.bin", 9, 1, []byte("body of a"), 1, 1))...), "430 no such article\r\n"...))
	}()

	c.sendBody("a@x")
	c.sendBody("b@x")

	if err := c.flush(); err != nil {
		t.Fatal(err)
	}

	if a, b := <-lines, <-lines; a != "BODY <a@x>\r\n" || b != "BODY <b@x>\r\n" {
		t.Fatalf("got %q and %q on the wire", a, b)
	}

	// Asking for b first would read a's reply as b's.
	if _, err := c.body("b@x"); !errors.Is(err, errOutOfOrder) {
		t.Fatalf("got %v for a reply read out of order, want errOutOfOrder", err)
	}

	if _, _, err := c.cmd("AUTHINFO PASS %s", "secret"); !errors.Is(err, errOutOfOrder) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v for a command while replies are due, want errOutOfOrder without the command", err)
	}

	if part, err := c.body("a@x"); err != nil || string(part.Data) != "body of a" {
		t.Fatalf("got %+v, %v for the first reply", part, err)
	}

	if _, err := c.body("b@x"); !errors.Is(err, ErrArticleNotFound) {
		t.Fatalf("got %v for the second reply, want ErrArticleNotFound", err)
	}

	if len(c.ahead) != 0 {
		t.Fatalf("got %d replies still due, want 0", len(c.ahead))
	}
}

// A reply that names another article than the one asked for, with more
// requests behind it, means the provider dropped a request.
func TestConnRejectsReplyForAnotherArticle(t *testing.T) {
	for _, tc := range []struct {
		reply string
		want  error
	}{
		{"222 0 <b@x>", errOutOfStep},
		{"222 0 <A@X>", nil},
		{"222 body follows", nil},
	} {
		client, server := net.Pipe()

		c := newConn(client, 5*time.Second)

		go func() {
			_, _ = bufio.NewReader(server).ReadString('\n')
			_, _ = server.Write(append([]byte(tc.reply+"\r\n"), dotStuff(EncodeYEnc("a.bin", 4, 1, []byte("body"), 1, 1))...))
		}()

		c.sendBody("a@x")
		c.sendBody("b@x")

		if err := c.flush(); err != nil {
			t.Fatal(err)
		}

		if _, err := c.body("a@x"); !errors.Is(err, tc.want) {
			t.Fatalf("got %v for reply %q, want %v", err, tc.reply, tc.want)
		}

		_ = client.Close()
		_ = server.Close()
	}
}

func TestParseProviderURLPipeline(t *testing.T) {
	p, err := ParseProviderURL("nntps://u:p@news.example.com?pipeline=4")
	if err != nil || p.Pipeline != 4 {
		t.Fatalf("got %+v, %v, want pipeline 4", p, err)
	}

	if p, err := ParseProviderURL("nntps://u:p@news.example.com"); err != nil || p.Pipeline != 0 {
		t.Fatalf("got %+v, %v, want the default", p, err)
	}

	for _, bad := range []string{"0", "-1", "17", "x"} {
		if _, err := ParseProviderURL("nntps://u:p@news.example.com?pipeline=" + bad); err == nil {
			t.Fatalf("got no error for pipeline=%s", bad)
		}
	}
}
