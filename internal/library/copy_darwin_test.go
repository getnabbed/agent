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

// On a volume that can clone, a copy is a clone: it holds the same bytes,
// has the library's permissions rather than the download's, is dated now
// rather than as the download, and never replaces a name already taken.
func TestCopyOnAPFSIsAClone(t *testing.T) {
	p, media, _ := ladderSetup(t)
	src, data := randomFile(t, filepath.Dir(media), 3<<20+17)

	if !canCloneNew(t, media) {
		t.Skipf("the volume of %s cannot clone", media)
	}

	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}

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

	if left := partials(t, media); len(left) != 0 {
		t.Fatalf("got partial copies left: %v", left)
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
