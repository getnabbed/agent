package rarmap

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// These tests build real sets with the real rar program and prove the
// mapping against them. They skip when no rar is installed. Old rar
// versions, which write the RAR 4 format, are found in the directory
// RARMAP_RAR_DIR names (see testdata/README.md).

var updateFixtures = flag.Bool("update-fixtures", false, "rewrite testdata/sets from the rar matrix")

// rarBin is one rar program and the archive formats it can write.
type rarBin struct {
	label   string
	path    string
	formats []rarFormat
}

// rarFormat is a format a rar program writes and the switch selecting it.
type rarFormat struct {
	format Format
	flag   string
}

var reRarVersion = regexp.MustCompile(`RAR (\d+)\.(\d+)`)

// rarBins finds the rar programs to test with.
func rarBins(t testing.TB) []rarBin {
	t.Helper()

	var paths []string
	if p, err := exec.LookPath("rar"); err == nil {
		paths = append(paths, p)
	}

	if dir := os.Getenv("RARMAP_RAR_DIR"); dir != "" {
		more, _ := filepath.Glob(filepath.Join(dir, "rar[0-9]*"))
		sort.Strings(more)
		paths = append(paths, more...)
	}

	var bins []rarBin

	for _, p := range paths {
		if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}

		out, _ := exec.Command(p).CombinedOutput()

		m := reRarVersion.FindSubmatch(out)
		if m == nil {
			continue
		}

		major, _ := strconv.Atoi(string(m[1]))
		b := rarBin{label: "rar" + string(m[1]) + string(m[2]), path: p}

		switch {
		case major < 5:
			b.formats = []rarFormat{{FormatRAR4, ""}}
		case major < 7:
			b.formats = []rarFormat{{FormatRAR4, "-ma4"}, {FormatRAR5, "-ma5"}}
		default:
			b.formats = []rarFormat{{FormatRAR5, ""}}
		}

		bins = append(bins, b)
	}

	if len(bins) == 0 {
		t.Skip("no rar program found")
	}

	return bins
}

// input is one file or directory put into a set.
type input struct {
	path string
	size int // -1 for a directory
}

// rarCase is one set to build.
type rarCase struct {
	name     string
	inputs   []input
	volume   string   // the -v switch value; empty for a single archive
	args     []string // further switches
	comment  string   // archive comment, set through -z
	eligible bool
	// fixture marks a case small enough to commit under testdata/sets.
	fixture bool
	// only restricts the case to one format, zero for both.
	only Format
}

func content(name string, size int) []byte {
	sum := sha256.Sum256([]byte(name))
	rng := rand.NewChaCha8(sum)
	data := make([]byte, size)
	_, _ = rng.Read(data)

	return data
}

var longName = strings.Repeat("A.Very.Long.Release.Name.", 8) + "mkv"

