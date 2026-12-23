package rardecode

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/testsize"
)

var updateFixtures = flag.Bool("update-fixtures", false, "rewrite testdata/sets with the rar programs found")

// setsDirs are the directories of committed sets: this package's, made
// to exercise the decoders, and the mapping package's, which are mostly
// stored but come from seven rar versions.
var setsDirs = []string{"testdata/sets", "../postproc/rarmap/testdata/sets"}

// want is a set's want.json: how it was made and what it holds.
type want struct {
	Program string            `json:"program"`
	Args    string            `json:"args"`
	Files   map[string]string `json:"files,omitempty"`
	// Upstream is the error upstream rardecode v2.4.6 ends with on a
	// set that unrar and this package read: one of the faults in how it
	// places filters (upstreamFilterPositions).
	Upstream string `json:"upstream,omitempty"`
}

func readWant(t testing.TB, dir string) want {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(dir, "want.json"))
	if err != nil {
		t.Fatalf("read want.json: %v", err)
	}

	var w want
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("parse want.json: %v", err)
	}

	return w
}

// differsFromUpstream tells whether damaged copies of a committed set
// of this package may be read differently by upstream: a set upstream
// fails on as it is, or one with BLAKE2sp hashes, which upstream does
// not check.
func differsFromUpstream(t testing.TB, name string) bool {
	t.Helper()

	w := readWant(t, filepath.Join("testdata", "sets", name))

	return w.Upstream != "" || strings.Contains(w.Args, "-htb")
}

// unrarSums extracts the set with unrar, if it is installed, and returns
// the sha256 of every file it wrote, by name with forward slashes. It
// returns nil when there is no unrar or unrar fails.
func unrarSums(t *testing.T, first, pass string) map[string]string {
	t.Helper()

	bin, err := exec.LookPath("unrar")
	if err != nil {
		return nil
	}

	out := t.TempDir()
	p := "-p-"

	if pass != "" {
		p = "-p" + pass
	}

	cmd := exec.Command(bin, "x", "-o+", "-inul", p, first, out+string(filepath.Separator))
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")

	if err := cmd.Run(); err != nil {
		return nil
	}

	sums := map[string]string{}

	err = filepath.Walk(out, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}

		// unrar makes a link of a link entry.
		if !info.Mode().IsRegular() {
			rel, _ := filepath.Rel(out, path)
			sums[filepath.ToSlash(rel)] = ""

			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		rel, _ := filepath.Rel(out, path)
		sum := sha256.Sum256(data)
		sums[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])

		return nil
	})
	if err != nil {
		t.Fatalf("read what unrar wrote: %v", err)
	}

	return sums
}

// largeSet is the unpacked size from which a set that upstream fails on
// is decoded less often where coverage is counted under the race
// detector (testsize): a decoder of this package takes seven seconds
// there for 36 MiB that take it a tenth of a second in a plain run.
const largeSet = 16 << 20

// unpackedSize adds up the sizes the headers of a set give its files. A
// set that cannot be listed counts as empty.
func unpackedSize(first, pass string) int64 {
	files, err := List(first, forkOptions(pass, 0)...)
	if err != nil {
		return 0
	}

	var total int64
	for _, f := range files {
		total += f.UnPackedSize
	}

	return total
}

