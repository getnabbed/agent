package library

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// kernelRungs are the copies Linux can do without this process touching
// the bytes, cheapest first.
var kernelRungs = []rung{
	{rungClone, cloneRung},
	{rungCopyFileRange, copyFileRangeRung},
	{rungSendfile, sendfileRung},
}

// Names of the rungs only Linux has.
const (
	rungCopyFileRange = "copy_file_range"
	rungSendfile      = "sendfile"
)

// errNoProgress is a kernel copy call that reported success and moved
// nothing before the end of the file, as some file systems do instead of
// failing. The next rung takes over.
var errNoProgress = errors.New("kernel copy made no progress")

// sys holds the system calls of the kernel rungs, which tests replace to
// make one fail as it would on another kernel or file system.
var sys = struct {
	clone         func(out, in int) error
	copyFileRange func(in int, inOff *int64, out int, outOff *int64, n int) (int, error)
	sendfile      func(out, in int, inOff *int64, n int) (int, error)
	fallocate     func(fd int, mode uint32, off, n int64) error
	// copyFileRangeOK reports whether the kernel's copy_file_range can be
	// trusted.
	copyFileRangeOK func() bool
}{
	clone: unix.IoctlFileClone,
	copyFileRange: func(in int, inOff *int64, out int, outOff *int64, n int) (int, error) {
		return unix.CopyFileRange(in, inOff, out, outOff, n, 0)
	},
	sendfile:        unix.Sendfile,
	fallocate:       unix.Fallocate,
	copyFileRangeOK: sync.OnceValue(func() bool { return kernelAtLeast(kernelRelease(), 5, 3) }),
}

// cloneNew is not available on Linux, where a clone is made into a file
// that already exists (see cloneRung).
func cloneNew(*os.File, *folder, string) error { return errors.ErrUnsupported }

// touch is for clones made by cloneNew.
func touch(*os.File) {}

// cloneRung makes the new file share the download's blocks (FICLONE), which
// btrfs, XFS, bcachefs and ZFS from 2.2 can do within one file system, also
// between btrfs subvolumes, where a rename or a hard link fails. It is one
// call for the whole file.
func cloneRung(_ context.Context, c *copyState) error {
	return c.fds(func(in, out int) error {
		for {
			err := sys.clone(out, in)
			if errors.Is(err, unix.EINTR) {
				continue
			}

			if err != nil {
				return err
			}

			c.off = c.size

			return nil
		}
	})
}

// copyFileRangeRung lets the file system copy: a server-side copy on NFS
// and SMB, shared blocks between ZFS datasets, a copy inside the kernel
// within one file system. Since Linux 5.19 it refuses two file systems of
// different kinds (EXDEV), which is what sendfileRung is for.
func copyFileRangeRung(ctx context.Context, c *copyState) error {
	if !sys.copyFileRangeOK() {
		return errors.ErrUnsupported
	}

	c.prepare()

	return c.fds(func(in, out int) error {
		for c.off < c.size {
			if err := ctx.Err(); err != nil {
				return err
			}

			inOff, outOff := c.off, c.off

			n, err := sys.copyFileRange(in, &inOff, out, &outOff, int(min(c.size-c.off, kernelChunk)))
			switch {
			case errors.Is(err, unix.EINTR):
				continue
			case err != nil:
				return err
			case n <= 0:
				return errNoProgress
			}

			c.off += int64(n)
		}

		return nil
	})
}

// sendfileRung has the kernel copy from the download's cached pages
// straight into the new file's, between any two file systems. The bytes
// never enter this process.
func sendfileRung(ctx context.Context, c *copyState) error {
	c.prepare()

	return c.fds(func(in, out int) error {
		// sendfile writes at the new file's own offset.
		if _, err := unix.Seek(out, c.off, io.SeekStart); err != nil {
			return err
		}

		for c.off < c.size {
			if err := ctx.Err(); err != nil {
				return err
			}

			inOff := c.off

			n, err := sys.sendfile(out, in, &inOff, int(min(c.size-c.off, kernelChunk)))
			switch {
			case errors.Is(err, unix.EINTR):
				continue
			case err != nil:
				return err
			case n <= 0:
				return errNoProgress
			}

			c.off += int64(n)
		}

		return nil
	})
}

// prepareFiles reserves the space for the rest of the copy, so the new
// file is laid out in one piece where the file system can, and asks for the
// download to be read ahead further. Both are hints: a file system that
// takes neither copies just the same, and a disk too full for the
// reservation fails the copy when a write does.
func prepareFiles(c *copyState) {
	_ = c.fds(func(in, out int) error {
		_ = unix.Fadvise(in, 0, 0, unix.FADV_SEQUENTIAL)
		_ = sys.fallocate(out, unix.FALLOC_FL_KEEP_SIZE, c.off, c.size-c.off)

		return nil
	})
}

// fds runs fn with the descriptors of c.in and c.out, which stay open
// until it returns.
func (c *copyState) fds(fn func(in, out int) error) error {
	rin, err := c.in.SyscallConn()
	if err != nil {
		return err
	}

	rout, err := c.out.SyscallConn()
	if err != nil {
		return err
	}

	var opErr error

	err = rin.Control(func(in uintptr) {
		err := rout.Control(func(out uintptr) { opErr = fn(int(in), int(out)) })
		if err != nil {
			opErr = err
		}
	})
	if err != nil {
		return err
	}

	return opErr
}

// kernelRelease is the running kernel's release, such as "6.1.21-v8+".
func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return ""
	}

	return unix.ByteSliceToString(u.Release[:])
}

// kernelAtLeast reports whether release is version major.minor or later.
// A release it cannot read counts as older.
//
// copy_file_range before Linux 5.3 could report success having copied
// nothing or the wrong bytes (see copy_file_range(2), VERSIONS).
func kernelAtLeast(release string, major, minor int) bool {
	parts := strings.SplitN(release, ".", 3)
	if len(parts) < 2 {
		return false
	}

	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}

	// The minor may run straight into a suffix, as in "5.10-rc1".
	digits := 0
	for digits < len(parts[1]) && parts[1][digits] >= '0' && parts[1][digits] <= '9' {
		digits++
	}

	mnr, err := strconv.Atoi(parts[1][:digits])
	if err != nil {
		return false
	}

	return maj > major || (maj == major && mnr >= minor)
}
