//go:build linux

package library

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// Knobs for BenchmarkPlaceCopy, to time one rung of the copy ladder where
// the file systems would otherwise pick another:
//
//	NABBED_PLACE_BENCH_RUNG      "sendfile" or "read-write": the rungs
//	                             above it fail as if unsupported
//	NABBED_PLACE_BENCH_PREALLOC  "0" skips reserving the space
//	NABBED_PLACE_BENCH_BUF       the read and write buffer, in bytes
func init() {
	unsupported := func() {
		sys.clone = func(int, int) error { return unix.EOPNOTSUPP }
		sys.copyFileRange = func(int, *int64, int, *int64, int) (int, error) { return 0, unix.ENOSYS }
	}

	switch os.Getenv("NABBED_PLACE_BENCH_RUNG") {
	case rungSendfile:
		unsupported()
	case rungReadWrite:
		unsupported()

		sys.sendfile = func(int, int, *int64, int) (int, error) { return 0, unix.ENOSYS }
	}

	if n, err := strconv.Atoi(os.Getenv("NABBED_PLACE_BENCH_BUF")); err == nil {
		copyBufs = bufPool(n)
	}

	if os.Getenv("NABBED_PLACE_BENCH_PREALLOC") == "0" {
		sys.fallocate = func(int, uint32, int64, int64) error { return unix.EOPNOTSUPP }
	}
}
