package rardecode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"path"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"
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

// checkSeeks moves about in rs, a file that holds data and has just
// been opened, and compares every place it reports and every byte it
// reads there with data.
func checkSeeks(t *testing.T, name string, rs io.ReadSeeker, data []byte) {
	t.Helper()

	size := int64(len(data))

	seek := func(offset int64, whence int, want int64) {
		t.Helper()

		got, err := rs.Seek(offset, whence)
		if err != nil || got != want {
			t.Fatalf("%s: Seek(%d, %d) = %d, %v, want %d and nil", name, offset, whence, got, err, want)
		}
	}

	read := func(from, n int64) {
		t.Helper()

		buf := make([]byte, n)
		if _, err := io.ReadFull(rs, buf); err != nil {
			t.Fatalf("%s: read %d bytes at %d: %v", name, n, from, err)
		}

		if !bytes.Equal(buf, data[from:from+n]) {
			t.Fatalf("%s: the %d bytes read at %d are not the file's", name, n, from)
		}
	}

	// To the end, back to the start, and to the end again.
	read(0, size)
	seek(0, io.SeekStart, 0)
	read(0, size)

	if n, err := rs.Read(make([]byte, 8)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("%s: Read at the end = %d, %v, want 0 and io.EOF", name, n, err)
	}

	// From each of the three places a seek counts from, to anywhere.
	rng := rand.New(rand.NewPCG(1, uint64(size)))
	pos := size

	for range 300 {
		target := rng.Int64N(size + 1)

		switch whence := rng.IntN(3); whence {
		case io.SeekStart:
			seek(target, whence, target)
		case io.SeekCurrent:
			seek(target-pos, whence, target)
		case io.SeekEnd:
			seek(target-size, whence, target)
		}

		n := rng.Int64N(min(96, size-target) + 1)
		read(target, n)
		pos = target + n

		seek(0, io.SeekCurrent, pos)
	}

	// Nowhere outside the file, and a refused seek moves nothing.
	for _, bad := range []struct {
		offset int64
		whence int
	}{{-1, io.SeekStart}, {1, io.SeekEnd}, {-pos - 1, io.SeekCurrent}, {size - pos + 1, io.SeekCurrent}, {0, 3}} {
		if got, err := rs.Seek(bad.offset, bad.whence); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("%s: Seek(%d, %d) = %d, %v, want fs.ErrInvalid", name, bad.offset, bad.whence, got, err)
		}

		seek(0, io.SeekCurrent, pos)
	}

	// A copy, which goes by WriteTo, starts where the seek left off too.
	seek(size/3, io.SeekStart, size/3)

	var rest bytes.Buffer
	if _, err := io.Copy(&rest, rs); err != nil {
		t.Fatalf("%s: copy from %d: %v", name, size/3, err)
	}

	if !bytes.Equal(rest.Bytes(), data[size/3:]) {
		t.Fatalf("%s: a copy from %d gave %d bytes that are not the file's last %d", name, size/3, rest.Len(), size-size/3)
	}
}

// TestSeekInStoredFile seeks in stored files that lie across volumes.
// The file system opens a stored file that has no checksum left to
// check as an io.ReadSeeker. Its Seek moved the packed data and left
// the count of bytes read where it was, and that count is what a seek
// from the current place starts from and what ends a read at the size
// of the file.
func TestSeekInStoredFile(t *testing.T) {
	for _, set := range storedSets {
		t.Run(set, func(t *testing.T) {
			dir := filepath.Join(rarmapSets, set)
			w := readWant(t, dir)

			// A file whose checksum is still to be checked is read from
			// its start to its end and cannot seek.
			fsys, err := OpenFS(firstVolume(t, dir), SkipCheck)
			if err != nil {
				t.Fatalf("OpenFS: %v", err)
			}

			for name, sum := range w.Files {
				data, err := fsys.ReadFile(name)
				if err != nil || sha256Hex(data) != sum {
					t.Fatalf("ReadFile(%q): %d bytes, %v, that are not the file's", name, len(data), err)
				}

				f, err := fsys.Open(name)
				if err != nil {
					t.Fatalf("Open(%q): %v", name, err)
				}

				rs, ok := f.(io.ReadSeeker)
				if !ok {
					t.Fatalf("Open(%q) is a %T, want an io.ReadSeeker", name, f)
				}

				checkSeeks(t, name, rs, data)
				_ = f.Close()
			}
		})
	}
}

// openDir opens the directory name of fsys for reading its entries.
func openDir(t *testing.T, fsys fs.FS, name string) fs.ReadDirFile {
	t.Helper()

	f, err := fsys.Open(name)
	if err != nil {
		t.Fatalf("Open(%q): %v", name, err)
	}

	t.Cleanup(func() { _ = f.Close() })

	dir, ok := f.(fs.ReadDirFile)
	if !ok {
		t.Fatalf("Open(%q) is a %T, want a fs.ReadDirFile", name, f)
	}

	return dir
}

// entryNames calls ReadDir(n) once and returns the names it gave. It
// fails the test unless the error is wantErr.
func entryNames(t *testing.T, dir fs.ReadDirFile, n int, wantErr error) []string {
	t.Helper()

	entries, err := dir.ReadDir(n)
	if !errors.Is(err, wantErr) {
		t.Fatalf("ReadDir(%d) = %d entries, %v, want the error %v", n, len(entries), err, wantErr)
	}

	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}

	return names
}

