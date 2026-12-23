package rardecode

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"testing"
	"time"
)

// The tests in this file hold RarFS to what io/fs asks of a file system.

// openSetFS opens the set in dir as a file system.
func openSetFS(t *testing.T, dir string) *RarFS {
	t.Helper()

	w := readWant(t, dir)

	fsys, err := OpenFS(firstVolume(t, dir), forkOptions(password(w.Args), 0)...)
	if err != nil {
		t.Fatalf("OpenFS(%s): %v", dir, err)
	}

	return fsys
}

// checkImpliedInfo checks what the file system says of a directory it
// made up: a directory of no size, with no time and nothing behind it.
func checkImpliedInfo(t *testing.T, what string, info fs.FileInfo, name string) {
	t.Helper()

	if info.Name() != name {
		t.Fatalf("%s: Name() = %q, want %q", what, info.Name(), name)
	}

	if !info.IsDir() || !info.Mode().IsDir() || info.Mode().Type() != fs.ModeDir {
		t.Fatalf("%s: IsDir() = %v, Mode() = %v, want a directory", what, info.IsDir(), info.Mode())
	}

	if info.Size() != 0 || !info.ModTime().IsZero() || info.Sys() != nil {
		t.Fatalf("%s: Size() = %d, ModTime() = %v, Sys() = %v, want 0, the zero time and nil",
			what, info.Size(), info.ModTime(), info.Sys())
	}
}

// checkImpliedDir calls every method of the file system, and of the
// file, the entries and the infos it hands out, on a directory the
// archive has no entry for.
func checkImpliedDir(t *testing.T, fsys *RarFS, name string) {
	t.Helper()

	if node := fsys.ftree[name]; node == nil || node.blocks != nil {
		t.Fatalf("%s: the archive has an entry for it, or nothing below it; the test needs a directory made up by OpenFS", name)
	}

	info, err := fsys.Stat(name)
	if err != nil {
		t.Fatalf("Stat(%q): %v", name, err)
	}

	checkImpliedInfo(t, "Stat("+name+")", info, path.Base(name))

	f, err := fsys.Open(name)
	if err != nil {
		t.Fatalf("Open(%q): %v", name, err)
	}
	defer func() { _ = f.Close() }()

	info, err = f.Stat()
	if err != nil {
		t.Fatalf("Open(%q).Stat(): %v", name, err)
	}

	checkImpliedInfo(t, "Open("+name+").Stat()", info, path.Base(name))

	dir, ok := f.(fs.ReadDirFile)
	if !ok {
		t.Fatalf("Open(%q) is a %T, want a fs.ReadDirFile", name, f)
	}

	opened, err := dir.ReadDir(-1)
	if err != nil || len(opened) == 0 {
		t.Fatalf("Open(%q).ReadDir(-1) = %d entries, %v, want some and nil", name, len(opened), err)
	}

	listed, err := fsys.ReadDir(name)
	if err != nil || len(listed) != len(opened) {
		t.Fatalf("ReadDir(%q) = %d entries, %v, want %d and nil", name, len(listed), err, len(opened))
	}

	for _, e := range listed {
		einfo, err := e.Info()
		if err != nil {
			t.Fatalf("%s: entry %s: Info(): %v", name, e.Name(), err)
		}

		if einfo.Name() != e.Name() || einfo.IsDir() != e.IsDir() || einfo.Mode().Type() != e.Type() {
			t.Fatalf("%s: entry %s differs from its Info(): %s", name, fs.FormatDirEntry(e), fs.FormatFileInfo(einfo))
		}
	}

	if name != "." {
		parent, err := fsys.ReadDir(path.Dir(name))
		if err != nil {
			t.Fatalf("ReadDir(%q): %v", path.Dir(name), err)
		}

		found := false

		for _, e := range parent {
			if e.Name() != path.Base(name) {
				continue
			}

			found = true

			if !e.IsDir() || e.Type() != fs.ModeDir {
				t.Fatalf("%s as an entry: IsDir() = %v, Type() = %v, want a directory", name, e.IsDir(), e.Type())
			}

			einfo, err := e.Info()
			if err != nil {
				t.Fatalf("%s as an entry: Info(): %v", name, err)
			}

			checkImpliedInfo(t, name+" as an entry: Info()", einfo, path.Base(name))
		}

		if !found {
			t.Fatalf("ReadDir(%q) does not list %s", path.Dir(name), path.Base(name))
		}
	}

	// ReadFile gives no bytes and no error for any directory, as upstream
	// has it.
	if data, err := fsys.ReadFile(name); err != nil || len(data) != 0 {
		t.Fatalf("ReadFile(%q) = %d bytes, %v, want 0 and nil", name, len(data), err)
	}

	target, err := fsys.ReadLink(name)

	var pe *fs.PathError
	if !errors.As(err, &pe) || pe.Op != "readlink" || pe.Path != name || !errors.Is(pe.Err, fs.ErrInvalid) {
		t.Fatalf("ReadLink(%q) = %q, %#v, want a *fs.PathError of readlink, %s and fs.ErrInvalid", name, target, err, name)
	}
}

