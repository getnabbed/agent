package usenet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

const (
	// segmentAttempts bounds tries of one article on one provider after
	// connection errors. Missing or damaged articles move to the next
	// provider at once.
	segmentAttempts    = 3
	checkpointInterval = 5 * time.Second
	janitorInterval    = 30 * time.Second

	// maxTransfers bounds articles being fetched, decoded and written at
	// once, across every download and whatever the sources' connection
	// limits add up to (up to 32 sources of 100 connections are accepted).
	// It is also the most connections of one provider a download uses. An
	// article holds at most maxArticleBytes and maxPartBytes while in
	// flight, and typically under 2 MiB. Requests sent ahead on a connection
	// hold nothing here: their replies wait in the socket.
	maxTransfers = 128
)

// ErrNoProvider means no usenet provider is configured.
var ErrNoProvider = errors.New("no usenet provider configured")

// Engine is the native usenet engine. It owns one connection pool per
// provider, shared by every download.
type Engine struct {
	timeout time.Duration
	backoff func(failures int) time.Duration
	log     *slog.Logger
	hook    atomic.Pointer[func(id string)]

	notifier atomic.Pointer[Notifier]

	// transfers holds a token for each article in flight; see maxTransfers.
	transfers chan struct{}

	// fast names the fast paths that are on; see Option. With none, a
	// download runs as it did in v0.2.2: no probe, the articles in the
	// NZB's order, one request at a time on a connection.
	fast fast.Set
	// kern is the yEnc kernel every connection decodes with, nil for the
	// byte-wise reader alone, and kernFailed names the kernels that failed
	// their check when it was chosen.
	kern       *kernel
	kernFailed []string
	// noHasher is set when the MD5 routine that hashes files while they
	// are written failed its check: see WithoutHashing.
	noHasher bool

	proofMu sync.Mutex
	proofs  []*Proof

	// follower, guarded by mu, is told of each download as it starts; see
	// follow.go.
	follower Follower

	mu        sync.Mutex
	providers []*registered // priority order
	stop      chan struct{}
	stopped   chan struct{}
}

type registered struct {
	id   string
	pool *pool
}

// Option changes how an Engine made by New works.
type Option func(*options)

type options struct {
	fast     fast.Set
	kernel   string
	noHasher bool
}

// WithFast turns the given fast paths on. The engine goes by yenc,
// pipelining, hash-while-writing, write-once and stop-early; without the
// option all are off.
func WithFast(on fast.Set) Option {
	return func(o *options) { o.fast, _ = on.Resolve() }
}

// WithYEncKernel names the yEnc kernel to decode with, whether the yenc
// fast path is on or off: one of KernelNames. Empty and "auto" leave the
// choice to the fast path. It is for diagnosis.
func WithYEncKernel(name string) Option {
	return func(o *options) { o.kernel = name }
}

// WithoutHashing keeps files from being hashed while they are written
// even when the fast paths ask for it, because the MD5 routine that does
// it failed its check (par2.Selection.HasherOK). Writing a RAR set once
// depends on that hashing and is given up with it.
func WithoutHashing() Option {
	return func(o *options) { o.noHasher = true }
}

// New returns an Engine with no providers. Call Close to release
// connections.
func New(log *slog.Logger, opts ...Option) *Engine {
	if log == nil {
		log = slog.Default()
	}

	var o options
	for _, opt := range opts {
		opt(&o)
	}

	e := &Engine{
		timeout:   60 * time.Second,
		backoff:   dialBackoff,
		log:       log.With("engine", "usenet"),
		transfers: make(chan struct{}, maxTransfers),
		fast:      o.fast,
		noHasher:  o.noHasher,
		stop:      make(chan struct{}),
		stopped:   make(chan struct{}),
	}

	e.kern, e.kernFailed = chooseKernel(o.fast.Has(fast.YEnc), o.kernel, e.log)

	go e.janitor()

	return e
}

// Fast returns the fast paths the engine was made with.
func (e *Engine) Fast() fast.Set { return e.fast }

// YEncKernel returns the name of the kernel articles are decoded with,
// and the names of the faster ones that failed their check.
func (e *Engine) YEncKernel() (name string, failed []string) {
	return kernelName(e.kern), slices.Clone(e.kernFailed)
}

