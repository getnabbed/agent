package library

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// randomFile writes size incompressible bytes to a new file in dir and
// returns its path and the bytes.
func randomFile(t *testing.T, dir string, size int) (string, []byte) {
	t.Helper()

	data := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{byte(size), byte(size >> 8), byte(size >> 16)}).Read(data)

	name := filepath.Join(dir, "download.mkv")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}

	return name, data
}

// copyOnce copies src into a new file in dir with copyFile and returns the
// new file's path and the rungs used.
func copyOnce(t *testing.T, src, dir string) (string, string, error) {
	t.Helper()

	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = in.Close() }()

	dst := filepath.Join(dir, "copy.mkv")
	_ = os.Remove(dst)

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		t.Fatal(err)
	}

	by, err := copyFile(context.Background(), out, in)
	if cerr := out.Close(); cerr != nil {
		t.Fatal(cerr)
	}

	return dst, by, err
}

// wantFile fails unless name holds exactly want.
func wantFile(t *testing.T, name string, want []byte) {
	t.Helper()

	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, want) {
		at := 0
		for at < len(got) && at < len(want) && got[at] == want[at] {
			at++
		}

		t.Fatalf("got %d bytes in %s, want %d; they differ at offset %d", len(got), filepath.Base(name), len(want), at)
	}
}

// setBufSize makes the read and write loop use buffers of n bytes for the
// rest of the test.
func setBufSize(t *testing.T, n int) {
	t.Helper()

	old := copyBufs
	copyBufs = bufPool(n)

	t.Cleanup(func() { copyBufs = old })
}

// Whatever rungs this platform and this folder's file system offer, the
// copy holds the same bytes, at sizes on both sides of every boundary.
func TestCopyFileIsByteIdentical(t *testing.T) {
	sizes := []int{0, 1, 511, 512, 513, 4095, 4096, 4097, copyBufSize - 1, copyBufSize, copyBufSize + 1, kernelChunk - 1, kernelChunk, kernelChunk + 1, 2*kernelChunk + 12345}

	for _, size := range sizes {
		dir := t.TempDir()
		src, data := randomFile(t, dir, size)

		dst, by, err := copyOnce(t, src, dir)
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}

		wantFile(t, dst, data)

		if (by == "") != (size == 0) {
			t.Fatalf("%d bytes: got rungs %q", size, by)
		}
	}
}

// The read and write loop alone, the rung every platform ends on, with
// buffers that do and do not divide the file.
func TestReadWriteLoopIsByteIdentical(t *testing.T) {
	for _, buf := range []int{1, 7, 512, 4096, 1 << 20} {
		for _, size := range []int{0, 1, 4096, 100_003} {
			if buf < 512 && size > 4096 {
				continue
			}

			setBufSize(t, buf)

			dir := t.TempDir()
			src, data := randomFile(t, dir, size)

			in, err := os.Open(src)
			if err != nil {
				t.Fatal(err)
			}

			dst := filepath.Join(dir, "copy.mkv")

			out, err := os.Create(dst)
			if err != nil {
				t.Fatal(err)
			}

			c := &copyState{in: in, out: out}
			if err := readWrite(context.Background(), c); err != nil {
				t.Fatalf("buffer %d, %d bytes: %v", buf, size, err)
			}

			_, _ = in.Close(), out.Close()

			if c.off != int64(size) {
				t.Fatalf("buffer %d: got offset %d after copying %d bytes", buf, c.off, size)
			}

			wantFile(t, dst, data)
		}
	}

}

// A copy that starts partway, as after a kernel rung gave up, continues at
// that byte in both files.
func TestReadWriteLoopContinuesFromAnOffset(t *testing.T) {
	dir := t.TempDir()
	src, data := randomFile(t, dir, 300_000)

	for _, off := range []int{1, 4096, 123_457, 299_999, 300_000} {
		in, err := os.Open(src)
		if err != nil {
			t.Fatal(err)
		}

		dst := filepath.Join(dir, "copy.mkv")
		if err := os.WriteFile(dst, data[:off], 0o644); err != nil {
			t.Fatal(err)
		}

		out, err := os.OpenFile(dst, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}

		// size is what a kernel rung believed; the loop finds the real end.
		for _, size := range []int64{int64(off), 300_000} {
			c := &copyState{in: in, out: out, off: int64(off), size: size}
			if err := readWrite(context.Background(), c); err != nil {
				t.Fatalf("from %d: %v", off, err)
			}

			if c.off != 300_000 {
				t.Fatalf("from %d: got offset %d at the end", off, c.off)
			}
		}

		_, _ = in.Close(), out.Close()

		wantFile(t, dst, data)
	}
}