// checkSet proves one set on disk: every decoder agrees, the output is
// what w says (if it says), and what unrar writes (if installed). A set
// that w says upstream fails on must fail so, with upstream and with
// this package placing filters as upstream does, and be read by this
// package as shipped.
func checkSet(t *testing.T, dir string, w want) {
	t.Helper()

	first := firstVolume(t, dir)
	pass := password(w.Args)
	open := func(im impl) (*archive, error) { return im.open(first, pass) }

	var got trace

	if w.Upstream == "" {
		got = same(t, allImpls, open, 1<<40)
	} else {
		// A large set, where coverage is counted under the race detector
		// (see sampled and largeSet), is decoded twice and not four
		// times: by upstream, which has to fail as w says, and by this
		// package as shipped, whose output the checksums and unrar have
		// to agree with. That this package fails as upstream does when
		// it is told to, and that it reads the set with its fast loops
		// off, is left to the other runs.
		theirImpls, own := upstreamImpls, ownImpls
		if testsize.Reduced() && unpackedSize(first, pass) > largeSet {
			theirImpls, own = []impl{implUpstream}, []impl{implFast}
		}

		theirs := same(t, theirImpls, open, 1<<40)
		if !theirs.failsWith(w.Upstream) {
			t.Fatalf("upstream is to fail with %q, and does this:\n%v", w.Upstream, theirs)
		}

		got = same(t, own, open, 1<<40)
		if got.failed() {
			t.Fatalf("a set that unrar reads is not read here:\n%v", got)
		}
	}

	sums := map[string]string{}

	for _, e := range got.Entries {
		if e.Err != "" {
			// A set upstream cannot read is not read here either: that
			// the decoders agree is all there is to prove.
			t.Logf("no decoder reads %s: %s", e.Name, e.Err)
			return
		}

		if !e.Dir {
			sums[e.Name] = e.Sum
		}
	}

	if got.Err != "" {
		t.Logf("no decoder reads the set to its end: %s", got.Err)
		return
	}

	for name, sum := range w.Files {
		if sums[name] != sum {
			t.Fatalf("%s: sha256 %q, want %s\n%v", name, sums[name], sum, got)
		}
	}

	ref := unrarSums(t, first, pass)
	if ref == nil {
		return
	}

	for name, sum := range ref {
		if sum != "" && sums[name] != sum {
			t.Fatalf("%s: sha256 %q, unrar wrote %s\n%v", name, sums[name], sum, got)
		}
	}

	for _, e := range got.Entries {
		if _, ok := ref[e.Name]; !ok && e.Size > 0 {
			t.Fatalf("%s: decoded here, but unrar wrote no such file", e.Name)
		}
	}
}

// TestFixtures decodes every committed set with upstream and with this
// package, fast loops on and off, and compares all three with each
// other, with the checksums recorded when the set was made, and with
// unrar when it is installed. It needs no rar program.
func TestFixtures(t *testing.T) {
	count := 0

	for _, sets := range setsDirs {
		dirs, err := filepath.Glob(filepath.Join(sets, "*"))
		if err != nil {
			t.Fatal(err)
		}

		for _, dir := range dirs {
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				continue
			}

			count++

			t.Run(filepath.Base(dir), func(t *testing.T) {
				checkSet(t, dir, readWant(t, dir))
			})
		}
	}

	if count < 50 {
		t.Fatalf("found %d sets, want the mapping package's 50 and this package's own", count)
	}
}

// setFile is one input file of a set to build.
type setFile struct {
	name string
	kind string
	size int
}

// setCase is one set to build with a rar program.
type setCase struct {
	name  string
	files []setFile
	args  []string
	// rar4 asks for the RAR 4 format, which needs a rar older than 7.
	rar4 bool
	// program names one old rar (as rar420) instead of the newest found.
	program string
	// fixture marks a case small enough to commit under testdata/sets.
	fixture bool
	// upstream is the error upstream ends with on the set, if it fails.
	upstream string
}

func one(kind string, size int) []setFile { return []setFile{{"movie.mkv", kind, size}} }

var solidFiles = []setFile{{"a.bin", "mixed", 70 << 10}, {"sub/b.txt", "text", 50 << 10}, {"c.bin", "mixed", 60 << 10}}

// nestedFiles are archived by name, so the set holds no entry for any
// of their directories.
var nestedFiles = []setFile{{"top.txt", "text", 2 << 10}, {"deep/a/one.txt", "text", 3 << 10}, {"deep/b/two.txt", "mixed", 3 << 10},
	{"deep/c.txt", "text", 2 << 10}, {"deep/d.txt", "text", 2 << 10}, {"deep/e.txt", "text", 2 << 10}}

