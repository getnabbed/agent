// Package agentrun drives the agent's real download pipeline for the
// bench rig, with no control plane: the state store, the usenet engine,
// the download manager with its state machine, the PAR2 and extraction
// assembler and the library importer are the production types, wired as
// internal/cli wires them. Only three things stand in for the cloud: the
// NZB comes from a file instead of the payload API, the provider comes
// from a NABBED_NNTP-style URL, and StartDownload and the library root are
// applied directly instead of arriving as commands.
//
// The rig is test tooling. The agent binary does not import this package.
package agentrun

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/getnabbed/agent/internal/download"
	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/library"
	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/postproc"
	"github.com/getnabbed/agent/internal/store"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// Options configure Run.
type Options struct {
	// NZB is the release's NZB file.
	NZB string
	// Title is the release title, as the control plane would send it.
	Title string
	// Providers is a provider list in NABBED_NNTP form, such as
	// "nntp://bench:bench@127.0.0.1:1190?connections=20". The agent only
	// accepts plaintext credentials for a loopback host.
	Providers string
	// TLSInsecure accepts the bench server's self-signed certificate for
	// nntps:// providers, through the Provider.TLSConfig field the agent's
	// own tests use.
	TLSInsecure bool
	// WorkDir holds the agent's state database and download directory. It
	// must be empty or absent.
	WorkDir string
	// LibraryDir is the library root files are imported into. On another
	// file system than WorkDir, import copies instead of renaming.
	LibraryDir string
	// Mode is the import mode. The default is AUTO, as in production.
	Mode pb.ImportMode
	// Handler receives the pipeline's log records. nil discards them.
	Handler slog.Handler
	// Fast names the fast paths that are on, as usenet.fast does for the
	// agent. The zero value is none of them: the agent's default.
	Fast fast.Set
	// YEncKernel and PAR2Kernel name a kernel, as NABBED_YENC and
	// NABBED_PAR2 do for the agent. Empty lets the fast paths choose.
	YEncKernel, PAR2Kernel string
}

// Stage is one timed part of the pipeline.
type Stage struct {
	Name    string  `json:"name"`
	Seconds float64 `json:"seconds"`
}

// File is one imported file, relative to the library root.
type File struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// Report is the outcome of one run.
type Report struct {
	// Fast is the fast paths the run had on, as usenet.fast would list
	// them, after what a failed self-test took away. YEncKernel, PAR2Kernel
	// and MD5Lanes are what the run decoded, repaired and hashed with.
	Fast       string `json:"fast"`
	YEncKernel string `json:"yenc_kernel"`
	PAR2Kernel string `json:"par2_kernel"`
	MD5Lanes   int    `json:"md5_lanes"`
	// State is the final download state: DONE or FAILED.
	State string `json:"state"`
	// Failure is the failure class and detail when State is FAILED.
	Failure string `json:"failure,omitempty"`
	// Seconds is the time from StartDownload being applied to the final
	// state being recorded.
	Seconds float64 `json:"seconds"`
	// Stages splits Seconds by what the pipeline was doing.
	Stages []Stage `json:"stages"`
	// Notes are the notes the pipeline attached to its updates.
	Notes []string `json:"notes,omitempty"`
	// DownloadBytes, MissingArticles and AvgBps are the transfer's stats.
	DownloadBytes   uint64 `json:"download_bytes"`
	MissingArticles uint32 `json:"missing_articles"`
	AvgBps          uint64 `json:"avg_bps"`
	// Files are the imported files.
	Files []File `json:"files,omitempty"`
	// PeakRSSBytes is the process's own peak resident memory, where the
	// platform exposes it. The caller of Run fills it in.
	PeakRSSBytes int64 `json:"peak_rss_bytes,omitempty"`
}

const (
	rootID     = "bench"
	downloadID = "bench-1"
)

