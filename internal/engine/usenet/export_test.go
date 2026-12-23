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
)

// TestServer exposes the fake NNTP server to the external tests in this
// directory, which use the engine together with other packages.
type TestServer struct{ s *fakeNNTP }

// NewTestServer starts a fake NNTP server without authentication.
func NewTestServer(t *testing.T) *TestServer { return &TestServer{s: newFakeNNTP(t, "", "")} }

// Engine returns an engine whose only provider is the server.
func (ts *TestServer) Engine(t *testing.T, conns int) *Engine {
	return newTestEngine(t, ts.s.provider("", "", conns))
}

// EngineWith is Engine with the fast paths in on turned on as well as the
// ones the suite runs with: for a test that is about those paths.
func (ts *TestServer) EngineWith(t *testing.T, conns int, on fast.Set) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), append(SuiteOptions(), WithFast(fasttest.Set()|on))...)
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// EngineOnly is Engine with exactly the fast paths in on, whatever the
// suite runs with: for a test of what a path does when it is off.
func (ts *TestServer) EngineOnly(t *testing.T, conns int, on fast.Set) *Engine {
	t.Helper()

	e := New(slog.New(slog.DiscardHandler), WithFast(on), WithYEncKernel(os.Getenv(yencEnv)))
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
// paths NABBED_TEST_FAST names, all of them by default, and the kernel
// NABBED_YENC names.
func SuiteOptions() []Option {
	return []Option{WithFast(fasttest.Set()), WithYEncKernel(os.Getenv(yencEnv))}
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

			art := EncodeYEnc(f.Name, int64(len(f.Data)), int64(lo+1), data, p+1, total)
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

// LoggedEngine is Engine with the engine's log sent to log.
func (ts *TestServer) LoggedEngine(t *testing.T, conns int, log *slog.Logger) *Engine {
	t.Helper()

	e := New(log, SuiteOptions()...)
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p0", ts.s.provider("", "", conns))

	return e
}

// CheckpointName is the file a release download keeps its progress in.
const CheckpointName = checkpointName