// setCases are the sets TestGenerated builds. Those marked fixture are
// the ones committed; the rest are too large to commit and run only
// where a rar program is installed.
var setCases = []setCase{
	// RAR 5 format, every method, dictionaries smaller and larger than
	// the file. The window is never smaller than 256 KiB.
	{name: "r5-m1", files: one("mixed", 300<<10), args: []string{"-m1", "-md128k"}, fixture: true},
	{name: "r5-m2", files: one("mixed", 150<<10), args: []string{"-m2", "-md256k"}, fixture: true},
	{name: "r5-m3", files: one("mixed", 300<<10), args: []string{"-m3", "-md128k"}, fixture: true},
	{name: "r5-m4", files: one("mixed", 150<<10), args: []string{"-m4", "-md1m"}, fixture: true},
	{name: "r5-m5", files: one("mixed", 300<<10), args: []string{"-m5", "-md128k"}, fixture: true},
	{name: "r5-solid", files: solidFiles, args: []string{"-m3", "-s", "-md128k"}, fixture: true},
	// Directories the file system has to make up (fs_test.go). Files of a
	// solid set cannot be opened by name, so this one is not solid.
	{name: "r5-nested", files: nestedFiles, args: []string{"-m3"}, fixture: true},
	{name: "r5-volumes", files: one("mixed", 200<<10), args: []string{"-m3", "-md128k", "-v20k"}, fixture: true},
	{name: "r5-x86", files: one("x86", 120<<10), args: []string{"-m3", "-mcE+"}, fixture: true},
	{name: "r5-delta", files: one("wav", 120<<10), args: []string{"-m3", "-mcD+"}, fixture: true},
	{name: "r5-table", files: one("table", 120<<10), args: []string{"-m3"}, fixture: true},
	// rar 5.50 is the last here to use the ARM filter.
	{name: "r5-arm", files: one("arm", 120<<10), args: []string{"-m5"}, program: "rar550", fixture: true},
	{name: "r5-rar550", files: one("mixed", 150<<10), args: []string{"-m3"}, program: "rar550", fixture: true},
	{name: "r5-runs", files: one("runs", 300<<10), args: []string{"-m3", "-md128k"}, fixture: true},
	{name: "r5-text", files: one("text", 150<<10), args: []string{"-m5"}, fixture: true},
	{name: "r5-blake2", files: one("mixed", 60<<10), args: []string{"-m3", "-htb"}, fixture: true},
	// BLAKE2sp over stored data, where nothing else can tell a changed
	// byte; of a file in several volumes, whose last part holds the hash;
	// and of an encrypted file, whose hash is stored keyed.
	{name: "r5-blake2-stored", files: one("text", 6<<10), args: []string{"-m0", "-htb"}, fixture: true},
	{name: "r5-blake2-volumes", files: one("mixed", 40<<10), args: []string{"-m0", "-htb", "-v20k"}, fixture: true},
	{name: "r5-blake2-encrypted", files: one("text", 6<<10), args: []string{"-m3", "-htb", "-psecret"}, fixture: true},
	{name: "r5-encrypted", files: one("mixed", 60<<10), args: []string{"-m3", "-psecret"}, fixture: true},
	{name: "r5-encrypted-headers", files: one("mixed", 60<<10), args: []string{"-m3", "-hpsecret", "-v20k"}, fixture: true},
	{name: "r5-tiny", files: one("text", 6<<10), args: []string{"-m3"}, fixture: true},
	{name: "r5-tiny-x86", files: one("x86", 6<<10), args: []string{"-m3", "-mcE+"}, fixture: true},
	{name: "r5-tiny-delta", files: one("table", 6<<10), args: []string{"-m3", "-mcD+"}, fixture: true},

	// RAR 4 format: the RAR 3 algorithm, with its PPM text model and the
	// filters it runs as programs for its virtual machine.
	{name: "r4-m1", files: one("mixed", 300<<10), args: []string{"-m1", "-md64k"}, rar4: true, fixture: true},
	{name: "r4-m2", files: one("mixed", 150<<10), args: []string{"-m2", "-md256k"}, rar4: true, fixture: true},
	{name: "r4-m3", files: one("mixed", 300<<10), args: []string{"-m3", "-md128k"}, rar4: true, fixture: true},
	{name: "r4-m4", files: one("mixed", 150<<10), args: []string{"-m4", "-md1024k"}, rar4: true, fixture: true},
	{name: "r4-m5", files: one("mixed", 300<<10), args: []string{"-m5", "-md64k"}, rar4: true, fixture: true},
	{name: "r4-solid", files: solidFiles, args: []string{"-m5", "-s", "-md64k"}, rar4: true, fixture: true},
	{name: "r4-volumes", files: one("mixed", 200<<10), args: []string{"-m5", "-md64k", "-v20k"}, rar4: true, fixture: true},
	{name: "r4-ppm", files: one("text", 150<<10), args: []string{"-m5", "-mct+"}, rar4: true, fixture: true},
	{name: "r4-ppm-mixed", files: one("mixed", 100<<10), args: []string{"-m3", "-mct+"}, rar4: true, fixture: true},
	{name: "r4-x86", files: one("x86", 120<<10), args: []string{"-m3", "-mcE+"}, rar4: true, fixture: true},
	{name: "r4-delta", files: one("table", 120<<10), args: []string{"-m3", "-mcD+"}, rar4: true, fixture: true},
	{name: "r4-audio", files: one("wav", 120<<10), args: []string{"-m3", "-mcA+"}, rar4: true, fixture: true},
	{name: "r4-rgb", files: one("rgb", 120<<10), args: []string{"-m3", "-mcC+"}, rar4: true, fixture: true},
	{name: "r4-auto", files: []setFile{{"a.wav", "wav", 60 << 10}, {"b.bmp", "rgb", 60 << 10}, {"c.exe", "x86", 60 << 10},
		{"d.txt", "text", 60 << 10}}, args: []string{"-m5"}, rar4: true, fixture: true},
	{name: "r4-runs", files: one("runs", 300<<10), args: []string{"-m3", "-md64k"}, rar4: true, fixture: true},
	{name: "r4-encrypted", files: one("mixed", 60<<10), args: []string{"-m3", "-psecret"}, rar4: true, fixture: true},
	{name: "r4-encrypted-headers", files: one("mixed", 60<<10), args: []string{"-m3", "-hpsecret", "-v20k"}, rar4: true, fixture: true},
	{name: "r4-tiny", files: one("text", 6<<10), args: []string{"-m3", "-mct-"}, rar4: true, fixture: true},
	{name: "r4-tiny-ppm", files: one("text", 6<<10), args: []string{"-m5", "-mct+"}, rar4: true, fixture: true},
	{name: "r4-tiny-x86", files: one("x86", 6<<10), args: []string{"-m3", "-mcE+"}, rar4: true, fixture: true},
	// Only rar older than 5 takes -mcI+, the Itanium filter.
	{name: "r4-itanium", files: one("mixed", 100<<10), args: []string{"-m3", "-mcI+"}, rar4: true, program: "rar420", fixture: true},
	{name: "r4-rar420", files: one("mixed", 150<<10), args: []string{"-m3"}, rar4: true, program: "rar420", fixture: true},
	{name: "r4-rar393", files: one("mixed", 150<<10), args: []string{"-m5"}, rar4: true, program: "rar393", fixture: true},

	// Sets rar wrote, unrar reads and upstream fails on, one for each way
	// it misplaces a filter (upstreamFilterPositions).
	//
	// A filter block across the end of the window, and the next filter
	// queued while the window is filled for the rest of it. In a solid
	// archive the second file starts anywhere in the window, and rar
	// cuts its filter blocks at multiples of 64 KiB of the file. rar 7.00
	// names each filter where its block starts; rar 6.24 writing the RAR
	// 4 format names those of 256 KiB at once.
	{name: "r5-filter-across-window", files: []setFile{{"a.dbf", "table", 150000}, {"b.dbf", "table", 200001}},
		args: []string{"-m3", "-s", "-md256k"}, fixture: true, upstream: "rardecode: invalid filter"},
	{name: "r4-filter-across-window", files: []setFile{{"a.dbf", "table", 70000}, {"b.dbf", "table", 267144}},
		args: []string{"-m3", "-s", "-md256k", "-v20k"}, rar4: true, fixture: true, upstream: "rardecode: invalid filter"},
	// A filter queued a few hundred bytes before the end of one window
	// for a block in the next, after a window without filters. rar 3.00
	// to 4.11 name a filter that far before the 32 KiB it is for; upstream
	// runs it a window early and the checksum fails.
	// More filters in one window than upstream will queue: 36 MiB that
	// change kind every 2 KiB, with a dictionary that holds all of it.
	{name: "r5-many-filters", files: one("tiles", 36<<20), args: []string{"-m3", "-md64m"}, fixture: true,
		upstream: "rardecode: too many filters"},
	{name: "r4-filter-window-ahead", files: one("runs+table@262200", 290000), args: []string{"-m3", "-md64"}, rar4: true,
		program: "rar393", fixture: true, upstream: "rardecode: bad file checksum"},

	// Too large to commit: files several times the dictionary, so that
	// matches reach back across the end of the window many times over.
	{name: "big-r5-m1", files: one("mixed", 12<<20), args: []string{"-m1", "-md1m"}},
	{name: "big-r5-m3", files: one("mixed", 24<<20), args: []string{"-m3", "-md4m"}},
	{name: "big-r5-m5", files: one("mixed", 12<<20), args: []string{"-m5", "-md128k"}},
	{name: "big-r5-m3-32m", files: one("mixed", 40<<20), args: []string{"-m3", "-md32m", "-v7m"}},
	{name: "big-r5-solid", files: []setFile{{"a.bin", "mixed", 5 << 20}, {"b.exe", "x86", 3 << 20}, {"c.wav", "wav", 3 << 20},
		{"d.bin", "mixed", 5 << 20}, {"e.arm", "arm", 2 << 20}}, args: []string{"-m4", "-s", "-md2m"}},
	{name: "big-r5-blake2", files: one("mixed", 12<<20), args: []string{"-m2", "-md2m", "-htb"}},
	{name: "big-r4-m1", files: one("mixed", 12<<20), args: []string{"-m1", "-md1024k"}, rar4: true},
	{name: "big-r4-m3", files: one("mixed", 24<<20), args: []string{"-m3", "-md4096k"}, rar4: true},
	{name: "big-r4-m5", files: one("mixed", 24<<20), args: []string{"-m5", "-md4096k", "-v5m"}, rar4: true},
	{name: "big-r4-m5-64k", files: one("mixed", 12<<20), args: []string{"-m5", "-md64k"}, rar4: true},
	{name: "big-r4-solid", files: []setFile{{"a.bin", "mixed", 5 << 20}, {"b.exe", "x86", 3 << 20}, {"c.wav", "wav", 3 << 20},
		{"d.txt", "text", 3 << 20}, {"e.bmp", "rgb", 3 << 20}, {"f.bin", "mixed", 5 << 20}}, args: []string{"-m5", "-s", "-md512k"},
		rar4: true},
	{name: "big-r4-ppm", files: one("text", 8<<20), args: []string{"-m5", "-mct+"}, rar4: true},
}

