package usenet_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/par2/par2test"
	"github.com/getnabbed/agent/internal/postproc"
	"github.com/getnabbed/agent/internal/postproc/rarmap"
	"github.com/getnabbed/agent/internal/testsize"
)

// These tests run the same release through a download that writes a
// stored RAR set once and through the ordinary one (volume files, PAR2
// over them, extraction), and compare everything that comes out. The RAR
// sets are rarmap's fixtures, made by real rar programs.

const setsDir = "../../postproc/rarmap/testdata/sets"

// fixture is one of rarmap's RAR sets.
type fixture struct {
	name    string
	volumes []usenet.Posted
	// eligible says the set can be laid out directly, and files then
	// gives the sha256 of every file it holds.
	eligible bool
	files    map[string]string
}

func loadFixture(t *testing.T, name string) fixture {
	t.Helper()

	dir := filepath.Join(setsDir, name)

	raw, err := os.ReadFile(filepath.Join(dir, "want.json"))
	if err != nil {
		t.Fatal(err)
	}

	var want struct {
		Eligible bool              `json:"eligible"`
		Files    map[string]string `json:"files"`
	}

	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	f := fixture{name: name, eligible: want.Eligible, files: want.Files}

	for _, e := range entries {
		// Two sets come with a PAR2 index of their own; the tests make theirs.
		if e.Name() == "want.json" || strings.HasSuffix(e.Name(), ".par2") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		f.volumes = append(f.volumes, usenet.Posted{Name: e.Name(), Data: data})
	}

	return f
}

// release is a fixture as posted: its volumes, perhaps under other names,
// and a PAR2 set over them.
type release struct {
	files []usenet.Posted
	// names maps a volume's fixture name to the name it is posted under.
	names map[string]string
}

type postOptions struct {
	// obfuscate posts the volumes under names that say nothing; the PAR2
	// set still knows the real ones. hidePAR2 does the same to the PAR2
	// files.
	obfuscate, hidePAR2 bool
	// noPAR2 posts no PAR2 files at all.
	noPAR2 bool
	// par2OfPosted makes the PAR2 set from the files as they are posted,
	// so it cannot give obfuscated volumes their names back.
	par2OfPosted bool
	// recovery is how many recovery slices are posted, in two volumes.
	recovery int
}

const (
	sliceSize = 64
	partSize  = 200
)

func (f fixture) post(o postOptions) release {
	rel := release{names: map[string]string{}}

	var protected []par2test.File

	for i, v := range f.volumes {
		name := v.Name
		if o.obfuscate {
			name = fmt.Sprintf("%016x", 0x9e3779b97f4a7c15*uint64(i+1))
		}

		rel.names[v.Name] = name
		rel.files = append(rel.files, usenet.Posted{Name: name, Data: v.Data})
		if o.par2OfPosted {
			protected = append(protected, par2test.File{Name: name, Data: v.Data})
			continue
		}

		protected = append(protected, par2test.File{Name: v.Name, Data: v.Data})
	}

	if o.noPAR2 {
		return rel
	}

	set := par2test.New(sliceSize, protected)
	first := o.recovery / 3

	par := []usenet.Posted{
		{Name: "set.par2", Data: set.Index()},
		{Name: par2test.VolumeName("set", 0, first), Data: set.Volume(0, first)},
		{Name: par2test.VolumeName("set", first, o.recovery-first), Data: set.Volume(first, o.recovery-first)},
	}

	for i := range par {
		if o.hidePAR2 {
			par[i].Name = fmt.Sprintf("%016x", 0xc2b2ae3d27d4eb4f*uint64(i+1))
		}
	}

	// PAR2 files first or last makes no difference to either path; they
	// go in the middle of nothing, at the end, as most posts have them.
	rel.files = append(rel.files, par...)

	return rel
}

// id is the message id of article part, from 1, of a fixture volume.
func (r release) id(volume string, part int) string {
	return fmt.Sprintf("%s-%d@test", r.names[volume], part)
}

// logs collects log messages.
type logs struct {
	mu   sync.Mutex
	msgs []string
	// reread is what assembly says it read of a set written once to check
	// it against its RAR checksums, or -1.
	reread int64
	// on, if set, is called with every message, in the goroutine that logs.
	on func(msg string)
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }
func (l *logs) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logs) WithGroup(string) slog.Handler            { return l }

func (l *logs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.msgs = append(l.msgs, r.Message)

	if r.Message == msgChecked {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "read_bytes" {
				l.reread = a.Value.Int64()
			}

			return true
		})
	}

	l.mu.Unlock()

	if l.on != nil {
		l.on(r.Message)
	}

	return nil
}

func (l *logs) has(msg string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Contains(l.msgs, msg)
}

// outcome is everything a download and its assembly leave behind.
type outcome struct {
	// Err is the failure, of the download or of assembly, or "".
	Err string
	// Files lists the result's files with their sizes, and Tree what is
	// in the work directory afterwards, apart from the engine's own
	// records.
	Files []engine.File
	Tree  map[string]string
	Notes []string
	// Missing and Deferred are the download's.
	Missing  int
	Deferred []string

	// once says the download laid the set out directly, and fellBack that
	// assembly then wrote the volumes out after all.
	once, fellBack bool
	// staged says the set was laid out around volumes whose headers could
	// not be read, and completed that assembly laid those out after repair.
	staged, completed bool
	// reread is how many bytes of the set's files assembly read to check
	// them against the RAR checksums, or -1 if it did not get that far.
	reread int64
}

const (
	msgOnce      = "writing rar set once"
	msgStaged    = "staging the rar volumes whose headers cannot be read"
	msgCompleted = "laid out the rar volumes that were staged"
	msgChecked   = "checked the rar set against its checksums"
	msgFellBack  = "extracting the rar set the ordinary way"
	// What assembly logs while it lays out staged volumes: after it has
	// made room for them, and after the checkpoint describes the whole set.
	msgExtending = "laying out the staged rar volumes"
	msgRecorded  = "recorded the whole rar set"
)

func sum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func workTree(t *testing.T, dir string) map[string]string {
	t.Helper()

	out := map[string]string{}

	for name, data := range tree(t, dir) {
		switch {
		case name == "payload.nzb", name == "extract.json", strings.HasPrefix(name, ".nabbed-usenet"):
		default:
			out[name] = sum(data)
		}
	}

	return out
}

