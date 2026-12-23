package usenet

import (
	"log/slog"
	"os"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
	"github.com/getnabbed/agent/internal/par2"
)

// The suite runs with the fast paths NABBED_TEST_FAST names: all of them
// by default, none of them with NABBED_TEST_FAST=none. A test that is
// about one fast path turns it on itself. NABBED_YENC and NABBED_PAR2
// name the kernels, as they do for the agent.
func TestMain(m *testing.M) {
	on := fasttest.Set()

	par2.Configure(par2.Options{Fast: on.Has(fast.PAR2), Hasher: true, Kernel: os.Getenv("NABBED_PAR2")})

	// Readers the tests make outside an engine decode as an engine's do.
	baseKernel, _ = chooseKernel(on.Has(fast.YEnc), os.Getenv(yencEnv), slog.Default())

	os.Exit(m.Run())
}
