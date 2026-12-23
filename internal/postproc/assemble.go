// Package postproc turns what an engine downloaded into complete files:
// PAR2 verification and name restoration, PAR2 repair with recovery
// volumes fetched on demand, then RAR, 7z and ZIP extraction (design 0005).
// It works only inside the job's work directory, through os.Root.
package postproc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// maxIndexBytes bounds one PAR2 index file. Real ones are kilobytes.
const maxIndexBytes = 32 << 20

// sniffBytes is how much of a file's start is read to tell a PAR2 file by
// its content.
const sniffBytes = 1 << 20

// Assembler verifies downloads against their PAR2 recovery set, restores
// obfuscated file names, repairs damaged and missing files, extracts RAR,
// 7z and ZIP archives into extracted/, and then deletes the archives and
// PAR2 files. It implements download.Assembler.
type Assembler struct {
	Log *slog.Logger
	// Fast names the fast paths that are on (internal/fast). Assembly
	// goes by write-once, hash-while-writing, early-extract and rar-fast,
	// and reports par2, which par2.Configure switches for the process.
	// With none on it works as it did in v0.2.2: every file is read to
	// verify it, archives are extracted after verification by the upstream
	// RAR decoder, and a RAR set an earlier run wrote once is first
	// written out as the volume files it would have been.
	Fast fast.Set
	// Fetcher downloads recovery volumes the engine deferred, when repair
	// needs them. Without one, only volumes already on disk are used.
	Fetcher Fetcher
	// RepairMemory bounds the memory PAR2 repair uses; 0 means 256 MiB.
	RepairMemory int64
	// MaxEntries caps files and directories per job's archives; 0 means
	// 10000.
	MaxEntries int
	// Slack is how far archive output may exceed twice the downloaded size;
	// 0 means 1 GiB. Releases are mostly stored uncompressed, so more than
	// that is a decompression bomb.
	Slack int64
	// Extractions bounds archives extracted at once, across every job this
	// Assembler handles, so decoder memory stays within Extractions times
	// the per-archive cap however many downloads finish together; 0 means 2.
	Extractions int

	slotsOnce sync.Once
	slots     chan struct{}

	// follow is extraction started while a download runs; see early.go.
	follow follow

	// repairProgress, if set, is called after each repair pass (tests).
	repairProgress func(done, total int)
}

// Fetcher downloads files an engine deliberately left out of a job, such as
// PAR2 recovery volumes. The usenet engine implements it.
type Fetcher interface {
	// FetchFiles downloads the named files, as listed in the engine
	// result's Deferred, into the job's work directory. The result lists
	// the paths written; MissingArticles counts parts no provider had.
	FetchFiles(ctx context.Context, job engine.Job, names []string) (*engine.Result, error)
}

// proofTaker is a Fetcher that remembers what a download it ran knew
// about its files. The usenet engine is one.
type proofTaker interface {
	TakeProof(dir string) *usenet.Proof
}

// takeProof returns what the download knew about the files in the job's
// work directory, or nil: then every file is read, as after a restart.
func (a *Assembler) takeProof(job engine.Job) *usenet.Proof {
	if t, ok := a.Fetcher.(proofTaker); ok {
		return t.TakeProof(job.Dir)
	}

	return nil
}

// Assemble implements download.Assembler. It can run again on its own
// output: files already renamed are found under their new names, and a
// finished extraction is not repeated.
func (a *Assembler) Assemble(ctx context.Context, job engine.Job, res *engine.Result) (*engine.Result, error) {
	log := a.Log
	if log == nil {
		log = slog.Default()
	}

	log = log.With("download_id", job.ID)

	// Which fast paths this assembly took, and which it gave up, goes on
	// the download's timeline however it ends.
	job.Paths = &engine.Paths{}
	defer func() { job.Paths.Note(job.Notes, log) }()

	// What unpack does not take of an extraction started while the
	// download ran is stopped and deleted, however this ends.
	defer a.dropEarly(job.Dir, log)

	root, err := os.OpenRoot(job.Dir)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "open work dir: %v", err)
	}

	defer func() { _ = root.Close() }()

	// Taken even when it will not be used: it describes the files as the
	// download left them, and no later run may rely on it.
	proof := a.takeProof(job)

	if m, ok := readMarker(root); ok {
		return finish(root, m, log), nil
	}

	dv, err := openDirect(root, proof, log)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "open the rar set written once: %v", err)
	}

	if dv == nil {
		return a.assemble(ctx, root, job, res, proof, nil, log)
	}

	defer dv.close()

	// A set whose volumes' names would mean something else as files is
	// written out before anything is done with it. So is any set when
	// writing once is off: the download that wrote it ran with it on,
	// before the setting was changed, and the rest is done the old way.
	err = dv.usable()
	if err == nil && !a.Fast.Has(fast.WriteOnce) {
		err = errOnceOff
	}

	if err != nil {
		if err := a.writeOut(ctx, job, dv, err, log); err != nil {
			return nil, err
		}

		return a.assemble(ctx, root, job, res, nil, nil, log)
	}

	return a.assemble(ctx, root, job, res, proof, dv, log)
}