// on reports whether fast path p is on for this engine.
func (e *Engine) on(p fast.Set) bool {
	if e.noHasher && p&(fast.HashWhileWriting|fast.WriteOnce) != 0 {
		return false
	}

	return e.fast.Has(p)
}

// probes reports whether a release download that starts from nothing
// first fetches the ends of every file (single.go): when any of the fast
// paths that go by what those articles hold is on.
func (e *Engine) probes() bool {
	return e.on(fast.HashWhileWriting) || e.on(fast.WriteOnce) || e.on(fast.StopEarly)
}

// transferSlot waits for one of the maxTransfers slots and returns the func
// that frees it.
func (e *Engine) transferSlot(ctx context.Context) (func(), error) {
	select {
	case e.transfers <- struct{}{}:
		return func() { <-e.transfers }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SetHealthHook sets fn to be called with a provider's id whenever its
// health changes; read it with Health. fn must not block.
func (e *Engine) SetHealthHook(fn func(id string)) {
	e.hook.Store(&fn)
}

// Health returns provider id's health and whether the provider exists.
func (e *Engine) Health(id string) (Health, bool) {
	pl := e.pool(id)
	if pl == nil {
		return Health{}, false
	}

	return pl.currentHealth(), true
}

// Check connects to provider id now and returns why it cannot be used, or
// nil. Working open connections count as a pass.
func (e *Engine) Check(ctx context.Context, id string) error {
	pl := e.pool(id)
	if pl == nil {
		return ErrNoProvider
	}

	return pl.check(ctx)
}

func (e *Engine) pool(id string) *pool {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, r := range e.providers {
		if r.id == id {
			return r.pool
		}
	}

	return nil
}

// SetProvider adds or replaces provider id. Providers are tried in the
// order they were first added. Downloads in progress keep the pool they
// started with until they finish.
func (e *Engine) SetProvider(id string, p Provider) {
	pl := newPool(p, e.timeout, e.log)
	pl.backoff = e.backoff

	// With pipelining off a connection carries one request at a time, as
	// it always did. A depth the provider's own settings name stands.
	if p.Pipeline == 0 && !e.on(fast.Pipelining) {
		pl.pipe = pipeState{depth: 1}
	}

	dial := pl.dial
	pl.dial = func(ctx context.Context) (*conn, error) {
		c, err := dial(ctx)
		if c != nil {
			c.articles.kern = e.kern
		}

		return c, err
	}
	pl.onChange = func() {
		if fn := e.hook.Load(); fn != nil {
			(*fn)(id)
		}
	}
	e.watchLimit(id, pl)

	e.mu.Lock()
	defer e.mu.Unlock()

	for _, r := range e.providers {
		if r.id == id {
			r.pool.close()
			r.pool = pl

			return
		}
	}

	e.providers = append(e.providers, &registered{id: id, pool: pl})
}

// RemoveProvider removes provider id.
func (e *Engine) RemoveProvider(id string) {
	defer e.resolveCapped(id)

	e.mu.Lock()
	defer e.mu.Unlock()

	for i, r := range e.providers {
		if r.id == id {
			r.pool.close()
			e.providers = append(e.providers[:i], e.providers[i+1:]...)

			return
		}
	}
}

// Close closes every provider's connections.
func (e *Engine) Close() error {
	e.mu.Lock()
	select {
	case <-e.stop:
	default:
		close(e.stop)
	}

	for _, r := range e.providers {
		r.pool.close()
	}
	e.mu.Unlock()

	<-e.stopped

	return nil
}

func (e *Engine) janitor() {
	defer close(e.stopped)

	t := time.NewTicker(janitorInterval)
	defer t.Stop()

	for {
		select {
		case <-e.stop:
			return
		case <-t.C:
			e.mu.Lock()
			for _, r := range e.providers {
				r.pool.closeIdle()
			}
			e.mu.Unlock()
		}
	}
}

// route returns the pools to try for a job, in order: the job's own source,
// the other primaries, then backups.
func (e *Engine) route(sourceID string) []*pool {
	e.mu.Lock()
	defer e.mu.Unlock()

	var first, primaries, backups []*pool

	for _, r := range e.providers {
		switch {
		case r.id == sourceID && !r.pool.p.Backup:
			first = append(first, r.pool)
		case r.pool.p.Backup:
			backups = append(backups, r.pool)
		default:
			primaries = append(primaries, r.pool)
		}
	}

	return append(append(first, primaries...), backups...)
}

// sourceIDs maps each pool in route to its source id.
func (e *Engine) sourceIDs(route []*pool) map[*pool]string {
	e.mu.Lock()
	defer e.mu.Unlock()

	ids := make(map[*pool]string, len(route))
	for _, r := range e.providers {
		ids[r.pool] = r.id
	}

	return ids
}

// Protocol implements engine.Engine.
func (e *Engine) Protocol() pb.Protocol { return pb.Protocol_PROTOCOL_USENET }

// Available implements engine.Engine: at least one primary provider exists.
func (e *Engine) Available() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, r := range e.providers {
		if !r.pool.p.Backup {
			return true
		}
	}

	return false
}

type workItem struct {
	file, seg int
	segment   Segment
}

// Download implements engine.Engine. PAR2 recovery volumes are not
// downloaded; they are listed in the result's Deferred for FetchFiles.
func (e *Engine) Download(ctx context.Context, job engine.Job, progress func(engine.Progress)) (*engine.Result, error) {
	return e.start(ctx, job, checkpointName, func(name string) bool { return !IsPAR2Volume(name) }, progress, true)
}

// FetchFiles downloads the named files of job's NZB into the work
// directory, as Download would have: typically the PAR2 recovery volumes it
// deferred, once repair needs them. Names are those Download reported;
// others are ignored. It uses the same provider pools as downloads and
// resumes from its own checkpoint. The result lists the files fetched, and
// MissingArticles counts articles no provider had.
func (e *Engine) FetchFiles(ctx context.Context, job engine.Job, names []string) (*engine.Result, error) {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}

	return e.start(ctx, job, fetchCheckpointName, func(name string) bool { return want[name] }, nil, false)
}