type runOptions struct {
	single bool
	conns  int
	// between runs after the download and before assembly.
	between func(t *testing.T, job engine.Job, e *usenet.Engine)
	// download replaces the plain download, for runs that are interrupted
	// and resumed.
	download func(t *testing.T, srv *usenet.TestServer, job engine.Job, log *slog.Logger) (*usenet.Engine, *engine.Result, error)
	// onLog is called with every log message of the run and the job, in
	// the goroutine that logs it.
	onLog func(msg string, srv *usenet.TestServer, job engine.Job)
}

// run posts rel to a server of its own, downloads and assembles it.
func run(t *testing.T, rel release, drop map[string]bool, corrupt map[string]int, o runOptions) outcome {
	t.Helper()

	srv := usenet.NewTestServer(t)
	job := srv.PostRelease(t, rel.files, partSize, drop, corrupt)
	job.Notes = &engine.Notes{}

	if o.conns == 0 {
		o.conns = 4
	}

	seen := &logs{reread: -1}
	log := slog.New(seen)

	if o.onLog != nil {
		seen.on = func(msg string) { o.onLog(msg, srv, job) }
	}

	var (
		e   *usenet.Engine
		res *engine.Result
		err error
	)

	if o.download != nil {
		e, res, err = o.download(t, srv, job, log)
	} else {
		e = srv.LoggedEngine(t, o.conns, log)
		e.SetSinglePass(o.single)
		res, err = e.Download(context.Background(), job, nil)
	}

	out := outcome{once: seen.has(msgOnce), staged: seen.has(msgStaged)}

	if err == nil {
		out.Missing, out.Deferred = res.MissingArticles, slices.Sorted(slices.Values(res.Deferred))

		if o.between != nil {
			o.between(t, job, e)
		}

		a := &postproc.Assembler{Fast: e.Fast(), Log: log, Fetcher: e}

		var done *engine.Result
		if done, err = a.Assemble(context.Background(), job, res); err == nil {
			out.Files = done.Files

			// A second run finds the work done.
			again, err := a.Assemble(context.Background(), job, res)
			if err != nil || !reflect.DeepEqual(again.Files, done.Files) {
				t.Fatalf("got %+v, %v from assembling again, want %+v", again, err, done.Files)
			}
		}
	}

	if err != nil {
		out.Err = err.Error()
	}

	out.fellBack, out.completed = seen.has(msgFellBack), seen.has(msgCompleted)

	seen.mu.Lock()
	out.reread = seen.reread
	seen.mu.Unlock()
	out.Tree = workTree(t, job.Dir)

	for _, n := range job.Notes.Drain() {
		// Which fast paths a run took is what the two ways differ in.
		if n.Code == engine.CodeFastPaths {
			continue
		}

		keys := make([]string, 0, len(n.Attrs))
		for k, v := range n.Attrs {
			keys = append(keys, k+"="+v)
		}

		slices.Sort(keys)
		out.Notes = append(out.Notes, fmt.Sprintf("%s %s %q %v", n.Severity, n.Code, n.Message, keys))
	}

	return out
}

// same fails the test unless both paths left the same behind.
func same(t *testing.T, once, plain outcome) {
	t.Helper()

	if once.Err != plain.Err {
		t.Fatalf("got error %q writing once, %q the ordinary way", once.Err, plain.Err)
	}

	if !reflect.DeepEqual(once.Files, plain.Files) {
		t.Fatalf("got files %+v writing once, %+v the ordinary way", once.Files, plain.Files)
	}

	if once.Missing != plain.Missing || !slices.Equal(once.Deferred, plain.Deferred) {
		t.Fatalf("got %d missing, deferred %v writing once; %d and %v the ordinary way", once.Missing, once.Deferred, plain.Missing, plain.Deferred)
	}

	if !slices.Equal(once.Notes, plain.Notes) {
		t.Fatalf("got notes\n%s\nwriting once and\n%s\nthe ordinary way", strings.Join(once.Notes, "\n"), strings.Join(plain.Notes, "\n"))
	}

	// After a failure the work directory holds the download for a retry,
	// in whichever form it was written.
	if once.Err != "" {
		return
	}

	if !reflect.DeepEqual(once.Tree, plain.Tree) {
		t.Fatalf("got work directory\n%v\nwriting once and\n%v\nthe ordinary way", once.Tree, plain.Tree)
	}
}

// holds fails the test unless the work directory holds exactly the files
// of the fixture, under extracted/, byte for byte.
func (f fixture) holds(t *testing.T, o outcome) {
	t.Helper()

	want := map[string]string{}
	for name, sum := range f.files {
		want["extracted/"+name] = sum
	}

	if !reflect.DeepEqual(o.Tree, want) {
		t.Fatalf("got work directory %v, want the set's files %v", o.Tree, want)
	}

	if len(o.Files) != len(want) {
		t.Fatalf("got %d files in the result, want %d", len(o.Files), len(want))
	}
}

// Every fixture, as posted with a PAR2 set and nothing missing, comes out
// the same both ways. The sets that can be laid out directly are, with no
// falling back, and hold exactly the files rar packed.
func TestWriteOnceMatchesOrdinaryPathOnEveryFixture(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(setsDir)
	if err != nil {
		t.Fatal(err)
	}

	direct := 0

	for _, e := range entries {
		t.Run(e.Name(), func(t *testing.T) {
			f := loadFixture(t, e.Name())
			rel := f.post(postOptions{recovery: 6})

			once := run(t, rel, nil, nil, runOptions{single: true})
			plain := run(t, rel, nil, nil, runOptions{})

			same(t, once, plain)

			if plain.once || plain.fellBack {
				t.Fatal("the ordinary path wrote the set once")
			}

			if once.once != f.eligible {
				t.Fatalf("got written once %v, want %v as the fixture says", once.once, f.eligible)
			}

			// rardecode cannot read what rar 5.00 wrote around a recovery
			// record: such a set fails to extract either way.
			if !f.eligible || plain.Err != "" {
				return
			}

			if once.fellBack {
				t.Fatal("the set was written once and then extracted the ordinary way")
			}

			if once.Err != "" {
				t.Fatal(once.Err)
			}

			f.holds(t, once)

			// Every byte was tallied as it was written: the RAR checksums
			// are checked without reading the files.
			if once.reread != 0 {
				t.Fatalf("got %d bytes read to check the RAR checksums, want none", once.reread)
			}

			direct++
		})
	}

	if direct < 30 {
		t.Fatalf("got %d sets written once, want most of the fixtures", direct)
	}
}

// the sets the damage tests run on: both formats, one file and several.
var damageSets = []string{"one-file-rar700-rar5", "one-file-rar420-rar4", "several-files-rar700-rar5", "several-files-rar420-rar4"}

