package usenet

import (
	"log/slog"
	"os"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/testsize"
)

// The suite runs with the fast paths NABBED_USENET_FAST names: none by
// default, as the agent does, and all of them with NABBED_USENET_FAST=all.
// A test that is about one fast path turns it on itself. NABBED_YENC and NABBED_PAR2
// name the kernels, as they do for the agent.
func TestMain(m *testing.M) {
	on := fasttest.Set()

	par2.Configure(par2.Options{Fast: on.Has(fast.PAR2), Hasher: true, Kernel: os.Getenv("NABBED_PAR2")})

	// Readers the tests make outside an engine decode as an engine's do.
	baseKernel, _ = chooseKernel(on.Has(fast.YEnc), os.Getenv(yencEnv), slog.Default())

	pipeArticle = testsize.Pick(pipeArticle, pipeArticle/8)

	os.Exit(m.Run())
}