var rarCases = []rarCase{
	{name: "one-file", inputs: []input{{"movie.mkv", 3000}}, volume: "700b", eligible: true, fixture: true},
	{name: "one-file-single", inputs: []input{{"movie.mkv", 1500}}, eligible: true, fixture: true},
	{name: "tiny-volumes", inputs: []input{{"movie.mkv", 9000}}, volume: "500b", eligible: true},
	{name: "smaller-than-volume", inputs: []input{{"small.bin", 300}}, volume: "1000b", eligible: true, fixture: true},
	{name: "several-files", inputs: []input{{"a.mkv", 1200}, {"b.mkv", 700}, {"c.nfo", 120}, {"d.mkv", 1500}},
		volume: "700b", eligible: true, fixture: true},
	{name: "empty-files", inputs: []input{{"empty.txt", 0}, {"a.mkv", 1500}, {"z-empty.txt", 0}}, volume: "700b",
		eligible: true, fixture: true},
	{name: "only-empty", inputs: []input{{"empty.txt", 0}}, eligible: true},
	{name: "directories", inputs: []input{{"dir", -1}, {"dir/sub", -1}, {"dir/sub/a.mkv", 1500}, {"dir/b.nfo", 90},
		{"emptydir", -1}}, volume: "700b", args: []string{"-r"}, eligible: true, fixture: true},
	{name: "recovery-record", inputs: []input{{"movie.mkv", 3000}}, volume: "1500b", args: []string{"-rr5p"},
		eligible: true, fixture: true},
	{name: "recovery-record-big", inputs: []input{{"movie.mkv", 200000}, {"b.nfo", 500}}, volume: "50k",
		args: []string{"-rr10p"}, eligible: true},
	{name: "comment", inputs: []input{{"movie.mkv", 2000}}, volume: "900b", comment: "A release comment.\nSecond line.\n",
		eligible: true, fixture: true},
	{name: "long-name", inputs: []input{{longName, 2000}}, volume: "1000b", eligible: true, fixture: true},
	{name: "unicode-name", inputs: []input{{"Fête du cinéma — 映画.mkv", 2000}, {"dir-ü", -1}, {"dir-ü/ñ.nfo", 50}},
		volume: "900b", args: []string{"-r"}, eligible: true, fixture: true},
	// RAR 4 on Unix cannot store a character outside the basic plane.
	{name: "emoji-name", inputs: []input{{"Film 🎬 night.mkv", 2000}}, volume: "900b", eligible: true, fixture: true,
		only: FormatRAR5},
	{name: "quick-open", inputs: []input{{"a.mkv", 1500}, {"b.mkv", 700}}, volume: "900b", args: []string{"-qo+"},
		eligible: true, fixture: true, only: FormatRAR5},
	{name: "blake2", inputs: []input{{"a.mkv", 1500}}, volume: "700b", args: []string{"-htb"}, only: FormatRAR5,
		fixture: true},
	{name: "large-volumes", inputs: []input{{"movie.mkv", 5 << 20}, {"sample.mkv", 300000}}, volume: "1m", eligible: true},
	{name: "times", inputs: []input{{"movie.mkv", 2000}}, volume: "900b", args: []string{"-tsm", "-tsc", "-tsa"},
		eligible: true, fixture: true},
	{name: "old-names", inputs: []input{{"movie.mkv", 3000}}, volume: "700b", args: []string{"-vn"}, eligible: true,
		fixture: true, only: FormatRAR4},
	// rar does not make a solid archive of stored files, whatever -s says.
	{name: "solid-stored", inputs: []input{{"a.mkv", 2500}, {"b.mkv", 1700}}, volume: "1000b", args: []string{"-s"},
		eligible: true},

	{name: "compressed", inputs: []input{{"movie.mkv", 3000}}, volume: "700b", args: []string{"-m3"}, fixture: true},
	{name: "compressed-best", inputs: []input{{"text.txt", -2}}, volume: "1000b", args: []string{"-m5"}},
	{name: "encrypted-data", inputs: []input{{"movie.mkv", 3000}}, volume: "700b", args: []string{"-psecret"}, fixture: true},
	{name: "encrypted-headers", inputs: []input{{"movie.mkv", 3000}}, volume: "700b", args: []string{"-hpsecret"},
		fixture: true},
	{name: "solid", inputs: []input{{"a.txt", -2}, {"b.txt", -2}}, volume: "1000b", args: []string{"-m3", "-s"}, fixture: true},
	{name: "symlink", inputs: []input{{"movie.mkv", 1500}, {"link", -3}}, volume: "700b", args: []string{"-ol"}, fixture: true},
	{name: "mixed-methods", inputs: []input{{"a.mkv", 2500}, {"b.txt", -2}}, volume: "1000b", args: []string{"-m3", "-msmkv"}},
}

// fixtureFrom says which programs' sets are committed: every fixture
// case from one RAR 4 and one RAR 5 writer, and a few cases from the
// others for the quirks of their versions.
var fixtureFrom = map[string][]string{
	"rar420": nil,
	"rar700": nil,
	"rar393": {"one-file", "unicode-name"},
	"rar500": {"one-file", "recovery-record"},
	"rar550": {"one-file"},
	"rar624": {"one-file", "recovery-record", "directories"},
}

func (c rarCase) isFixture(bin rarBin) bool {
	only, ok := fixtureFrom[bin.label]

	return c.fixture && ok && (only == nil || slices.Contains(only, c.name))
}

