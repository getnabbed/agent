package par2

import (
	"fmt"
	"strings"
	"testing"
)

// TestKernelNames prints the values of NABBED_PAR2 that select a different
// kernel on this processor, as the one line .github/scripts/test-kernels.sh
// reads to run the tests once with each. The format is that script's.
func TestKernelNames(t *testing.T) {
	if len(kernels) == 0 {
		t.Fatal("got no kernels")
	}

	// The vector kernels, the portable one, and the scalar loop that
	// repair runs on with the fast path off.
	names := KernelNames()

	for _, name := range names {
		if _, ok := kernelByName(name); !ok {
			t.Fatalf("kernel %q is listed but cannot be named", name)
		}
	}

	fmt.Printf("nabbed-kernels: %s %s\n", kernelEnv, strings.Join(names, " "))
}

// The kernel NABBED_PAR2 names is the one the whole suite repairs with,
// whether the fast path is on or off.
func TestSuiteRunsOnTheNamedKernel(t *testing.T) {
	name := testOptions().Kernel
	if name == "" || name == "auto" {
		t.Skipf("%s names no kernel", kernelEnv)
	}

	if _, ok := kernelByName(name); !ok {
		t.Skipf("this processor has no kernel %q", name)
	}

	if active.name != name {
		t.Fatalf("got the suite on kernel %q, want %q as %s says", active.name, name, kernelEnv)
	}
}
