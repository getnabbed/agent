package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// canCloneNew reports whether dir's volume can clone a file (APFS can).
func canCloneNew(t *testing.T, dir string) bool {
	t.Helper()

	src, dst := filepath.Join(dir, ".probe-src"), filepath.Join(dir, ".probe-dst")
	if err := os.WriteFile(src, []byte("probe"), 0o600); err != nil {
		t.Fatal(err)
	}

	defer func() { _, _ = os.Remove(src), os.Remove(dst) }()

	return unix.Clonefile(src, dst, 0) == nil
}

// cloneForTest returns the clone call tests make their clones with: the
// real one. It skips the test where the volume of dir cannot clone.
func cloneForTest(t *testing.T, dir string) func(in *os.File, d *folder, name string) error {
	t.Helper()

	if !canCloneNew(t, dir) {
		t.Skipf("the volume of %s cannot clone, so clonefile cannot be tested here", dir)
	}

	return cloneNew
}

// On a volume that can clone, a copy is a clone: it holds the same bytes,
// has the library's permissions rather than the download's, is dated now
// rather than as the download, and never replaces a name already taken.
// The clone is made beside the download and is in the library only once
// it has its name.
func TestCopyOnAPFSIsAClone(t *testing.T) {
	p, media, src, data := cloneSetup(t, 3<<20+17)

	if !canCloneNew(t, media) {
		t.Skipf("the volume of %s cannot clone, so clonefile cannot be tested here", media)
	}

	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}

	synced := 0

	setHooks(t, func() {
		hooks.syncFile = func(f *os.File) error {
			synced++

			if in, beside := partials(t, media), partials(t, filepath.Dir(src)); len(in) != 0 || len(beside) != 1 {
				t.Errorf("got partial copies %v in the library and %v beside the download at the sync, want none and one", in, beside)
			}

			return f.Sync()
		}
	})

	d := openTestFolder(t, media)

	by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
	if err != nil || by != rungClone {
		t.Fatalf("got rungs %q, %v; want %q", by, err, rungClone)
	}

	dst := filepath.Join(media, "ep.mkv")
	wantFile(t, dst, data)

	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}

	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("got mode %v for the clone, want 0644", fi.Mode().Perm())
	}

	if age := time.Since(fi.ModTime()); age > time.Hour {
		t.Fatalf("got a clone dated %v ago, want now", age)
	}

	if synced != 1 {
		t.Fatalf("got %d syncs of the clone, want 1", synced)
	}

	wantNoPartials(t, media, src)

	// A clone is a file of its own: one name, and not the download's.
	if _, links, ok := ownerAndLinks(fi); !ok || links != 1 {
		t.Fatalf("got %d names for the clone, want 1", links)
	}

	if sfi, err := os.Stat(src); err != nil || os.SameFile(fi, sfi) {
		t.Fatalf("got %v, same file = %v; want the clone to be another file than the download", err, os.SameFile(fi, sfi))
	}

	// The download is untouched, and writing to it leaves the clone alone.
	wantFile(t, src, data)

	if err := os.WriteFile(src, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}

	wantFile(t, dst, data)
}

// The clone call itself refuses a name that exists, link or file, and
// follows nothing there.
func TestCloneNewNeverReplaces(t *testing.T) {
	_, media, _ := ladderSetup(t)
	src, _ := randomFile(t, filepath.Dir(media), 4096)

	if !canCloneNew(t, media) {
		t.Skipf("the volume of %s cannot clone", media)
	}

	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(media, "taken"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(victim, filepath.Join(media, "link")); err != nil {
		t.Fatal(err)
	}

	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = in.Close() }()

	d := openTestFolder(t, media)

	for _, name := range []string{"taken", "link"} {
		if err := cloneNew(in, d, name); err == nil {
			t.Fatalf("got a clone made over %q", name)
		}
	}

	wantFile(t, filepath.Join(media, "taken"), []byte("old"))
	wantFile(t, victim, []byte("keep"))
}
