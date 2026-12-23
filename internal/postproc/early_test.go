package postproc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getnabbed/agent/bench/gen"
	"github.com/getnabbed/agent/bench/nntpd"
	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
)

// earlySet is a compressed RAR 5 set of five volumes with a PAR2 index
// and one recovery volume, made by real programs (see the README beside
// it).
const earlySet = "../rardecode/testdata/sets/r5-volumes"

// messages records log messages, so a test can tell which way a release
// was extracted.
type messages struct {
	slog.Handler
	mu   sync.Mutex
	seen []string
}

func (m *messages) Enabled(context.Context, slog.Level) bool { return true }

func (m *messages) Handle(_ context.Context, r slog.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.seen = append(m.seen, r.Message)

	return nil
}

func (m *messages) WithAttrs([]slog.Attr) slog.Handler { return m }
func (m *messages) WithGroup(string) slog.Handler      { return m }

func (m *messages) has(msg string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return slices.Contains(m.seen, msg)
}

const (
	msgEarly    = "extracting while the download runs"
	msgNotUsed  = "not using what was extracted while downloading"
	msgGivenUp  = "extraction ahead of the download given up"
	msgRepaired = "par2 repair finished"
)

// earlyRelease is a release posted to a server of its own, with an engine
// and an Assembler that follows its downloads.
type earlyRelease struct {
	job  engine.Job
	eng  *usenet.Engine
	asm  *Assembler
	log  *messages
	want map[string]string
}

// postEarly posts the files of earlySet that keep says to, under the
// names rename gives them, without the articles drop lists per file.
// Extraction while downloading is on whatever the suite runs with: it is
// what these tests are about.
func postEarly(t *testing.T, keep func(name string) bool, rename func(name string) string, drop map[string][]int) *earlyRelease {
	t.Helper()

	return postEarlyWith(t, fasttest.Set()|fast.EarlyExtract, keep, rename, drop)
}