// Run downloads, verifies, repairs, extracts and imports one NZB and
// reports how long each part took.
func Run(ctx context.Context, o Options) (*Report, error) {
	rec := &recorder{next: o.Handler, mu: &sync.Mutex{}, marks: map[string]time.Time{}}
	log := slog.New(rec)

	nzb, err := os.ReadFile(o.NZB)
	if err != nil {
		return nil, fmt.Errorf("read nzb: %w", err)
	}

	stateDir := filepath.Join(o.WorkDir, "state")

	for _, d := range []string{stateDir, o.LibraryDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}

	st, err := store.Open(ctx, stateDir, "bench-agent", log)
	if err != nil {
		return nil, fmt.Errorf("open state: %w", err)
	}

	defer func() { _ = st.Close() }()

	// The fast paths reach the pipeline as internal/cli hands them down.
	on, _ := o.Fast.Resolve()

	sel := par2.Configure(par2.Options{Fast: on.Has(fast.PAR2), Hasher: on.Has(fast.HashWhileWriting), Kernel: o.PAR2Kernel, Log: log})
	engineOpts := []usenet.Option{usenet.WithFast(on), usenet.WithYEncKernel(o.YEncKernel)}

	if !sel.HasherOK {
		engineOpts = append(engineOpts, usenet.WithoutHashing())
		on &^= fast.HashWhileWriting | fast.WriteOnce
	}

	policy, _, err := library.NewPolicy([]string{o.LibraryDir}, 0o644, 0o755)
	if err != nil {
		return nil, err
	}

	policy.Fast = on

	lib := library.New(st, policy, log)

	providers, err := usenet.ParseProviderList(o.Providers)
	if err != nil {
		return nil, fmt.Errorf("usenet provider: %w", err)
	}

	nntp := usenet.New(log, engineOpts...)
	defer func() { _ = nntp.Close() }()

	yenc, _ := nntp.YEncKernel()

	for i, p := range providers {
		if p.TLS && o.TLSInsecure {
			// The bench server's certificate is self-signed.
			p.TLSConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} //nolint:gosec // loopback test server
		}

		nntp.SetProvider(fmt.Sprintf("local:%d", i+1), p)
	}

	asm := &postproc.Assembler{Fast: on, Log: log, Fetcher: nntp}
	if on.Has(fast.EarlyExtract) {
		nntp.SetFollower(asm)
	}

	m, err := download.New(download.Config{
		Store:     st,
		Engines:   []engine.Engine{nntp},
		Fetcher:   fileFetcher{id: "bench-nzb", data: nzb},
		Dir:       filepath.Join(o.WorkDir, "downloads"),
		Assembler: asm,
		Importer:  &library.Importer{Library: lib, Log: log},
		Log:       log,
	})
	if err != nil {
		return nil, fmt.Errorf("download manager: %w", err)
	}

	mode := o.Mode
	if mode == pb.ImportMode_IMPORT_MODE_UNSPECIFIED {
		mode = pb.ImportMode_IMPORT_MODE_AUTO
	}

	// What PutLibraryRoot and SetImportPolicy would have stored.
	err = st.Update(ctx, func(tx *store.Tx) error {
		root := &pb.LibraryRoot{
			Id: rootID, Kind: pb.LibraryKind_LIBRARY_KIND_MOVIES, Path: o.LibraryDir,
			FolderTemplate: "{movie_title} ({year})", FileTemplate: "{movie_title} ({year})",
		}
		if err := lib.Put(ctx, tx, root); err != nil {
			return err
		}

		return lib.SetImportPolicy(ctx, tx, &pb.SetImportPolicy{Mode: mode})
	})
	if err != nil {
		return nil, fmt.Errorf("configure library: %w", err)
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	var wg sync.WaitGroup

	wg.Go(func() { _ = m.Run(runCtx) })

	defer wg.Wait()
	defer stop()

	sum := sha256.Sum256(nzb)
	spec := &pb.Download{
		Id: downloadID, AcquisitionId: "bench-acq", RootId: rootID,
		Naming: &pb.NamingContext{Title: o.Title, Year: 2026},
		Release: &pb.Release{
			Protocol: pb.Protocol_PROTOCOL_USENET, Title: o.Title,
			Payload: &pb.Release_PayloadRef{PayloadRef: &pb.PayloadRef{
				Id: "bench-nzb", Sha256: sum[:], Size: uint64(len(nzb)), Kind: pb.PayloadKind_PAYLOAD_KIND_NZB,
			}},
		},
	}

	// The clock starts when the NZB is handed over: StartDownload.
	start := time.Now()

	err = st.Update(ctx, func(tx *store.Tx) error {
		return m.Start(ctx, tx, &pb.StartDownload{Download: spec})
	})
	if err != nil {
		return nil, fmt.Errorf("start download: %w", err)
	}

	m.Kick()

	rep, err := watch(ctx, st, rec, start)
	if rep != nil {
		rep.Fast, rep.YEncKernel, rep.PAR2Kernel, rep.MD5Lanes = on.String(), yenc, sel.Kernel, sel.MD5Lanes
	}

	return rep, err
}

