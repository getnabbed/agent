package library

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// setSys replaces system calls of the kernel rungs for the rest of the
// test.
func setSys(t *testing.T, set func()) {
	t.Helper()

	old := sys

	t.Cleanup(func() { sys = old })

	set()
}

// noClone makes every copy move the bytes for the rest of the test, as on
// a file system that cannot clone.
func noClone(t *testing.T) {
	t.Helper()

	setSys(t, func() { sys.clone = func(int, int) error { return unix.EOPNOTSUPP } })
}

// forceRung makes the rungs above name fail as unsupported for the rest of
// the test, so name is the first that can work.
func forceRung(t *testing.T, name string) {
	t.Helper()

	setSys(t, func() {
		if name == rungClone {
			return
		}

		sys.clone = func(int, int) error { return unix.EOPNOTSUPP }

		if name == rungCopyFileRange {
			return
		}

		sys.copyFileRange = func(int, *int64, int, *int64, int) (int, error) { return 0, unix.ENOSYS }

		if name == rungSendfile {
			return
		}

		sys.sendfile = func(int, int, *int64, int) (int, error) { return 0, unix.ENOSYS }
	})
}

// canClone reports whether a file in from can be cloned into to.
func canClone(t *testing.T, from, to string) bool {
	t.Helper()

	return probe(t, from, to, func(in, out int) error { return unix.IoctlFileClone(out, in) })
}

// canCopyFileRange reports whether copy_file_range works from from to to.
func canCopyFileRange(t *testing.T, from, to string) bool {
	t.Helper()

	return probe(t, from, to, func(in, out int) error {
		var inOff, outOff int64

		n, err := unix.CopyFileRange(in, &inOff, out, &outOff, 4096, 0)
		if err == nil && n != 4096 {
			err = errNoProgress
		}

		return err
	})
}

// probe tries op on a new 4 KiB file in from and a new empty file in to.
func probe(t *testing.T, from, to string, op func(in, out int) error) bool {
	t.Helper()

	src, dst := filepath.Join(from, ".probe-src"), filepath.Join(to, ".probe-dst")
	if err := os.WriteFile(src, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}

	defer func() { _, _ = os.Remove(src), os.Remove(dst) }()

	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = in.Close() }()

	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = out.Close() }()

	return op(int(in.Fd()), int(out.Fd())) == nil
}

// Each rung, with the ones above it unavailable, copies the same bytes.
func TestEachRungAlone(t *testing.T) {
	for _, name := range []string{rungClone, rungCopyFileRange, rungSendfile, rungReadWrite} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			if name == rungClone && !canClone(t, dir, dir) {
				t.Skipf("the file system of %s cannot clone; TestPlaceBetweenGivenFolders tests it on one that can", dir)
			}

			if name == rungCopyFileRange && !canCopyFileRange(t, dir, dir) {
				t.Skipf("copy_file_range does not work in %s", dir)
			}

			forceRung(t, name)

			for _, size := range []int{1, 4097, kernelChunk + 1, 2*kernelChunk + 12345} {
				src, data := randomFile(t, dir, size)

				dst, by, err := copyOnce(t, src, dir)
				if err != nil || by != name {
					t.Fatalf("%d bytes: got rungs %q, %v; want %q", size, by, err, name)
				}

				wantFile(t, dst, data)
			}
		})
	}
}

// intercept puts step in front of the system call of the rung called name
// for the rest of the test. When step reports that it handled the call, the
// call moves nothing and returns step's error; otherwise the real call runs.
func intercept(t *testing.T, name string, step func() (handled bool, err error)) {
	t.Helper()

	realClone, realCFR, realSendfile := sys.clone, sys.copyFileRange, sys.sendfile

	setSys(t, func() {
		switch name {
		case rungClone:
			sys.clone = func(out, in int) error {
				if handled, err := step(); handled {
					return err
				}

				return realClone(out, in)
			}
		case rungCopyFileRange:
			sys.copyFileRange = func(in int, inOff *int64, out int, outOff *int64, n int) (int, error) {
				if handled, err := step(); handled {
					return 0, err
				}

				return realCFR(in, inOff, out, outOff, n)
			}
		case rungSendfile:
			sys.sendfile = func(out, in int, inOff *int64, n int) (int, error) {
				if handled, err := step(); handled {
					return 0, err
				}

				return realSendfile(out, in, inOff, n)
			}
		default:
			t.Fatalf("no system call to intercept for %q", name)
		}
	})
}

// injectAt makes the system call of the rung called name answer err, and
// move nothing, once it has worked `after` times.
func injectAt(t *testing.T, name string, after int, err error) {
	t.Helper()

	calls := 0

	intercept(t, name, func() (bool, error) {
		calls++

		return calls > after, err
	})
}

