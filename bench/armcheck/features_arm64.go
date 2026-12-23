package main

import (
	"golang.org/x/sys/cpu"

	"github.com/getnabbed/agent/internal/cpucache"
	"github.com/getnabbed/agent/internal/hotloop"
)

func cpucacheCore() string { return cpucache.Get().Core }

// features lists what golang.org/x/sys/cpu, which the agent's kernels are
// chosen by, sees of this processor. A Raspberry Pi 4 has asimd and crc32
// of these and nothing else.
func features() []string {
	a := cpu.ARM64

	var fs []string

	for _, f := range []struct {
		name string
		has  bool
	}{
		{"fp", a.HasFP}, {"asimd", a.HasASIMD}, {"crc32", a.HasCRC32}, {"aes", a.HasAES}, {"pmull", a.HasPMULL},
		{"sha1", a.HasSHA1}, {"sha2", a.HasSHA2}, {"sha3", a.HasSHA3}, {"sha512", a.HasSHA512}, {"atomics", a.HasATOMICS},
		{"asimddp", a.HasASIMDDP}, {"asimdrdm", a.HasASIMDRDM}, {"sve", a.HasSVE}, {"sve2", a.HasSVE2}, {"cpuid", a.HasCPUID},
	} {
		if f.has {
			fs = append(fs, f.name)
		}
	}

	return fs
}

// likePi4 says whether the processor has a Raspberry Pi 4's features and
// no others, or how it differs.
func likePi4() string {
	if err := hotloop.CheckPi4(); err != nil {
		return err.Error()
	}

	return "yes"
}