// fileFetcher serves the NZB the way the payload API would.
type fileFetcher struct {
	id   string
	data []byte
}

// Fetch implements download.PayloadFetcher.
func (f fileFetcher) Fetch(_ context.Context, id string, w io.Writer) error {
	if id != f.id {
		return fmt.Errorf("unknown payload %q", id)
	}

	_, err := w.Write(f.data)

	return err
}

// watch reads the outbox, as the link to the cloud would, until the
// download settles, and builds the report from the state changes.
func watch(ctx context.Context, st *store.Store, rec *recorder, start time.Time) (*Report, error) {
	rep := &Report{}
	at := map[pb.DownloadState]time.Time{}

	var (
		after int64
		final pb.DownloadState
	)

	for final == pb.DownloadState_DOWNLOAD_STATE_UNSPECIFIED {
		_, events, last, err := st.PendingEvents(ctx, after, 64)
		if err != nil {
			return nil, fmt.Errorf("read events: %w", err)
		}

		now := time.Now()
		after = max(after, last)

		for _, ev := range events {
			if done := ev.GetImportCompleted(); done != nil {
				for _, f := range done.GetFiles() {
					rep.Files = append(rep.Files, File{Path: f.GetRelativePath(), Size: int64(f.GetSize())})
				}
			}

			u := ev.GetDownloadUpdate()
			if u == nil {
				continue
			}

			if _, seen := at[u.GetState()]; !seen {
				at[u.GetState()] = now
			}

			for _, n := range u.GetNotes() {
				rep.Notes = append(rep.Notes, n.GetMessage())
			}

			// Stats go out when the transfer ends and again at the end; the
			// later copy no longer counts the articles repair made up for.
			if s := u.GetStats(); s != nil {
				rep.DownloadBytes, rep.AvgBps = s.GetBytes(), s.GetAvgBps()
				rep.MissingArticles = max(rep.MissingArticles, s.GetMissingArticles())
			}

			switch u.GetState() {
			case download.Done:
				final = download.Done
			case download.Failed:
				final = download.Failed
				rep.Failure = fmt.Sprintf("%s: %s", u.GetFailure().GetClass(), u.GetFailure().GetDetail())
			}
		}

		if final != pb.DownloadState_DOWNLOAD_STATE_UNSPECIFIED || len(events) > 0 {
			continue
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-st.EventsAdded():
		case <-time.After(250 * time.Millisecond):
		}
	}

	end := at[final]
	rep.State = stateName(final)
	rep.Seconds = end.Sub(start).Seconds()
	rep.Stages = stages(start, end, at, rec.snapshot())

	if final == download.Failed {
		return rep, errors.New("download failed: " + rep.Failure)
	}

	return rep, nil
}

func stateName(s pb.DownloadState) string {
	const prefix = "DOWNLOAD_STATE_"

	name := s.String()
	if len(name) > len(prefix) {
		return name[len(prefix):]
	}

	return name
}