// writeOut gives up handling dv as a set written once, for the reason
// given: its volumes become the files they would have been.
func (a *Assembler) writeOut(ctx context.Context, job engine.Job, dv *directView, reason error, log *slog.Logger) error {
	log.Info("extracting the rar set the ordinary way", "reason", reason)

	// Turning the path off is no fallback of this download's.
	if !errors.Is(reason, errOnceOff) {
		job.Paths.GaveUp(fast.WriteOnce.String(), reason.Error())
	}

	if err := dv.materialise(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "write out the rar volumes: %v", err)
	}

	return nil
}

// unpackSet is unpack for a work directory that may hold a RAR set
// written once. When the set turns out not to be what its layout says (an
// error wrapping errNotDirect), its volumes are written out as files,
// under the names they have by now, and unpacked the ordinary way.
// Verification, renaming and repair are behind at that point and were
// done on the volumes' bytes, as the ordinary way does them on files, so
// only what unpacking the set noted is taken back.
func (a *Assembler) unpackSet(
	ctx context.Context, root *os.Root, job engine.Job, files, par2Files []string, dv *directView, repaired []damage, log *slog.Logger,
) (*engine.Result, error) {
	if dv == nil {
		return a.unpack(ctx, root, job, files, par2Files, nil, nil, log)
	}

	notes := job.Notes
	job.Notes = &engine.Notes{}

	out, err := a.unpack(ctx, root, job, files, par2Files, dv, repaired, log)
	if !errors.Is(err, errNotDirect) {
		notes.Append(job.Notes.Drain())
		return out, err
	}

	job.Notes = notes

	if err := a.writeOut(ctx, job, dv, err, log); err != nil {
		return nil, err
	}

	return a.unpack(ctx, root, job, files, par2Files, nil, nil, log)
}