// start downloads the files of job's NZB that want accepts, tracking
// progress in the checkpoint file ckptName.
func (e *Engine) start(ctx context.Context, job engine.Job, ckptName string, want func(name string) bool, progress func(engine.Progress), main bool) (*engine.Result, error) {
	route := e.route(job.SourceID)

	if !slices.ContainsFunc(route, func(pl *pool) bool { return !pl.p.Backup }) {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_CLIENT, false, "%v", ErrNoProvider)
	}

	root, err := os.OpenRoot(job.Dir)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "open work dir: %v", err)
	}

	defer func() { _ = root.Close() }()

	nzb, err := e.readNZB(root, job.PayloadPath)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_PAYLOAD, false, "%v", err)
	}

	ckpt, err := loadCheckpoint(root, ckptName)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "read checkpoint: %v", err)
	}

	// Article data goes in its own directory so that no NZB file name can
	// collide with the payload or the checkpoint.
	if err := root.MkdirAll(dataDir, 0o750); err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "create data dir: %v", err)
	}

	data, err := root.OpenRoot(dataDir)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "open data dir: %v", err)
	}

	defer func() { _ = data.Close() }()

	if main {
		// What an earlier run knew of this job's files no longer holds.
		e.dropProof(job.Dir)
	}

	d := &download{
		e: e, dir: job.Dir, root: root, data: data, nzb: nzb, route: route, ckpt: ckpt, ckptName: ckptName, want: want,
		files:  map[int]*outFile{},
		sizes:  map[int]int64{},
		ids:    e.sourceIDs(route),
		served: map[*pool]*atomic.Int64{},
		notes:  job.Notes,
		paths:  &engine.Paths{},
		main:   main,
	}

	for _, pl := range route {
		d.served[pl] = &atomic.Int64{}
	}

	for i := range nzb.Files {
		if s := ckpt.size(i); s > 0 {
			d.sizes[i] = s
		}
	}

	return d.run(ctx, progress)
}

// dataDir holds downloaded files inside the work directory.
const dataDir = "data"

// absMaxFileSize bounds any single file when the NZB gives no sizes.
const absMaxFileSize = 1 << 40

// errBadPart marks an article whose yEnc headers contradict the NZB or
// other parts of the same file. Refetching cannot fix it.
var errBadPart = errors.New("yenc part inconsistent with its file")

