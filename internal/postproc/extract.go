package postproc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

const (
	// extractDir holds archive contents inside the work directory.
	extractDir = "extracted"
	// markerFile records a finished extraction, so a rerun after a crash
	// during clean-up does not look for archives it already deleted.
	markerFile = "extract.json"
	// maxDictBytes caps the decoder memory one archive may ask for. RAR5
	// defaults to 32 MiB, 7-Zip's ultra preset to 64 MiB for LZMA2 and
	// 192 MiB for PPMd; the formats allow 4 GiB and more, which would let one
	// release exhaust memory. Most releases are stored and need none.
	maxDictBytes = 256 << 20
	// maxDepth bounds directory nesting inside an archive.
	maxDepth = 32

	defaultMaxEntries  = 10000
	defaultSlack       = 1 << 30
	defaultExtractions = 2
)

var (
	errBudget    = errors.New("archive output exceeds the limit")
	errEntries   = errors.New("archive has too many entries")
	errEncrypted = errors.New("archive is password protected")
)

// diskError marks a failure writing output, which is worth retrying.
type diskError struct{ err error }

func (e diskError) Error() string { return e.err.Error() }
func (e diskError) Unwrap() error { return e.err }

type kind int

const (
	kindRAR kind = iota
	kind7z
	kindZIP
)

func (k kind) String() string {
	switch k {
	case kindRAR:
		return "rar"
	case kind7z:
		return "7z"
	default:
		return "zip"
	}
}

// archive is one archive to extract, named by its first volume.
type archive struct {
	kind kind
	name string
}

var (
	reRarPart = regexp.MustCompile(`(?i)\.part(\d+)\.rar$`)
	reRar     = regexp.MustCompile(`(?i)\.rar$`)
	re7zSplit = regexp.MustCompile(`(?i)\.7z\.(\d+)$`)
	re7z      = regexp.MustCompile(`(?i)\.7z$`)
	reZip     = regexp.MustCompile(`(?i)\.zip$`)

	magicRAR = []byte("Rar!\x1a\x07")
	magic7z  = []byte("7z\xbc\xaf\x27\x1c")
	magicZIP = []byte("PK\x03\x04")
)

// findArchives returns the first volume of each archive among files, by
// name, confirmed by the file's signature. Later volumes are found by the
// readers.
func findArchives(fsys fs.FS, files []string, log *slog.Logger) []archive {
	var out []archive

	for _, f := range files {
		base := path.Base(f)

		var k kind

		switch {
		case reRarPart.MatchString(base):
			if n, _ := strconv.Atoi(reRarPart.FindStringSubmatch(base)[1]); n != 1 {
				continue
			}

			k = kindRAR
		case reRar.MatchString(base):
			k = kindRAR
		case re7zSplit.MatchString(base):
			if n, _ := strconv.Atoi(re7zSplit.FindStringSubmatch(base)[1]); n != 1 {
				continue
			}

			k = kind7z
		case re7z.MatchString(base):
			k = kind7z
		case reZip.MatchString(base):
			k = kindZIP
		default:
			continue
		}

		if !hasMagic(fsys, f, k) {
			log.Warn("not extracting: file does not look like its extension says", "file", f, "kind", k)
			continue
		}

		out = append(out, archive{kind: k, name: f})
	}

	return out
}

func hasMagic(fsys fs.FS, name string, k kind) bool {
	f, err := fsys.Open(name)
	if err != nil {
		return false
	}

	defer func() { _ = f.Close() }()

	head := make([]byte, 8)
	n, _ := io.ReadFull(f, head)
	head = head[:n]

	switch k {
	case kindRAR:
		return bytes.HasPrefix(head, magicRAR)
	case kind7z:
		return bytes.HasPrefix(head, magic7z)
	default:
		return bytes.HasPrefix(head, magicZIP)
	}
}

// extractor writes archive entries under extractDir within the limits of
// one job.
type extractor struct {
	ctx  context.Context
	root *os.Root
	// fsys is where archives are read from: the work directory, with the
	// volumes of a set written once in it as files.
	fsys fs.FS
	log  *slog.Logger
	// files are the job's data files, where multi-volume archives find
	// their volumes.
	files   []string
	budget  int64
	entries int
	used    map[string]bool
	written []string
	// joined lists the files joinSplits created in this run.
	joined  []string
	skipped int
	// out, if set, is the directory entries are written to in place of
	// extractDir, under the paths they would have there (see early.go).
	out string
	// fastRAR makes RAR archives be read by the in-tree decoder in place
	// of the upstream one (the rar-fast fast path), and paths, which may
	// be nil, is told when one was.
	fastRAR bool
	paths   *engine.Paths
}