// damaged returns the fixtures the tests of damaged releases run on:
// damageSets, or two of the four under the race detector with coverage
// (testsize), where each release costs seconds. The two still have both
// RAR formats between them, a set of one file and a set of several; the
// other two pairings of format and shape go through the same code.
func damaged() []string {
	if testsize.Reduced() {
		return []string{"one-file-rar420-rar4", "several-files-rar700-rar5"}
	}

	return damageSets
}

// parts returns how many articles a fixture volume is posted in.
func (f fixture) parts(volume int) int {
	return (len(f.volumes[volume].Data) + partSize - 1) / partSize
}

// Articles missing from the middle of volumes: the set is written once
// with holes, PAR2 repairs the volumes, and the repaired slices land in
// the files the set holds.
func TestWriteOnceRepairsMissingArticles(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{recovery: 12})

			// The second article of the first volume and of the last but
			// one: payload, away from the headers.
			drop := map[string]bool{
				rel.id(f.volumes[0].Name, 2):                true,
				rel.id(f.volumes[len(f.volumes)-2].Name, 3): true,
			}

			once := run(t, rel, drop, nil, runOptions{single: true})
			plain := run(t, rel, drop, nil, runOptions{})

			same(t, once, plain)

			if !once.once || once.fellBack || once.Err != "" || once.Missing != 2 {
				t.Fatalf("got written once %v, fell back %v, error %q, %d missing; want a set written once and repaired in place",
					once.once, once.fellBack, once.Err, once.Missing)
			}

			f.holds(t, once)

			if !slices.ContainsFunc(once.Notes, func(n string) bool { return strings.Contains(n, "par2.repaired") }) {
				t.Fatalf("got notes %v, want a repair", once.Notes)
			}

			// The RAR checksums are checked by reading what the repair
			// wrote and what never arrived, not the files from end to end.
			var size int64
			for _, file := range once.Files {
				size += file.Size
			}

			if once.reread <= 0 || once.reread >= size {
				t.Fatalf("got %d of %d bytes read to check the RAR checksums, want only what was repaired", once.reread, size)
			}
		})
	}
}

// staged fails the test unless the set was laid out around volumes whose
// headers could not be read, completed after repair and never written out
// as volume files, and the work directory holds exactly the set's files.
func (f fixture) stagedAndCompleted(t *testing.T, o outcome) {
	t.Helper()

	if !o.once || !o.staged || !o.completed || o.fellBack || o.Err != "" {
		t.Fatalf("got written once %v, staged %v, completed %v, fell back %v, error %q; want a set written once around its unreadable volumes and completed after repair",
			o.once, o.staged, o.completed, o.fellBack, o.Err)
	}

	f.holds(t, o)
}

// The first or the last article of a volume is missing: its headers
// cannot be read, so nothing is guessed about it. That volume alone, or
// with the volumes whose place hangs on it, is downloaded as a file; the
// others are written once. After PAR2 has repaired it, its headers are
// read, the whole set is resolved and held against what was written, and
// its payload is copied into place. Every volume of every set, both ends.
func TestWriteOnceStagesVolumesWhoseHeadersAreMissing(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		f := loadFixture(t, name)
		rel := f.post(postOptions{recovery: 12})

		for v := range f.volumes {
			for _, which := range []string{"first", "last"} {
				t.Run(fmt.Sprintf("%s/volume %d/%s", name, v, which), func(t *testing.T) {
					part := 1
					if which == "last" {
						part = f.parts(v)
					}

					drop := map[string]bool{rel.id(f.volumes[v].Name, part): true}

					once := run(t, rel, drop, nil, runOptions{single: true})
					plain := run(t, rel, drop, nil, runOptions{})

					same(t, once, plain)
					f.stagedAndCompleted(t, once)

					// The repair wrote to the staged volume alone, which was
					// tallied as it was copied in: nothing is read again.
					if once.reread != 0 {
						t.Fatalf("got %d bytes read to check the RAR checksums, want none", once.reread)
					}
				})
			}
		}
	}
}

// Several volumes cannot be read: next to each other, apart with a
// readable one between them whose place then hangs on both, at both ends
// of the set, and all but one. Payload is missing as well, in a volume
// that cannot be read and in one that is written once, and a volume is
// missing altogether, so that repair makes its file from nothing.
func TestWriteOnceStagesSeveralVolumes(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		f := loadFixture(t, name)
		rel := f.post(postOptions{recovery: 40})
		last := len(f.volumes) - 1

		type lost struct{ volume, part int }

		for _, c := range []struct {
			name string
			lost []lost
		}{
			{"neighbours", []lost{{1, 1}, {2, 1}}},
			{"apart", []lost{{0, 1}, {2, 1}}},
			{"both ends", []lost{{0, 1}, {last, f.parts(last)}}},
			{"head and tail of one", []lost{{1, 1}, {1, f.parts(1)}}},
			{"all but the first", func() (out []lost) {
				for v := 1; v <= last; v++ {
					out = append(out, lost{v, 1})
				}

				return out
			}()},
			{"all but the last", func() (out []lost) {
				for v := range last {
					out = append(out, lost{v, f.parts(v)})
				}

				return out
			}()},
			{"headers and payload of one", []lost{{1, 1}, {1, 2}, {1, 3}}},
			{"every article of one", func() (out []lost) {
				for p := 1; p <= f.parts(1); p++ {
					out = append(out, lost{1, p})
				}

				return out
			}()},
			{"headers of one, payload of others", []lost{{2, 1}, {0, 2}, {1, 3}, {last - 1, 2}}},
		} {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				drop := map[string]bool{}
				for _, l := range c.lost {
					drop[rel.id(f.volumes[l.volume].Name, l.part)] = true
				}

				once := run(t, rel, drop, nil, runOptions{single: true})
				plain := run(t, rel, drop, nil, runOptions{})

				same(t, once, plain)

				if once.Missing != len(drop) {
					t.Fatalf("got %d articles missing, want %d", once.Missing, len(drop))
				}

				// One file through every volume, and neither its first part
				// nor its last can be read: no volume's place in the file is
				// known, so there is nothing to write once.
				if c.name == "both ends" && strings.HasPrefix(name, "one-file") {
					if once.once || once.Err != "" {
						t.Fatalf("got written once %v, error %q; want the ordinary path and a repaired release", once.once, once.Err)
					}

					f.holds(t, once)

					return
				}

				f.stagedAndCompleted(t, once)
			})
		}
	}
}

