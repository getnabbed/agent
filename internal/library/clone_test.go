package library

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// Only a folder that its owner alone can write to, owned by this user,
// counts as this user's alone.
func TestOnlyOwnerWrites(t *testing.T) {
	const me = 501

	for _, tc := range []struct {
		mode  fs.FileMode
		owner int
		want  bool
	}{
		{fs.ModeDir | 0o700, me, true},
		{fs.ModeDir | 0o750, me, true},
		{fs.ModeDir | 0o755, me, true},
		{fs.ModeDir | 0o500, me, true},
		{fs.ModeDir | 0o770, me, false},
		{fs.ModeDir | 0o775, me, false},
		{fs.ModeDir | 0o757, me, false},
		{fs.ModeDir | 0o777, me, false},
		{fs.ModeDir | fs.ModeSticky | 0o777, me, false},
		{fs.ModeDir | fs.ModeSetgid | 0o775, me, false},
		{fs.ModeDir | 0o700, 0, false},
		{fs.ModeDir | 0o755, me + 1, false},
		{0o600, me, false},
		{fs.ModeSymlink | 0o700, me, false},
	} {
		if got := onlyOwnerWrites(tc.mode, tc.owner, me); got != tc.want {
			t.Errorf("onlyOwnerWrites(%v, owner %d) = %v, want %v", tc.mode, tc.owner, got, tc.want)
		}
	}

	// Root is a user like any other here.
	if !onlyOwnerWrites(fs.ModeDir|0o755, 0, 0) || onlyOwnerWrites(fs.ModeDir|0o755, me, 0) {
		t.Error("onlyOwnerWrites treats root's folders differently")
	}
}

// What the opened file must show to be taken for the clone, and what each
// kind of substitute shows instead.
func TestCloneFactsCheck(t *testing.T) {
	const me = 501

	clone := cloneFacts{regular: true, named: true, owner: me, me: me, links: 1, size: 4096, want: 4096}

	for _, tc := range []struct {
		name string
		set  func(c *cloneFacts)
		ok   bool
	}{
		{"the clone", func(*cloneFacts) {}, true},
		{"a link, a directory or a pipe", func(c *cloneFacts) { c.regular = false }, false},
		{"a name that now holds another file", func(c *cloneFacts) { c.named = false }, false},
		{"a hard link to another file", func(c *cloneFacts) { c.links = 2 }, false},
		{"a hard link to the download", func(c *cloneFacts) { c.source, c.links = true, 2 }, false},
		{"the download, renamed", func(c *cloneFacts) { c.source = true }, false},
		{"a file whose last name was removed", func(c *cloneFacts) { c.links = 0 }, false},
		{"another user's file", func(c *cloneFacts) { c.owner = me + 1 }, false},
		{"root's file", func(c *cloneFacts) { c.owner = 0 }, false},
		{"a shorter file", func(c *cloneFacts) { c.size = 4095 }, false},
		{"a longer file", func(c *cloneFacts) { c.size = 4097 }, false},
		{"an empty file", func(c *cloneFacts) { c.size = 0 }, false},
		// Nothing tells this one from the clone, which is why a clone is
		// made only where nobody else can put it there.
		{"this user's own file of the same size, renamed", func(*cloneFacts) {}, true},
	} {
		c := clone
		tc.set(&c)

		err := c.check()
		if (err == nil) != tc.ok {
			t.Errorf("%s: got %v, want accepted = %v", tc.name, err, tc.ok)
		}

		if err != nil && !errors.Is(err, errNotTheClone) {
			t.Errorf("%s: got %v, want errNotTheClone", tc.name, err)
		}
	}
}

