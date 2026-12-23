package postproc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
)

// Extraction ahead of the download's end.
//
// A release whose RAR set is compressed is extracted the ordinary way:
// its volumes are downloaded as files, verified, then decoded. Decoding is
// the longest of the three and needs nothing the first two have not
// already put on disk volume by volume, so it starts while the download
// runs (the engine's usenet.Follower) and follows it: each volume is
// opened once every article of it is written.
//
// That is a guess. A complete volume is not a verified one, and nothing
// here verifies it. The guess is settled where extraction always was, in
// unpack, which is reached only after verification:
//
//   - verification passed without repair, and the archive, its volumes
//     and the limits are the ones the ordinary way would use: the bytes
//     this run read are the bytes verification proved (a file is not
//     written to again once its last article is in), so its output is the
//     ordinary output, and is moved into place instead of made again;
//   - anything else, such as a repair, a renamed volume, a failed or
//     unfinished run, another archive ahead of this one: the output is
//     deleted and extraction runs the ordinary way from the start.
//
// So a damaged volume costs the work done on the guess, never a wrong
// file. The output is kept in earlyDir until it is adopted.

const (
	// earlyDir holds what a run ahead of the download's end extracts.
	earlyDir = "extracted.early"
	// followPoll is how often a volume not yet complete is looked at again.
	followPoll = 5 * time.Millisecond
)

var (
	errEarlyDropped  = errors.New("download ended without the volume")
	errEarlyBusy     = errors.New("another download is being extracted ahead")
	errEarlyNotReady = errors.New("volume is not as long as its articles say")
)

// follow is the Assembler's state for extraction ahead of the download's
// end.
type follow struct {
	mu   sync.Mutex
	runs map[string]*earlyRun
	// active counts runs holding an extraction slot. One at a time: with
	// the default of two slots, one is always left for a finished download.
	active int
}

// earlyRun is one download's extraction ahead of its end.
type earlyRun struct {
	cancel context.CancelFunc
	// done is closed when the run is over. The fields below are set by
	// then and not read before.
	done chan struct{}

	archive string
	volumes []string
	x       *extractor
	// granted is the output budget the run was given, in all.
	granted int64
	err     error
}

// Follow implements usenet.Follower: it starts extracting the release's
// RAR set, if it has exactly one archive and that is a RAR set with a
// name of its own.
//
// It does nothing unless the early-extract fast path is on: extraction
// then starts after verification, as it always did.
func (a *Assembler) Follow(w *usenet.Watch) {
	if !a.Fast.Has(fast.EarlyExtract) {
		return
	}

	first, ok := earlyArchive(w.Files())
	if !ok {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	run := &earlyRun{cancel: cancel, done: make(chan struct{}), archive: first}

	a.follow.mu.Lock()

	if a.follow.runs == nil {
		a.follow.runs = map[string]*earlyRun{}
	}

	old := a.follow.runs[w.Dir()]
	a.follow.runs[w.Dir()] = run

	a.follow.mu.Unlock()

	log := a.Log
	if log == nil {
		log = slog.Default()
	}

	go func() {
		defer close(run.done)
		defer cancel()

		// A run left by a download of the same job that never reached
		// assembly.
		if old != nil {
			old.cancel()
			<-old.done
		}

		run.err = a.extractEarly(ctx, w, run, log)
		if run.err == nil && ctx.Err() == nil {
			return
		}

		if run.err == nil {
			run.err = ctx.Err()
		}

		log.Debug("extraction ahead of the download given up", "archive", first, "err", run.err)
		removeEarly(w.Dir(), log)
	}()

	// A download that fails or is cancelled is never assembled.
	go func() {
		select {
		case <-w.Done():
			if !w.Succeeded() {
				cancel()
			}
		case <-run.done:
		}
	}()
}

// earlyArchive returns the first volume of the release's RAR set, when
// the files hold one archive and no more. The name must not look
// obfuscated: such a file may be renamed after verification, which this
// run would be in the way of.
func earlyArchive(files []string) (string, bool) {
	var first []string

	for _, f := range files {
		base := path.Base(f)

		switch {
		case reRarPart.MatchString(base):
			if n, _ := strconv.Atoi(reRarPart.FindStringSubmatch(base)[1]); n == 1 {
				first = append(first, f)
			}
		case reRar.MatchString(base):
			first = append(first, f)
		case re7zSplit.MatchString(base), re7z.MatchString(base), reZip.MatchString(base), reRawSplit.MatchString(base):
			return "", false
		}
	}

	if len(first) != 1 || looksObfuscated(first[0]) {
		return "", false
	}

	return first[0], true
}

// extractEarly extracts the archive into earlyDir, reading each volume
// when the download has written all of it.
func (a *Assembler) extractEarly(ctx context.Context, w *usenet.Watch, run *earlyRun, log *slog.Logger) error {
	root, err := os.OpenRoot(w.Dir())
	if err != nil {
		return err
	}

	defer func() { _ = root.Close() }()

	if err := root.RemoveAll(earlyDir); err != nil {
		return err
	}

	// Entries and names are counted as the ordinary way counts them from
	// its first archive. The budget grows with the volumes read: twice
	// their size, and the slack. The ordinary way allows at least that.
	x := &extractor{
		ctx:     ctx,
		root:    root,
		log:     log,
		files:   w.Files(),
		budget:  a.slack(),
		entries: a.maxEntries(),
		used:    map[string]bool{},
		out:     earlyDir,
		fastRAR: a.Fast.Has(fast.RARFast),
	}
	run.x, run.granted = x, x.budget

	vols := &followFS{ctx: ctx, w: w, root: root, seen: map[string]bool{}}
	vols.grant = func(size int64) {
		x.budget += 2 * size
		run.granted += 2 * size
	}
	x.fsys = vols

	// Nothing is decoded, and no memory taken for it, before the first
	// volume is there and is a RAR file.
	first, err := vols.Open(run.archive)
	if err != nil {
		return err
	}

	_ = first.Close()

	if !hasMagic(vols, run.archive, kindRAR) {
		return fmt.Errorf("%s is not a rar file", path.Base(run.archive))
	}

	release, err := a.earlySlot()
	if err != nil {
		return err
	}

	defer release()

	log.Info("extracting while the download runs", "archive", run.archive)

	run.volumes, err = x.rar(run.archive)

	return err
}

// earlySlot takes an extraction slot if one is free and no other run
// ahead of a download holds one. It never waits: a download that has
// finished comes first.
func (a *Assembler) earlySlot() (func(), error) {
	a.slotsOnce.Do(func() { a.slots = make(chan struct{}, a.extractions()) })

	a.follow.mu.Lock()
	defer a.follow.mu.Unlock()

	if a.follow.active > 0 {
		return nil, errEarlyBusy
	}

	select {
	case a.slots <- struct{}{}:
	default:
		return nil, errEarlyBusy
	}

	a.follow.active++

	return func() {
		<-a.slots

		a.follow.mu.Lock()
		a.follow.active--
		a.follow.mu.Unlock()
	}, nil
}

// removeEarly deletes earlyDir in the work directory dir.
func removeEarly(dir string, log *slog.Logger) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}

	defer func() { _ = root.Close() }()

	if err := root.RemoveAll(earlyDir); err != nil {
		log.Warn("remove output extracted ahead of the download", "err", err)
	}
}