// A rung that fails, with any of the errors a kernel or a file system
// answers when it cannot do the copy, hands on to the next one at the byte
// it reached: at the first call or partway through the file.
func TestRungFallsThroughOnErrno(t *testing.T) {
	errnos := []unix.Errno{
		unix.EXDEV, unix.ENOTSUP, unix.EOPNOTSUPP, unix.EINVAL, unix.ENOSYS,
		unix.EPERM, unix.EACCES, unix.EIO, unix.ENOTTY, unix.EBADF, unix.EOVERFLOW,
		unix.ETXTBSY, unix.EAGAIN, unix.ENOSPC, unix.EFBIG, unix.ENOMEM,
	}

	next := map[string]string{rungCopyFileRange: rungSendfile, rungSendfile: rungReadWrite}

	dir := t.TempDir()
	src, data := randomFile(t, dir, 2*kernelChunk+12345)

	small := filepath.Join(dir, "small")
	if err := os.WriteFile(small, data[:70_000], 0o600); err != nil {
		t.Fatal(err)
	}

	if !canCopyFileRange(t, dir, dir) {
		t.Skipf("copy_file_range does not work in %s", dir)
	}

	for _, errno := range errnos {
		for _, name := range []string{rungClone, rungCopyFileRange, rungSendfile} {
			for after := range 3 {
				if name == rungClone && after > 0 {
					continue
				}

				t.Run(fmt.Sprintf("%s/%s/after-%d", name, unix.ErrnoName(errno), after), func(t *testing.T) {
					if name != rungClone {
						forceRung(t, name)
					}

					injectAt(t, name, after, errno)

					// Partway needs chunks; the first call is the same for any size.
					from, want := src, data
					if after == 0 {
						from, want = small, data[:70_000]
					}

					dst, by, err := copyOnce(t, from, dir)
					if err != nil {
						t.Fatalf("got %v, want the next rung to finish the copy", err)
					}

					wantFile(t, dst, want)

					wantBy := name + "+" + next[name]
					switch {
					case name == rungClone:
						wantBy = rungCopyFileRange
					case after == 0:
						wantBy = next[name]
					}

					if by != wantBy {
						t.Fatalf("got rungs %q, want %q", by, wantBy)
					}
				})
			}
		}
	}
}

// Every kernel rung can fail in turn and the read and write loop still
// copies the file.
func TestAllKernelRungsFailing(t *testing.T) {
	dir := t.TempDir()
	src, data := randomFile(t, dir, kernelChunk+99)

	for _, errno := range []unix.Errno{unix.EXDEV, unix.ENOTSUP, unix.EOPNOTSUPP, unix.EINVAL, unix.ENOSYS} {
		t.Run(unix.ErrnoName(errno), func(t *testing.T) {
			setSys(t, func() {
				sys.clone = func(int, int) error { return errno }
				sys.copyFileRange = func(int, *int64, int, *int64, int) (int, error) { return 0, errno }
				sys.sendfile = func(int, int, *int64, int) (int, error) { return 0, errno }
			})

			dst, by, err := copyOnce(t, src, dir)
			if err != nil || by != rungReadWrite {
				t.Fatalf("got rungs %q, %v; want %q", by, err, rungReadWrite)
			}

			wantFile(t, dst, data)
		})
	}
}

// A call interrupted by a signal is made again, not taken for a failure.
func TestInterruptedKernelCallIsRetried(t *testing.T) {
	dir := t.TempDir()
	src, data := randomFile(t, dir, kernelChunk+99)

	for _, name := range []string{rungCopyFileRange, rungSendfile} {
		t.Run(name, func(t *testing.T) {
			if name == rungCopyFileRange && !canCopyFileRange(t, dir, dir) {
				t.Skipf("copy_file_range does not work in %s", dir)
			}

			forceRung(t, name)

			interrupts := 0

			intercept(t, name, func() (bool, error) {
				interrupts++

				return interrupts%2 == 1, unix.EINTR
			})

			dst, by, err := copyOnce(t, src, dir)
			if err != nil || by != name {
				t.Fatalf("got rungs %q, %v; want %q alone", by, err, name)
			}

			if interrupts != 4 {
				t.Fatalf("got %d calls, want two chunks each interrupted once", interrupts)
			}

			wantFile(t, dst, data)
		})
	}

	// The clone too. It has to fail in the end where the file system cannot.
	t.Run(rungClone, func(t *testing.T) {
		interrupts := 0

		intercept(t, rungClone, func() (bool, error) {
			if interrupts++; interrupts <= 2 {
				return true, unix.EINTR
			}

			return true, unix.EOPNOTSUPP
		})

		dst, _, err := copyOnce(t, src, dir)
		if err != nil || interrupts != 3 {
			t.Fatalf("got %v after %d clone calls, want 3 calls", err, interrupts)
		}

		wantFile(t, dst, data)
	})
}