// maxFileSize bounds file i's decoded size. Encoded article bytes always
// exceed decoded bytes, so the NZB total plus slack is a safe ceiling.
func (d *download) maxFileSize(i int) int64 {
	n := d.nzb.Files[i].Bytes()
	if n <= 0 {
		return absMaxFileSize
	}

	return min(n+n/8+1<<20, absMaxFileSize)
}

// claimSize records file i's size from its first decoded part and checks
// every later part against it.
func (d *download) claimSize(i int, size int64) error {
	if size > d.maxFileSize(i) {
		return fmt.Errorf("%w: declared size %d exceeds %d", errBadPart, size, d.maxFileSize(i))
	}

	d.sizesMu.Lock()
	defer d.sizesMu.Unlock()

	if have, ok := d.sizes[i]; ok && have != size {
		return fmt.Errorf("%w: declared size %d, earlier parts said %d", errBadPart, size, have)
	}

	d.sizes[i] = size

	return nil
}

func (e *Engine) readNZB(root *os.Root, payloadPath string) (*NZB, error) {
	f, err := root.Open(baseName(payloadPath))
	if err != nil {
		return nil, fmt.Errorf("open nzb: %w", err)
	}

	defer func() { _ = f.Close() }()

	return ParseNZB(f)
}

// download is one run of one job.
type download struct {
	e *Engine
	// dir is the job's work directory, which root is open on.
	dir   string
	root  *os.Root // work dir: payload and checkpoint
	data  *os.Root // work dir/data: downloaded files only
	nzb   *NZB
	route []*pool
	ckpt  *checkpoint
	// ckptName is the checkpoint file; want selects the NZB files to fetch.
	ckptName string
	want     func(name string) bool

	// filesMu guards files, never a write or a sync: see outFile.
	filesMu sync.Mutex
	files   map[int]*outFile
	// flushMu makes flush one at a time.
	flushMu sync.Mutex

	sizesMu sync.Mutex
	sizes   map[int]int64

	doneBytes atomic.Int64
	missing   atomic.Int64

	// A release is beyond repair once the articles missing from every
	// provider add up to more than its PAR2 files hold: repair can never
	// restore more than that. See recoveryCapacity.
	recovery     int64
	repairKnown  bool
	missingBytes atomic.Int64
	checked      atomic.Int64

	// ids names each pool's source; served counts the articles each one
	// supplied in this run, for stats and notes.
	ids    map[*pool]string
	served map[*pool]*atomic.Int64
	notes  *engine.Notes
	// paths collects the fast paths the run took and gave up; see
	// notePaths.
	paths *engine.Paths
	// main is set for a release download, not a fetch of recovery volumes.
	main bool

	// total is the size of everything the run downloads, for progress.
	total atomic.Int64

	// What follows is the single pass of single.go and direct.go. All of
	// it is set between two fetchAll calls, when no article is in flight.

	// probing is set while the first articles of every file are fetched;
	// spans then records where each one went.
	probing atomic.Bool
	spansMu sync.Mutex
	spans   map[int][]span
	// gaps counts, per file, the probed articles no provider had: seg is
	// their number and n their bytes.
	gaps map[int]span
	// hasher hashes the files as they are written; feeds holds each NZB
	// file's part in it, nil for a file that is not hashed.
	// behind wakes writeBehind; nil where the system cannot write behind.
	behind chan struct{}

	// probeLost lists the probed articles no provider had, as file and
	// article index, and blocks counts the PAR2 slices missing articles
	// have damaged; nil when that cannot be told. See blockTally.
	probeLost [][2]int
	blocks    *blockTally
	// blocksGrew is set when a written article added to the count, for
	// the scheduler to look at it again.
	blocksGrew atomic.Bool

	hasher *par2.Hasher
	feeds  []*par2.FileHasher
	// partLen is the length of each hashed file's first article.
	partLen []int64
	// direct is the RAR set being written straight into the files it
	// holds, or nil.
	direct *directRun
}