// onDisk returns where the entry with the path p under extractDir is
// written.
func (x *extractor) onDisk(p string) string {
	if x.out == "" {
		return p
	}

	return x.out + p[len(extractDir):]
}

// discard removes what this run wrote, after a failure: everything under
// extractDir and the files joined from splits. A failed job is kept on
// disk for RetryDownload, which extracts again from the download, so its
// partial output would only hold space; a hostile release could otherwise
// leave up to its whole output budget behind each time.
func (x *extractor) discard() {
	if err := x.root.RemoveAll(extractDir); err != nil {
		x.log.Warn("remove output of failed extraction", "err", err)
	}

	for _, f := range x.joined {
		if err := x.root.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			x.log.Warn("remove joined file of failed extraction", "file", f, "err", err)
		}
	}
}

// entryPath maps an archive entry name to a path under extractDir. Every
// component is sanitised like an NZB file name; ".." is refused.
func entryPath(name string) (string, bool) {
	name = strings.ReplaceAll(name, "\\", "/")

	parts := []string{extractDir}
	for _, c := range strings.Split(name, "/") {
		switch c {
		case "", ".":
			continue
		case "..":
			return "", false
		}

		parts = append(parts, usenet.SafeName(c, len(parts)))
	}

	if len(parts) == 1 || len(parts) > maxDepth+1 {
		return "", false
	}

	return path.Join(parts...), true
}

// count spends one entry of the job's limit. Every entry an archive lists
// counts, including links and other entries that are skipped.
func (x *extractor) count() error {
	x.entries--
	if x.entries < 0 {
		return errEntries
	}

	return nil
}

// skip records an entry that is not a regular file or directory, such as a
// link, which is never created.
func (x *extractor) skip(name, why string) {
	x.skipped++
	x.log.Warn("skipping archive entry", "entry", name, "reason", why)
}

func (x *extractor) mkdir(name string) error {
	p, ok := entryPath(name)
	if !ok {
		x.skip(name, "unsafe path")
		return nil
	}

	if err := x.root.MkdirAll(x.onDisk(p), 0o750); err != nil {
		return diskError{err}
	}

	return nil
}

// create writes one regular file from r. A name used twice, or two names
// that differ only in case, get a numbered suffix.
func (x *extractor) create(name string, r io.Reader) error {
	p, ok := entryPath(name)
	if !ok {
		x.skip(name, "unsafe path")
		return nil
	}

	p = uniqueTarget(p, x.used)
	at := x.onDisk(p)

	if err := x.root.MkdirAll(path.Dir(at), 0o750); err != nil {
		return diskError{err}
	}

	f, err := x.root.OpenFile(at, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return diskError{err}
	}

	_, err = io.Copy(&budgetWriter{x: x, w: f}, r)
	if cerr := f.Close(); err == nil && cerr != nil {
		err = diskError{cerr}
	}

	if err != nil {
		_ = x.root.Remove(at)
		return err
	}

	x.written = append(x.written, p)

	return nil
}

// budgetWriter stops an archive from writing more than the job allows and
// stops copying when the job is cancelled.
type budgetWriter struct {
	x *extractor
	w io.Writer
}

func (b *budgetWriter) Write(p []byte) (int, error) {
	if err := b.x.ctx.Err(); err != nil {
		return 0, err
	}

	if int64(len(p)) > b.x.budget {
		return 0, errBudget
	}

	n, err := b.w.Write(p)
	b.x.budget -= int64(n)

	if err != nil {
		return n, diskError{err}
	}

	return n, nil
}

// marker is written once extraction has finished, before clean-up.
type marker struct {
	// Remove lists archive volumes and PAR2 files to delete.
	Remove []string `json:"remove"`
	// Files is the assembled output.
	Files []string `json:"files"`
}

func readMarker(root *os.Root) (*marker, bool) {
	raw, err := fs.ReadFile(root.FS(), markerFile)
	if err != nil {
		return nil, false
	}

	var m marker
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}

	return &m, true
}

func writeMarker(root *os.Root, m *marker) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}

	tmp := markerFile + ".tmp"
	if err := root.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}

	return root.Rename(tmp, markerFile)
}