// build makes the case's set with rar in a fresh directory and returns
// the volumes and the files that went in.
func (c rarCase) build(t testing.TB, bin rarBin, f rarFormat) (vols, want map[string][]byte, dirs []string) {
	t.Helper()

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	out := filepath.Join(dir, "out")
	want = map[string][]byte{}

	for _, d := range []string{src, out} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var names []string

	for _, in := range c.inputs {
		p := filepath.Join(src, filepath.FromSlash(in.path))

		var err error

		switch in.size {
		case -1:
			err = os.MkdirAll(p, 0o755)
			dirs = append(dirs, in.path)
		case -2: // compressible text
			err = os.WriteFile(p, []byte(strings.Repeat("the quick brown fox jumps over the lazy dog\n", 300)), 0o644)
		case -3:
			err = os.Symlink("movie.mkv", p)
		default:
			want[in.path] = content(in.path, in.size)
			err = os.WriteFile(p, want[in.path], 0o644)
		}

		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(in.path, "/") {
			names = append(names, in.path)
		}
	}

	args := []string{"a", "-m0", "-idq", "-y"}
	if c.volume != "" {
		args = append(args, "-v"+c.volume)
	}

	if f.flag != "" {
		args = append(args, f.flag)
	}

	if c.comment != "" {
		cf := filepath.Join(dir, "comment.txt")
		if err := os.WriteFile(cf, []byte(c.comment), 0o644); err != nil {
			t.Fatal(err)
		}

		args = append(args, "-z"+cf)
	}

	args = append(args, c.args...)
	args = append(args, "--", filepath.Join(out, "set.rar"))
	args = append(args, names...)

	cmd := exec.Command(bin.path, args...)
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")

	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", bin.label, args, err, msg)
	}

	return readDir(t, out), want, dirs
}

func readDir(t testing.TB, dir string) map[string][]byte {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	out := map[string][]byte{}

	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".json") || strings.HasSuffix(e.Name(), ".par2") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		out[e.Name()] = data
	}

	return out
}

// fixtureWant is the want.json of a committed set.
type fixtureWant struct {
	Program  string `json:"program"`
	Args     string `json:"args"`
	Eligible bool   `json:"eligible"`
	// Reason is why a set is not eligible.
	Reason string `json:"reason,omitempty"`
	// RardecodeFails marks a set rardecode cannot read.
	RardecodeFails bool `json:"rardecode_fails,omitempty"`
	// Files maps each file's name to the sha256 of its content.
	Files map[string]string `json:"files,omitempty"`
	Dirs  []string          `json:"dirs,omitempty"`
}

func (c rarCase) applies(bin rarBin, f rarFormat) bool {
	return c.only == 0 || c.only == f.format
}

func sums(files map[string][]byte) map[string]string {
	out := map[string]string{}

	for name, data := range files {
		sum := sha256.Sum256(data)
		out[name] = hex.EncodeToString(sum[:])
	}

	return out
}

// reason strips the volume name resolveSet puts before an error, which
// depends on the order volumes were read in.
func reason(err error) string {
	_, after, _ := strings.Cut(err.Error(), ErrNotEligible.Error()+": ")

	return after
}

func TestRarMatrix(t *testing.T) {
	bins := rarBins(t)

	for _, bin := range bins {
		for _, f := range bin.formats {
			for _, c := range rarCases {
				if !c.applies(bin, f) {
					continue
				}

				t.Run(fmt.Sprintf("%s/%v/%s", bin.label, f.format, c.name), func(t *testing.T) {
					vols, want, _ := c.build(t, bin, f)
					fw := fixtureWant{
						Program:  bin.label,
						Args:     strings.Join(append([]string{"a", "-m0", "-v" + c.volume, f.flag}, c.args...), " "),
						Eligible: c.eligible,
					}

					if c.eligible {
						// rardecode refuses the recovery record header of
						// RAR 5.00, whose extra record size is a byte short.
						fw.RardecodeFails = bin.label == "rar500" && f.format == FormatRAR5 &&
							strings.HasPrefix(c.name, "recovery-record")

						m, _ := checkSet(t, vols, want, 1, fw.RardecodeFails)
						fw.Dirs = m.Dirs
						fw.Files = sums(want)

						checkUnrar(t, vols, want)
						t.Log(describe(m))
					} else {
						err := mustNotResolve(t, vols)
						fw.Reason = reason(err)
						t.Log(err)
					}

					if *updateFixtures && c.isFixture(bin) {
						writeFixture(t, fmt.Sprintf("%s-%s-%v", c.name, bin.label, f.format), vols, fw)
					}
				})
			}
		}
	}
}

