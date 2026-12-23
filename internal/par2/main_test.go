package par2

import (
	"os"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/fast/fasttest"
)

// kernelEnv names the kernel the tests run repair on, as NABBED_PAR2 does
// for the agent.
const kernelEnv = "NABBED_PAR2"

// testOptions are the options the suite runs with: the fast path on or
// off as NABBED_USENET_FAST says (off unless it names par2 or all).
func testOptions() Options {
	return Options{Fast: fasttest.Set().Has(fast.PAR2), Hasher: true, Kernel: os.Getenv(kernelEnv)}
}

func TestMain(m *testing.M) {
	Configure(testOptions())

	os.Exit(m.Run())
}

// configure runs the rest of the test with o in place of the suite's
// options.
func configure(t *testing.T, o Options) Selection {
	t.Helper()
	t.Cleanup(func() { Configure(testOptions()) })

	return Configure(o)
}