// postEarlyWith is postEarly with exactly the fast paths in on.
func postEarlyWith(t *testing.T, on fast.Set, keep func(name string) bool, rename func(name string) string, drop map[string][]int) *earlyRelease {
	t.Helper()

	root := t.TempDir()
	dir := filepath.Join(root, "rel")

	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(earlySet)
	if err != nil {
		t.Fatal(err)
	}

	var files []gen.PostFile

	for _, e := range entries {
		name := e.Name()
		if name == "want.json" || !keep(name) {
			continue
		}

		pf := gen.PostFile{Path: filepath.Join(earlySet, name), Name: rename(name), Drop: map[int]bool{}}
		for _, part := range drop[name] {
			pf.Drop[part] = true
		}

		files = append(files, pf)
	}

	// Articles of 3000 bytes: seven to a volume.
	posted, err := gen.Post(dir, files, gen.PostOptions{
		Title: "rel", SubjectPrefix: "rel", ArticleBytes: 3000, LineLength: 128,
		Group: "alt.binaries.test", Poster: "t <t@example.invalid>", Seed: 1, Date: time.Unix(1_700_000_000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}

	srv, err := nntpd.New(nntpd.Config{Dir: root, User: "bench", Pass: "bench", MaxConns: 8, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = srv.Serve(ln) }()

	t.Cleanup(func() { _ = srv.Close() })

	p, err := usenet.ParseProviderURL("nntp://bench:bench@" + ln.Addr().String() + "?connections=4")
	if err != nil {
		t.Fatal(err)
	}

	r := &earlyRelease{log: &messages{}}
	log := slog.New(r.log)

	r.eng = usenet.New(log, usenet.WithFast(on))
	t.Cleanup(func() { _ = r.eng.Close() })
	r.eng.SetProvider("local:1", p)

	r.asm = &Assembler{Fast: on, Log: log, Fetcher: r.eng}
	r.eng.SetFollower(r.asm)

	work := t.TempDir()

	raw, err := os.ReadFile(posted.NZB)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(work, "payload.nzb"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	r.job = engine.Job{ID: "t", Dir: work, PayloadPath: filepath.Join(work, "payload.nzb"), Notes: &engine.Notes{}}

	raw, err = os.ReadFile(filepath.Join(earlySet, "want.json"))
	if err != nil {
		t.Fatal(err)
	}

	var w struct {
		Files map[string]string `json:"files"`
	}

	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}

	r.want = w.Files

	return r
}

func everything(string) bool   { return true }
func asPosted(n string) string { return n }
func onlyRAR(n string) bool    { return strings.HasSuffix(n, ".rar") }

// run downloads and assembles the release.
func (r *earlyRelease) run(t *testing.T) (*engine.Result, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := r.eng.Download(ctx, r.job, func(engine.Progress) {})
	if err != nil {
		return nil, err
	}

	return r.asm.Assemble(ctx, r.job, res)
}

// check fails the test unless the release came out as the files the set
// holds, and nothing of an extraction ahead of the download is left.
func (r *earlyRelease) check(t *testing.T, out *engine.Result) {
	t.Helper()

	if len(out.Files) != len(r.want) {
		t.Fatalf("got files %s, want %d", paths(out), len(r.want))
	}

	for _, f := range out.Files {
		data, err := os.ReadFile(filepath.Join(r.job.Dir, f.Path))
		if err != nil {
			t.Fatal(err)
		}

		sum := sha256.Sum256(data)
		if got, want := hex.EncodeToString(sum[:]), r.want[filepath.Base(f.Path)]; got != want {
			t.Fatalf("%s: sha256 %s, want %s", f.Path, got, want)
		}

		if !strings.HasPrefix(f.Path, extractDir+"/") {
			t.Fatalf("output %s is not under %s", f.Path, extractDir)
		}
	}

	r.gone(t)
}

// gone fails the test if anything of an extraction ahead of the download
// is left in the work directory or the Assembler.
func (r *earlyRelease) gone(t *testing.T) {
	t.Helper()

	if exists(r.job, earlyDir) {
		t.Fatalf("%s is left behind", earlyDir)
	}

	r.asm.follow.mu.Lock()
	defer r.asm.follow.mu.Unlock()

	if len(r.asm.follow.runs) != 0 || r.asm.follow.active != 0 || len(r.asm.slots) != 0 {
		t.Fatalf("left behind: %d runs, %d active, %d slots held", len(r.asm.follow.runs), r.asm.follow.active, len(r.asm.slots))
	}
}

func TestExtractsWhileDownloading(t *testing.T) {
	for name, keep := range map[string]func(string) bool{"with par2": everything, "without par2": onlyRAR} {
		t.Run(name, func(t *testing.T) {
			r := postEarly(t, keep, asPosted, nil)

			out, err := r.run(t)
			if err != nil {
				t.Fatal(err)
			}

			r.check(t, out)

			if !r.log.has(msgEarly) || r.log.has(msgNotUsed) || r.log.has(msgGivenUp) {
				t.Fatalf("the set was not extracted while it was downloaded: %q", r.log.seen)
			}

			if n := noted(r.job)["extract.done"]; n == nil {
				t.Fatal("no note of the extraction")
			}
		})
	}
}

// A volume with an article missing is never read ahead of repair: the
// guess is given up and the set extracted the ordinary way afterwards.
func TestDamagedVolumeIsExtractedAfterRepair(t *testing.T) {
	for _, vol := range []string{"set.part01.rar", "set.part03.rar", "set.part05.rar"} {
		t.Run(vol, func(t *testing.T) {
			r := postEarly(t, everything, asPosted, map[string][]int{vol: {2}})

			out, err := r.run(t)
			if err != nil {
				t.Fatal(err)
			}

			r.check(t, out)

			if !r.log.has(msgRepaired) || !r.log.has(msgGivenUp) {
				t.Fatalf("the set was not repaired, or the extraction ahead of it not given up: %q", r.log.seen)
			}
		})
	}
}

// Without PAR2 a missing article fails the release before unpacking:
// what was extracted of the volumes before it must not stay.
func TestNothingExtractedAheadOutlivesAFailedAssembly(t *testing.T) {
	r := postEarly(t, onlyRAR, asPosted, map[string][]int{"set.part04.rar": {3}})

	if _, err := r.run(t); err == nil {
		t.Fatal("assembled a release with an article missing and no PAR2")
	}

	r.gone(t)

	if exists(r.job, extractDir) {
		t.Fatalf("%s is left behind", extractDir)
	}
}

// A download that is cancelled is never assembled; the extraction it
// started stops by itself and deletes its output.
func TestCancelledDownloadStopsExtractingAhead(t *testing.T) {
	r := postEarly(t, onlyRAR, asPosted, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := r.eng.Download(ctx, r.job, func(engine.Progress) {}); err == nil {
		t.Fatal("a cancelled download succeeded")
	}

	r.asm.follow.mu.Lock()
	run := r.asm.follow.runs[r.job.Dir]
	r.asm.follow.mu.Unlock()

	if run != nil {
		select {
		case <-run.done:
		case <-time.After(30 * time.Second):
			t.Fatal("the extraction ahead of a cancelled download goes on")
		}
	}

	if exists(r.job, earlyDir) {
		t.Fatalf("%s is left behind", earlyDir)
	}
}

// Volumes under obfuscated names are renamed after verification, so they
// are not read ahead of it.
func TestObfuscatedSetIsNotExtractedAhead(t *testing.T) {
	hexName := func(n string) string {
		if strings.HasSuffix(n, ".par2") {
			return n
		}

		sum := sha256.Sum256([]byte(n))

		return hex.EncodeToString(sum[:16])
	}

	r := postEarly(t, everything, hexName, nil)

	out, err := r.run(t)
	if err != nil {
		t.Fatal(err)
	}

	r.check(t, out)

	if r.log.has(msgEarly) {
		t.Fatal("an obfuscated set was extracted ahead of verification")
	}
}

func TestEarlyArchive(t *testing.T) {
	tests := []struct {
		files []string
		want  string
	}{
		{[]string{"data/a.part01.rar", "data/a.part02.rar", "data/a.par2"}, "data/a.part01.rar"},
		{[]string{"data/a.part001.rar", "data/a.part010.rar"}, "data/a.part001.rar"},
		{[]string{"data/a.rar", "data/a.r00", "data/a.r01"}, "data/a.rar"},
		{[]string{"data/a.part02.rar", "data/a.part03.rar"}, ""},
		{[]string{"data/a.part01.rar", "data/b.part01.rar"}, ""},
		{[]string{"data/a.rar", "data/b.zip"}, ""},
		{[]string{"data/a.rar", "data/b.7z.001"}, ""},
		{[]string{"data/a.rar", "data/movie.mkv.001"}, ""},
		{[]string{"data/0123456789abcdef0123456789abcdef.rar"}, ""},
		{[]string{"data/movie.mkv", "data/a.par2"}, ""},
	}

	for _, tt := range tests {
		if got, _ := earlyArchive(tt.files); got != tt.want {
			t.Fatalf("earlyArchive(%q) = %q, want %q", tt.files, got, tt.want)
		}
	}
}

// One extraction ahead of a download at a time, and none when every slot
// is taken: a finished download never waits behind two guesses.
func TestExtractingAheadLeavesASlotFree(t *testing.T) {
	a := &Assembler{Fast: fasttest.Set(), Log: quiet}

	release, err := a.earlySlot()
	if err != nil {
		t.Fatal(err)
	}

	if _, err := a.earlySlot(); err == nil {
		t.Fatal("two extractions ahead of their downloads at once")
	}

	if got := len(a.slots); got != 1 {
		t.Fatalf("got %d slots held, want 1", got)
	}

	release()

	full := &Assembler{Fast: fasttest.Set(), Log: quiet, Extractions: 1}

	held, err := full.extractSlot(context.Background(), quiet)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := full.earlySlot(); err == nil {
		t.Fatal("took a slot when none was free")
	}

	held()
}