// A folder is this user's alone by its owner and its mode, read from the
// open folder.
func TestFolderAlone(t *testing.T) {
	_, _, src, _ := cloneSetup(t, 1)
	work := filepath.Dir(src)

	for _, tc := range []struct {
		mode fs.FileMode
		want bool
	}{
		{0o700, true},
		{0o750, true},
		{0o755, true},
		{0o770, false},
		{0o775, false},
		{0o707, false},
		{0o777, false},
		{fs.ModeSticky | 0o777, false},
	} {
		if err := os.Chmod(work, tc.mode); err != nil {
			t.Fatal(err)
		}

		if got := openTestFolder(t, work).alone(); got != tc.want {
			t.Errorf("mode %v: got alone = %v, want %v", tc.mode, got, tc.want)
		}
	}

	// Another user's folder is not, whatever its mode. Only root can make
	// one here.
	if err := os.Chmod(work, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Chown(work, os.Geteuid()+1, -1); err != nil {
		t.Logf("cannot give the folder away to test another owner: %v", err)

		return
	}

	if openTestFolder(t, work).alone() {
		t.Error("got another user's folder counted as this user's alone")
	}
}

// substitute is something put where a clone was made, in place of it.
type substitute struct {
	name string
	// put puts it at path, which is free. victim is a file of this user's
	// that others cannot read, in a folder of its own.
	put func(t *testing.T, path, victim string)
}

// substitutes are what someone who can write to a folder can give a name
// in it to.
var substitutes = []substitute{
	{"a hard link to an unrelated file", func(t *testing.T, path, victim string) {
		t.Helper()

		if err := os.Link(victim, path); err != nil {
			t.Fatal(err)
		}
	}},
	{"a symlink", func(t *testing.T, path, victim string) {
		t.Helper()

		if err := os.Symlink(victim, path); err != nil {
			t.Fatal(err)
		}
	}},
	{"a directory", func(t *testing.T, path, _ string) {
		t.Helper()

		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}},
	{"another regular file, renamed there", func(t *testing.T, path, _ string) {
		t.Helper()

		theirs := filepath.Join(filepath.Dir(path), "theirs.mkv")
		if err := os.WriteFile(theirs, []byte("not the episode"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Rename(theirs, path); err != nil {
			t.Fatal(err)
		}
	}},
}

// victimFile makes a file of this user's that others cannot read, dated
// long ago, in a folder of its own.
func victimFile(t *testing.T) (string, time.Time) {
	t.Helper()

	name := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(name, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(name, old, old); err != nil {
		t.Fatal(err)
	}

	return name, old
}

// wantUntouched fails if the victim lost its bytes, its mode or its date.
func wantUntouched(t *testing.T, victim string, old time.Time) {
	t.Helper()

	wantFile(t, victim, []byte("keep"))

	fi, err := os.Stat(victim)
	if err != nil {
		t.Fatal(err)
	}

	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("got mode %v for the unrelated file, want 0600", fi.Mode().Perm())
	}

	if !fi.ModTime().Equal(old) {
		t.Fatalf("got the unrelated file dated %v, want %v", fi.ModTime(), old)
	}
}

// Someone who can write to the library folder swaps every partial copy
// they find there for something of theirs, in the moment between the clone
// being made and its being opened. They find none: the clone is beside the
// download, where they cannot go. The clone becomes the file, and what
// they aimed at is neither published nor changed.
func TestLibraryWriterCannotSwapTheClone(t *testing.T) {
	for _, sub := range substitutes {
		t.Run(sub.name, func(t *testing.T) {
			p, media, src, data := cloneSetup(t, 100_000)
			victim, old := victimFile(t)
			clone := cloneForTest(t, filepath.Dir(src))

			swapped := 0

			setHooks(t, func() {
				hooks.cloneNew = func(in *os.File, d *folder, name string) error {
					if err := clone(in, d, name); err != nil {
						return err
					}

					for _, found := range partials(t, media) {
						swapped++

						if err := os.Remove(filepath.Join(media, found)); err != nil {
							t.Error(err)
						}

						sub.put(t, filepath.Join(media, found), victim)
					}

					return nil
				}
			})

			method, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
			if err != nil || method != "copy" {
				t.Fatalf("got %q, %v; want a copy", method, err)
			}

			if swapped != 0 {
				t.Errorf("got %d partial copies in the library for its writers to swap, want none", swapped)
			}

			wantUntouched(t, victim, old)

			dst := filepath.Join(media, "ep.mkv")
			wantFile(t, dst, data)

			if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o644 {
				t.Fatalf("got %v, %v at the final name, want a regular file with mode 0644", fi, err)
			}

			if by != rungClone {
				t.Fatalf("got the copy made by %q, want %q", by, rungClone)
			}

			wantNoPartials(t, media, src)
			wantFile(t, src, data)
		})
	}
}

// Beside the download only this user can swap the clone. If it happens all
// the same, what stands there is not taken for the clone where it can be
// told apart: it is not opened for long, not given the library's mode or
// date, and not published. The file is copied instead.
func TestCloneSwappedBesideTheDownloadIsRefused(t *testing.T) {
	subs := append([]substitute{}, substitutes...)
	subs = append(subs, substitute{"a hard link to the download", func(t *testing.T, path, _ string) {
		t.Helper()

		if err := os.Link(filepath.Join(filepath.Dir(path), "download.mkv"), path); err != nil {
			t.Fatal(err)
		}
	}})
	subs = append(subs, pipeSubstitute...)

	for _, sub := range subs {
		t.Run(sub.name, func(t *testing.T) {
			p, media, src, data := cloneSetup(t, 100_000)
			victim, old := victimFile(t)
			clone := cloneForTest(t, filepath.Dir(src))

			setHooks(t, func() {
				hooks.cloneNew = func(in *os.File, d *folder, name string) error {
					if err := clone(in, d, name); err != nil {
						return err
					}

					path := filepath.Join(d.root.Name(), name)
					if err := os.Remove(path); err != nil {
						return err
					}

					sub.put(t, path, victim)

					return nil
				}
			})

			method, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
			if err != nil || method != "copy" {
				t.Fatalf("got %q, %v; want a copy", method, err)
			}

			if by == rungClone || by == "" {
				t.Errorf("got the copy made by %q, want the bytes copied", by)
			}

			wantUntouched(t, victim, old)

			dst := filepath.Join(media, "ep.mkv")
			wantFile(t, dst, data)

			if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("got %v, %v at the final name, want a regular file", fi, err)
			}

			wantNoPartials(t, media, src)
			wantFile(t, src, data)

			if fi, err := os.Stat(src); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("got %v, %v for the download, want its mode still 0600", fi, err)
			}
		})
	}
}

// Where others can write to the download's folder, no clone is made there
// or anywhere: the copy is created exclusively in the library.
func TestNoCloneWhereOthersCanWrite(t *testing.T) {
	for _, mode := range []fs.FileMode{0o770, 0o775, 0o777, fs.ModeSticky | 0o777} {
		p, media, src, data := cloneSetup(t, 100_000)

		if err := os.Chmod(filepath.Dir(src), mode); err != nil {
			t.Fatal(err)
		}

		asked := 0

		setHooks(t, func() {
			hooks.cloneNew = func(in *os.File, d *folder, name string) error {
				asked++

				return fakeClone(in, d, name)
			}
		})

		method, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if err != nil || method != "copy" {
			t.Fatalf("mode %v: got %q, %v; want a copy", mode, method, err)
		}

		if asked != 0 || by == rungClone || by == "" {
			t.Fatalf("mode %v: got %d clones asked for and the copy made by %q, want none and the bytes copied", mode, asked, by)
		}

		wantFile(t, filepath.Join(media, "ep.mkv"), data)
		wantNoPartials(t, media, src)
	}
}

// A platform with no clone under a new name does not look at the
// download's folder at all.
func TestNoCloneCallMeansNoClone(t *testing.T) {
	p, media, src, data := cloneSetup(t, 100_000)

	setHooks(t, func() { hooks.cloneNew = nil })

	// A leftover that only a clone attempt would remove.
	left := filepath.Join(filepath.Dir(src), partialName("download.mkv"))
	if err := os.WriteFile(left, []byte("left"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
	if err != nil || by == rungClone || by == "" {
		t.Fatalf("got %q, %v; want the bytes copied", by, err)
	}

	wantFile(t, filepath.Join(media, "ep.mkv"), data)
	wantFile(t, left, []byte("left"))
}

// A clone left beside the download by a run that died is removed by the
// next, and a clone whose import fails or finds its name taken is removed
// at once.
func TestCloneIsNeverLeftBesideTheDownload(t *testing.T) {
	// dieAtTheSync runs a placement that ends at the sync as a killed
	// process would: with the clone made and nothing tidied up.
	dieAtTheSync := func(t *testing.T, p *Policy, media, src string) {
		t.Helper()

		setHooks(t, func() {
			hooks.cloneNew = cloneForTest(t, filepath.Dir(src))
			hooks.syncFile = func(*os.File) error {
				runtime.Goexit()

				return nil
			}
		})

		done := make(chan struct{})

		go func() {
			defer close(done)

			_, _ = p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		}()

		<-done

		if in, beside := partials(t, media), partials(t, filepath.Dir(src)); len(in) != 0 || len(beside) != 1 {
			t.Fatalf("got partial copies %v in the library and %v beside the download after the crash, want none and one", in, beside)
		}

		if exists(filepath.Join(media, "ep.mkv")) {
			t.Fatal("got the final name taken by a run that died before its rename")
		}
	}

	t.Run("after a crash", func(t *testing.T) {
		p, media, src, data := cloneSetup(t, 100_000)

		dieAtTheSync(t, p, media, src)

		// And half of one, as from a run that died sooner.
		left := filepath.Join(filepath.Dir(src), partialName("download.mkv"))
		if err := os.WriteFile(left, data[:1000], 0o600); err != nil {
			t.Fatal(err)
		}

		setHooks(t, func() { hooks.syncFile = func(f *os.File) error { return f.Sync() } })

		_, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if err != nil || by != rungClone {
			t.Fatalf("got %q, %v; want a clone", by, err)
		}

		wantFile(t, filepath.Join(media, "ep.mkv"), data)
		wantNoPartials(t, media, src)
	})

	// The next run may be unable to clone. It still removes what the last
	// one left.
	t.Run("after a crash, when the next run cannot clone", func(t *testing.T) {
		p, media, src, data := cloneSetup(t, 100_000)

		dieAtTheSync(t, p, media, src)

		if err := os.Chmod(filepath.Dir(src), 0o777); err != nil {
			t.Fatal(err)
		}

		setHooks(t, func() { hooks.syncFile = func(f *os.File) error { return f.Sync() } })

		_, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if err != nil || by == rungClone || by == "" {
			t.Fatalf("got %q, %v; want the bytes copied", by, err)
		}

		wantFile(t, filepath.Join(media, "ep.mkv"), data)
		wantNoPartials(t, media, src)
	})

	t.Run("after a failed sync", func(t *testing.T) {
		p, media, src, data := cloneSetup(t, 100_000)
		errDisk := errors.New("disk gone")

		setHooks(t, func() {
			hooks.cloneNew = cloneForTest(t, filepath.Dir(src))
			hooks.syncFile = func(*os.File) error { return errDisk }
		})

		_, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if !errors.Is(err, errDisk) || by != rungClone {
			t.Fatalf("got %v by %q, want the sync failure of a clone", err, by)
		}

		wantNothingPlaced(t, media, src, data)
	})

	t.Run("when the name is taken meanwhile", func(t *testing.T) {
		p, media, src, data := cloneSetup(t, 100_000)
		dst := filepath.Join(media, "ep.mkv")

		setHooks(t, func() {
			hooks.cloneNew = cloneForTest(t, filepath.Dir(src))
			hooks.syncFile = func(f *os.File) error {
				if err := os.WriteFile(dst, []byte("theirs"), 0o644); err != nil {
					t.Error(err)
				}

				return f.Sync()
			}
		})

		_, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if !errors.Is(err, ErrExists) || by != rungClone {
			t.Fatalf("got %v by %q, want ErrExists for a clone", err, by)
		}

		wantFile(t, dst, []byte("theirs"))
		wantFile(t, src, data)
		wantNoPartials(t, media, src)
	})
}

// A clone that cannot be renamed into the library, for whatever reason,
// does not fail the import: it is removed and the file is copied the
// ordinary way, synced before it has its name like any copy.
func TestCloneThatCannotBeBroughtInIsCopiedInstead(t *testing.T) {
	p, media, src, data := cloneSetup(t, 100_000)
	dst := filepath.Join(media, "ep.mkv")

	synced := 0

	setHooks(t, func() {
		hooks.cloneNew = cloneForTest(t, filepath.Dir(src))
		hooks.syncFile = func(f *os.File) error {
			synced++

			if exists(dst) {
				t.Errorf("got the final name taken before sync %d", synced)
			}

			// The clone goes missing before its rename.
			for _, name := range partials(t, filepath.Dir(src)) {
				if err := os.Remove(filepath.Join(filepath.Dir(src), name)); err != nil {
					t.Error(err)
				}
			}

			return f.Sync()
		}
	})

	method, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
	if err != nil || method != "copy" {
		t.Fatalf("got %q, %v; want a copy", method, err)
	}

	if by == rungClone || by == "" || synced != 2 {
		t.Fatalf("got the copy made by %q after %d syncs, want the bytes copied and synced after the clone was", by, synced)
	}

	wantFile(t, dst, data)
	wantFile(t, src, data)
	wantNoPartials(t, media, src)

	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("got %v, %v for the copy, want mode 0644", fi, err)
	}
}
