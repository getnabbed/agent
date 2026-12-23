package usenet

import (
	"log/slog"
	"os"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/hotloop"
)

// With NABBED_EXPECT_CPU=pi4 the processor is a Raspberry Pi 4's as far as
// Go can tell, and articles are decoded by the kernel built for it.
func TestKernelsOnARaspberryPi4(t *testing.T) {
	if os.Getenv(hotloop.ExpectEnv) != "pi4" {
		t.Skipf("%s is not pi4", hotloop.ExpectEnv)
	}

	if err := hotloop.CheckPi4(); err != nil {
		t.Fatal(err)
	}

	if got, want := kernelNames(), []string{"scalar", "neon", "neon-branch", "portable"}; len(got) != len(want) || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("got kernels %v, want %v", got, want)
	}

	if os.Getenv(yencEnv) == "" {
		e := New(slog.New(slog.DiscardHandler), WithFast(fast.YEnc))
		defer func() { _ = e.Close() }()

		if got, failed := e.YEncKernel(); got != "neon" || len(failed) != 0 {
			t.Fatalf("got kernel %s (failed %v), want neon", got, failed)
		}
	}
}