// An interrupted call is not made again for an import cancelled meanwhile,
// whichever rung it is. The clone has no other call to notice it in.
func TestInterruptedKernelCallIsNotRetriedOnceCancelled(t *testing.T) {
	for _, name := range []string{rungClone, rungCopyFileRange, rungSendfile} {
		t.Run(name, func(t *testing.T) {
			p, media, _ := ladderSetup(t)
			src, data := randomFile(t, filepath.Dir(media), kernelChunk+99)

			if name == rungCopyFileRange && !canCopyFileRange(t, media, media) {
				t.Skipf("copy_file_range does not work in %s", media)
			}

			forceRung(t, name)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			calls := 0

			intercept(t, name, func() (bool, error) {
				calls++

				cancel()

				return true, unix.EINTR
			})

			d := openTestFolder(t, media)

			by, err := p.copyIntoBy(ctx, d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v by %q, want context.Canceled", err, by)
			}

			if calls != 1 {
				t.Fatalf("got %d calls, want the interrupted one alone", calls)
			}

			wantNothingPlaced(t, media, src, data)
		})
	}
}

// A kernel copy that reports success and moves nothing, as some file
// systems do instead of failing, is handed on rather than repeated.
func TestKernelCopyMakingNoProgressIsHandedOn(t *testing.T) {
	dir := t.TempDir()
	src, data := randomFile(t, dir, 2*kernelChunk+99)

	if !canCopyFileRange(t, dir, dir) {
		t.Skipf("copy_file_range does not work in %s", dir)
	}

	for _, tc := range []struct {
		rung   string
		after  int
		wantBy string
	}{
		{rungCopyFileRange, 0, rungSendfile},
		{rungCopyFileRange, 1, rungCopyFileRange + "+" + rungSendfile},
		{rungSendfile, 0, rungReadWrite},
		{rungSendfile, 2, rungSendfile + "+" + rungReadWrite},
	} {
		t.Run(fmt.Sprintf("%s/after-%d", tc.rung, tc.after), func(t *testing.T) {
			forceRung(t, tc.rung)

			injectAt(t, tc.rung, tc.after, nil)

			dst, by, err := copyOnce(t, src, dir)
			if err != nil || by != tc.wantBy {
				t.Fatalf("got rungs %q, %v; want %q", by, err, tc.wantBy)
			}

			wantFile(t, dst, data)
		})
	}
}

// The copy ends where the download ends when it is read, whatever size it
// had when the copy began.
func TestDownloadThatChangesSizeDuringTheCopy(t *testing.T) {
	for _, name := range []string{rungCopyFileRange, rungSendfile, rungReadWrite} {
		for _, grow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/grow-%v", name, grow), func(t *testing.T) {
				dir := t.TempDir()
				src, data := randomFile(t, dir, kernelChunk+99)

				if name == rungCopyFileRange && !canCopyFileRange(t, dir, dir) {
					t.Skipf("copy_file_range does not work in %s", dir)
				}

				forceRung(t, name)

				// The download changes just after its size was read: at the
				// first system call of the first rung tried.
				want := data[:kernelChunk/2]
				if grow {
					want = append(append([]byte{}, data...), "more bytes"...)
				}

				changed := false
				first := map[string]string{rungCopyFileRange: rungCopyFileRange, rungSendfile: rungSendfile, rungReadWrite: rungSendfile}[name]

				intercept(t, first, func() (bool, error) {
					if !changed {
						changed = true

						if err := os.WriteFile(src, want, 0o600); err != nil {
							t.Error(err)
						}
					}

					return name == rungReadWrite, unix.ENOSYS
				})

				dst, _, err := copyOnce(t, src, dir)
				if err != nil || !changed {
					t.Fatalf("got %v, changed %v", err, changed)
				}

				wantFile(t, dst, want)
			})
		}
	}
}

// copy_file_range before Linux 5.3 is not trusted and never called.
func TestOldKernelSkipsCopyFileRange(t *testing.T) {
	dir := t.TempDir()
	src, data := randomFile(t, dir, kernelChunk+99)

	noClone(t)
	setSys(t, func() {
		sys.copyFileRangeOK = func() bool { return false }
		sys.copyFileRange = func(int, *int64, int, *int64, int) (int, error) {
			t.Error("copy_file_range called on a kernel where it is not trusted")

			return 0, unix.EIO
		}
	})

	dst, by, err := copyOnce(t, src, dir)
	if err != nil || by != rungSendfile {
		t.Fatalf("got rungs %q, %v; want %q", by, err, rungSendfile)
	}

	wantFile(t, dst, data)
}

