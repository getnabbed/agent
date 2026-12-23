package usenet

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
	"github.com/getnabbed/agent/internal/testsize"
)

// TestServer exposes the fake NNTP server to the external tests in this
// directory, which use the engine together with other packages.
type TestServer struct{ s *fakeNNTP }

// NewTestServer starts a fake NNTP server without authentication.
func NewTestServer(t *testing.T) *TestServer { return &TestServer{s: newFakeNNTP(t, "", "")} }

// Engine returns an engine whose only provider is the server, made with
// the suite's options.
func (ts *TestServer) Engine(t *testing.T, conns int) *Engine {
	t.Helper()

	return ts.EngineWith(t, conns, fast.None)
}

// EngineWith is Engine with the fast paths in on turned on as well as the
// ones the suite runs with: for a test that is about those paths.
func (ts *TestServer) EngineWith(t *testing.T, conns int, on fast.Set) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), WithFast(fasttest.Set()|on), WithYEncKernel(suiteKernel()))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// EngineOnly is Engine with exactly the fast paths in on, whatever the
// suite runs with: for a test of what a path does when it is off. Its
// kernel is the engine's own choice for those paths, in every kind of run.
func (ts *TestServer) EngineOnly(t *testing.T, conns int, on fast.Set) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), WithFast(on), WithYEncKernel(os.Getenv(yencEnv)))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// suiteKernel names the yEnc kernel of the suite's engines: the one
// NABBED_YENC names, and with none named the engine's own choice, unless
// the race detector and coverage are both on (testsize.Reduced).
//
// With no fast path on, the byte-wise reader decodes every byte of every
// article. Under the race detector with coverage that takes three
// microseconds a byte, and up to twenty on several connections at once,
// which wait on each other's coverage counters: ten seconds for a release
// of two megabytes, and most of the suite's time. So there, and only
// there, a suite that runs without the yenc fast path has its engines
// decode the plain runs of data lines with the portable kernel, as that
// fast path does on a processor with no vector kernel. It is Go: the race detector still sees every byte
// written, which it would not of a kernel in assembly. The fast paths the
// engine reports are unchanged; control lines, line starts and everything
// unusual still go through the byte-wise reader; and what the engine does
// with an article is the same.
//
// What still runs the byte-wise reader on whole articles there, on one
// connection and on several: the engines made with exactly the fast paths
// a test names (EngineOnly, and the tests of the fast paths themselves),
// and the reader's own tests, which compare it with every kernel. In a
// plain run, and under the race detector alone, every engine decodes as
// the suite says.
func suiteKernel() string {
	if name := os.Getenv(yencEnv); name != "" || !testsize.Reduced() || fasttest.Set()&fast.YEnc != 0 {
		return name
	}

	return portableKernel.name
}

// bulkKernel names the yEnc kernel of an engine made for a test that
// cannot do with less than megabytes: suiteKernel's, but under the race
// detector with coverage (testsize.Reduced) the fastest kernel the
// processor has.
//
// A test whose articles and slices must be the size they are, for its PAR2
// arithmetic to come out, downloads megabytes on several connections,
// which there wait on each other's coverage counters even in the portable
// kernel. Its engines, of BulkEngineWith and BulkEngineOnly, decode with
// a vector kernel there, as with the yenc fast path on. That kernel is
// assembly, which the race detector does not follow: the paths these
// tests are about are also run, on less data, by tests whose engines
// decode in Go (TestSinglePassHashesWhileWriting, TestRepairableLossKeepsGoing
// and the other tests of the stop rules in the package itself).
func bulkKernel() string {
	if name := os.Getenv(yencEnv); name != "" || !testsize.Reduced() {
		return name
	}

	return kernels[0].name
}

// BulkEngineWith is EngineWith for a test that needs megabytes: see
// bulkKernel.
func (ts *TestServer) BulkEngineWith(t *testing.T, conns int, on fast.Set) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), WithFast(fasttest.Set()|on), WithYEncKernel(bulkKernel()))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// BulkEngineOnly is EngineOnly for a test that needs megabytes: see
// bulkKernel.
func (ts *TestServer) BulkEngineOnly(t *testing.T, conns int, on fast.Set) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), WithFast(on), WithYEncKernel(bulkKernel()))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// Post posts files in articles of partSize bytes, leaving out the message
// ids in drop, and returns a job for their NZB. Message ids are
// "<name>-<part>@test", counting parts from 1.
func (ts *TestServer) Post(t *testing.T, files map[string][]byte, partSize int, drop map[string]bool) engine.Job {
	job, _ := buildJob(t, ts.s, files, partSize, drop)
	return job
}