// assemble is Assemble once the work directory is open. dv is the RAR
// set the download wrote once, or nil.
func (a *Assembler) assemble(
	ctx context.Context, root *os.Root, job engine.Job, res *engine.Result, proof *usenet.Proof, dv *directView, log *slog.Logger,
) (*engine.Result, error) {
	files, err := listFiles(root, res)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "list files: %v", err)
	}

	files = dv.with(files)
	index, volumes, data := sortFiles(root, files)
	par2Files := slices.Concat(index, volumes)

	// A release whose every PAR2 file carries recovery slices is described
	// by any of them: the smallest stands in for the index.
	if len(index) == 0 && len(volumes) > 0 {
		index = []string{smallest(root, volumes)}
	}

	if len(index) == 0 {
		if err := withoutPar2(res); err != nil {
			return nil, err
		}

		return a.unpackSet(ctx, root, job, files, par2Files, dv, nil, log)
	}

	p, set, err := readSet(root, index)
	if err != nil {
		log.Warn("cannot read PAR2 index", "err", err)

		if err := withoutPar2(res); err != nil {
			return nil, err
		}

		return a.unpackSet(ctx, root, job, files, par2Files, dv, nil, log)
	}

	dir := path.Dir(index[0])
	targets := map[*par2.File]string{}
	used := map[string]bool{}

	for i, f := range set.Files {
		targets[f] = path.Join(dir, uniqueTarget(usenet.SafeName(f.Name, i), used))
	}

	// Every protected file is hashed in full, even with no articles missing.
	// A yEnc CRC is optional, and only proves an article arrived as its
	// poster encoded it, not that it holds the data the PAR2 set describes.
	//
	// What the download hashed while it wrote the files counts as read: see
	// par2.Hasher for what that proves.
	var hasher *par2.Hasher
	if proof != nil && a.Fast.Has(fast.HashWhileWriting) {
		hasher = proof.Hasher
	}

	a.notePAR2(job, hasher != nil)

	rep, err := par2.Verify(ctx, dv.fsys(root), set, data, par2.VerifyOptions{
		Target: func(f *par2.File) string { return targets[f] },
		Hasher: hasher,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "verify: %v", err)
	}

	renamed := a.restoreNames(root, dv, rep, targets, log)
	if len(renamed) > 0 {
		job.Notes.Info("name.restored", fmt.Sprintf("Restored %d obfuscated file names from PAR2", len(renamed)), "count", len(renamed))
	}

	current := make([]string, 0, len(files))
	for _, f := range files {
		if to, ok := renamed[f]; ok {
			f = to
		}

		current = append(current, f)
	}

	if rep.Complete() {
		log.Info("par2 verification passed", "files", len(rep.Files), "renamed", len(renamed))
		job.Notes.Info("par2.verified", fmt.Sprintf("PAR2 verified %d files", len(rep.Files)), "files", len(rep.Files))
		return a.unpackSet(ctx, root, job, current, par2Files, dv, nil, log)
	}

	// Repair works on the files where they are now.
	for i, r := range rep.Files {
		if to, ok := renamed[r.Found]; ok {
			rep.Files[i].Found = to
		}
	}

	r := &repair{
		a: a, job: job, res: res, root: root, parser: p, set: set, rep: rep,
		targets: targets, volumes: volumes, log: log,
	}

	// Volumes written once are repaired where their bytes are.
	if dv != nil {
		r.open = dv.repairOpen
	}

	if err := r.run(ctx); err != nil {
		return nil, err
	}

	// Repair may have created files and fetched volumes; list them afresh.
	files, err = listFiles(root, res)
	if err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "list files: %v", err)
	}

	files = dv.with(files)
	index, volumes, _ = sortFiles(root, files)

	return a.unpackSet(ctx, root, job, files, slices.Concat(index, volumes), dv, repairedSlices(rep, set.SliceSize), log)
}

// errOnceOff is why a RAR set written once is written out as volume files
// when the write-once fast path is off.
var errOnceOff = errors.New("writing once is turned off")

// notePAR2 records the fast paths verification and repair of this job
// run on. hashed says the download's own hashing stands in for reading
// the files.
func (a *Assembler) notePAR2(job engine.Job, hashed bool) {
	sel := par2.Current()

	if a.Fast.Has(fast.PAR2) {
		job.Paths.Used(fast.PAR2.String(), fmt.Sprintf("%s, md5 x%d", sel.Kernel, sel.MD5Lanes))
	}

	for _, name := range sel.Failed {
		job.Paths.Failed(fast.PAR2.String(), fmt.Sprintf("kernel %s failed its self-test", name))
	}

	switch {
	case hashed:
		job.Paths.Used(fast.HashWhileWriting.String(), "")
	case a.Fast.Has(fast.HashWhileWriting) && sel.HasherOK:
		// The download did not hash, or what it hashed is gone with the
		// process that ran it.
		job.Paths.GaveUp(fast.HashWhileWriting.String(), "the download left no hashes; the files are read to verify them")
	}
}

// sortFiles sorts the downloaded files into PAR2 index files, PAR2
// recovery volumes and the rest. A PAR2 file is known by its name or by
// its content: obfuscated posts name them like any other file.
func sortFiles(root *os.Root, files []string) (index, volumes, data []string) {
	for _, f := range files {
		switch {
		case par2.IsVolume(f):
			// Recovery volumes are only fetched for repair.
			volumes = append(volumes, f)
		case strings.EqualFold(path.Ext(f), ".par2"):
			index = append(index, f)
		default:
			switch sniff(root, f) {
			case par2.Volume:
				volumes = append(volumes, f)
			case par2.Index:
				index = append(index, f)
			default:
				data = append(data, f)
			}
		}
	}

	return index, volumes, data
}