func TestKernelAtLeast(t *testing.T) {
	for release, want := range map[string]bool{
		"6.18.44-fc-v4990":   true,
		"6.1.21-v8+":         true,
		"5.3.0":              true,
		"5.3":                true,
		"5.10-rc1":           true,
		"5.15.0-1034-raspi":  true,
		"10.0.1":             true,
		"5.2.21":             false,
		"4.4.302+":           false, // Synology DSM 7
		"4.19.0-25-arm64":    false,
		"3.10.108":           false,
		"":                   false,
		"5":                  false,
		"five.three":         false,
		"5.x":                false,
		"-1.9":               false,
		"5.-3":               false,
		"99999999999999999.": false,
	} {
		if got := kernelAtLeast(release, 5, 3); got != want {
			t.Errorf("kernelAtLeast(%q, 5, 3) = %v, want %v", release, got, want)
		}
	}

	if !sys.copyFileRangeOK() && kernelAtLeast(kernelRelease(), 5, 3) {
		t.Errorf("copy_file_range is off on kernel %q", kernelRelease())
	}
}

// sparseFile makes a file of size bytes that is mostly holes, with data at
// the given offsets, and returns its path.
func sparseFile(t *testing.T, dir string, size int64, islands []int64) string {
	t.Helper()

	name := filepath.Join(dir, "sparse.mkv")

	f, err := os.Create(name)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}

	for i, off := range islands {
		island := []byte(fmt.Sprintf("island %d at offset %d|", i, off))
		if _, err := f.WriteAt(island, off); err != nil {
			t.Fatal(err)
		}
	}

	return name
}

// A download with holes, one of them at its end, is copied to the same
// bytes and the same size by every rung.
func TestSparseDownloadCopiesExactly(t *testing.T) {
	const size = 40<<20 + 4321

	for _, name := range []string{rungClone, rungCopyFileRange, rungSendfile, rungReadWrite} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			if name == rungClone && !canClone(t, dir, dir) || name == rungCopyFileRange && !canCopyFileRange(t, dir, dir) {
				t.Skipf("%s is not available in %s", name, dir)
			}

			forceRung(t, name)

			src := sparseFile(t, dir, size, []int64{0, 5<<20 + 3, kernelChunk - 10, 33 << 20})

			dst, by, err := copyOnce(t, src, dir)
			if err != nil || by != name {
				t.Fatalf("got rungs %q, %v; want %q", by, err, name)
			}

			if fi, err := os.Stat(dst); err != nil || fi.Size() != size {
				t.Fatalf("got %v, %v; want %d bytes", fi, err, size)
			}

			sameBytes(t, src, dst)
		})
	}
}

// A file past 4 GiB keeps every byte, around the 2 GiB and 4 GiB marks
// where a 32-bit offset or count would wrap. It writes 4 GiB, so it runs
// only when asked:
//
//	NABBED_TEST_LARGE=1       run it
//	NABBED_TEST_LARGE_DIR     folder to use, instead of a temporary one
func TestFileLargerThan4GiB(t *testing.T) {
	if os.Getenv("NABBED_TEST_LARGE") != "1" {
		t.Skip("set NABBED_TEST_LARGE=1; it writes 4 GiB for each rung")
	}

	const size = 4<<30 + 3*kernelChunk + 4321

	base := os.Getenv("NABBED_TEST_LARGE_DIR")
	if base == "" {
		base = t.TempDir()
	}

	for _, name := range []string{rungClone, rungCopyFileRange, rungSendfile, rungReadWrite} {
		t.Run(name, func(t *testing.T) {
			dir, err := os.MkdirTemp(base, "large")
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = os.RemoveAll(dir) }()

			if name == rungClone && !canClone(t, dir, dir) || name == rungCopyFileRange && !canCopyFileRange(t, dir, dir) {
				t.Skipf("%s is not available in %s", name, dir)
			}

			forceRung(t, name)

			src := sparseFile(t, dir, size, []int64{
				0, 1<<31 - 7, 1 << 31, 1<<32 - 7, 1 << 32, 1<<32 + kernelChunk - 3, size - 40,
			})

			dst, by, err := copyOnce(t, src, dir)
			if err != nil || by != name {
				t.Fatalf("got rungs %q, %v; want %q", by, err, name)
			}

			if fi, err := os.Stat(dst); err != nil || fi.Size() != size {
				t.Fatalf("got %v, %v; want %d bytes", fi, err, int64(size))
			}

			sameBytes(t, src, dst)
		})
	}
}

// otherFileSystem returns a new folder on a file system other than dir's,
// or skips the test. /dev/shm is a tmpfs on most Linux systems.
func otherFileSystem(t *testing.T, dir string) string {
	t.Helper()

	shm, err := os.MkdirTemp("/dev/shm", "nabbed-place-test")
	if err != nil {
		t.Skipf("no second file system to test with: %v", err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(shm) })

	var a, b unix.Stat_t
	if err := errors.Join(unix.Stat(dir, &a), unix.Stat(shm, &b)); err != nil {
		t.Fatal(err)
	}

	if a.Dev == b.Dev {
		t.Skipf("%s and %s are one file system", dir, shm)
	}

	return shm
}