// rarProgram is a rar program.
type rarProgram struct {
	label string
	path  string
	major int
}

// formatArgs returns the switch that makes the program write the RAR 4
// or the RAR 5 format, and false if it cannot write it.
func (p *rarProgram) formatArgs(rar4 bool) ([]string, bool) {
	switch {
	case p.major < 5:
		return nil, rar4
	case rar4:
		return []string{"-ma4"}, p.major < 7
	default:
		return []string{"-ma5"}, true
	}
}

// rarPrograms finds the rar programs by label, such as rar624: rar on
// the PATH, and the ones called rar<version> in the directory
// RARMAP_RAR_DIR names, which the mapping package's tests use too (see
// testdata/README.md). It also returns the newest that writes each format.
func rarPrograms() (all map[string]*rarProgram, rar5, rar4 *rarProgram) {
	all = map[string]*rarProgram{}

	var paths []string

	if dir := os.Getenv("RARMAP_RAR_DIR"); dir != "" {
		paths, _ = filepath.Glob(filepath.Join(dir, "rar[0-9]*"))
		sort.Strings(paths)
	}

	if p, err := exec.LookPath("rar"); err == nil {
		paths = append(paths, p)
	}

	for _, p := range paths {
		out, _ := exec.Command(p).CombinedOutput()

		m := reVersion.FindSubmatch(out)
		if m == nil {
			continue
		}

		major, _ := strconv.Atoi(string(m[1]))
		prog := &rarProgram{label: "rar" + string(m[1]) + string(m[2]), path: p, major: major}
		all[prog.label] = prog

		if _, ok := prog.formatArgs(false); ok && (rar5 == nil || major >= rar5.major) {
			rar5 = prog
		}

		if _, ok := prog.formatArgs(true); ok && (rar4 == nil || major >= rar4.major) {
			rar4 = prog
		}
	}

	return all, rar5, rar4
}