// No volume's headers can be read: there is nothing to lay out, and the
// release takes the ordinary path from the start.
func TestWriteOnceNeedsOneReadableVolume(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{recovery: 40})

			drop := map[string]bool{}
			for _, v := range f.volumes {
				drop[rel.id(v.Name, 1)] = true
			}

			once := run(t, rel, drop, nil, runOptions{single: true})
			plain := run(t, rel, drop, nil, runOptions{})

			same(t, once, plain)

			if once.once || once.Err != "" {
				t.Fatalf("got written once %v, error %q; want the ordinary path and a repaired release", once.once, once.Err)
			}

			f.holds(t, once)
		})
	}
}

// A set laid out around an unreadable volume that PAR2 cannot repair, or
// that has no PAR2 files at all, fails exactly as the ordinary path does
// and leaves nothing that looks like a finished file.
func TestWriteOnceStagedBeyondRepair(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		for _, par2 := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/par2 %v", name, par2), func(t *testing.T) {
				f := loadFixture(t, name)
				rel := f.post(postOptions{recovery: 3, noPAR2: !par2})

				drop := map[string]bool{
					rel.id(f.volumes[1].Name, 1): true,
					rel.id(f.volumes[1].Name, 2): true,
					rel.id(f.volumes[2].Name, 3): true,
				}

				once := run(t, rel, drop, nil, runOptions{single: true})
				plain := run(t, rel, drop, nil, runOptions{})

				same(t, once, plain)

				if !once.once || !once.staged || once.completed || once.Err == "" {
					t.Fatalf("got written once %v, staged %v, completed %v, error %q; want a set written once around volume 1 and a failed repair",
						once.once, once.staged, once.completed, once.Err)
				}

				for name := range once.Tree {
					if strings.HasPrefix(name, "extracted/") {
						t.Fatalf("got %s left after a failed repair", name)
					}
				}
			})
		}
	}
}

// Obfuscated posts with a volume that cannot be read: the staged volume
// is a file that PAR2 renames, the others have no file to rename, and the
// set is completed under the names PAR2 gave.
func TestWriteOnceStagedObfuscated(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		for _, hide := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/par2 hidden %v", name, hide), func(t *testing.T) {
				f := loadFixture(t, name)
				rel := f.post(postOptions{obfuscate: true, hidePAR2: hide, recovery: 12})
				drop := map[string]bool{rel.id(f.volumes[1].Name, 1): true, rel.id(f.volumes[2].Name, 2): true}

				once := run(t, rel, drop, nil, runOptions{single: true})
				plain := run(t, rel, drop, nil, runOptions{})

				if hide {
					// See TestWriteOnceObfuscated.
					once.Deferred, plain.Deferred = nil, nil
					once.Notes, plain.Notes = nil, nil
				}

				same(t, once, plain)
				f.stagedAndCompleted(t, once)
			})
		}
	}
}

// A file that is no volume, with its first article missing, cannot be
// told from a volume by the download. With every volume readable the set
// is written once as ever; with one unreadable, the file is staged with
// it and found not to be a volume once PAR2 has repaired both.
func TestWriteOnceStagesAFileThatIsNoVolume(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		for _, alsoVolume := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/volume unreadable %v", name, alsoVolume), func(t *testing.T) {
				f := loadFixture(t, name)

				// The extra file is the release's first, where a sample or an
				// nfo is posted, and PAR2 protects it like the volumes.
				extra := usenet.Posted{Name: "release.nfo", Data: bytes.Repeat([]byte("nfo text, not an archive. "), 20)}
				f.volumes = append([]usenet.Posted{extra}, f.volumes...)
				rel := f.post(postOptions{recovery: 12})

				drop := map[string]bool{rel.id(extra.Name, 1): true}
				if alsoVolume {
					drop[rel.id(f.volumes[2].Name, 1)] = true
				}

				once := run(t, rel, drop, nil, runOptions{single: true})
				plain := run(t, rel, drop, nil, runOptions{})

				same(t, once, plain)

				if !once.once || once.staged != alsoVolume || once.completed != alsoVolume || once.fellBack || once.Err != "" {
					t.Fatalf("got written once %v, staged %v, completed %v, fell back %v, error %q; want a set written once, staged: %v",
						once.once, once.staged, once.completed, once.fellBack, once.Err, alsoVolume)
				}

				want := map[string]string{"data/" + extra.Name: sum(extra.Data)}
				for name, sum := range f.files {
					want["extracted/"+name] = sum
				}

				if !reflect.DeepEqual(once.Tree, want) {
					t.Fatalf("got work directory %v, want the set's files and the repaired extra file %v", once.Tree, want)
				}
			})
		}
	}
}

// Volumes whose names say nothing, with a PAR2 set that cannot give them
// back, and an article missing: from a volume's headers, so the volume is
// staged, or from its payload. The set is repaired, and laid out if it
// was staged, and then, as no archive is found by name, every volume is
// written out as the file it would have been. What was done before that
// is told once, as the ordinary way tells it.
func TestWriteOnceRepairedSetFallsBackToVolumeFiles(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		for _, staged := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/staged %v", name, staged), func(t *testing.T) {
				f := loadFixture(t, name)
				rel := f.post(postOptions{obfuscate: true, par2OfPosted: true, recovery: 12})

				// The first article holds headers; the first one that holds
				// none is payload alone.
				part := 1
				for !staged && slices.Contains(f.headerParts(t, 1), part) {
					part++
				}

				drop := map[string]bool{rel.id(f.volumes[1].Name, part): true}

				once := run(t, rel, drop, nil, runOptions{single: true})
				plain := run(t, rel, drop, nil, runOptions{})

				same(t, once, plain)

				if !once.once || once.staged != staged || once.completed != staged || !once.fellBack || once.Err != "" {
					t.Fatalf("got written once %v, staged %v, completed %v, fell back %v, error %q; want the set repaired and then written out, staged: %v",
						once.once, once.staged, once.completed, once.fellBack, once.Err, staged)
				}

				if !slices.ContainsFunc(once.Notes, func(n string) bool { return strings.Contains(n, "par2.repaired") }) {
					t.Fatalf("got notes %v, want the repair told", once.Notes)
				}

				// Byte for byte the volumes that were posted, the repaired one
				// too, and nothing else.
				want := map[string]string{}
				for _, v := range f.volumes {
					want["data/"+rel.names[v.Name]] = sum(v.Data)
				}

				if !reflect.DeepEqual(once.Tree, want) {
					t.Fatalf("got work directory %v, want the volumes %v", once.Tree, want)
				}
			})
		}
	}
}

