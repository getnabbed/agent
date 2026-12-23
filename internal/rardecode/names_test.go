package rardecode

import (
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf8"
)

// fileNames returns the names of the entries that are files, sorted.
func (tr trace) fileNames() []string {
	var names []string

	for _, e := range tr.Entries {
		if !e.Dir {
			names = append(names, e.Name)
		}
	}

	slices.Sort(names)

	return names
}

// TestNamesFromPOSIXLocale reads two archives rar wrote under the POSIX
// locale, of files whose names are UTF-8 on disk. The names must come
// out as they were, which is what unrar writes (asked when installed).
// Upstream gives the names as stored, with the marker and the private
// use characters, and in the RAR 4 archive without their last character.
func TestNamesFromPOSIXLocale(t *testing.T) {
	want := []string{"aé.mkv", "sub/plain.txt", "sub/x✓yüz.bin"}

	for name, upstream := range map[string][]string{
		"posix-r5.rar": {"a\ufffe\ue0c3\ue0a9.mkv", "sub/plain.txt", "sub/x\ufffe\ue0e2\ue09c\ue093y\ue0c3\ue0bcz.bin"},
		"posix-r4.rar": {"a\ufffe\ue0c3\ue0a9.mk", "sub/plain.txt", "sub/x\ufffe\ue0e2\ue09c\ue093y\ue0c3\ue0bcz.bi"},
	} {
		t.Run(name, func(t *testing.T) {
			first := filepath.Join("testdata", "names", name)
			open := func(im impl) (*archive, error) { return im.open(first, "") }

			got := same(t, ownImpls, open, 1<<20)
			if got.failed() {
				t.Fatalf("read: %v", got)
			}

			if names := got.fileNames(); !slices.Equal(names, want) {
				t.Errorf("got names %q, want %q", names, want)
			}

			theirs := same(t, upstreamImpls, open, 1<<20)
			if names := theirs.fileNames(); !slices.Equal(names, upstream) {
				t.Errorf("as upstream got names %q, want %q", names, upstream)
			}

			ref := unrarSums(t, first, "")
			if ref == nil {
				return
			}

			for _, e := range got.Entries {
				if e.Dir {
					continue
				}

				if sum, ok := ref[e.Name]; !ok || sum != e.Sum {
					t.Errorf("%q: unrar wrote no such file, or other bytes", e.Name)
				}
			}
		})
	}
}

// TestRestoreName checks the names that must be left as they are.
func TestRestoreName(t *testing.T) {
	for name, want := range map[string]string{
		"plain.txt":                        "plain.txt",
		"aé.mkv":                           "aé.mkv",
		"a\ufffe\ue0c3\ue0a9.mkv":          "aé.mkv",
		"a\ue0c3\ue0a9.mkv":                "a\ue0c3\ue0a9.mkv",    // no marker
		"lat\ufffe\ue0e9n.txt":             "lat\ufffe\ue0e9n.txt", // the bytes are not UTF-8
		"a\ufffe\ue041.txt":                "a\ue041.txt",          // not a stored byte
		"d\ufffe\ue0c3\ue0a9/\ue0c3\ue0bc": "dé/ü",                 // one marker for the name
		"\ufffe":                           "",                     // nothing but the marker
		"日本\ufffe\ue0e2\ue09c\ue093":       "日本✓",                  // real characters stay
		"a\ufffe\ue0c3":                    "a\ufffe\ue0c3",        // half a character
		"a\ufffe\ue100b":                   "a\ue100b",             // past the bytes
		"a\ufffe\ue07fb":                   "a\ue07fb",             // before the bytes rar stores
		string([]byte{'a', 0xff, 'b'}):     string([]byte{'a', 0xff, 'b'}),
	} {
		if got := restoreName(name); got != want {
			t.Errorf("restoreName(%q) = %q, want %q", name, got, want)
		}
	}
}

// TestDecodeNameBounds feeds decodeName encoded names that ask for more
// characters than the plain name has bytes, which upstream never reads
// and which must not read past the plain name. TestNamesFromPOSIXLocale
// has a real name that is longer than its plain name.
func TestDecodeNameBounds(t *testing.T) {
	for _, buf := range [][]byte{
		{'a', 0, 0, 0xff, 0x7f, 0x7f, 0x7f, 0x7f},            // runs of plain bytes past the end
		{'a', 'b', 0, 0, 0x3f, 'x', 'y', 'z', 0xff, 0x7f, 1}, // three characters, then a run
		{0, 0xe0, 0xc0, 0x85, 0x00, 0xff, 0x01},              // an empty plain name
		{'a', 0, 0, 0xc0, 0x80},                              // a run with a correction and no byte for it
	} {
		if got := decodeName(buf); utf8.RuneCountInString(got) > 2*len(buf) {
			t.Errorf("decodeName(%x) is %d characters", buf, utf8.RuneCountInString(got))
		}
	}
}