// build makes the case's set in dir and returns its input files by name
// and what to record of it.
func (c setCase) build(t *testing.T, prog *rarProgram, dir string) (map[string][]byte, want) {
	t.Helper()

	format, ok := prog.formatArgs(c.rar4)
	if !ok {
		t.Fatalf("%s cannot write the format of %s", prog.label, c.name)
	}

	src := t.TempDir()
	inputs := map[string][]byte{}

	var names []string

	for i, f := range c.files {
		data := payload(f.kind, f.size, uint64(len(c.name))*1000+uint64(i))
		inputs[f.name] = data
		names = append(names, f.name)

		p := filepath.Join(src, filepath.FromSlash(f.name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}

	args := slices.Concat([]string{"a", "-idq", "-r"}, format, c.args)
	cmd := exec.Command(prog.path, slices.Concat(args, []string{filepath.Join(abs, "set.rar")}, names)...)
	cmd.Dir = src

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", prog.label, strings.Join(args, " "), err, out)
	}

	w := want{Program: prog.label, Args: strings.Join(slices.Concat(format, c.args), " "), Files: map[string]string{}, Upstream: c.upstream}

	for name, data := range inputs {
		sum := sha256.Sum256(data)
		w.Files[name] = hex.EncodeToString(sum[:])
	}

	return inputs, w
}

// TestGenerated builds sets with the rar programs it finds and proves
// each against its input files, upstream and unrar. With -update-fixtures
// it also rewrites the committed sets (see testdata/README.md). It skips
// without a rar program, and skips the RAR 4 format cases without an old
// one.
func TestGenerated(t *testing.T) {
	all, rar5, rar4 := rarPrograms()
	if len(all) == 0 {
		t.Skip("no rar program found")
	}

	if *updateFixtures {
		for _, label := range []string{"rar393", "rar420", "rar550", "rar624", "rar700"} {
			if all[label] == nil {
				t.Fatalf("-update-fixtures needs rar 7.00 on the PATH and rar393, rar420, rar550 and rar624 in RARMAP_RAR_DIR; no %s", label)
			}
		}

		rar5, rar4 = all["rar700"], all["rar624"]
	}

	for _, c := range setCases {
		prog := rar5

		switch {
		case c.program != "":
			prog = all[c.program]
		case c.rar4:
			prog = rar4
		}

		t.Run(c.name, func(t *testing.T) {
			if prog == nil {
				t.Skip("no rar program that writes this set")
			}

			if !c.fixture && (testing.Short() || raceEnabled) {
				t.Skip("large set")
			}

			// What is left here is a committed set made again. Where
			// coverage is counted under the race detector (testsize) the
			// committed one, which TestFixtures decodes, is enough.
			if testsize.Reduced() && !*updateFixtures {
				t.Skip("TestFixtures decodes the committed set")
			}

			dir := t.TempDir()
			if c.fixture && *updateFixtures {
				// Only the sets that -run selects are written again.
				dir = filepath.Join("testdata", "sets", c.name)
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}

				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
			}

			inputs, w := c.build(t, prog, dir)
			checkSet(t, dir, w)

			// The decoders agree with each other and with unrar; that the
			// set holds what went in is rar's part, checked all the same.
			got := run(implFast, func() (*archive, error) { return implFast.open(firstVolume(t, dir), password(w.Args)) },
				byWriteTo, 1<<40, func(name string, data []byte) {
					if sha256.Sum256(data) != sha256.Sum256(inputs[name]) {
						t.Fatalf("%s: differs from the file that was archived", name)
					}

					delete(inputs, name)
				})
			if got.Err != "" || len(inputs) != 0 {
				t.Fatalf("decoded with %d files left over:\n%v", len(inputs), got)
			}

			if c.fixture && *updateFixtures {
				raw, err := json.MarshalIndent(w, "", "  ")
				if err != nil {
					t.Fatal(err)
				}

				if err := os.WriteFile(filepath.Join(dir, "want.json"), append(raw, '\n'), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
