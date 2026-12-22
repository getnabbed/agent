package library

import (
	"os"

	"golang.org/x/sys/unix"
)

// kernelRungs is empty on macOS, which copies between two open files only
// through this process. Its clone is made before the new file exists (see
// cloneNew).
var kernelRungs []rung

// cloneNew makes name in d a clone of in (clonefile), which APFS can do
// within one volume. The clone shares the download's blocks until either
// changes. The call fails if name exists, link or not, and follows nothing
// at that name. The clone belongs to this process's user, as a new file
// would, and has the download's mode, extended attributes and ACL, as a
// renamed or hard-linked download has. The caller sets the mode.
func cloneNew(in *os.File, d *folder, name string) error {
	rc, err := in.SyscallConn()
	if err != nil {
		return err
	}

	var opErr error

	err = rc.Control(func(src uintptr) {
		opErr = d.at(func(dir int) error {
			return unix.Fclonefileat(int(src), dir, name, unix.CLONE_NOOWNERCOPY)
		})
	})
	if err != nil {
		return err
	}

	return opErr
}

// touch sets a clone's times to now, as a copy's would be. A clone starts
// with the download's.
func touch(f *os.File) {
	rc, err := f.SyscallConn()
	if err != nil {
		return
	}

	_ = rc.Control(func(fd uintptr) { _ = unix.Futimes(int(fd), nil) })
}
