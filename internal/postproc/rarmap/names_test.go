package rarmap

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// renameEntry returns the volume vol with the entry of the file block fb
// under the name stored, written as the format stores it, its header
// resized to hold it and every header sealed again.
func renameEntry(t testing.TB, vol []byte, format Format, fb FileBlock, stored string) []byte {
	t.Helper()

	old := fb.Name
	if format == FormatRAR4 {
		old = strings.ReplaceAll(old, "/", `\`)
	}

	head := vol[fb.HeaderOff:fb.DataOff]

	at := bytes.Index(head, []byte(old))
	if bytes.Count(head, []byte(old)) != 1 {
		t.Fatalf("the header of %q does not hold its name exactly once", fb.Name)
	}

	nameOff := fb.HeaderOff + int64(at)
	out := slices.Concat(vol[:nameOff], []byte(stored), vol[nameOff+int64(len(old)):])
	hdr := out[fb.HeaderOff:]
	size := len(head) + len(stored) - len(old)

	if format == FormatRAR4 {
		binary.LittleEndian.PutUint16(hdr[5:], uint16(size))
		binary.LittleEndian.PutUint16(hdr[26:], uint16(len(stored)))

		return seal(out)
	}

	// RAR 5 counts the header from after its size field, and the name's
	// length sits right before the name. Both are one byte while small.
	if hdr[4] >= 0x80 || size-5 >= 0x80 || int(hdr[at-1]) != len(old) {
		t.Fatalf("the header of %q is not one this helper can resize", fb.Name)
	}

	hdr[4] = byte(size - 5)
	hdr[at-1] = byte(len(stored))

	return seal(out)
}

// asDirectory returns the volume vol with the entry of the file block fb,
// an empty file, turned into a directory entry.
func asDirectory(t testing.TB, vol []byte, format Format, fb FileBlock) []byte {
	t.Helper()

	if fb.PackedSize != 0 || fb.UnpackedSize != 0 || fb.SplitBefore || fb.SplitAfter {
		t.Fatalf("%q is not an empty file", fb.Name)
	}

	out := slices.Clone(vol)

	if format == FormatRAR4 {
		out[fb.HeaderOff+3] |= file4DictMask
	} else {
		out[unpacked5(out, fb.HeaderOff)-1] |= file5Dir
	}

	return seal(out)
}

// nameEdit changes the entries of a set by name.
type nameEdit struct {
	// rename gives entries another name, in the form the parser returns.
	rename map[string]string
	// raw gives entries another name, in the bytes the header stores.
	raw map[string]string
	// dirs turns empty files into directory entries.
	dirs []string
}

// apply returns the set with the edit made to every volume. A file that
// continues through several volumes is renamed in each.
func (e nameEdit) apply(t testing.TB, vols map[string][]byte) map[string][]byte {
	t.Helper()

	out := map[string][]byte{}

	for file, vol := range vols {
		v, err := Parse(bytes.NewReader(vol), int64(len(vol)))
		if err != nil || !v.Eligible() {
			t.Fatalf("%s: %v, eligible %v", file, err, v.Eligible())
		}

		// From the last entry to the first, so that a header that
		// changes size moves none that is still to be edited.
		for i := len(v.Files) - 1; i >= 0; i-- {
			fb := v.Files[i]

			if slices.Contains(e.dirs, fb.Name) {
				vol = asDirectory(t, vol, v.Format, fb)
			}

			stored, ok := e.raw[fb.Name]
			if name, renamed := e.rename[fb.Name]; renamed {
				stored, ok = name, true

				if v.Format == FormatRAR4 {
					stored = strings.ReplaceAll(name, "/", `\`)
				}
			}

			if ok {
				vol = renameEntry(t, vol, v.Format, fb, stored)
			}
		}

		out[file] = vol
	}

	return out
}

// entries lists the names of a mapping's files and directories, sorted.
func entries(m *Mapping) (files, dirs []string) {
	for _, f := range m.Files {
		files = append(files, f.Name)
	}

	slices.Sort(files)

	return files, slices.Sorted(slices.Values(m.Dirs))
}

// nameCase is a set whose entries are edited, and what must come of it.
type nameCase struct {
	name string
	// set is a fixture by its name without the program and format.
	set  string
	edit nameEdit
	// only limits the case to one format, when it is about how that
	// format stores names.
	only Format
	// want is part of the reason the set is refused for. Empty for a
	// set that must stay eligible.
	want string
}

// The fixtures behind nameCases hold these entries, in archive order:
//
//	directories: file dir/sub/a.mkv (split), file dir/b.nfo,
//	             directories dir/sub, dir, emptydir
//	empty-files: file empty.txt (empty), file a.mkv (split),
//	             file z-empty.txt (empty)
var nameCases = []nameCase{
	{
		name: "a directory entry twice", set: "directories",
		edit: nameEdit{rename: map[string]string{"emptydir": "dir"}},
		want: `two directories named "dir"`,
	},
	{
		name: "a nested directory entry twice", set: "directories",
		edit: nameEdit{rename: map[string]string{"emptydir": "dir/sub"}},
		want: `two directories named "dir/sub"`,
	},
	{
		name: "a file named like a directory before it", set: "empty-files",
		edit: nameEdit{dirs: []string{"empty.txt"}, rename: map[string]string{"empty.txt": "media", "z-empty.txt": "media"}},
		want: `a file and a directory are both named "media"`,
	},
	{
		name: "a split file named like a directory before it", set: "empty-files",
		edit: nameEdit{dirs: []string{"empty.txt"}, rename: map[string]string{"empty.txt": "a.mkv"}},
		want: `a file and a directory are both named "a.mkv"`,
	},
	{
		name: "a directory named like a file before it", set: "directories",
		edit: nameEdit{rename: map[string]string{"emptydir": "dir/b.nfo"}},
		want: `a file and a directory are both named "dir/b.nfo"`,
	},
	{
		name: "a directory named like a split file before it", set: "directories",
		edit: nameEdit{rename: map[string]string{"dir/sub": "dir/sub/a.mkv"}},
		want: `a file and a directory are both named "dir/sub/a.mkv"`,
	},
	{
		name: "a file inside a file before it", set: "empty-files",
		edit: nameEdit{rename: map[string]string{"z-empty.txt": "a.mkv/z.txt"}},
		want: `"a.mkv/z.txt" lies inside "a.mkv", which is a file`,
	},
	{
		name: "a file inside a file after it", set: "empty-files",
		edit: nameEdit{rename: map[string]string{"empty.txt": "a.mkv/deep/e.txt"}},
		want: `"a.mkv/deep/e.txt" lies inside "a.mkv", which is a file`,
	},
	{
		// In byte order "dir-x" and "dir.x" sort between "dir" and
		// "dir/b.nfo"; the file and what is inside it are still found.
		name: "a file inside a file, with names that sort between them", set: "directories",
		edit: nameEdit{rename: map[string]string{"dir/sub/a.mkv": "dir", "dir/sub": "dir-x", "dir": "dir.x", "emptydir": "dir!"}},
		want: `"dir/b.nfo" lies inside "dir", which is a file`,
	},
	{
		name: "a directory inside a file", set: "directories",
		edit: nameEdit{rename: map[string]string{"emptydir": "dir/b.nfo/extras"}},
		want: `"dir/b.nfo/extras" lies inside "dir/b.nfo", which is a file`,
	},
	{
		name: "a file inside an empty file", set: "empty-files",
		edit: nameEdit{rename: map[string]string{"z-empty.txt": "empty.txt/z"}},
		want: `"empty.txt/z" lies inside "empty.txt", which is a file`,
	},
	{
		// RAR 4 separates with a backslash and the parser returns a
		// slash for it, so the two spellings are one name there, as they
		// are for two files.
		name: "a directory entry twice, once with each separator", set: "directories", only: FormatRAR4,
		edit: nameEdit{raw: map[string]string{"emptydir": "dir/sub"}},
		want: `two directories named "dir/sub"`,
	},
	{
		name: "a file inside a file, with a plain slash", set: "empty-files", only: FormatRAR4,
		edit: nameEdit{raw: map[string]string{"z-empty.txt": "a.mkv/z.txt"}},
		want: `"a.mkv/z.txt" lies inside "a.mkv", which is a file`,
	},

	// Sets that stay eligible: these names do not collide.
	{
		name: "names that differ in case", set: "directories",
		edit: nameEdit{rename: map[string]string{"emptydir": "Dir", "dir/b.nfo": "dir/SUB"}},
	},
	{
		name: "names that share a prefix", set: "directories",
		edit: nameEdit{rename: map[string]string{"emptydir": "dir/b.nfo.d", "dir/b.nfo": "dir/sub/a.mkv.nfo"}},
	},
	{
		name: "a file inside a directory entry", set: "directories",
		edit: nameEdit{rename: map[string]string{"dir/b.nfo": "emptydir/b.nfo"}},
	},
	{
		name: "a directory made from an empty file", set: "empty-files",
		edit: nameEdit{dirs: []string{"empty.txt"}, rename: map[string]string{"empty.txt": "media", "z-empty.txt": "media/z.txt"}},
	},
	{
		// In RAR 5 a backslash is an ordinary byte of a name.
		name: "a backslash in a RAR 5 name", set: "directories", only: FormatRAR5,
		edit: nameEdit{raw: map[string]string{"emptydir": `dir\sub`, "dir/b.nfo": `dir\b.nfo\x`}},
	},
}

// fixturesOf lists the eligible fixtures of one kind, in every program
// and format they exist in.
func fixturesOf(t testing.TB, set string) []string {
	t.Helper()

	var out []string

	for _, name := range eligibleFixtures(t) {
		if strings.HasPrefix(name, set+"-rar") {
			out = append(out, name)
		}
	}

	if len(out) < 2 {
		t.Fatalf("%d fixtures of kind %q", len(out), set)
	}

	return out
}

// TestLayoutRefusesNameCollisions edits the names in real archives so
// that entries collide. Such a set is one for the ordinary path: resolving
// it, whole or with any of its volumes unknown, must fail with
// ErrNotEligible and never with ErrBadMapping, the error of a mapping
// that broke its own rules. Names that only come close to colliding must
// leave the set eligible.
func TestLayoutRefusesNameCollisions(t *testing.T) {
	for _, c := range nameCases {
		for _, fix := range fixturesOf(t, c.set) {
			base := fixture(t, fix)
			format := mustParseSet(t, base).vols[0].Format

			if c.only != 0 && c.only != format {
				continue
			}

			t.Run(c.name+"/"+fix, func(t *testing.T) {
				p := mustParseSet(t, c.edit.apply(t, base))
				rng := rand.New(rand.NewPCG(59, uint64(len(fix))))

				// Every choice of known volumes, in a random order.
				for mask := 1; mask < 1<<len(p.vols); mask++ {
					l := NewLayout()

					for _, n := range rng.Perm(len(p.vols)) {
						if mask>>n&1 == 0 {
							continue
						}

						if err := l.Add(p.vols[n]); err != nil {
							t.Fatalf("add volume %d: %v", n, err)
						}
					}

					part, partErr := l.ResolvePartial()
					checkNameOutcome(t, fmt.Sprintf("ResolvePartial with volumes %b", mask), part, partErr)

					if !l.Complete() {
						continue
					}

					m, fullErr := l.Resolve()
					checkNameOutcome(t, "Resolve", m, fullErr)

					for what, err := range map[string]error{"Resolve": fullErr, "ResolvePartial with every volume": partErr} {
						switch {
						case c.want == "" && err != nil:
							t.Fatalf("%s: %v, want the set resolved", what, err)
						case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
							t.Fatalf("%s: %v, want it refused for: %s", what, err, c.want)
						}
					}

					if c.want != "" {
						continue
					}

					// The set resolved under the names it was given.
					files, dirs := entries(m)

					for _, name := range slices.Concat(slices.Collect(maps.Values(c.edit.rename)), slices.Collect(maps.Values(c.edit.raw))) {
						if !slices.Contains(files, name) && !slices.Contains(dirs, name) {
							t.Fatalf("resolved without an entry named %q: files %q, directories %q", name, files, dirs)
						}
					}
				}
			})
		}
	}
}

// checkNameOutcome checks what resolving a layout gave: a mapping that
// is valid and holds no colliding names, or ErrNotEligible.
func checkNameOutcome(t *testing.T, what string, m *Mapping, err error) {
	t.Helper()

	if err != nil {
		if !errors.Is(err, ErrNotEligible) || errors.Is(err, ErrBadMapping) {
			t.Fatalf("%s: %v, want ErrNotEligible", what, err)
		}

		return
	}

	if err := m.Validate(); err != nil {
		t.Fatalf("%s: mapping invalid: %v", what, err)
	}

	// Comparing every pair is slow for the largest sets a fuzzer builds.
	files, dirs := entries(m)
	if len(files)+len(dirs) > 512 {
		return
	}

	if clash := nameClash(files, dirs); clash != "" {
		t.Fatalf("%s: resolved with colliding names: %s", what, clash)
	}
}

// nameClash says, by comparing every pair, how the entries of a set
// collide: two of one name, or one inside a file. It is empty if they do
// not. It is the slow and plain statement of the rule the layout keeps.
func nameClash(files, dirs []string) string {
	all := slices.Concat(files, dirs)

	for i, a := range all {
		for k, b := range all {
			switch {
			case i == k:
			case a == b:
				return fmt.Sprintf("two entries named %q", a)
			case i < len(files) && strings.HasPrefix(b, a) && strings.HasPrefix(b[len(a):], "/"):
				return fmt.Sprintf("%q inside the file %q", b, a)
			}
		}
	}

	return ""
}

// TestRandomNamesNeverBreakTheMapping gives the entries of parsed sets
// names drawn from a small pool, so that every kind of collision comes up
// often, and lays out every choice of volumes. Whatever the names, the
// layout resolves into a valid mapping without colliding names or refuses
// the set with ErrNotEligible; it refuses whenever the names collide, and
// never for names alone when they do not.
func TestRandomNamesNeverBreakTheMapping(t *testing.T) {
	// Several of these sort between "a" and "a/b" in byte order.
	pool := []string{
		"a", "b", "a/b", "a/b/c", "a/c", "b/a", "A", "a/B", "ab", "a.b", "a-b", "a!", "a b",
		"a/", "a//b", "a/b.c", "a/b-c", "é", "a/é", "a/b/c/d/e",
	}

	rounds := 4000
	if testing.Short() {
		rounds = 400
	}

	rng := rand.New(rand.NewPCG(59, 2))

	var sets []string
	for _, kind := range []string{"directories", "empty-files", "several-files"} {
		sets = append(sets, fixturesOf(t, kind)...)
	}

	var refused, resolved, collided int

	for _, fix := range sets {
		p := mustParseSet(t, fixture(t, fix))

		var (
			names []string
			empty []string // files that can pass for a directory entry
		)

		for _, v := range p.vols {
			for _, fb := range v.Files {
				if slices.Contains(names, fb.Name) {
					continue
				}

				names = append(names, fb.Name)

				if !fb.Dir && fb.PackedSize == 0 && fb.UnpackedSize == 0 && !fb.SplitBefore && !fb.SplitAfter {
					empty = append(empty, fb.Name)
				}
			}
		}

		for range rounds {
			// Mostly distinct names, so that sets without a collision
			// come up as well.
			to := map[string]string{}
			distinct := rng.IntN(3) != 0
			perm := rng.Perm(len(pool))

			for i, name := range names {
				if distinct {
					to[name] = pool[perm[i]]
				} else {
					to[name] = pool[rng.IntN(len(pool))]
				}
			}

			asDir := map[string]bool{}
			for _, name := range empty {
				asDir[name] = rng.IntN(2) == 0
			}

			mask := 1 + rng.IntN(1<<len(p.vols)-1)
			l := NewLayout()

			var files, dirs []string

			for _, n := range rng.Perm(len(p.vols)) {
				if mask>>n&1 == 0 {
					continue
				}

				v := *p.vols[n]
				v.Files = slices.Clone(v.Files)

				for i := range v.Files {
					fb := &v.Files[i]
					fb.Dir = fb.Dir || asDir[fb.Name]
					fb.Name = to[fb.Name]

					switch {
					case fb.Dir:
						dirs = append(dirs, fb.Name)
					case !slices.Contains(files, fb.Name):
						files = append(files, fb.Name)
					}
				}

				if err := l.Add(&v); err != nil {
					t.Fatalf("%s: add volume %d: %v", fix, n, err)
				}
			}

			// Two files given one name are not counted here: in a
			// partial mapping they may pass for two runs of one file.
			clash := nameClash(files, dirs)
			same := len(files)+len(dirs) == len(names) && clash == "" && mask == 1<<len(p.vols)-1

			part, partErr := l.ResolvePartial()
			checkNameOutcome(t, fix+": ResolvePartial", part, partErr)

			outcomes := map[string]error{"ResolvePartial": partErr}

			if l.Complete() {
				m, err := l.Resolve()
				checkNameOutcome(t, fix+": Resolve", m, err)

				outcomes["Resolve"] = err
			}

			for what, err := range outcomes {
				switch {
				case clash != "" && err == nil:
					t.Fatalf("%s: %s accepted names %v, directories %v: %s", fix, what, files, dirs, clash)
				case same && err != nil:
					// Every entry kept a name of its own: the set is the
					// fixture under other names.
					t.Fatalf("%s: %s refused names %v, directories %v, which do not collide: %v", fix, what, files, dirs, err)
				}
			}

			switch {
			case clash != "":
				collided++
			case partErr != nil:
				refused++
			default:
				resolved++
			}
		}
	}

	t.Logf("%d layouts: %d with colliding names, all refused; %d refused for something else; %d resolved",
		collided+refused+resolved, collided, refused, resolved)

	if collided == 0 || resolved == 0 {
		t.Fatal("the names did not reach every outcome")
	}
}