// TestFixtures runs the committed sets, which need no rar program.
func TestFixtures(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "sets", "*"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no fixtures under testdata/sets (err %v)", err)
	}

	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, "want.json"))
			if err != nil {
				t.Fatal(err)
			}

			var fw fixtureWant
			if err := json.Unmarshal(data, &fw); err != nil {
				t.Fatal(err)
			}

			vols := readDir(t, dir)

			if !fw.Eligible {
				if err := mustNotResolve(t, vols); reason(err) != fw.Reason {
					t.Fatalf("refused with %q, want %q", reason(err), fw.Reason)
				}

				return
			}

			var want map[string][]byte

			if fw.RardecodeFails {
				// Without rardecode the originals are the only
				// reference; they are made from their names.
				want = map[string][]byte{}
				for name := range fw.Files {
					want[name] = content(name, fixtureSize(t, fw, name))
				}
			}

			m, st := checkSet(t, vols, want, 7, fw.RardecodeFails)

			got := map[string][]byte{}
			for i, f := range m.Files {
				got[f.Name] = st.files[i].(memStore)
			}

			if !reflect.DeepEqual(sums(got), fw.Files) {
				t.Fatalf("file checksums = %v, want %v", sums(got), fw.Files)
			}

			gotDirs, wantDirs := slices.Clone(m.Dirs), slices.Clone(fw.Dirs)
			sort.Strings(gotDirs)
			sort.Strings(wantDirs)

			if !slices.Equal(gotDirs, wantDirs) {
				t.Fatalf("dirs = %q, want %q", gotDirs, wantDirs)
			}
		})
	}
}

// fixtureSize finds the size of a fixture's input file among the cases.
func fixtureSize(t *testing.T, fw fixtureWant, name string) int {
	t.Helper()

	for _, c := range rarCases {
		for _, in := range c.inputs {
			if in.path != name || in.size < 0 {
				continue
			}

			sum := sha256.Sum256(content(name, in.size))
			if hex.EncodeToString(sum[:]) == fw.Files[name] {
				return in.size
			}
		}
	}

	t.Fatalf("no case makes %q", name)

	return 0
}

func writeFixture(t *testing.T, name string, vols map[string][]byte, fw fixtureWant) {
	t.Helper()

	dir := filepath.Join("testdata", "sets", name)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	for vol, data := range vols {
		if err := os.WriteFile(filepath.Join(dir, vol), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	data, err := json.MarshalIndent(fw, "", "  ")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "want.json"), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// checkUnrar extracts the set with unrar, a third opinion besides the
// originals and rardecode, when it is installed.
func checkUnrar(t *testing.T, vols, want map[string][]byte) {
	t.Helper()

	unrar, err := exec.LookPath("unrar")
	if err != nil {
		return
	}

	dir := t.TempDir()
	out := filepath.Join(dir, "x")

	var first string

	for name, data := range vols {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}

		if v, err := ParseHead(data, int64(len(data))); v != nil && v.Number == 0 && (err == nil || errors.Is(err, ErrNeedMore)) {
			first = name
		}
	}

	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(unrar, "x", "-idq", "-y", filepath.Join(dir, first), out+string(filepath.Separator))
	cmd.Env = append(os.Environ(), "LC_ALL=C.UTF-8")

	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("unrar: %v\n%s", err, msg)
	}

	for name, data := range want {
		got, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name)))
		if err != nil || string(got) != string(data) {
			t.Fatalf("unrar's %q differs from the original (err %v)", name, err)
		}
	}
}

// TestRarBoundaries sweeps file sizes across a whole volume's worth, so
// that somewhere a file ends exactly where a volume ends, and checks every
// set on the way.
func TestRarBoundaries(t *testing.T) {
	if testing.Short() {
		t.Skip("sweeps hundreds of sets")
	}

	for _, bin := range rarBins(t) {
		for _, f := range bin.formats {
			t.Run(fmt.Sprintf("%s/%v", bin.label, f.format), func(t *testing.T) {
				t.Parallel()

				exact, empty := 0, 0

				for size := 600; size < 1150; size++ {
					c := rarCase{inputs: []input{{"a.mkv", size}, {"b.mkv", 333}}, volume: "500b"}
					vols, want, _ := c.build(t, bin, f)

					m, _ := checkSet(t, vols, want, uint64(size), false)
					if t.Failed() {
						t.Fatalf("size %d failed", size)
					}

					p, err := parseSet(vols)
					if err != nil {
						t.Fatal(err)
					}

					for n, v := range p.vols {
						// A file that ends with its volume shows in one of
						// two ways. RAR 4 writers leave the volume's last
						// block uncontinued. RAR 5 writers start the next
						// file there anyway, with an empty first part.
						if k := len(v.Files); n < len(p.vols)-1 && k > 0 && !v.Files[k-1].SplitAfter {
							exact++
						}

						for _, fb := range v.Files {
							if (fb.SplitBefore || fb.SplitAfter) && fb.PackedSize == 0 {
								empty++
							}
						}
					}

					_ = m
				}

				t.Logf("%d volumes ended exactly with a file, %d split files had an empty part", exact, empty)

				if exact+empty == 0 {
					t.Fatal("the sweep never put a file's end on a volume's end")
				}
			})
		}
	}
}