// headerParts lists the articles, from 1, of a fixture volume that hold
// any byte that is not payload: the ones its headers cannot be read
// without.
func (f fixture) headerParts(t *testing.T, volume int) []int {
	t.Helper()

	data := f.volumes[volume].Data

	v, err := rarmap.Parse(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}

	var parts []int

	for _, r := range v.Meta {
		for p := r.Off / partSize; p <= (r.Off+r.Len-1)/partSize; p++ {
			if !slices.Contains(parts, int(p)+1) {
				parts = append(parts, int(p)+1)
			}
		}
	}

	return parts
}

// Any one article that holds headers, of any volume of any fixture that
// can be laid out, is missing. Headers in the middle of a volume are only
// asked for once the first and last article have been read, so some of
// these are found missing late in the probe. Either way the outcome is
// the ordinary path's, and the set is written once around the unreadable
// volume whenever another volume's place is known.
func TestWriteOnceAnyMissingHeaderArticle(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(setsDir)
	if err != nil {
		t.Fatal(err)
	}

	var runs, staged atomic.Int64

	// Every fixture and every header article make 446 releases, each
	// downloaded twice. Under the race detector with coverage (testsize)
	// three fixtures stand for the rest: a set of one file, one of several
	// (see damaged), and one with recovery records, whose headers lie in
	// the middle of its volumes. Of each of their volumes the first
	// header article, the last and one between are missing in turn.
	wantRuns, wantStaged := int64(400), int64(250)
	sample := append([]string{"recovery-record-rar700-rar5"}, damaged()...)

	if testsize.Reduced() {
		wantRuns, wantStaged = 20, 12
	}

	t.Run("sets", func(t *testing.T) {
		for _, e := range entries {
			if testsize.Reduced() && !slices.Contains(sample, e.Name()) {
				continue
			}

			f := loadFixture(t, e.Name())
			if !f.eligible || len(f.volumes) < 2 {
				continue
			}

			rel := f.post(postOptions{recovery: 12})

			for v := range f.volumes {
				parts := f.headerParts(t, v)
				if testsize.Reduced() && len(parts) > 3 {
					parts = []int{parts[0], parts[len(parts)/2], parts[len(parts)-1]}
				}

				for _, part := range parts {
					t.Run(fmt.Sprintf("%s/volume %d/article %d", e.Name(), v, part), func(t *testing.T) {
						t.Parallel()

						drop := map[string]bool{rel.id(f.volumes[v].Name, part): true}

						once := run(t, rel, drop, nil, runOptions{single: true})
						plain := run(t, rel, drop, nil, runOptions{})

						same(t, once, plain)
						runs.Add(1)

						// rardecode cannot read what rar 5.00 wrote around a
						// recovery record: such a set fails either way.
						if plain.Err != "" {
							return
						}

						// Bytes of a recovery record are no payload and no
						// header either: without them the set is laid out whole.
						if once.Err != "" || once.fellBack || once.completed != once.staged || (once.staged && !once.once) {
							t.Fatalf("got written once %v, staged %v, completed %v, fell back %v, error %q", once.once, once.staged, once.completed, once.fellBack, once.Err)
						}

						f.holds(t, once)

						if once.completed {
							staged.Add(1)
						}
					})
				}
			}
		}
	})

	t.Logf("%d of %d releases written once around the unreadable volume", staged.Load(), runs.Load())

	if runs.Load() < wantRuns || staged.Load() < wantStaged {
		t.Fatalf("got %d of %d releases written once around the unreadable volume, want at least %d of %d", staged.Load(), runs.Load(), wantStaged, wantRuns)
	}
}

// copyTree copies the directory from to a new one and returns it.
func copyTree(t *testing.T, from string) string {
	t.Helper()

	to := t.TempDir()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}

	return to
}

// restarted is what a new process makes of the work directory dir of job:
// it downloads what the checkpoint says is left and assembles.
func restarted(t *testing.T, srv *usenet.TestServer, job engine.Job, dir string) outcome {
	t.Helper()

	job.Dir, job.PayloadPath = dir, filepath.Join(dir, filepath.Base(job.PayloadPath))
	job.Notes = &engine.Notes{}

	seen := &logs{reread: -1}
	log := slog.New(seen)

	e := srv.LoggedEngine(t, 2, log)
	e.SetSinglePass(true)

	out := outcome{}

	res, err := e.Download(context.Background(), job, nil)
	if err == nil {
		var done *engine.Result
		if done, err = (&postproc.Assembler{Fast: e.Fast(), Log: log, Fetcher: e}).Assemble(context.Background(), job, res); err == nil {
			out.Files = done.Files
		}
	}

	if err != nil {
		out.Err = err.Error()
	}

	out.fellBack, out.completed = seen.has(msgFellBack), seen.has(msgCompleted)

	seen.mu.Lock()
	out.reread = seen.reread
	seen.mu.Unlock()
	out.Tree = workTree(t, dir)

	return out
}

// A download of a set laid out around an unreadable volume is killed in
// the middle, in a volume written once or in the staged one, and resumed
// by a new process: the checkpoint holds the partial layout and which
// files are staged, so the rest goes where it would have gone.
func TestWriteOnceStagedKillAndResume(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		f := loadFixture(t, name)
		rel := f.post(postOptions{recovery: 12})
		drop := map[string]bool{rel.id(f.volumes[1].Name, 1): true}
		plain := run(t, rel, drop, nil, runOptions{})

		for where, stall := range map[string]string{
			"in a volume written once": rel.id(f.volumes[len(f.volumes)-2].Name, 3),
			"in the staged volume":     rel.id(f.volumes[1].Name, 3),
		} {
			t.Run(name+"/"+where, func(t *testing.T) {
				var set *usenet.DirectSet

				once := run(t, rel, drop, nil, runOptions{download: interrupted(stall, true, func(t *testing.T, job engine.Job) {
					root, err := os.OpenRoot(job.Dir)
					if err != nil {
						t.Fatal(err)
					}

					defer func() { _ = root.Close() }()

					if set, _, err = usenet.LoadDirect(root); err != nil {
						t.Fatal(err)
					}
				})})

				same(t, once, plain)

				if set == nil || !set.Mapping.Partial || len(set.Staged) == 0 {
					t.Fatalf("got %+v in the checkpoint of the interrupted download, want a partial layout with staged files", set)
				}

				if !once.completed || once.fellBack || once.Err != "" {
					t.Fatalf("got completed %v, fell back %v, error %q; want the resumed set completed after repair", once.completed, once.fellBack, once.Err)
				}

				f.holds(t, once)
			})
		}
	}
}