// acrossSetup returns a policy, a library root and a download of size
// bytes that are on two file systems; toShm picks which holds the library.
func acrossSetup(t *testing.T, size int, toShm bool) (*Policy, string, string, []byte) {
	t.Helper()

	disk := t.TempDir()
	shm := otherFileSystem(t, disk)

	work, media := disk, filepath.Join(shm, "media")
	if !toShm {
		work, media = shm, filepath.Join(disk, "media")
	}

	if err := os.Mkdir(media, 0o755); err != nil {
		t.Fatal(err)
	}

	src, data := randomFile(t, work, size)

	p, _, err := newLadderPolicy([]string{media})
	if err != nil {
		t.Fatal(err)
	}

	return p, media, src, data
}

// Every mode, between two real file systems in both directions: the file
// arrives whole with the library's permissions, by a copy, and only a move
// takes the download away.
func TestPlaceAcrossFileSystems(t *testing.T) {
	for _, toShm := range []bool{true, false} {
		for _, tc := range []struct {
			mode    pb.ImportMode
			torrent bool
			keepSrc bool
		}{
			{pb.ImportMode_IMPORT_MODE_MOVE, false, false},
			{pb.ImportMode_IMPORT_MODE_COPY, false, true},
			{pb.ImportMode_IMPORT_MODE_HARDLINK, false, true},
			{pb.ImportMode_IMPORT_MODE_AUTO, false, false},
			{pb.ImportMode_IMPORT_MODE_AUTO, true, true},
		} {
			p, media, src, data := acrossSetup(t, 2*kernelChunk+12345, toShm)

			method, err := p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "Show/Season 01/ep.mkv", Mode: tc.mode, Torrent: tc.torrent})
			if err != nil || method != "copy" {
				t.Fatalf("%v torrent=%v to shm=%v: got %q, %v; want a copy", tc.mode, tc.torrent, toShm, method, err)
			}

			dst := filepath.Join(media, "Show", "Season 01", "ep.mkv")
			wantFile(t, dst, data)

			if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o644 {
				t.Fatalf("%v: got file mode %v, want 0644", tc.mode, fi.Mode().Perm())
			}

			if _, err := os.Stat(src); (err == nil) != tc.keepSrc {
				t.Fatalf("%v torrent=%v: download kept = %v, want %v", tc.mode, tc.torrent, err == nil, tc.keepSrc)
			}

			if left := partials(t, filepath.Dir(dst)); len(left) != 0 {
				t.Fatalf("%v: got partial copies left: %v", tc.mode, left)
			}
		}
	}
}

// Between two file systems the kernel does the copy, not this process.
func TestCopyAcrossFileSystemsStaysInTheKernel(t *testing.T) {
	for _, toShm := range []bool{true, false} {
		p, media, src, data := acrossSetup(t, kernelChunk+99, toShm)
		d := openTestFolder(t, media)

		by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
		if err != nil {
			t.Fatal(err)
		}

		// Linux 5.3 to 5.18 let copy_file_range cross file systems.
		if by != rungSendfile && by != rungCopyFileRange {
			t.Fatalf("to shm=%v: got rungs %q, want %q or %q", toShm, by, rungSendfile, rungCopyFileRange)
		}

		wantFile(t, filepath.Join(media, "ep.mkv"), data)
	}
}

// A move across file systems whose copy fails at any step keeps the
// download and leaves nothing in the library.
func TestFailedMoveAcrossFileSystemsKeepsTheDownload(t *testing.T) {
	errDisk := errors.New("disk gone")

	t.Run("sync fails", func(t *testing.T) {
		setHooks(t, func() { hooks.syncFile = func(*os.File) error { return errDisk } })

		p, media, src, data := acrossSetup(t, 100_000, true)

		_, err := p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_MOVE})
		if !errors.Is(err, errDisk) {
			t.Fatalf("got %v, want the sync failure", err)
		}

		if ents, _ := os.ReadDir(media); len(ents) != 0 {
			t.Fatalf("got %d files after a failed sync", len(ents))
		}

		wantFile(t, src, data)
	})

	// The disk takes no more than a chunk and a half, from any rung.
	for _, name := range []string{rungSendfile, rungReadWrite} {
		t.Run("write fails partway by "+name, func(t *testing.T) {
			forceRung(t, name)

			p, media, src, data := acrossSetup(t, 3*kernelChunk, true)

			limitFileSize(t, kernelChunk+kernelChunk/2)

			_, err := p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_MOVE})
			if !errors.Is(err, unix.EFBIG) {
				t.Fatalf("got %v, want the write failure", err)
			}

			if ents, _ := os.ReadDir(media); len(ents) != 0 {
				t.Fatalf("got %d files after a failed copy", len(ents))
			}

			wantFile(t, src, data)
		})
	}

	t.Run("name taken meanwhile", func(t *testing.T) {
		p, media, src, data := acrossSetup(t, 100_000, false)
		dst := filepath.Join(media, "ep.mkv")

		setHooks(t, func() {
			hooks.syncFile = func(f *os.File) error {
				if err := os.WriteFile(dst, []byte("theirs"), 0o644); err != nil {
					t.Error(err)
				}

				return f.Sync()
			}
		})

		_, err := p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_MOVE})
		if !errors.Is(err, ErrExists) {
			t.Fatalf("got %v, want ErrExists", err)
		}

		wantFile(t, dst, []byte("theirs"))
		wantFile(t, src, data)
	})
}