// unpack extracts the archives among files into extractDir, then deletes
// the archives and par2 files. It returns the assembled result: extracted
// files plus downloaded files that were neither archives nor PAR2.
//
// dv is the RAR set the download wrote once, or nil. Its files are
// checked against the RAR checksums and linked into extractDir instead of
// extracted; repaired, when not nil, says PAR2 repair has run and what it
// rebuilt.
func (a *Assembler) unpack(
	ctx context.Context, root *os.Root, job engine.Job, files, par2Files []string, dv *directView, repaired []damage, log *slog.Logger,
) (*engine.Result, error) {
	if dv != nil {
		// A set laid out around volumes that could not be read is made
		// whole first, now that PAR2 has had its say on every volume.
		partial := dv.set.Mapping.Partial

		dv.forget(repaired)

		err := dv.complete(ctx, log)
		if err == nil && partial {
			log.Info("laid out the rar volumes that were staged", "volumes", len(dv.set.Volumes), "files", len(dv.set.Files))
		}

		if err == nil {
			err = dv.prove(ctx)
		}

		if err == nil {
			log.Debug("checked the rar set against its checksums", "read_bytes", dv.reread)
		}

		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}

			if errors.Is(err, errNotDirect) {
				return nil, err
			}

			return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "check the rar set written once: %v", err)
		}
	}

	var data []string
	for _, f := range files {
		if !slices.Contains(par2Files, f) {
			data = append(data, f)
		}
	}

	var input int64
	for _, f := range data {
		if size, ok := dv.size(root, f); ok {
			input += size
		}
	}

	// What was extracted while the download ran is a guess that only a
	// set verified as downloaded bears out; see early.go.
	early := a.takeEarly(job.Dir)
	if early != nil && (dv != nil || repaired != nil) {
		early.drop(job.Dir, log)
		early = nil
	}

	// A guess left by a run of the agent that did not get this far.
	if early == nil {
		if err := root.RemoveAll(earlyDir); err != nil {
			return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "clear %s: %v", earlyDir, err)
		}
	}

	if err := root.RemoveAll(extractDir); err != nil {
		return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "clear %s: %v", extractDir, err)
	}

	// Joining a split spends its size of the budget and extracting a
	// joined archive about as much again, which 2×input covers.
	x := &extractor{
		ctx:     ctx,
		root:    root,
		fsys:    dv.fsys(root),
		log:     log,
		budget:  2*input + a.slack(),
		entries: a.maxEntries(),
		used:    map[string]bool{},
		fastRAR: a.Fast.Has(fast.RARFast),
		paths:   job.Paths,
	}

	done := false
	defer func() {
		if !done {
			x.discard()
		}
	}()

	data, pieces, err := x.joinSplits(data)
	if err != nil {
		if early != nil {
			early.drop(job.Dir, log)
		}

		return nil, classifyJoin(ctx, err)
	}

	if len(pieces) > 0 {
		job.Notes.Info("split.joined", fmt.Sprintf("Joined %d split pieces", len(pieces)), "pieces", len(pieces))
	}

	x.files = data
	archives := findArchives(x.fsys, data, log)

	remove := slices.Concat(par2Files, pieces)

	var ahead []string
	if early != nil {
		ahead = early.adopt(ctx, x, archives, data, job.Dir)
	}

	if ahead != nil {
		job.Paths.Used(fast.EarlyExtract.String(), "")
	}

	for i, arc := range archives {
		var (
			volumes []string
			err     error
		)

		switch _, direct := dv.volume(arc.name); {
		case i == 0 && ahead != nil:
			volumes = ahead
		case direct && arc.kind == kindRAR:
			if volumes, err = x.rarDirect(dv, arc.name); err == nil {
				job.Paths.Used(fast.WriteOnce.String(), "")
			}
		default:
			volumes, err = a.extractOne(ctx, x, arc, log)
		}

		if errors.Is(err, errNotDirect) {
			return nil, err
		}

		if err != nil {
			return nil, classify(ctx, arc, err)
		}

		log.Info("extracted archive", "archive", arc.name, "kind", arc.kind, "volumes", len(volumes))
		job.Notes.Info("extract.done", fmt.Sprintf("Extracted %s (%s, %d volumes)", path.Base(arc.name), arc.kind, len(volumes)),
			"archive", path.Base(arc.name), "kind", arc.kind, "volumes", len(volumes))
		remove = append(remove, volumes...)
	}

	if dv != nil {
		// A set no archive of the release led to is not extracted the
		// ordinary way either; what becomes of it then is not for this
		// path to decide.
		if !dv.done {
			return nil, notDirect("no archive of the release is the set written once")
		}

		dv.close()
		remove = append(remove, dv.leftovers()...)
	}

	m := &marker{Remove: remove}
	for _, f := range data {
		if !slices.Contains(remove, f) {
			m.Files = append(m.Files, f)
		}
	}

	m.Files = append(m.Files, x.written...)
	m.Files = nameMainFile(root, m.Files, job.Title, log, job.Notes)

	if len(archives) > 0 || len(remove) > 0 {
		if err := writeMarker(root, m); err != nil {
			return nil, engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "record extraction: %v", err)
		}
	}

	done = true

	if x.skipped > 0 {
		log.Warn("archives had entries that were not extracted", "entries", x.skipped)
		job.Notes.Warn("extract.entries_skipped", fmt.Sprintf("%d archive entries were not extracted (unsafe names or links)", x.skipped),
			"count", x.skipped)
	}

	return finish(root, m, log), nil
}

