package par2

import "golang.org/x/sys/cpu"

// mulAddNEON adds c*src to dst over n bytes, a positive multiple of 32.
//
//go:noescape
func mulAddNEON(dst, src *byte, n int, t *tables)

func archKernels() []*kernel {
	// Advanced SIMD is part of every ARMv8-A application profile; the
	// check costs nothing and covers a kernel that hides it.
	if !cpu.ARM64.HasASIMD {
		return nil
	}

	return []*kernel{{name: "neon", prepare: prepareSplit, mulAdd: blocks(32, false, mulAddNEON), stripe: 8 << 10}}
}