// limitFileSize makes writes past n bytes of any file fail with EFBIG for
// the rest of the test, as a full disk fails them with ENOSPC.
func limitFileSize(t *testing.T, n uint64) {
	t.Helper()

	var old unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}

	// Without this the kernel also kills the process.
	signal.Ignore(unix.SIGXFSZ)

	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: n, Max: old.Max}); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = unix.Setrlimit(unix.RLIMIT_FSIZE, &old)

		signal.Reset(unix.SIGXFSZ)
	})
}

// A kernel copy checks for cancellation between chunks, so a cancelled
// import stops within one chunk however slow the disk. Here each chunk
// takes 50 ms, a disk writing 80 MB/s.
func TestCancelStopsAKernelCopyWithinAChunk(t *testing.T) {
	for _, name := range []string{rungCopyFileRange, rungSendfile} {
		t.Run(name, func(t *testing.T) {
			p, media, _ := ladderSetup(t)
			src, data := randomFile(t, filepath.Dir(media), 6*kernelChunk)

			if name == rungCopyFileRange && !canCopyFileRange(t, media, media) {
				t.Skipf("copy_file_range does not work in %s", media)
			}

			forceRung(t, name)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var cancelled time.Time

			calls := 0

			intercept(t, name, func() (bool, error) {
				if calls++; calls == 3 {
					cancelled = time.Now()

					cancel()
				}

				time.Sleep(50 * time.Millisecond)

				return false, nil
			})

			d := openTestFolder(t, media)

			_, err := p.copyIntoBy(ctx, d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
			took := time.Since(cancelled)

			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want context.Canceled", err)
			}

			if calls != 3 {
				t.Fatalf("got %d chunks copied, want it to stop in the third", calls)
			}

			if took > time.Second {
				t.Fatalf("took %v to stop after cancelling", took)
			}

			if ents, _ := os.ReadDir(media); len(ents) != 0 {
				t.Fatalf("got %d files after a cancelled copy", len(ents))
			}

			wantFile(t, src, data)
		})
	}
}

// A process killed in the middle of a copy leaves the final name free and
// one partial copy. The next run removes it and places the file whole.
func TestKilledMidCopyLeavesOnlyAPartialFile(t *testing.T) {
	if args := os.Getenv("NABBED_TEST_PLACE_CRASH"); args != "" {
		crashHelper(args)

		return
	}

	p, media, _ := ladderSetup(t)
	src, data := randomFile(t, filepath.Dir(media), 6*kernelChunk)

	cmd := exec.Command(os.Args[0], "-test.run=^TestKilledMidCopyLeavesOnlyAPartialFile$")
	cmd.Env = append(os.Environ(), "NABBED_TEST_PLACE_CRASH="+src+string(os.PathListSeparator)+media)

	err := cmd.Start()
	if errors.Is(err, unix.ENOEXEC) {
		t.Skipf("this test binary cannot start itself, as under an emulator: %v", err)
	}

	if err != nil {
		t.Fatal(err)
	}

	// Wait until the copy is under way, then kill it without warning.
	deadline := time.Now().Add(30 * time.Second)

	for {
		if left := partials(t, media); len(left) == 1 {
			if fi, err := os.Stat(filepath.Join(media, left[0])); err == nil && fi.Size() >= kernelChunk {
				break
			}
		}

		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()

			t.Fatal("the copy never got under way")
		}

		time.Sleep(5 * time.Millisecond)
	}

	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	_ = cmd.Wait()

	dst := filepath.Join(media, "ep.mkv")
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v for the final name after a kill, want it absent", err)
	}

	left := partials(t, media)
	if len(left) != 1 {
		t.Fatalf("got partial copies %v after a kill, want one", left)
	}

	if fi, _ := os.Stat(filepath.Join(media, left[0])); fi.Size() >= int64(len(data)) {
		t.Fatalf("got a partial copy of %d bytes; the kill came too late to test anything", fi.Size())
	}

	wantFile(t, src, data)

	if _, err := p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY}); err != nil {
		t.Fatal(err)
	}

	wantFile(t, dst, data)

	if left := partials(t, media); len(left) != 0 {
		t.Fatalf("got partial copies left by the rerun: %v", left)
	}
}

