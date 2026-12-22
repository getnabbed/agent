//go:build !unix

package main

import "os"

// usage copies a finished child's CPU times into res. Peak memory is not
// available here.
func usage(ps *os.ProcessState, res *result) {
	if ps == nil {
		return
	}

	res.UserSeconds = ps.UserTime().Seconds()
	res.SysSeconds = ps.SystemTime().Seconds()
}
