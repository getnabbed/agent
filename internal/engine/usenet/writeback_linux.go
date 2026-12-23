package usenet

import (
	"os"

	"golang.org/x/sys/unix"
)

// canWriteBehind says startWriteback does something on this system.
const canWriteBehind = true

// startWriteback asks the kernel to begin writing f's dirty pages to the
// disk and returns without waiting for them. It makes nothing durable:
// that is still the fsync's work, which then finds less left to do.
func startWriteback(f *os.File) {
	c, err := f.SyscallConn()
	if err != nil {
		return
	}

	// A hint: a file system that cannot take it loses nothing.
	_ = c.Control(func(fd uintptr) {
		_ = unix.SyncFileRange(int(fd), 0, 0, unix.SYNC_FILE_RANGE_WRITE)
	})
}