// crashHelper is the process TestKilledMidCopyLeavesOnlyAPartialFile kills:
// it copies one chunk, then so slowly that it never finishes in time.
func crashHelper(args string) {
	src, media, _ := strings.Cut(args, string(os.PathListSeparator))

	orig, calls := sys.sendfile, 0
	sys.clone = func(int, int) error { return unix.EOPNOTSUPP }
	sys.copyFileRange = func(int, *int64, int, *int64, int) (int, error) { return 0, unix.ENOSYS }
	sys.sendfile = func(out, in int, inOff *int64, n int) (int, error) {
		if calls++; calls > 1 {
			time.Sleep(5 * time.Second)
		}

		return orig(out, in, inOff, n)
	}

	p, _, err := newLadderPolicy([]string{media})
	if err != nil {
		os.Exit(3)
	}

	_, _ = p.Place(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})

	os.Exit(4)
}

// The cheapest rung that works is the one used, between real folders:
// every ordered pair of the folders listed in NABBED_TEST_PLACE_DIRS
// (separated like PATH). List folders on file systems that can clone
// (btrfs, XFS with reflink, bcachefs, ZFS), two subvolumes of one btrfs,
// and anything else of interest. What each pair supports is found by
// asking the kernel directly, apart from the ladder.
func TestPlaceBetweenGivenFolders(t *testing.T) {
	list := os.Getenv("NABBED_TEST_PLACE_DIRS")
	if list == "" {
		t.Skip("set NABBED_TEST_PLACE_DIRS to folders on the file systems to test")
	}

	const size = 4*kernelChunk + 12345

	dirs := filepath.SplitList(list)

	for _, from := range dirs {
		for _, to := range dirs {
			t.Run(filepath.Base(from)+"→"+filepath.Base(to), func(t *testing.T) {
				work, err := os.MkdirTemp(from, "nabbed-work")
				if err != nil {
					t.Fatal(err)
				}

				media, err := os.MkdirTemp(to, "nabbed-media")
				if err != nil {
					t.Fatal(err)
				}

				t.Cleanup(func() { _, _ = os.RemoveAll(work), os.RemoveAll(media) })

				p, _, err := newLadderPolicy([]string{media})
				if err != nil {
					t.Fatal(err)
				}

				want := rungSendfile

				switch {
				case canClone(t, work, media):
					want = rungClone
				case canCopyFileRange(t, work, media):
					want = rungCopyFileRange
				}

				src, data := randomFile(t, work, size)
				d := openTestFolder(t, media)

				// A clone takes no space: measure once the download is on disk.
				syncAll(t, src)

				free := freeBytes(t, media)

				by, err := p.copyIntoBy(context.Background(), d, "copy.mkv", Placement{Src: src, Root: media, Rel: "copy.mkv"})
				if err != nil || by != want {
					t.Fatalf("got rungs %q, %v; want %q", by, err, want)
				}

				wantFile(t, filepath.Join(media, "copy.mkv"), data)

				if used := free - freeBytes(t, media); want == rungClone && used > size/4 {
					t.Fatalf("got %d bytes of disk used by a clone of %d bytes, want next to none", used, size)
				}

				// Each mode through Place: the file arrives whole, and only
				// a move takes the download away.
				for _, tc := range []struct {
					mode    pb.ImportMode
					keepSrc bool
				}{
					{pb.ImportMode_IMPORT_MODE_COPY, true},
					{pb.ImportMode_IMPORT_MODE_HARDLINK, true},
					{pb.ImportMode_IMPORT_MODE_MOVE, false},
				} {
					rel := "Show/" + tc.mode.String() + ".mkv"

					method, err := p.Place(context.Background(), Placement{Src: src, Root: media, Rel: rel, Mode: tc.mode})
					if err != nil {
						t.Fatalf("%v: %v", tc.mode, err)
					}

					dst := filepath.Join(media, filepath.FromSlash(rel))
					wantFile(t, dst, data)

					if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o644 {
						t.Fatalf("%v: got file mode %v, want 0644", tc.mode, fi.Mode().Perm())
					}

					if _, err := os.Stat(src); (err == nil) != tc.keepSrc {
						t.Fatalf("%v: download kept = %v, want %v", tc.mode, err == nil, tc.keepSrc)
					}

					t.Logf("%v placed by %s (a copy here goes by %s)", tc.mode, method, by)
				}
			})
		}
	}
}

// syncAll flushes name to the disk.
func syncAll(t *testing.T, name string) {
	t.Helper()

	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// freeBytes is the free space of dir's file system.
func freeBytes(t *testing.T, dir string) int64 {
	t.Helper()

	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}

	return int64(st.Bfree) * int64(st.Bsize) //nolint:unconvert // Bsize is 32 bits on some platforms
}

// fakeFICLONE stands in for FICLONE on a file system without it: it fills
// the new file with the download's bytes in one call.
func fakeFICLONE(out, in int) error {
	var st unix.Stat_t
	if err := unix.Fstat(in, &st); err != nil {
		return err
	}

	for off := int64(0); off < st.Size; {
		if _, err := unix.Sendfile(out, in, &off, int(st.Size-off)); err != nil {
			return err
		}
	}

	return nil
}