// Log messages of the pipeline that mark where one part ends and the next
// begins inside the assembling state.
const (
	msgVerified  = "par2 verification passed"
	msgDamaged   = "par2 verification failed"
	msgRepairing = "repairing with par2"
	msgRepaired  = "par2 repair finished"
	msgExtracted = "extracted archive"
)

// stages splits the run by the download's state changes and, inside
// assembling, by the assembler's own log messages. Every stage that ran
// is listed in order; together they add up to the run.
func stages(start, end time.Time, at map[pb.DownloadState]time.Time, marks map[string]time.Time) []Stage {
	type point struct {
		name string
		t    time.Time
		ok   bool
	}

	state := func(s pb.DownloadState) (time.Time, bool) {
		t, ok := at[s]
		return t, ok
	}

	mark := func(msg string) (time.Time, bool) {
		t, ok := marks[msg]
		return t, ok
	}

	// Each point is where the named stage begins.
	var points []point

	add := func(name string, t time.Time, ok bool) {
		points = append(points, point{name: name, t: t, ok: ok})
	}

	add("queue", start, true)

	t, ok := state(download.Fetching)
	add("fetch_nzb", t, ok)

	t, ok = state(download.Downloading)
	add("download", t, ok)

	t, ok = state(download.Assembling)
	add("verify", t, ok)

	t, ok = mark(msgDamaged)
	add("repair_fetch", t, ok)

	t, ok = mark(msgRepairing)
	add("repair", t, ok)

	// Extraction follows a passed verification or a finished repair.
	if t, ok = mark(msgRepaired); !ok {
		t, ok = mark(msgVerified)
	}

	add("extract", t, ok)

	t, ok = mark(msgExtracted)
	add("cleanup", t, ok)

	t, ok = state(download.Importing)
	add("place", t, ok)

	// A state change is timed when its event is read, a little after it
	// happened, and a log message when it is written. With an assembly
	// that takes milliseconds a message can so carry an earlier time than
	// the state it was logged in. Stages follow one another: none begins
	// before the one ahead of it.
	latest := start

	for i := range points {
		if !points[i].ok {
			continue
		}

		if points[i].t.Before(latest) {
			points[i].t = latest
		}

		latest = points[i].t
	}

	var out []Stage

	for i, p := range points {
		if !p.ok {
			continue
		}

		next := end

		for _, q := range points[i+1:] {
			if q.ok {
				next = q.t
				break
			}
		}

		if next.Before(p.t) {
			next = p.t
		}

		out = append(out, Stage{Name: p.name, Seconds: next.Sub(p.t).Seconds()})
	}

	return out
}

// recorder passes log records on and remembers when each message of
// interest was last logged.
type recorder struct {
	next slog.Handler

	mu    *sync.Mutex
	marks map[string]time.Time
}

// Enabled implements slog.Handler. Info is always wanted: the markers are
// logged at that level or above.
func (r *recorder) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelInfo || r.next != nil && r.next.Enabled(ctx, l)
}

// Handle implements slog.Handler.
func (r *recorder) Handle(ctx context.Context, rec slog.Record) error {
	switch rec.Message {
	case msgVerified, msgDamaged, msgRepairing, msgRepaired, msgExtracted:
		r.mu.Lock()
		r.marks[rec.Message] = time.Now()
		r.mu.Unlock()
	}

	if r.next != nil && r.next.Enabled(ctx, rec.Level) {
		return r.next.Handle(ctx, rec)
	}

	return nil
}

// WithAttrs implements slog.Handler.
func (r *recorder) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *r
	if r.next != nil {
		c.next = r.next.WithAttrs(attrs)
	}

	return &c
}

// WithGroup implements slog.Handler.
func (r *recorder) WithGroup(name string) slog.Handler {
	c := *r
	if r.next != nil {
		c.next = r.next.WithGroup(name)
	}

	return &c
}

func (r *recorder) snapshot() map[string]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make(map[string]time.Time, len(r.marks))
	for k, v := range r.marks {
		out[k] = v
	}

	return out
}