// Bodies counts the articles served so far.
func (ts *TestServer) Bodies() int64 { return ts.s.bodies.Load() }

// yencEnv names the yEnc kernel the suite decodes with, as NABBED_YENC
// does for the agent.
const yencEnv = "NABBED_YENC"

// SuiteOptions are the options the suite's engines are made with: the fast
// paths NABBED_USENET_FAST names, none by default, and suiteKernel's
// kernel.
func SuiteOptions() []Option {
	return []Option{WithFast(fasttest.Set()), WithYEncKernel(suiteKernel())}
}

// singlePassPaths are the fast paths of the single pass of single.go.
const singlePassPaths = fast.HashWhileWriting | fast.WriteOnce | fast.StopEarly

// SetSinglePass turns the single pass of a release download on or off:
// hashing while writing, writing a RAR set once and the count of damaged
// blocks. A test can so run both ways whatever the suite runs with.
func (e *Engine) SetSinglePass(on bool) {
	if e.fast &^= singlePassPaths; on {
		e.fast |= singlePassPaths
	}
}

// SetFast replaces the fast paths the engine was made with. Providers
// added before the call keep the pipelining they were given.
func (e *Engine) SetFast(on fast.Set) { e.fast, _ = on.Resolve() }

// Posted is one file of a release to post.
type Posted struct {
	Name string
	Data []byte
}

// PostRelease posts files, in order, in articles of partSize bytes and
// returns a job for their NZB, like Post. Articles named in drop are left
// out. Articles named in corrupt are posted with the byte at the given
// offset changed before encoding: the article is sound, its content is
// not what the file held.
func (ts *TestServer) PostRelease(t *testing.T, files []Posted, partSize int, drop map[string]bool, corrupt map[string]int) engine.Job {
	t.Helper()

	dir := t.TempDir()

	var nzb strings.Builder
	nzb.WriteString(`<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)

	for _, f := range files {
		total := max(1, (len(f.Data)+partSize-1)/partSize)
		fmt.Fprintf(&nzb, `<file subject="&quot;%s&quot; yEnc (1/%d)"><segments>`, f.Name, total)

		for p := range total {
			lo, hi := p*partSize, min((p+1)*partSize, len(f.Data))
			id := fmt.Sprintf("%s-%d@test", f.Name, p+1)
			data := f.Data[lo:hi]

			if at, ok := corrupt[id]; ok {
				data = bytes.Clone(data)
				data[at] ^= 0x5a
			}

			art := postedArticle(f.Name, int64(len(f.Data)), int64(lo+1), data, p+1, total)
			if !drop[id] {
				ts.s.add(id, art)
			}

			fmt.Fprintf(&nzb, `<segment bytes="%d" number="%d">%s</segment>`, len(art), p+1, id)
		}

		nzb.WriteString(`</segments></file>`)
	}

	nzb.WriteString(`</nzb>`)

	if err := os.WriteFile(filepath.Join(dir, "payload.nzb"), []byte(nzb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	return engine.Job{ID: "d1", Dir: dir, PayloadPath: filepath.Join(dir, "payload.nzb")}
}

// Stall makes the server never answer the first request for each of the
// named articles, so a download stops there until it is cancelled.
func (ts *TestServer) Stall(ids ...string) {
	for _, id := range ids {
		ts.s.inject(id, faultStall)
	}
}

// Stalled gets a value each time a request arrives that Stall told the
// server never to answer.
func (ts *TestServer) Stalled() <-chan struct{} { return ts.s.stalling }

// SteppingEngine is LoggedEngine with one connection that asks for one
// article at a time, whatever the suite runs with: it asks for an article
// only when it has written the one before. When its download reaches an
// article the server never answers (Stall), which Stalled tells, it has
// written everything it was sent and will get nothing more: that is the
// moment to cut it off, known without waiting to see whether it has gone
// quiet.
func (ts *TestServer) SteppingEngine(t *testing.T, log *slog.Logger) *Engine {
	t.Helper()

	p := ts.s.provider("", "", 1)
	p.Pipeline = 1

	e := New(log, WithFast(fasttest.Set()), WithYEncKernel(suiteKernel()))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", p)

	return e
}

// LoggedEngine is Engine with the engine's log sent to log.
func (ts *TestServer) LoggedEngine(t *testing.T, conns int, log *slog.Logger) *Engine {
	t.Helper()

	e := New(log, WithFast(fasttest.Set()), WithYEncKernel(suiteKernel()))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// CheckpointName is the file a release download keeps its progress in.
const CheckpointName = checkpointName
