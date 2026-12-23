package main

import (
	"golang.org/x/sys/cpu"

	"github.com/getnabbed/agent/internal/cpucache"
)

func cpucacheCore() string { return cpucache.Get().Core }

// features lists what golang.org/x/sys/cpu sees of this processor. The
// 32-bit build has no vector kernels, whatever is listed here.
func features() []string {
	a := cpu.ARM

	var fs []string

	for _, f := range []struct {
		name string
		has  bool
	}{
		{"vfpv3", a.HasVFPv3}, {"vfpv4", a.HasVFPv4}, {"neon", a.HasNEON}, {"idiva", a.HasIDIVA}, {"crc32", a.HasCRC32},
		{"aes", a.HasAES}, {"pmull", a.HasPMULL}, {"sha1", a.HasSHA1}, {"sha2", a.HasSHA2},
	} {
		if f.has {
			fs = append(fs, f.name)
		}
	}

	return fs
}

// likePi4 is empty: the comparison is for the arm64 build.
func likePi4() string { return "" }