// cancelAfter is a context that reports cancellation from its nth check
// on, so a test can stop a copy at an exact point.
type cancelAfter struct {
	context.Context
	left atomic.Int64
}

func (c *cancelAfter) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}

	return nil
}

func cancelAfterChecks(n int64) *cancelAfter {
	c := &cancelAfter{Context: context.Background()}
	c.left.Store(n)

	return c
}

// A copy cancelled partway stops there. It leaves no file under the final
// name and no partial copy, and a move keeps the download.
func TestCancelledMidCopyLeavesNothing(t *testing.T) {
	setBufSize(t, 64<<10)
	noClone(t)

	for _, mode := range []pb.ImportMode{pb.ImportMode_IMPORT_MODE_COPY, pb.ImportMode_IMPORT_MODE_MOVE} {
		p, media, _ := ladderSetup(t)
		src, data := randomFile(t, filepath.Dir(media), 3*kernelChunk)

		// Straight to the copy: a rename would finish before any check.
		d := openTestFolder(t, media)
		ctx := cancelAfterChecks(6)

		by, err := p.copyIntoBy(ctx, d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: mode})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v: got %v by %q, want context.Canceled", mode, err, by)
		}

		if ents, _ := os.ReadDir(media); len(ents) != 0 {
			t.Fatalf("%v: got %d files after a cancelled copy", mode, len(ents))
		}

		wantNoPartials(t, media, src)

		wantFile(t, src, data)
	}
}

// Place itself reports the cancellation of a move that had to copy.
func TestPlaceCancelledBeforeACopyKeepsTheDownload(t *testing.T) {
	p, media, src := ladderSetup(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := p.Place(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}

	if _, err := os.Stat(src); err != nil {
		t.Fatalf("got %v, want the download kept", err)
	}
}

// setHooks replaces copy steps for the rest of the test.
func setHooks(t *testing.T, set func()) {
	t.Helper()

	old := hooks

	t.Cleanup(func() { hooks = old })

	set()
}

// The order that makes a copy safe to lose power in: the bytes are complete
// and have their permissions under the partial name before they are synced,
// the final name appears only after the sync, and the download goes last.
// That holds wherever the partial copy is made.
func TestCopyIsSyncedBeforeItIsNamed(t *testing.T) {
	eachWay(t, func(t *testing.T, w way) {
		p, media, src, data := w.setup(t, 200_000)
		dst := filepath.Join(media, "ep.mkv")

		synced := 0

		setHooks(t, func() {
			hooks.syncFile = func(f *os.File) error {
				synced++

				if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("got %v for the final name before the sync, want it absent", err)
				}

				wantFile(t, w.partial(t, media, src), data)

				if fi, err := f.Stat(); err != nil || fi.Size() != int64(len(data)) {
					t.Errorf("got %v, %v for the file being synced", fi, err)
				} else if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644 {
					t.Errorf("got mode %v at the sync, want 0644", fi.Mode().Perm())
				}

				if _, err := os.Stat(src); err != nil {
					t.Errorf("got %v for the download at the sync, want it still there", err)
				}

				return f.Sync()
			}
		})

		// A move that cannot rename copies, then removes the download.
		d := openTestFolder(t, media)

		by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
		if err != nil {
			t.Fatal(err)
		}

		w.wantBy(t, by)

		if synced != 1 {
			t.Fatalf("got %d syncs of the copy, want 1", synced)
		}

		wantFile(t, dst, data)
		wantNoPartials(t, media, src)
	})
}

// A copy that cannot be synced is not there: nothing takes the final name
// and the partial copy is removed, wherever it was made.
func TestFailedSyncLeavesNothing(t *testing.T) {
	eachWay(t, func(t *testing.T, w way) {
		errDisk := errors.New("disk gone")
		p, media, src, data := w.setup(t, 100_000)

		setHooks(t, func() { hooks.syncFile = func(*os.File) error { return errDisk } })

		_, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if !errors.Is(err, errDisk) {
			t.Fatalf("got %v, want the sync failure", err)
		}

		w.wantBy(t, by)
		wantNothingPlaced(t, media, src, data)
	})
}