// TestImpliedDirectories reads directories the archive has no entry
// for: the root, and one known only as the parent of a file. OpenFS makes
// these up with no header behind them, and ReadLink read that header.
func TestImpliedDirectories(t *testing.T) {
	for _, set := range []string{"r5-solid", "r4-solid"} {
		t.Run(set, func(t *testing.T) {
			fsys := openSetFS(t, filepath.Join("testdata", "sets", set))

			checkImpliedDir(t, fsys, ".")
			checkImpliedDir(t, fsys, "sub")

			sub, err := fsys.Sub("sub")
			if err != nil {
				t.Fatalf("Sub(sub): %v", err)
			}

			// The root of a subtree is made up too.
			checkImpliedDir(t, sub.(*RarFS), ".")
		})
	}
}

// rarmapSets is where the mapping package keeps its sets, which are
// stored, not compressed, in volumes of 700 bytes.
const rarmapSets = "../postproc/rarmap/testdata/sets"

// storedSets are sets of stored files that lie across volumes, one in
// each format.
var storedSets = []string{"several-files-rar700-rar5", "several-files-rar420-rar4"}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

// readNothing reads into a slice of no length, which io.Reader allows
// and which is to give 0 and nil at once. A read that never returns is
// the fault it looks for, so it waits ten seconds and no longer; the
// goroutine of such a read cannot be stopped and ends with the test.
func readNothing(t *testing.T, what string, r io.Reader) {
	t.Helper()

	type result struct {
		n   int
		err error
	}

	done := make(chan result, 1)

	go func() {
		n, err := r.Read(nil)
		done <- result{n, err}
	}()

	select {
	case got := <-done:
		if got.n != 0 || got.err != nil {
			t.Fatalf("%s: Read of no bytes = %d, %v, want 0 and nil", what, got.n, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: Read of no bytes has not returned in 10 seconds", what)
	}
}

// readAround reads all of r, with a read of no bytes before the first
// byte and another after the first few.
func readAround(t *testing.T, what string, r io.Reader) []byte {
	t.Helper()

	readNothing(t, what+", at the start", r)

	head := make([]byte, 64)
	if _, err := io.ReadFull(r, head); err != nil {
		t.Fatalf("%s: read the first %d bytes: %v", what, len(head), err)
	}

	readNothing(t, what+", after 64 bytes", r)

	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("%s: read the rest: %v", what, err)
	}

	return append(head, rest...)
}

// TestReadOfNoBytes reads no bytes from stored files, before their
// first byte and after some, through the file system and through
// Reader. The read of packed data went round for ever on such a read,
// waiting for a byte or an error.
func TestReadOfNoBytes(t *testing.T) {
	for _, set := range storedSets {
		t.Run(set, func(t *testing.T) {
			dir := filepath.Join(rarmapSets, set)
			w := readWant(t, dir)
			fsys := openSetFS(t, dir)

			for name, sum := range w.Files {
				f, err := fsys.Open(name)
				if err != nil {
					t.Fatalf("Open(%q): %v", name, err)
				}

				data := readAround(t, "Open("+name+")", f)
				_ = f.Close()

				if got := sha256Hex(data); got != sum {
					t.Fatalf("Open(%q): sha256 %s, want %s", name, got, sum)
				}
			}

			rc, err := OpenReader(firstVolume(t, dir))
			if err != nil {
				t.Fatalf("OpenReader: %v", err)
			}
			defer func() { _ = rc.Close() }()

			for range w.Files {
				h, err := rc.Next()
				if err != nil {
					t.Fatalf("Next: %v", err)
				}

				data := readAround(t, "Reader at "+h.Name, rc)
				if got := sha256Hex(data); got != w.Files[h.Name] {
					t.Fatalf("Reader at %s: sha256 %s, want %s", h.Name, got, w.Files[h.Name])
				}
			}
		})
	}
}
