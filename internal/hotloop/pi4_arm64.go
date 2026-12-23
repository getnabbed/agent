package hotloop

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/cpu"
)

// ExpectEnv names a processor the tests of the kernel packages expect to
// run on. With NABBED_EXPECT_CPU=pi4 they fail unless the processor, as
// Go sees it, has the features of a Raspberry Pi 4 and no others, and the
// agent picked the kernels meant for it. bench/armcheck/pi4-suite.sh sets
// it, under an emulator.
const ExpectEnv = "NABBED_EXPECT_CPU"

// ErrNotPi4 is returned by CheckPi4 when the processor has a feature a
// Raspberry Pi 4 lacks, or lacks one it has.
var ErrNotPi4 = errors.New("not the features of a raspberry pi 4")

// CheckPi4 reports whether the processor, as golang.org/x/sys/cpu sees
// it, is a Raspberry Pi 4's BCM2711 in what the agent and the Go library
// choose code by: Advanced SIMD and CRC32, and neither AES, 64-bit
// polynomial multiplication, SHA, atomics, dot product nor SVE. GODEBUG
// can switch features off: cpu.aes=off and so on.
func CheckPi4() error {
	a := cpu.ARM64

	var wrong []string

	for _, f := range []struct {
		name      string
		has, want bool
	}{
		{"asimd", a.HasASIMD, true}, {"crc32", a.HasCRC32, true},
		{"aes", a.HasAES, false}, {"pmull", a.HasPMULL, false}, {"sha1", a.HasSHA1, false}, {"sha2", a.HasSHA2, false},
		{"sha3", a.HasSHA3, false}, {"sha512", a.HasSHA512, false}, {"atomics", a.HasATOMICS, false},
		{"asimddp", a.HasASIMDDP, false}, {"asimdrdm", a.HasASIMDRDM, false}, {"sve", a.HasSVE, false},
	} {
		switch {
		case f.has && !f.want:
			wrong = append(wrong, "has "+f.name)
		case !f.has && f.want:
			wrong = append(wrong, "lacks "+f.name)
		}
	}

	if len(wrong) > 0 {
		return fmt.Errorf("%w: the processor %s", ErrNotPi4, strings.Join(wrong, ", "))
	}

	return nil
}