// Assembly is cut off while it lays out the staged volumes: after it has
// made room for them in the set, with the checkpoint still describing the
// partial layout, and after the checkpoint describes the whole set, with
// the staged files not yet deleted. A new process, given the work
// directory exactly as it was at that moment, ends with the same files.
func TestWriteOnceStagedCrashStates(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		f := loadFixture(t, name)
		rel := f.post(postOptions{recovery: 12})
		drop := map[string]bool{rel.id(f.volumes[1].Name, 1): true, rel.id(f.volumes[2].Name, 2): true}

		for _, at := range []string{msgExtending, msgRecorded} {
			t.Run(name+"/"+at, func(t *testing.T) {
				var (
					snapshot string
					server   *usenet.TestServer
					crashed  engine.Job
				)

				once := run(t, rel, drop, nil, runOptions{single: true, onLog: func(msg string, srv *usenet.TestServer, job engine.Job) {
					if msg == at && snapshot == "" {
						snapshot, server, crashed = copyTree(t, job.Dir), srv, job
					}
				}})

				f.stagedAndCompleted(t, once)

				if snapshot == "" {
					t.Fatalf("assembly never logged %q", at)
				}

				root, err := os.OpenRoot(snapshot)
				if err != nil {
					t.Fatal(err)
				}

				set, ok, err := usenet.LoadDirect(root)
				_ = root.Close()

				// Before the checkpoint is replaced the set is the partial one,
				// whatever was already made for the whole one; after, the whole.
				if want := at == msgExtending; err != nil || !ok || set.Mapping.Partial != want {
					t.Fatalf("got a set %v (%v) in the snapshot, partial %v; want one, partial %v", ok, err, set != nil && set.Mapping.Partial, want)
				}

				again := restarted(t, server, crashed, snapshot)

				if again.Err != "" || again.fellBack || again.completed != (at == msgExtending) {
					t.Fatalf("got error %q, fell back %v, completed %v from the restarted assembly", again.Err, again.fellBack, again.completed)
				}

				if !reflect.DeepEqual(again.Tree, once.Tree) || !reflect.DeepEqual(again.Files, once.Files) {
					t.Fatalf("got %v, %+v from the restarted assembly, want %v, %+v", again.Tree, again.Files, once.Tree, once.Files)
				}
			})
		}
	}
}

// An article arrives whole, with the right yEnc checksum, but its bytes
// are not what the poster's PAR2 set describes. In a header the set is
// not laid out at all. In the payload the wrong bytes go into the file,
// PAR2 finds them and the repair fixes the file in place.
func TestWriteOnceCorruptPost(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		for _, where := range []string{"header", "payload"} {
			t.Run(name+"/"+where, func(t *testing.T) {
				f := loadFixture(t, name)
				rel := f.post(postOptions{recovery: 12})

				// Byte 20 of a volume is in its archive header or its first
				// file header, whose checksums then fail; the second article
				// is payload.
				corrupt := map[string]int{rel.id(f.volumes[1].Name, 2): partSize / 2}
				if where == "header" {
					corrupt = map[string]int{rel.id(f.volumes[1].Name, 1): 20}
				}

				once := run(t, rel, nil, corrupt, runOptions{single: true})
				plain := run(t, rel, nil, corrupt, runOptions{})

				same(t, once, plain)

				if once.Err != "" || once.fellBack {
					t.Fatalf("got error %q, fell back %v; want the release repaired", once.Err, once.fellBack)
				}

				if want := where == "payload"; once.once != want {
					t.Fatalf("got written once %v, want %v", once.once, want)
				}

				f.holds(t, once)
			})
		}
	}
}

// A corrupt post with no PAR2 files to tell: the RAR checksum is the only
// witness. Writing once must fail as extraction does, with nothing left
// that looks like a finished file.
func TestWriteOnceCorruptPostWithoutPAR2(t *testing.T) {
	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{noPAR2: true})
			corrupt := map[string]int{rel.id(f.volumes[len(f.volumes)-2].Name, 3): partSize / 2}

			once := run(t, rel, nil, corrupt, runOptions{single: true})
			plain := run(t, rel, nil, corrupt, runOptions{})

			same(t, once, plain)

			if !once.once || !once.fellBack || once.Err == "" {
				t.Fatalf("got written once %v, fell back %v, error %q; want the set written once, then refused by its checksum", once.once, once.fellBack, once.Err)
			}

			for name := range once.Tree {
				if strings.HasPrefix(name, "extracted/") || strings.HasPrefix(name, "direct/") {
					t.Fatalf("got %s left after a failed assembly", name)
				}
			}
		})
	}
}

// A clean release without PAR2 files is proven by the RAR checksums
// alone, which the download tallied while writing.
func TestWriteOnceWithoutPAR2(t *testing.T) {
	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{noPAR2: true})

			once := run(t, rel, nil, nil, runOptions{single: true})
			plain := run(t, rel, nil, nil, runOptions{})

			same(t, once, plain)

			if !once.once || once.fellBack || once.Err != "" {
				t.Fatalf("got written once %v, fell back %v, error %q; want a set written once", once.once, once.fellBack, once.Err)
			}

			f.holds(t, once)
		})
	}
}

// Obfuscated posts: the volumes, and then the PAR2 files too, are posted
// under names that say nothing. PAR2 gives the volumes their names back,
// without there being files to rename.
func TestWriteOnceObfuscated(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		for _, hide := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/par2 hidden %v", name, hide), func(t *testing.T) {
				f := loadFixture(t, name)
				rel := f.post(postOptions{obfuscate: true, hidePAR2: hide, recovery: 12})
				drop := map[string]bool{rel.id(f.volumes[0].Name, 2): true}

				for _, d := range []map[string]bool{nil, drop} {
					once := run(t, rel, d, nil, runOptions{single: true})
					plain := run(t, rel, d, nil, runOptions{})

					if hide {
						// The ordinary path cannot tell the recovery volumes
						// from their names and downloads them all: what it
						// defers and fetches differs, the result must not.
						once.Deferred, plain.Deferred = nil, nil
						once.Notes, plain.Notes = nil, nil
					}

					same(t, once, plain)

					if !once.once || once.fellBack || once.Err != "" {
						t.Fatalf("got written once %v, fell back %v, error %q; want a set written once", once.once, once.fellBack, once.Err)
					}

					f.holds(t, once)
				}
			})
		}
	}
}