// A kernel rung asks about cancellation before each call, not after the
// last. An import cancelled while that call runs gets no file, though the
// call finished the copy; a move across file systems keeps the download.
func TestCancelledDuringTheLastKernelCallLeavesNothing(t *testing.T) {
	const size = 2*kernelChunk + 12345

	for _, name := range []string{rungClone, rungCopyFileRange, rungSendfile} {
		for _, across := range []bool{false, true} {
			// copy_file_range refuses two file systems of different kinds.
			if across && name == rungCopyFileRange {
				continue
			}

			t.Run(fmt.Sprintf("%s across=%v", name, across), func(t *testing.T) {
				var (
					p          *Policy
					media, src string
					data       []byte
				)

				if across {
					p, media, src, data = acrossSetup(t, size, true)
				} else {
					p, media, _ = ladderSetup(t)
					src, data = randomFile(t, filepath.Dir(media), size)
				}

				if name == rungCopyFileRange && !canCopyFileRange(t, media, media) {
					t.Skipf("copy_file_range does not work in %s", media)
				}

				forceRung(t, name)

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				last := 0
				realCFR, realSendfile := sys.copyFileRange, sys.sendfile

				setSys(t, func() {
					switch name {
					case rungClone:
						sys.clone = func(out, in int) error {
							last++

							err := fakeFICLONE(out, in)

							cancel()

							return err
						}
					case rungCopyFileRange:
						sys.copyFileRange = func(in int, inOff *int64, out int, outOff *int64, n int) (int, error) {
							m, err := realCFR(in, inOff, out, outOff, n)
							if err == nil && *inOff == size {
								last++

								cancel()
							}

							return m, err
						}
					case rungSendfile:
						sys.sendfile = func(out, in int, inOff *int64, n int) (int, error) {
							m, err := realSendfile(out, in, inOff, n)
							if err == nil && *inOff == size {
								last++

								cancel()
							}

							return m, err
						}
					}
				})

				var (
					by  string
					err error
				)

				if across {
					_, by, err = p.PlaceBy(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_MOVE})
				} else {
					// On one file system a move is a rename, so go straight
					// to the copy.
					d := openTestFolder(t, media)

					by, err = p.copyIntoBy(ctx, d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
				}

				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v by %q, want context.Canceled", err, by)
				}

				if last != 1 || by != name {
					t.Fatalf("got the copy finished %d times by %q, want once by %q", last, by, name)
				}

				wantNothingPlaced(t, media, src, data)
			})
		}
	}
}

// A move across file systems that is cancelled once the copy has its name
// still takes the download away: the import has happened.
func TestMoveCancelledOnceNamedStillRemovesTheDownload(t *testing.T) {
	p, media, src, data := acrossSetup(t, kernelChunk+99, true)
	dst := filepath.Join(media, "ep.mkv")
	ctx := &cancelWhen{Context: context.Background(), done: func() bool { return exists(dst) }}

	method, err := p.Place(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_MOVE})
	if err != nil || method != "copy" {
		t.Fatalf("got %q, %v; want a copy", method, err)
	}

	if ctx.Err() == nil {
		t.Fatal("the context never reported its cancellation")
	}

	wantFile(t, dst, data)

	if exists(src) {
		t.Fatal("got the download kept after a finished move")
	}
}

// A clone is made beside the download, so it could be made whenever the
// download's own file system can clone. It is only any use if the library
// is on that file system too: otherwise it could not be renamed into
// place. Between two file systems no clone is asked for, and the bytes are
// copied.
func TestNoCloneBesideTheDownloadAcrossFileSystems(t *testing.T) {
	for _, toShm := range []bool{true, false} {
		for _, mode := range []pb.ImportMode{pb.ImportMode_IMPORT_MODE_COPY, pb.ImportMode_IMPORT_MODE_MOVE} {
			p, media, src, data := acrossSetup(t, kernelChunk+99, toShm)

			if err := os.Chmod(filepath.Dir(src), 0o700); err != nil {
				t.Fatal(err)
			}

			asked := 0

			setHooks(t, func() {
				hooks.cloneNew = func(in *os.File, d *folder, name string) error {
					asked++

					return fakeClone(in, d, name)
				}
			})

			method, by, err := p.PlaceBy(context.Background(), Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: mode})
			if err != nil || method != "copy" {
				t.Fatalf("%v to shm=%v: got %q, %v; want a copy", mode, toShm, method, err)
			}

			if asked != 0 || by == rungClone || by == "" {
				t.Fatalf("%v to shm=%v: got %d clones asked for and the copy made by %q, want none and the bytes copied", mode, toShm, asked, by)
			}

			wantFile(t, filepath.Join(media, "ep.mkv"), data)

			if exists(src) != (mode == pb.ImportMode_IMPORT_MODE_COPY) {
				t.Fatalf("%v to shm=%v: download kept = %v", mode, toShm, exists(src))
			}

			wantNoPartials(t, media, src)
		}
	}
}
