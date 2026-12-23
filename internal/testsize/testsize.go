// Package testsize tells tests how much work to do.
//
// The repository's required check runs "go test -race -cover ./...". With
// the race detector on, coverage counts atomically, and the race detector
// follows every atomic operation: each function the package under test
// enters costs four of them and each branch one more, about a microsecond
// a call. A loop that calls a function for every byte runs a hundred times
// slower than in a plain run, and a test that pushes megabytes through one
// takes minutes where it took a second.
//
// So a test that needs volume asks Reduced, or Pick, and does less when
// both are on. The rule for what "less" may be: fewer bytes, fewer random
// cases or fewer sizes that prove the same thing, and never a code path
// less. Every boundary, every kernel and every tail length the full test
// reaches, the reduced one reaches too, so the race detector sees the same
// goroutines do the same things to the same memory. What the full size
// adds is confidence in arithmetic over many inputs, and that does not
// need the race detector.
//
// The full sizes run wherever the two are not on together: "go test ./...",
// "go test -race ./...", and the jobs of the workflow that run the suites
// without the race detector (.github/scripts/test-fast-paths.sh and
// test-kernels.sh).
package testsize

import (
	"flag"
	"testing"
)

// Reduced reports whether tests are to do less work: the race detector and
// atomic coverage counters are both on in this test binary.
//
// A test binary learns its coverage mode when it starts, after every
// package has initialised its variables. Asked before that, Reduced could
// only say no, and the test would run in full where it must not: it
// panics instead. Ask from a test or from TestMain, not from the
// initialiser of a package-level variable.
func Reduced() bool {
	if flag.Lookup("test.run") == nil {
		panic("testsize: asked before the tests started; call it from a test or from TestMain, not from a package-level initialiser")
	}

	return raceEnabled && testing.CoverMode() == "atomic"
}

// Pick returns full, or reduced when Reduced says to do less.
func Pick[T any](full, reduced T) T {
	if Reduced() {
		return reduced
	}

	return full
}
