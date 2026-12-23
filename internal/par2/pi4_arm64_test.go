package par2

import (
	"os"
	"testing"

	"github.com/getnabbed/agent/internal/hotloop"
)

// With NABBED_EXPECT_CPU=pi4 the processor is a Raspberry Pi 4's as far as
// Go can tell, and repair and hashing run on the kernels built for it.
func TestKernelsOnARaspberryPi4(t *testing.T) {
	if os.Getenv(hotloop.ExpectEnv) != "pi4" {
		t.Skipf("%s is not pi4", hotloop.ExpectEnv)
	}

	if err := hotloop.CheckPi4(); err != nil {
		t.Fatal(err)
	}

	configure(t, Options{Fast: true, Hasher: true})

	if got, want := kernels[0].name, "neon-clmul"; got != want {
		t.Fatalf("got kernel %s, want %s", got, want)
	}

	if kernels[0].deferred == nil {
		t.Fatal("got no deferred kernel, want one")
	}

	if !md5Wide || !hasMD5Block2 {
		t.Fatalf("got md5Wide %v and hasMD5Block2 %v, want both", md5Wide, hasMD5Block2)
	}

	if got, want := NewSliceHasher(1<<20, 1<<20).lanes, md5Lanes; got != want {
		t.Fatalf("got a slice hasher of %d lanes, want %d", got, want)
	}
}
