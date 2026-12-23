package usenet

import (
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestKernelNames prints the values of NABBED_YENC that select a different
// decoder on this processor, as the one line .github/scripts/test-kernels.sh
// reads to run the tests once with each. The format is that script's.
func TestKernelNames(t *testing.T) {
	if len(kernels) == 0 {
		t.Fatal("got no kernels")
	}

	// The kernels, and "scalar": the byte-wise reader alone, which is not
	// in the list because it has no kernel.
	fmt.Printf("nabbed-kernels: %s %s\n", yencEnv, strings.Join(KernelNames(), " "))
}

// The kernel NABBED_YENC names is the one the suite's engines and the
// readers its tests make decode with, whether the fast path is on or off.
func TestSuiteRunsOnTheNamedKernel(t *testing.T) {
	name := os.Getenv(yencEnv)
	if name == "" || name == "auto" {
		t.Skipf("%s names no kernel", yencEnv)
	}

	if !slices.Contains(KernelNames(), name) {
		t.Skipf("this processor has no kernel %q", name)
	}

	if got := kernelName(baseKernel); got != name {
		t.Fatalf("got readers on kernel %q, want %q as %s says", got, name, yencEnv)
	}

	e := New(slog.New(slog.DiscardHandler), SuiteOptions()...)
	defer func() { _ = e.Close() }()

	if got, _ := e.YEncKernel(); got != name {
		t.Fatalf("got the suite's engines on kernel %q, want %q as %s says", got, name, yencEnv)
	}
}