// A file that takes the name while the copy runs, as from another import,
// is kept. The copy is refused and a move keeps the download.
func TestNameTakenDuringTheCopyIsNotReplaced(t *testing.T) {
	eachWay(t, func(t *testing.T, w way) {
		p, media, src, data := w.setup(t, 100_000)
		dst := filepath.Join(media, "ep.mkv")

		setHooks(t, func() {
			hooks.syncFile = func(f *os.File) error {
				if err := os.WriteFile(dst, []byte("theirs"), 0o644); err != nil {
					t.Error(err)
				}

				return f.Sync()
			}
		})

		d := openTestFolder(t, media)

		by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
		if !errors.Is(err, ErrExists) {
			t.Fatalf("got %v, want ErrExists", err)
		}

		w.wantBy(t, by)
		wantFile(t, dst, []byte("theirs"))
		wantFile(t, src, data)
		wantNoPartials(t, media, src)
	})
}

// fakeClone stands in for a platform's clone call: it makes name in d a
// private file holding in's bytes, as a clone would look, or fails if the
// name is taken.
func fakeClone(in *os.File, d *folder, name string) error {
	out, err := d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}

	_, err = io.Copy(out, io.NewSectionReader(in, 0, 1<<62))
	if cerr := out.Close(); err == nil {
		err = cerr
	}

	return err
}

// Where a file can be cloned under a new name, the clone becomes the copy:
// nothing more is written, and it gets the library's permissions and goes
// through the same sync and rename.
func TestCloneUnderANewNameIsTheCopy(t *testing.T) {
	p, media, src, data := cloneSetup(t, 100_000)

	synced := 0

	setHooks(t, func() {
		hooks.cloneNew = fakeClone
		hooks.syncFile = func(f *os.File) error {
			synced++

			return f.Sync()
		}
	})

	d := openTestFolder(t, media)

	by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
	if err != nil || by != rungClone {
		t.Fatalf("got %q, %v; want a clone", by, err)
	}

	dst := filepath.Join(media, "ep.mkv")
	wantFile(t, dst, data)

	if synced != 1 {
		t.Fatalf("got %d syncs of the clone, want 1", synced)
	}

	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o644 {
			t.Fatalf("got mode %v for the clone, want 0644", fi.Mode().Perm())
		}
	}

	wantNoPartials(t, media, src)

	// The name is taken now, and a clone never replaces it.
	if _, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"}); !errors.Is(err, ErrExists) {
		t.Fatalf("got %v cloning onto a taken name, want ErrExists", err)
	}

	wantNoPartials(t, media, src)
	wantFile(t, dst, data)
}

// A clone that fails, for any reason, is followed by an ordinary copy.
func TestFailedCloneFallsBackToACopy(t *testing.T) {
	for _, cloneErr := range []error{errors.ErrUnsupported, fs.ErrPermission, errors.New("cross-device link")} {
		p, media, _ := ladderSetup(t)
		src, data := randomFile(t, filepath.Dir(media), 100_000)

		setHooks(t, func() {
			hooks.cloneNew = func(*os.File, *folder, string) error { return cloneErr }
		})

		d := openTestFolder(t, media)

		by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
		if err != nil || by == rungClone || by == "" {
			t.Fatalf("%v: got %q, %v; want a copy", cloneErr, by, err)
		}

		wantFile(t, filepath.Join(media, "ep.mkv"), data)
	}
}

// If a link stands where the clone was just made, it is not followed and
// its target keeps its bytes and its mode. The file is copied instead.
func TestCloneSwappedForALinkIsNotFollowed(t *testing.T) {
	p, media, src, data := cloneSetup(t, 100_000)

	// A link that stays inside the folder, which os.Root would follow, and
	// one that leads out of it.
	for _, target := range []string{"other.mkv", filepath.Join(media, "other.mkv")} {
		victim := target
		if !filepath.IsAbs(victim) {
			victim = filepath.Join(filepath.Dir(src), target)
		}

		if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}

		setHooks(t, func() {
			hooks.cloneNew = func(_ *os.File, d *folder, name string) error {
				return os.Symlink(target, filepath.Join(d.root.Name(), name))
			}
		})

		d := openTestFolder(t, media)

		by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
		if err != nil || by == rungClone {
			t.Fatalf("got %q, %v; want a copy", by, err)
		}

		dst := filepath.Join(media, "ep.mkv")
		wantFile(t, dst, data)
		wantFile(t, victim, []byte("keep"))
		wantNoPartials(t, media, src)

		if fi, _ := os.Stat(victim); fi.Mode().Perm() != 0o600 {
			t.Fatalf("got mode %v for the link's target, want 0600", fi.Mode().Perm())
		}

		if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("got %v, %v at the final name, want a regular file", fi, err)
		}

		if err := os.Remove(dst); err != nil {
			t.Fatal(err)
		}
	}
}