// extractOne extracts arc while holding an extraction slot.
func (a *Assembler) extractOne(ctx context.Context, x *extractor, arc archive, log *slog.Logger) ([]string, error) {
	release, err := a.extractSlot(ctx, log)
	if err != nil {
		return nil, err
	}

	defer release()

	return x.extract(arc)
}

// extractSlot waits until fewer than Extractions archives are being
// extracted, across every job, and returns the func that frees the slot.
func (a *Assembler) extractSlot(ctx context.Context, log *slog.Logger) (func(), error) {
	a.slotsOnce.Do(func() { a.slots = make(chan struct{}, a.extractions()) })

	select {
	case a.slots <- struct{}{}:
		return func() { <-a.slots }, nil
	default:
	}

	log.Info("waiting for other downloads to finish extracting")

	select {
	case a.slots <- struct{}{}:
		return func() { <-a.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (x *extractor) extract(arc archive) ([]string, error) {
	switch arc.kind {
	case kindRAR:
		return x.rar(arc.name)
	case kind7z:
		return x.sevenZip(arc.name)
	default:
		return x.zip(arc.name)
	}
}

// finish deletes what m says to remove and lists the output that remains.
func finish(root *os.Root, m *marker, log *slog.Logger) *engine.Result {
	for _, f := range m.Remove {
		if err := root.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("remove after extraction", "file", f, "err", err)
		}
	}

	out := &engine.Result{}
	for _, f := range m.Files {
		fi, err := root.Stat(f)
		if err != nil {
			continue
		}

		out.Files = append(out.Files, engine.File{Path: f, Size: fi.Size()})
	}

	slices.SortFunc(out.Files, func(a, b engine.File) int { return strings.Compare(a.Path, b.Path) })

	return out
}

// classify turns an extraction error into the failure the cloud sees. A
// broken archive in a release whose files verified is broken for good, so
// only write errors are retryable.
func classify(ctx context.Context, arc archive, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	var de diskError

	switch {
	case errors.As(err, &de):
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "extract %s: %v", path.Base(arc.name), de.err)
	case errors.Is(err, errEncrypted):
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_EXTRACT, false, "%s is password protected", path.Base(arc.name))
	case errors.Is(err, errBudget), errors.Is(err, errEntries), errors.Is(err, errAmbiguousVolume):
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_EXTRACT, false, "%s: %v", path.Base(arc.name), err)
	case errors.Is(err, fs.ErrNotExist):
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_EXTRACT, false, "%s: a volume is missing: %v", path.Base(arc.name), err)
	}

	return engine.Fail(pb.FailureClass_FAILURE_CLASS_EXTRACT, false, "%s is corrupt or unsupported: %v", path.Base(arc.name), err)
}

// classifyJoin turns a failure to join a raw split into the failure the
// cloud sees. Like a broken archive, a damaged split is damaged for good.
func classifyJoin(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	var de diskError
	if errors.As(err, &de) {
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "join split file: %v", de.err)
	}

	if errors.Is(err, fs.ErrNotExist) {
		return engine.Fail(pb.FailureClass_FAILURE_CLASS_EXTRACT, false, "split file has a missing piece: %v", err)
	}

	return engine.Fail(pb.FailureClass_FAILURE_CLASS_EXTRACT, false, "split file cannot be joined: %v", err)
}

func (a *Assembler) maxEntries() int {
	if a.MaxEntries > 0 {
		return a.MaxEntries
	}

	return defaultMaxEntries
}

func (a *Assembler) slack() int64 {
	if a.Slack > 0 {
		return a.Slack
	}

	return defaultSlack
}

func (a *Assembler) extractions() int {
	if a.Extractions > 0 {
		return a.Extractions
	}

	return defaultExtractions
}