// More is missing than the recovery volumes can rebuild: both paths fail
// the same way and neither leaves a finished file.
func TestWriteOnceBeyondRepair(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{recovery: 3})

			drop := map[string]bool{}
			for v := range f.volumes[:2] {
				drop[rel.id(f.volumes[v].Name, 2)] = true
				drop[rel.id(f.volumes[v].Name, 3)] = true
			}

			once := run(t, rel, drop, nil, runOptions{single: true})
			plain := run(t, rel, drop, nil, runOptions{})

			same(t, once, plain)

			// In a set of several files the missing articles hold file
			// headers: its first volumes are staged, the others written once.
			if want := !strings.HasPrefix(name, "one-file"); once.Err == "" || !once.once || once.staged != want {
				t.Fatalf("got error %q, written once %v, staged %v; want a failed repair of a set written once, staged: %v",
					once.Err, once.once, once.staged, want)
			}

			for name := range once.Tree {
				if strings.HasPrefix(name, "extracted/") {
					t.Fatalf("got %s left after a failed repair", name)
				}
			}
		})
	}
}

// cutOff waits until the download that reports on failed has asked for an
// article the server never answers, and cancels it there. The download is
// a SteppingEngine's: it has written all it was sent by then.
func cutOff(t *testing.T, srv *usenet.TestServer, cancel context.CancelFunc, failed <-chan error) {
	t.Helper()

	select {
	case <-srv.Stalled():
	case err := <-failed:
		t.Fatalf("got %v from the download before it reached the stalled article", err)
	}

	cancel()

	if err := <-failed; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v from the interrupted download, want it cancelled", err)
	}
}

// interrupted downloads over one connection, which stalls at an article
// in the middle of the release, cancels the download there, and hands the
// work directory to after before a new engine downloads the rest.
func interrupted(stall string, single bool, after func(t *testing.T, job engine.Job)) func(*testing.T, *usenet.TestServer, engine.Job, *slog.Logger) (*usenet.Engine, *engine.Result, error) {
	return func(t *testing.T, srv *usenet.TestServer, job engine.Job, log *slog.Logger) (*usenet.Engine, *engine.Result, error) {
		t.Helper()

		srv.Stall(stall)

		first := srv.SteppingEngine(t, log)
		first.SetSinglePass(single)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		failed := make(chan error, 1)

		go func() {
			_, err := first.Download(ctx, job, nil)
			failed <- err
		}()

		cutOff(t, srv, cancel, failed)

		// The process is gone: nothing it knew in memory is left.
		_ = first.Close()

		if after != nil {
			after(t, job)
		}

		e := srv.LoggedEngine(t, 2, log)
		e.SetSinglePass(single)

		res, err := e.Download(context.Background(), job, nil)

		return e, res, err
	}
}

// A download is killed in the middle and resumed by a new process. The
// checkpoint holds the layout, so the rest goes into the same files; the
// hashing is gone, so everything is proven by reading.
func TestWriteOnceKillAndResume(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{recovery: 12})
			// Payload of a late volume: the layout is long known by then.
			stall := rel.id(f.volumes[len(f.volumes)-2].Name, 3)

			// Also with an article missing for good, so the resumed set is
			// repaired too.
			for _, drop := range []map[string]bool{nil, {rel.id(f.volumes[0].Name, 3): true}} {
				var direct bool

				once := run(t, rel, drop, nil, runOptions{download: interrupted(stall, true, func(t *testing.T, job engine.Job) {
					root, err := os.OpenRoot(job.Dir)
					if err != nil {
						t.Fatal(err)
					}

					defer func() { _ = root.Close() }()

					_, direct, err = usenet.LoadDirect(root)
					if err != nil {
						t.Fatal(err)
					}
				})})
				plain := run(t, rel, drop, nil, runOptions{})

				same(t, once, plain)

				if !direct || once.fellBack || once.Err != "" {
					t.Fatalf("got a layout in the checkpoint %v, fell back %v, error %q; want the resumed set written once", direct, once.fellBack, once.Err)
				}

				f.holds(t, once)

				// The ordinary path resumes as it always did.
				same(t, run(t, rel, drop, nil, runOptions{download: interrupted(stall, false, nil)}), plain)
			}
		})
	}
}

