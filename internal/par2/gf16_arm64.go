package par2

import (
	"golang.org/x/sys/cpu"

	"github.com/getnabbed/agent/internal/cpucache"
)

// mulAddNEON adds c*src to dst over n bytes, a positive multiple of 32.
//
//go:noescape
func mulAddNEON(dst, src *byte, n int, t *tables)

func archKernels() []*kernel {
	// Advanced SIMD is part of every ARMv8-A application profile; the
	// check costs nothing and covers a kernel that hides it. Nothing here
	// needs more: the multiply of bytes without carries that the first
	// kernel is built on is Advanced SIMD's own, not the 64-bit one of the
	// cryptography extension, which a Raspberry Pi 4 lacks.
	if !cpu.ARM64.HasASIMD {
		return nil
	}

	tbl := blocks(32, false, mulAddNEON)

	return []*kernel{
		// One buffer at a time (the matrix inversion, and what is left
		// after a buffer's last whole unit) this is the table kernel.
		{name: "neon-clmul", prepare: prepareSplit, mulAdd: tbl, stripe: 8 << 10, deferred: deferredCLMUL(cpucache.Get())},
		{name: "neon", prepare: prepareSplit, mulAdd: tbl, stripe: 8 << 10},
	}
}
