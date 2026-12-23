// Package fasttest tells tests which fast paths to run with, so that
// every suite can be run with them all on and with them all off:
//
//	go test ./...                        (all on)
//	NABBED_TEST_FAST=none go test ./...  (as v0.2.2)
//
// A test that is about one fast path turns that path on itself.
package fasttest

import (
	"os"

	"github.com/getnabbed/agent/internal/fast"
)

// Env names the fast paths tests run with: all (the default), none, or a
// comma list of names.
const Env = "NABBED_TEST_FAST"

// Set returns the fast paths tests are to run with. It panics on a value
// of Env that names no fast path, so that a typo does not pass for a run.
func Set() fast.Set {
	v, ok := os.LookupEnv(Env)
	if !ok || v == "" {
		return fast.All
	}

	s, err := fast.Parse(fast.Split(v))
	if err != nil {
		panic(Env + ": " + err.Error())
	}

	s, _ = s.Resolve()

	return s
}
