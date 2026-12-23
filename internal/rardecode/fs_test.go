package rardecode

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"testing"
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