func (d *download) run(ctx context.Context, progress func(engine.Progress)) (*engine.Result, error) {
	var (
		work     []workItem
		total    int64
		result   engine.Result
		included []int
		resumed  bool
	)

	d.recovery, d.repairKnown = recoveryCapacity(d.nzb)

	if d.main {
		d.resumeDirect()
	}

	for i, f := range d.nzb.Files {
		if !d.want(f.Name) {
			if IsPAR2Volume(f.Name) {
				result.Deferred = append(result.Deferred, f.Name)
			}

			continue
		}

		included = append(included, i)

		for s, seg := range f.Segments {
			total += seg.Bytes

			if d.ckpt.isDone(i, s) {
				d.doneBytes.Add(seg.Bytes)
				resumed = true

				continue
			}

			work = append(work, workItem{file: i, seg: s, segment: seg})
		}
	}

	d.total.Store(total)

	runStart, runStartAt := d.doneBytes.Load(), time.Now()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	// Progress and checkpoint tickers run until every article is fetched.
	stop := make(chan struct{})
	var bg sync.WaitGroup

	bg.Add(1)
	go func() {
		defer bg.Done()
		d.background(stop, progress)
	}()

	if canWriteBehind {
		d.behind = make(chan struct{}, 1)

		bg.Go(func() { d.writeBehind(stop) })
	}

	// A run that starts from nothing learns what the files are from their
	// first articles before it fetches the rest. A resumed one carries on
	// the way it began.
	if d.main && d.e.probes() && !resumed && d.direct == nil {
		var put []deferred

		work, included, put = d.single(ctx, cancel, included)

		for _, p := range put {
			result.Deferred = append(result.Deferred, p.name)

			if p.blocks > 0 {
				if result.DeferredBlocks == nil {
					result.DeferredBlocks = map[string]int{}
				}

				result.DeferredBlocks[p.name] = p.blocks
			}
		}
	}

	// Assembly may start on the files that are complete while the rest
	// are fetched; see follow.go.
	var watch *Watch
	if d.main && d.direct == nil {
		watch = d.e.follow(d, included)
	}

	defer watch.end()

	d.fetchAll(ctx, cancel, work)

	// Every article is written; what is left of hashing them is short.
	if d.hasher != nil {
		d.hasher.Wait()
	}

	close(stop)
	bg.Wait()

	if err := d.flush(); err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "flush: %v", err)
	}

	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return nil, cause
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	for _, i := range included {
		name := d.nzb.Files[i].Name
		size := d.ckpt.size(i)

		// A volume written straight into the files it holds has no file of
		// its own to size. It is still listed: assembly serves its bytes
		// under this path (see LoadDirect).
		if size > 0 && !d.direct.holds(i) {
			if err := d.truncate(i, size); err != nil {
				return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "size %s: %v", name, err)
			}
		}

		result.Files = append(result.Files, engine.File{Path: path.Join(dataDir, name), Size: size})
	}

	result.MissingArticles = int(d.missing.Load())

	// Only the main download reports stats; a fetch of recovery volumes
	// is part of assembly.
	if d.main {
		done := d.doneBytes.Load()
		result.Stats = &engine.Stats{
			Bytes: done, RunBytes: done - runStart, DurationMs: time.Since(runStartAt).Milliseconds(), SourceID: d.mostServed(),
		}
	}

	if d.main {
		d.noteRun(result.MissingArticles)
		d.notePaths(resumed)
	}

	if err := d.closeFiles(); err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "close: %v", err)
	}

	if d.main {
		d.e.putProof(d.proof())
	}

	watch.succeeded()

	return &result, nil
}

// mostServed returns the source that supplied the most articles this run,
// or "" when none did.
func (d *download) mostServed() string {
	var (
		best string
		n    int64
	)

	for _, pl := range d.route {
		if c := d.served[pl].Load(); c > n {
			best, n = d.ids[pl], c
		}
	}

	return best
}

// noteRun notes missing articles and articles that came from a source
// other than the first one tried.
func (d *download) noteRun(missing int) {
	if missing > 0 {
		d.notes.Warn("usenet.articles_missing", fmt.Sprintf("%d articles were missing from every usenet source", missing), "count", missing)
	}

	if len(d.route) == 0 {
		return
	}

	from := d.ids[d.route[0]]

	for _, pl := range d.route[1:] {
		if n := d.served[pl].Load(); n > 0 {
			d.notes.Info("usenet.provider_fallback", fmt.Sprintf("%d articles came from another usenet source", n),
				"from", from, "to", d.ids[pl], "articles", n)
		}
	}
}

