//go:build !arm64

package hotloop

import (
	"errors"
	"fmt"
	"runtime"
)

// ExpectEnv names a processor the tests of the kernel packages expect to
// run on. It means something only on arm64.
const ExpectEnv = "NABBED_EXPECT_CPU"

// ErrNotPi4 is returned by CheckPi4 when the processor is not a Raspberry
// Pi 4's in the features code is chosen by.
var ErrNotPi4 = errors.New("not the features of a raspberry pi 4")

// CheckPi4 fails on every architecture but arm64: the 32-bit build has no
// kernels chosen by feature.
func CheckPi4() error { return fmt.Errorf("%w: built for %s", ErrNotPi4, runtime.GOARCH) }