// sniff reads the start of a file to tell whether it is a PAR2 file.
func sniff(root *os.Root, name string) par2.Kind {
	f, err := root.Open(name)
	if err != nil {
		return par2.NotPAR2
	}

	defer func() { _ = f.Close() }()

	head := make([]byte, 64)

	n, _ := io.ReadFull(f, head)
	if !par2.IsPAR2(head[:n]) {
		return par2.NotPAR2
	}

	// Only now the megabyte that says which kind it is.
	rest, _ := io.ReadAll(io.LimitReader(f, sniffBytes-int64(n)))

	return par2.Sniff(append(head[:n], rest...))
}

// smallest returns the smallest of the named files.
func smallest(root *os.Root, names []string) string {
	best, size := names[0], int64(-1)

	for _, name := range names {
		fi, err := root.Stat(name)
		if err != nil {
			continue
		}

		if size < 0 || fi.Size() < size {
			best, size = name, fi.Size()
		}
	}

	return best
}

// withoutPar2 decides a release that has no usable PAR2 index: it can
// only pass when nothing is missing.
func withoutPar2(res *engine.Result) error {
	if res.MissingArticles > 0 {
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_INCOMPLETE, false,
			"%d articles missing and the release has no usable PAR2 files to repair them", res.MissingArticles)
	}

	return nil
}

// restoreNames renames files found under another name to their recovery-set
// name, when that name is free. It returns old path to new path. A volume
// of a set written once has no file to rename: it is known by the new
// name from then on.
func (a *Assembler) restoreNames(
	root *os.Root, dv *directView, rep *par2.Report, targets map[*par2.File]string, log *slog.Logger,
) map[string]string {
	renamed := map[string]string{}

	for _, r := range rep.Files {
		to := targets[r.File]
		if r.Found == "" || r.Found == to {
			continue
		}

		// Indexers often post readable names for a set whose PAR2 was made
		// from obfuscated files. Only trade an obfuscated name for a better one.
		if !looksObfuscated(r.Found) || looksObfuscated(to) {
			log.Debug("keeping downloaded file name", "file", r.Found, "par2_name", to)
			continue
		}

		if _, err := root.Lstat(to); err == nil {
			log.Warn("not restoring file name: the name is taken", "from", r.Found, "to", to)
			continue
		}

		if _, taken := dv.volume(to); taken {
			log.Warn("not restoring file name: the name is taken", "from", r.Found, "to", to)
			continue
		}

		if n, ok := dv.volume(r.Found); ok {
			dv.names[n] = to
		} else if err := root.Rename(r.Found, to); err != nil {
			log.Warn("restore file name", "from", r.Found, "to", to, "err", err)
			continue
		}

		dv.renamed(r.Found, to)

		log.Info("restored file name from par2", "from", r.Found, "to", to)
		renamed[r.Found] = to
	}

	return renamed
}

// listFiles returns the regular files in the directories that hold the
// result's files, so names changed by an earlier run are still seen. Paths
// are relative to the work directory, sorted.
func listFiles(root *os.Root, res *engine.Result) ([]string, error) {
	dirs := map[string]bool{}
	for _, f := range res.Files {
		dirs[path.Dir(filepath.ToSlash(f.Path))] = true
	}

	var out []string

	for d := range dirs {
		entries, err := fs.ReadDir(root.FS(), d)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, err
		}

		for _, e := range entries {
			if e.Type().IsRegular() {
				out = append(out, path.Join(d, e.Name()))
			}
		}
	}

	slices.Sort(out)

	return out, nil
}

// readSet parses the index files. The parser is returned so repair can add
// volumes to it.
func readSet(root *os.Root, index []string) (*par2.Parser, *par2.Set, error) {
	p := par2.NewParser()

	for _, name := range index {
		f, err := root.Open(name)
		if err != nil {
			return nil, nil, err
		}

		err = p.Read(io.LimitReader(f, maxIndexBytes))
		_ = f.Close()

		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
	}

	set, err := p.Set()

	return p, set, err
}

// uniqueTarget keeps two recovery-set files from claiming the same
// sanitised name.
func uniqueTarget(name string, used map[string]bool) string {
	key := strings.ToLower(name)
	if !used[key] {
		used[key] = true
		return name
	}

	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)

	for i := 1; ; i++ {
		cand := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if k := strings.ToLower(cand); !used[k] {
			used[k] = true
			return cand
		}
	}
}