// beyondRepair returns a failure once a release download has lost more
// article data than its PAR2 recovery volumes could restore, so a release
// taken down from every provider fails in minutes, not after every article
// has been asked for. It returns nil while repair may still succeed, for
// recovery fetches, and when the NZB names no PAR2 files.
func (d *download) beyondRepair(missing, missingBytes, checked int64) error {
	if !d.main || !d.repairKnown || missingBytes <= d.recovery {
		return nil
	}

	d.e.log.Info("usenet release cannot be repaired; stopping early",
		"missing_articles", missing, "missing_bytes", missingBytes, "recovery_bytes", d.recovery, "checked", checked)

	return engine.Fail(pb.FailureClass_FAILURE_CLASS_INCOMPLETE, false,
		"%d of the %d articles checked are missing (%s), more than the release's PAR2 files (%s) can repair",
		missing, checked, humanBytes(missingBytes), humanBytes(d.recovery))
}

// beyondRepairBlocks returns a failure once the articles missing from
// every provider have damaged more PAR2 slices than the release's PAR2
// files can hold recovery slices. Repair restores whole slices, so such a
// release cannot be repaired however few bytes it lacks: with slices of
// two articles every lost article costs a slice twice its size, and with
// slices that do not line up with the articles it costs two.
//
// It is the same stop as beyondRepair, counted in what repair counts in,
// and as careful: blockTally counts a slice only where it is certain that
// verification will find it damaged, and counts as recovery data whatever
// could be. It returns nil when the probe read no recovery set, and
// wherever beyondRepair would not judge either.
func (d *download) beyondRepairBlocks(missing, checked int64) error {
	lost, recovery, beyond := d.blocks.beyond()
	if !beyond {
		return nil
	}

	d.e.log.Info("usenet release cannot be repaired; stopping early",
		"missing_articles", missing, "damaged_blocks", lost, "recovery_blocks", recovery, "checked", checked)

	return engine.Fail(pb.FailureClass_FAILURE_CLASS_INCOMPLETE, false,
		"%d of the %d articles checked are missing and have damaged %d PAR2 blocks, more than the %d recovery blocks the release's PAR2 files can hold",
		missing, checked, lost, recovery)
}

// recoveryCapacity returns the most data PAR2 repair could restore for
// nzb, and whether that figure can be trusted.
//
// Every .par2 file counts, the index too, not only names in the
// name.vol00+01.par2 form: posters also write name.vol-01.par2 and other
// variants. Counting too much only makes the early stop later; counting
// too little would fail a release that repair could finish.
//
// The figure cannot be trusted when the NZB has no PAR2 files, or when any
// file has no extension: obfuscated names can hide recovery data under any
// name, so a release download then fetches every article as before.
func recoveryCapacity(nzb *NZB) (int64, bool) {
	var (
		bytes int64
		par2  bool
	)

	for _, f := range nzb.Files {
		ext := path.Ext(f.Name)
		if ext == "" || ext == "." {
			return 0, false
		}

		if strings.EqualFold(ext, ".par2") {
			par2 = true

			for _, seg := range f.Segments {
				bytes += seg.Bytes
			}
		}
	}

	return bytes, par2
}