// TestReadDirInParts reads a directory of five entries a few at a time,
// as fs.ReadDirFile lays down: ReadDir(n) gives at most n entries for an
// n above zero, and no entries with io.EOF once none are left; for any
// other n it gives the entries not yet read, and no error when there
// are none. ReadDir gave every entry whatever n was, gave them all over
// again for an n of zero or less, and never said io.EOF.
func TestReadDirInParts(t *testing.T) {
	fsys := openSetFS(t, filepath.Join("testdata", "sets", "r5-nested"))
	all := []string{"a", "b", "c.txt", "d.txt", "e.txt"}

	for n := 1; n <= len(all)+1; n++ {
		dir := openDir(t, fsys, "deep")

		for at := 0; at < len(all); at += n {
			want := all[at:min(at+n, len(all))]
			if got := entryNames(t, dir, n, nil); !slices.Equal(got, want) {
				t.Fatalf("ReadDir(%d) after %d entries = %v, want %v", n, at, got, want)
			}
		}

		// The end is reported every time it is asked for.
		for range 2 {
			if got := entryNames(t, dir, n, io.EOF); len(got) != 0 {
				t.Fatalf("ReadDir(%d) at the end = %v with io.EOF, want no entries", n, got)
			}
		}

		for _, rest := range []int{-1, 0} {
			if got := entryNames(t, dir, rest, nil); len(got) != 0 {
				t.Fatalf("ReadDir(%d) at the end = %v, want no entries", rest, got)
			}
		}
	}

	// Entries read in parts are not given again when the rest is asked for.
	for _, rest := range []int{-1, 0} {
		dir := openDir(t, fsys, "deep")

		if got := entryNames(t, dir, 2, nil); !slices.Equal(got, all[:2]) {
			t.Fatalf("ReadDir(2) = %v, want %v", got, all[:2])
		}

		if got := entryNames(t, dir, rest, nil); !slices.Equal(got, all[2:]) {
			t.Fatalf("ReadDir(%d) after 2 entries = %v, want %v", rest, got, all[2:])
		}

		if got := entryNames(t, dir, 1, io.EOF); len(got) != 0 {
			t.Fatalf("ReadDir(1) at the end = %v with io.EOF, want no entries", got)
		}
	}

	// What a caller appends to the entries it was given does not land on
	// the entries still to come.
	dir := openDir(t, fsys, "deep")

	first, err := dir.ReadDir(1)
	if err != nil || len(first) != 1 {
		t.Fatalf("ReadDir(1) = %d entries, %v, want 1 and nil", len(first), err)
	}

	_ = append(first, first[0])

	if got := entryNames(t, dir, -1, nil); !slices.Equal(got, all[1:]) {
		t.Fatalf("ReadDir(-1) after 1 entry and an append to it = %v, want %v", got, all[1:])
	}

	// A directory with nothing in it is at its end from the start.
	empty := openDir(t, openSetFS(t, filepath.Join(rarmapSets, "directories-rar700-rar5")), "emptydir")

	if got := entryNames(t, empty, -1, nil); len(got) != 0 {
		t.Fatalf("ReadDir(-1) of an empty directory = %v, want no entries", got)
	}

	if got := entryNames(t, empty, 1, io.EOF); len(got) != 0 {
		t.Fatalf("ReadDir(1) of an empty directory = %v with io.EOF, want no entries", got)
	}
}

// TestFileSystem runs testing/fstest over the file systems of sets of
// each shape: one compressed file, files in directories that have
// entries of their own and in ones that have none, an empty directory,
// empty files, a symbolic link, stored and compressed files across
// volumes, encrypted headers. fstest opens and reads everything in
// several ways and holds each answer to what io/fs lays down, and the
// files it reads to what io asks of a reader and a seeker.
//
// Solid sets are left out: their files cannot be opened by name
// (ErrSolidOpen), which fstest counts as a fault.
func TestFileSystem(t *testing.T) {
	for _, c := range []struct {
		dir string
		// more is what the set holds besides the files of its want.json.
		more []string
	}{
		{dir: "testdata/sets/r5-m3"},
		{dir: "testdata/sets/r4-m3"},
		{dir: "testdata/sets/r5-nested", more: []string{"deep", "deep/a", "deep/b"}},
		{dir: "testdata/sets/r5-volumes"},
		{dir: "testdata/sets/r4-volumes"},
		{dir: "testdata/sets/r5-encrypted-headers"},
		{dir: "testdata/sets/r4-encrypted-headers"},
		{dir: rarmapSets + "/directories-rar700-rar5", more: []string{"dir", "dir/sub", "emptydir"}},
		{dir: rarmapSets + "/directories-rar420-rar4", more: []string{"dir", "dir/sub", "emptydir"}},
		{dir: rarmapSets + "/empty-files-rar700-rar5"},
		{dir: rarmapSets + "/empty-files-rar420-rar4"},
		{dir: rarmapSets + "/several-files-rar700-rar5"},
		{dir: rarmapSets + "/several-files-rar420-rar4"},
		{dir: rarmapSets + "/symlink-rar700-rar5", more: []string{"link", "movie.mkv"}},
		{dir: rarmapSets + "/symlink-rar420-rar4", more: []string{"link", "movie.mkv"}},
		{dir: rarmapSets + "/unicode-name-rar700-rar5"},
	} {
		t.Run(path.Base(c.dir), func(t *testing.T) {
			dir := filepath.FromSlash(c.dir)
			fsys := openSetFS(t, dir)

			expected := slices.Concat(slices.Collect(maps.Keys(readWant(t, dir).Files)), c.more)
			if len(expected) == 0 {
				t.Fatalf("nothing is known to be in %s", c.dir)
			}

			slices.Sort(expected)

			if err := fstest.TestFS(fsys, expected...); err != nil {
				t.Fatal(err)
			}
		})
	}
}
