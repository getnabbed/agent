package main

import (
	"golang.org/x/sys/unix"
)

// machine is uname's machine field, such as aarch64.
func machine() string {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return ""
	}

	return unix.ByteSliceToString(u.Machine[:])
}

// deviceOf returns the device number of the file system holding path.
func deviceOf(path string) (major, minor uint32, ok bool) {
	var st unix.Stat_t
	if unix.Stat(path, &st) != nil {
		return 0, 0, false
	}

	//nolint:unconvert // Dev is 32 bits wide on some architectures.
	dev := uint64(st.Dev)

	return unix.Major(dev), unix.Minor(dev), true
}

func freeBytes(path string) int64 {
	var st unix.Statfs_t
	if unix.Statfs(path, &st) != nil {
		return 0
	}

	//nolint:unconvert // The fields' types differ between architectures.
	return int64(st.Bavail) * int64(st.Bsize)
}