// humanBytes renders n like "1.5 GB" for failure details.
func humanBytes(n int64) string {
	const unit = 1000

	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

func (d *download) allPrimariesDown() bool {
	for _, pl := range d.route {
		if !pl.p.Backup && !pl.down() {
			return false
		}
	}

	return true
}

// errDamaged marks an article that arrived but failed its checksum or
// contradicts the NZB. Another provider may hold a good copy.
var errDamaged = errors.New("damaged article")

// diskError marks a local write failure, which no retry can fix.
type diskError struct{ err error }

func (e *diskError) Error() string { return e.err.Error() }

func (e *diskError) Unwrap() error { return e.err }

// write writes one decoded article at its offset: in its file, or, for a
// volume of a RAR set written once, in the files the volume holds.
func (d *download) write(part *Part, it workItem) error {
	if err := d.claimSize(it.file, part.FileSize); err != nil {
		return fmt.Errorf("%w: %w", errDamaged, err)
	}

	off := part.Begin - 1

	if d.direct.holds(it.file) {
		if err := d.writeDirect(it.file, off, part.Data); err != nil {
			return err
		}
	} else {
		f, err := d.file(it.file)
		if err != nil {
			return &diskError{err}
		}

		if _, err := f.WriteAt(part.Data, off); err != nil {
			return &diskError{err}
		}
	}

	if d.probing.Load() {
		d.noteSpan(it, off, int64(len(part.Data)))
	}

	// Hashed from the bytes that were written, by the hasher's own
	// goroutines: the part's memory is theirs too until they are done.
	if d.feeds != nil {
		if fh := d.feeds[it.file]; fh != nil {
			part.retain()
			fh.WroteOwned(off, part.Data, part.Release)
		}
	}

	if d.blocks.wrote(it.file, it.seg, off, int64(len(part.Data)), part.FileSize, it.segment.Bytes) {
		d.blocksGrew.Store(true)
	}

	d.ckpt.markDone(it.file, it.seg, part.FileSize)
	d.doneBytes.Add(it.segment.Bytes)

	return nil
}

// outFile is an open data file. Writers take it with file and give it
// back with their one WriteAt or Truncate, so the lock on the file table is
// never held across a write, and flush knows which files to sync and when
// one may be closed.
type outFile struct {
	f *os.File
	// users counts callers between file and the end of their write.
	users atomic.Int32
	// dirty is set after each write and cleared by the flush that syncs it.
	dirty atomic.Bool
	// done is set, under filesMu, once every article of the file is
	// finished: flush closes the file after syncing it.
	done bool
	// unsent counts the bytes written since the kernel was last asked to
	// start writing the file out, and behind is who to tell when they are
	// many; see writeBehind.
	unsent atomic.Int64
	behind chan<- struct{}
}

// WriteAt writes b at off and gives the file back.
func (o *outFile) WriteAt(b []byte, off int64) (int, error) {
	n, err := o.f.WriteAt(b, off)

	// Dirty only once the data is written, so that the flush clearing the
	// mark syncs after the write. See flush.
	o.dirty.Store(true)

	if o.behind != nil && o.unsent.Add(int64(n)) >= writeBehindBytes {
		select {
		case o.behind <- struct{}{}:
		default:
		}
	}

	o.users.Add(-1)

	return n, err
}

// writeBehindBytes is how much is written to a file before the kernel is
// asked to start writing it out.
const writeBehindBytes = 8 << 20

// writeBehind has the kernel start writing out what the download has
// written, a few megabytes at a time, instead of leaving it all to the
// fsync at the end: on a fast connection that fsync would otherwise find
// most of the release still in memory and wait for all of it, after the
// last article has arrived. Nothing is promised by it. The fsync before
// each checkpoint is what makes data durable, as before; it has less left
// to do.
func (d *download) writeBehind(stop <-chan struct{}) {
	var files []*outFile

	for {
		select {
		case <-stop:
			return
		case <-d.behind:
		}

		// The files are held like a writer holds them, so that none is
		// closed under the call.
		d.filesMu.Lock()
		for _, o := range d.files {
			if o.unsent.Load() >= writeBehindBytes {
				o.users.Add(1)
				files = append(files, o)
			}
		}
		d.filesMu.Unlock()

		for _, o := range files {
			o.unsent.Store(0)
			startWriteback(o.f)
			o.users.Add(-1)
		}

		clear(files)
		files = files[:0]
	}
}

// Truncate sets the file's size and gives the file back.
func (o *outFile) Truncate(size int64) error {
	err := o.f.Truncate(size)

	o.dirty.Store(true)
	o.users.Add(-1)

	return err
}

// file returns file i for one WriteAt or Truncate, opening it if needed.
func (d *download) file(i int) (*outFile, error) {
	d.filesMu.Lock()
	defer d.filesMu.Unlock()

	if o, ok := d.files[i]; ok {
		o.users.Add(1)
		return o, nil
	}

	var (
		f   *os.File
		err error
	)

	if i < 0 {
		// A file of a RAR set written once: made when the set was laid out.
		f, err = d.root.OpenFile(storePath(i), os.O_RDWR, 0)
	} else {
		f, err = d.data.OpenFile(d.nzb.Files[i].Name, os.O_RDWR|os.O_CREATE, 0o644)
	}

	if err != nil {
		return nil, err
	}

	o := &outFile{f: f, behind: d.behind}
	o.users.Add(1)
	d.files[i] = o

	return o, nil
}

// fileDone marks file i as having no articles left to fetch, so the next
// flush closes it.
func (d *download) fileDone(i int) {
	d.filesMu.Lock()
	defer d.filesMu.Unlock()

	if o, ok := d.files[i]; ok {
		o.done = true
	}
}

// truncate sets file i's final size once its articles are fetched, and
// closes it: with files closed as they complete, a release of thousands
// never has them all open at once.
func (d *download) truncate(i int, size int64) error {
	f, err := d.file(i)
	if err != nil {
		return err
	}

	if err := f.Truncate(size); err != nil {
		return err
	}

	d.filesMu.Lock()
	delete(d.files, i)
	d.filesMu.Unlock()

	return f.f.Close()
}

// flush snapshots the checkpoint, fsyncs the files written since the last
// flush, then stores the snapshot. Every segment in the snapshot was
// written, and its file marked dirty, before the snapshot. Either this
// flush finds the mark and syncs the file, or an earlier flush cleared the
// mark and synced after that. So the checkpoint never claims data that is
// not on disk.
//
// The file table is locked only to list the files, never while syncing:
// writers go on during a slow sync.
func (d *download) flush() error {
	d.flushMu.Lock()
	defer d.flushMu.Unlock()

	raw, err := d.ckpt.snapshot()
	if err != nil {
		return err
	}

	var dirty []*outFile

	d.filesMu.Lock()
	for _, o := range d.files {
		if o.dirty.Swap(false) {
			dirty = append(dirty, o)
		}
	}
	d.filesMu.Unlock()

	var failed error

	for _, o := range dirty {
		// After a failure the rest stay dirty for the next flush.
		if failed != nil {
			o.dirty.Store(true)
			continue
		}

		if err := o.f.Sync(); err != nil {
			o.dirty.Store(true)
			failed = err
		}
	}

	if failed != nil {
		return failed
	}

	if err := writeCheckpoint(d.root, d.ckptName, raw); err != nil {
		return err
	}

	return d.closeDone()
}

// closeDone closes the files that have no articles left to fetch and
// nothing unsynced. Only flush calls it, so no sync is running.
func (d *download) closeDone() error {
	d.filesMu.Lock()
	defer d.filesMu.Unlock()

	var first error

	for i, o := range d.files {
		if !o.done || o.users.Load() != 0 || o.dirty.Load() {
			continue
		}

		if err := o.f.Close(); err != nil && first == nil {
			first = err
		}

		delete(d.files, i)
	}

	return first
}

func (d *download) closeFiles() error {
	d.filesMu.Lock()
	defer d.filesMu.Unlock()

	var first error
	for i, o := range d.files {
		if err := o.f.Close(); err != nil && first == nil {
			first = err
		}

		delete(d.files, i)
	}

	return first
}

func (d *download) background(stop <-chan struct{}, progress func(engine.Progress)) {
	pt := time.NewTicker(engine.ProgressInterval)
	defer pt.Stop()

	ct := time.NewTicker(checkpointInterval)
	defer ct.Stop()

	start, startAt := d.doneBytes.Load(), time.Now()
	meter := engine.NewMeter(startAt, start)

	for {
		select {
		case <-stop:
			// A final report, so a download faster than the interval still
			// reaches its end; the speed is this run's average.
			if progress != nil {
				cur := d.doneBytes.Load()
				speed := int64(float64(cur-start) / max(time.Since(startAt).Seconds(), 0.001))
				progress(engine.Progress{Bytes: cur, Total: d.total.Load(), SpeedBps: speed})
			}

			return
		case <-ct.C:
			if err := d.flush(); err != nil {
				d.e.log.Warn("save checkpoint", "err", err)
			}
		case now := <-pt.C:
			cur := d.doneBytes.Load()
			speed := meter.Add(now, cur)

			if progress != nil {
				progress(engine.Progress{Bytes: cur, Total: d.total.Load(), SpeedBps: speed})
			}
		}
	}
}