// takeEarly returns the run ahead of the download in dir, if there is
// one, and forgets it.
func (a *Assembler) takeEarly(dir string) *earlyRun {
	a.follow.mu.Lock()
	defer a.follow.mu.Unlock()

	run := a.follow.runs[dir]
	delete(a.follow.runs, dir)

	return run
}

// dropEarly stops the run ahead of the download in dir, if unpack did not
// take it, and deletes its output. Assemble calls it on its way out, so
// nothing of a guess outlives the assembly it was made for.
func (a *Assembler) dropEarly(dir string, log *slog.Logger) {
	if run := a.takeEarly(dir); run != nil {
		run.drop(dir, log)
	}
}

// drop stops the run and deletes its output.
func (r *earlyRun) drop(dir string, log *slog.Logger) {
	r.cancel()
	<-r.done
	removeEarly(dir, log)
}

// adopt settles the guess: it waits for the run, and if its output is
// what x would now make of archives' first archive, moves it into
// extractDir and gives x the run's count of names, entries and bytes. It
// returns the volumes the run read, or nil after deleting its output.
// data are the job's files as they are now.
func (r *earlyRun) adopt(ctx context.Context, x *extractor, archives []archive, data []string, dir string) []string {
	select {
	case <-r.done:
	case <-ctx.Done():
	}

	why := ""

	switch {
	case ctx.Err() != nil:
		why = "cancelled"
	case r.err != nil:
		why = r.err.Error()
	case len(archives) == 0 || archives[0].kind != kindRAR || archives[0].name != r.archive:
		why = "not the first archive of the release"
	case slices.ContainsFunc(r.volumes, func(v string) bool { return !slices.Contains(data, v) }):
		why = "a volume was renamed or is gone"
	case r.granted-r.x.budget > x.budget:
		why = "more output than the release may have"
	case len(x.used) > 0 || len(x.written) > 0:
		why = "not the first to write output"
	}

	if why == "" {
		if err := x.root.Rename(earlyDir, extractDir); err != nil {
			why = err.Error()
		}
	}

	if why != "" {
		x.log.Info("not using what was extracted while downloading", "archive", r.archive, "reason", why)
		x.paths.GaveUp(fast.EarlyExtract.String(), why)
		r.drop(dir, x.log)

		return nil
	}

	if r.x.fastRAR {
		x.paths.Used(fast.RARFast.String(), "")
	}

	x.budget -= r.granted - r.x.budget
	x.entries, x.used, x.written, x.skipped = r.x.entries, r.x.used, r.x.written, r.x.skipped

	return r.volumes
}

// followFS serves the files of a running download. Open waits until the
// download has written every article of the file.
type followFS struct {
	ctx  context.Context
	w    *usenet.Watch
	root *os.Root
	// grant is told the size of each file the first time it is opened.
	grant func(size int64)
	seen  map[string]bool
}

// Open implements fs.FS.
func (f *followFS) Open(name string) (fs.File, error) {
	if !slices.Contains(f.w.Files(), name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}

	size, err := f.wait(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}

	file, err := f.root.Open(name)
	if err != nil {
		return nil, err
	}

	// The download cuts a file to this size when it ends. One that is not
	// this long already is not read ahead of that.
	if fi, err := file.Stat(); err != nil || fi.Size() != size {
		_ = file.Close()
		return nil, &fs.PathError{Op: "open", Path: name, Err: errEarlyNotReady}
	}

	if !f.seen[name] {
		f.seen[name] = true
		f.grant(size)
	}

	return file, nil
}

// wait returns the size of the named file once the download has written
// all of it. A file the download ends without is not waited for further.
func (f *followFS) wait(name string) (int64, error) {
	tick := time.NewTicker(followPoll)
	defer tick.Stop()

	for {
		if size, ok := f.w.Written(name); ok {
			return size, nil
		}

		select {
		case <-f.ctx.Done():
			return 0, f.ctx.Err()
		case <-f.w.Done():
			if size, ok := f.w.Written(name); ok {
				return size, nil
			}

			return 0, errEarlyDropped
		case <-tick.C:
		}
	}
}
