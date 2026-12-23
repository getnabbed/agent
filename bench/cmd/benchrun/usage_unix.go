//go:build unix

package main

import (
	"os"
	"runtime"
	"syscall"
)

// usage copies a finished child's CPU times and peak resident memory into
// res.
func usage(ps *os.ProcessState, res *result) {
	if ps == nil {
		return
	}

	res.UserSeconds = ps.UserTime().Seconds()
	res.SysSeconds = ps.SystemTime().Seconds()

	if ru, ok := ps.SysUsage().(*syscall.Rusage); ok {
		// Linux reports kilobytes, macOS bytes. The field is 32 bits wide
		// on some platforms.
		res.PeakRSSBytes = int64(ru.Maxrss) //nolint:unconvert // int32 on 32-bit platforms
		if runtime.GOOS != "darwin" {
			res.PeakRSSBytes *= 1024
		}
	}
}
