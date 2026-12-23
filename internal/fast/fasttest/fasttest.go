// Package fasttest tells tests which fast paths to run with, so that
// every suite can be run with none of them on, which is how the agent
// runs unless told otherwise, and with all of them:
//
//	go test ./...                         (none: as v0.2.2)
//	NABBED_USENET_FAST=all go test ./...  (every fast path)
//
// The variable is the agent's own setting, read here for tests only: the
// packages under test take their fast paths as options and never read the
// environment. A test that is about one fast path turns that path on
// itself, and one about a path being off turns it off.
package fasttest

import (
	"os"

	"github.com/getnabbed/agent/internal/fast"
)

// Env names the fast paths tests run with: none when unset, or all, or a
// comma list of names. It is the agent's NABBED_USENET_FAST
// (config.EnvFast).
const Env = "NABBED_USENET_FAST"

// Set returns the fast paths tests are to run with. It panics on a value
// of Env that names no fast path, so that a typo does not pass for a run.
func Set() fast.Set {
	s, err := fast.Parse(fast.Split(os.Getenv(Env)))
	if err != nil {
		panic(Env + ": " + err.Error())
	}

	s, _ = s.Resolve()

	return s
}
