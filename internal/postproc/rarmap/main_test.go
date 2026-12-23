package rarmap_test

import (
	"os"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
	"github.com/getnabbed/agent/internal/par2"
)

// The suite runs with the fast paths NABBED_USENET_FAST names: none by
// default, as the agent does, and all of them with NABBED_USENET_FAST=all.
// A test that is about one fast path turns it on itself.
func TestMain(m *testing.M) {
	par2.Configure(par2.Options{Fast: fasttest.Set().Has(fast.PAR2), Hasher: true, Kernel: os.Getenv("NABBED_PAR2")})

	os.Exit(m.Run())
}