// What a crash can leave between writing and recording.
func TestWriteOnceCrashStates(t *testing.T) {
	t.Parallel()

	f := loadFixture(t, "several-files-rar700-rar5")
	rel := f.post(postOptions{recovery: 12})
	stall := rel.id(f.volumes[len(f.volumes)-2].Name, 3)
	plain := run(t, rel, nil, nil, runOptions{})

	for _, c := range []struct {
		name  string
		after func(t *testing.T, job engine.Job)
		// between runs after the resumed download finished.
		between func(t *testing.T, job engine.Job, e *usenet.Engine)
		direct  bool
	}{
		{
			// Payload reached the files but the checkpoint that says so
			// was never written: the articles are fetched and written
			// again, over the same bytes.
			name: "payload written, checkpoint behind", direct: true,
			after: func(t *testing.T, job engine.Job) {
				saved, err := os.ReadFile(filepath.Join(job.Dir, usenet.CheckpointName))
				if err != nil {
					t.Fatal(err)
				}

				// Finish the download, then put the old checkpoint back.
				srv := usenet.NewTestServer(t)
				full := srv.PostRelease(t, rel.files, partSize, nil, nil)
				full.Dir = job.Dir

				e := srv.Engine(t, 2)
				e.SetSinglePass(true)

				if _, err := e.Download(context.Background(), full, nil); err != nil {
					t.Fatal(err)
				}

				_ = e.Close()

				if err := os.WriteFile(filepath.Join(job.Dir, usenet.CheckpointName), saved, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// The layout was recorded but the volumes' own files, which
			// held the first articles until then, were not yet deleted.
			name: "staged volume files left behind", direct: true,
			after: func(t *testing.T, job engine.Job) {
				for _, v := range f.volumes {
					if err := os.WriteFile(filepath.Join(job.Dir, "data", v.Name), []byte("stale"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			// One of the set's files is gone: the layout cannot be relied
			// on, and the volumes are downloaded again the ordinary way.
			name: "a file of the set lost",
			after: func(t *testing.T, job engine.Job) {
				if err := os.Remove(filepath.Join(job.Dir, "direct", "f1")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// The checkpoint is from another layout version.
			name: "layout version changed",
			after: func(t *testing.T, job engine.Job) {
				p := filepath.Join(job.Dir, usenet.CheckpointName)

				raw, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}

				changed := bytes.Replace(raw, []byte(`"direct":{"version":2,`), []byte(`"direct":{"version":99,`), 1)
				if bytes.Equal(changed, raw) {
					t.Fatalf("checkpoint has no layout version to change: %s", raw)
				}

				if err := os.WriteFile(p, changed, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// Assembly was cut off while it wrote the volumes out for the
			// ordinary path: partial volume files lie next to the set.
			name: "fallback interrupted", direct: true,
			between: func(t *testing.T, job engine.Job, _ *usenet.Engine) {
				if err := os.WriteFile(filepath.Join(job.Dir, "data", f.volumes[0].Name), f.volumes[0].Data[:100], 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			var direct bool

			once := run(t, rel, nil, nil, runOptions{
				between: func(t *testing.T, job engine.Job, e *usenet.Engine) {
					root, err := os.OpenRoot(job.Dir)
					if err != nil {
						t.Fatal(err)
					}

					defer func() { _ = root.Close() }()

					if _, direct, err = usenet.LoadDirect(root); err != nil {
						t.Fatal(err)
					}

					if c.between != nil {
						c.between(t, job, e)
					}
				},
				download: interrupted(stall, true, c.after),
			})

			same(t, once, plain)

			if direct != c.direct || once.fellBack || once.Err != "" {
				t.Fatalf("got the set written once %v, fell back %v, error %q; want written once %v and no falling back", direct, once.fellBack, once.Err, c.direct)
			}

			f.holds(t, once)
		})
	}
}

// Turning the single pass off for a download that began with it on: the
// set's files are dropped and its volumes downloaded as files.
func TestWriteOnceTurnedOffBeforeResume(t *testing.T) {
	f := loadFixture(t, "one-file-rar700-rar5")
	rel := f.post(postOptions{recovery: 12})
	stall := rel.id(f.volumes[len(f.volumes)-2].Name, 3)

	once := run(t, rel, nil, nil, runOptions{download: func(t *testing.T, srv *usenet.TestServer, job engine.Job, log *slog.Logger) (*usenet.Engine, *engine.Result, error) {
		_, _, err := interrupted(stall, true, nil)(t, srv, job, log)
		if err != nil {
			t.Fatal(err)
		}

		// Again from the finished download, as a retry would, switched off.
		e := srv.LoggedEngine(t, 2, log)
		e.SetSinglePass(false)

		res, err := e.Download(context.Background(), job, nil)

		if _, err := os.Lstat(filepath.Join(job.Dir, "direct")); err == nil {
			t.Fatal("the set's files are still there with writing once turned off")
		}

		return e, res, err
	}})

	same(t, once, run(t, rel, nil, nil, runOptions{}))
	f.holds(t, once)
}

// Volumes posted under names that say nothing, with no PAR2 set to give
// them their names back: the download knows them by content and writes
// the set once, but assembly, like extraction, finds archives by name and
// finds none. The volumes are then written out as the files they would
// have been, and the outcome is the ordinary one.
func TestWriteOnceFallsBackToVolumeFiles(t *testing.T) {
	for _, name := range damaged() {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{obfuscate: true, noPAR2: true})

			once := run(t, rel, nil, nil, runOptions{single: true})
			plain := run(t, rel, nil, nil, runOptions{})

			same(t, once, plain)

			if !once.once || !once.fellBack || once.Err != "" {
				t.Fatalf("got written once %v, fell back %v, error %q; want the set written once and then written out", once.once, once.fellBack, once.Err)
			}

			// Byte for byte the volumes that were posted, and nothing else.
			want := map[string]string{}
			for _, v := range f.volumes {
				want["data/"+rel.names[v.Name]] = sum(v.Data)
			}

			if !reflect.DeepEqual(once.Tree, want) {
				t.Fatalf("got work directory %v, want the volumes %v", once.Tree, want)
			}
		})
	}
}

// An archive with more entries than a job may have fails the same way
// whether its set was written once or not.
func TestWriteOnceKeepsTheEntryLimit(t *testing.T) {
	f := loadFixture(t, "several-files-rar700-rar5")
	rel := f.post(postOptions{recovery: 6})

	var out [2]outcome

	for i, single := range []bool{true, false} {
		srv := usenet.NewTestServer(t)
		job := srv.PostRelease(t, rel.files, partSize, nil, nil)
		job.Notes = &engine.Notes{}

		seen := &logs{reread: -1}
		e := srv.LoggedEngine(t, 4, slog.New(seen))
		e.SetSinglePass(single)

		res, err := e.Download(context.Background(), job, nil)
		if err != nil {
			t.Fatal(err)
		}

		a := &postproc.Assembler{Fast: e.Fast(), Log: slog.New(seen), Fetcher: e, MaxEntries: 2}

		if _, err = a.Assemble(context.Background(), job, res); err == nil {
			t.Fatalf("single pass %v: got four files out of an archive limited to two entries", single)
		}

		out[i] = outcome{Err: err.Error(), once: seen.has("writing rar set once"), Tree: workTree(t, job.Dir)}

		for name := range out[i].Tree {
			if strings.HasPrefix(name, "extracted/") {
				t.Fatalf("single pass %v: got %s left by a refused archive", single, name)
			}
		}
	}

	if !out[0].once || out[0].Err != out[1].Err {
		t.Fatalf("got written once %v and error %q, want a set written once that fails as the ordinary path does: %q", out[0].once, out[0].Err, out[1].Err)
	}
}

// Entry names come from RAR headers and are not trusted. A file linked
// into place goes through the same name rules as one that is extracted.
func TestWriteOnceSanitisesEntryNames(t *testing.T) {
	for _, name := range []string{"directories-rar700-rar5", "directories-rar420-rar4", "emoji-name-rar700-rar5", "long-name-rar700-rar5", "unicode-name-rar420-rar4"} {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			rel := f.post(postOptions{recovery: 6})

			once := run(t, rel, nil, nil, runOptions{single: true})
			plain := run(t, rel, nil, nil, runOptions{})

			same(t, once, plain)

			if !once.once || once.fellBack || once.Err != "" {
				t.Fatalf("got written once %v, fell back %v, error %q; want a set written once", once.once, once.fellBack, once.Err)
			}

			for p := range once.Tree {
				if !strings.HasPrefix(p, "extracted/") {
					t.Fatalf("got %s outside extracted/", p)
				}
			}
		})
	}
}