// cloneSetup is ladderSetup with a download of size bytes in a folder that
// is this user's alone, so that a clone of it is made beside it. It skips
// the test where none ever is.
func cloneSetup(t *testing.T, size int) (p *Policy, media, src string, data []byte) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("Windows makes no clone: it cannot tell that the download's folder is this user's alone")
	}

	return workSetup(t, size)
}

// workSetup is ladderSetup with a download of size bytes in the work
// folder, which is made this user's alone.
func workSetup(t *testing.T, size int) (p *Policy, media, src string, data []byte) {
	t.Helper()

	p, media, video := ladderSetup(t)
	work := filepath.Dir(video)

	// Whatever the umask made of it.
	if err := os.Chmod(work, 0o700); err != nil {
		t.Fatal(err)
	}

	src, data = randomFile(t, work, size)

	return p, media, src, data
}

// way is one of the two places a partial copy is made in: created in the
// library folder, as every copy is on Linux and Windows, or cloned beside
// the download, as on macOS where the file system can. Which of them a
// platform takes when left alone must not decide what a test checks, so the
// tests of the steps around a partial copy run both ways on every platform,
// the second with the platform's clone call or a stand-in for it.
type way struct {
	name   string
	cloned bool
}

// eachWay runs test once for each way of making the partial copy.
func eachWay(t *testing.T, test func(t *testing.T, w way)) {
	t.Helper()

	for _, w := range []way{{"created in the library", false}, {"cloned beside the download", true}} {
		t.Run(w.name, func(t *testing.T) { test(t, w) })
	}
}

// setup is ladderSetup with a download of size bytes whose copies are made
// w's way for the rest of the test.
func (w way) setup(t *testing.T, size int) (p *Policy, media, src string, data []byte) {
	t.Helper()

	if !w.cloned {
		setHooks(t, func() { hooks.cloneNew = nil })

		return workSetup(t, size)
	}

	p, media, src, data = cloneSetup(t, size)
	clone := cloneForTest(t, filepath.Dir(src))

	setHooks(t, func() { hooks.cloneNew = clone })

	return p, media, src, data
}

// partial returns the path of the one partial copy there is. It fails
// unless there is exactly one and it is where w makes it.
func (w way) partial(t *testing.T, media, src string) string {
	t.Helper()

	in, beside := media, filepath.Dir(src)
	if w.cloned {
		in, beside = beside, in
	}

	here, there := partials(t, in), partials(t, beside)
	if len(here) != 1 || len(there) != 0 {
		t.Fatalf("%s: got partial copies %v in %s and %v in %s, want one and none", w.name, here, in, there, beside)
	}

	return filepath.Join(in, here[0])
}

// wantBy fails unless a copy made by the rungs by was made w's way.
func (w way) wantBy(t *testing.T, by string) {
	t.Helper()

	// A copy created in the library may be a clone too, where Linux can
	// clone into an open file; where the partial copy was says which way.
	if by == "" || (w.cloned && by != rungClone) {
		t.Fatalf("%s: got the copy made by %q", w.name, by)
	}
}

// wantNoPartials fails if a partial copy is left in the library folder
// media or beside the download src.
func wantNoPartials(t *testing.T, media, src string) {
	t.Helper()

	for _, dir := range []string{media, filepath.Dir(src)} {
		if left := partials(t, dir); len(left) != 0 {
			t.Fatalf("got partial copies left in %s: %v", dir, left)
		}
	}
}

// ladderSetup is placeSetup with the import fast path on, whatever the
// suite runs with: the copy ladder is what these tests are about.
func ladderSetup(t *testing.T) (*Policy, string, string) {
	t.Helper()

	p, media, src := placeSetup(t)
	p.Fast |= fast.Import

	return p, media, src
}

// newLadderPolicy is NewPolicy with the import fast path on.
func newLadderPolicy(allowed []string) (*Policy, []string, error) {
	p, warnings, err := NewPolicy(allowed, 0o644, 0o755)
	if p != nil {
		p.Fast = fast.Import
	}

	return p, warnings, err
}
