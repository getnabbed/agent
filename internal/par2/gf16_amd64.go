package par2

import "golang.org/x/sys/cpu"

// The assembly routines add c*src to dst over n bytes, a positive multiple
// of their block size (64 for AVX2 and GFNI, 32 for SSSE3).

//go:noescape
func mulAddAVX2(dst, src *byte, n int, t *tables)

//go:noescape
func mulAddGFNI(dst, src *byte, n int, t *tables)

//go:noescape
func mulAddSSSE3(dst, src *byte, n int, t *tables)

// cpuid7 returns ECX of CPUID leaf 7, subleaf 0.
func cpuid7() uint32

// cpuidGFNI is the GFNI bit in cpuid7. x/sys/cpu reports GFNI only together
// with AVX-512, and the processors that matter here (Alder Lake-N in small
// NAS boxes) have it with AVX2 alone.
const cpuidGFNI = 1 << 8

func archKernels() []*kernel {
	var ks []*kernel

	// HasAVX2 implies the OS saves YMM state, which the VEX-encoded GFNI
	// kernel needs too.
	gfni := cpu.X86.HasAVX2 && cpuid7()&cpuidGFNI != 0

	// The 512-bit packed form needs F (and the OS saving the registers,
	// which x/sys/cpu folds into every AVX-512 flag), byte permutes (VBMI)
	// and GFNI on those registers. One buffer at a time, as the matrix
	// inversion uses it, either is the same routine.
	if gfni && cpu.X86.HasAVX512F && cpu.X86.HasAVX512BW && cpu.X86.HasAVX512VBMI && cpu.X86.HasAVX512GFNI {
		ks = append(ks, &kernel{
			name: "gfni512", prepare: prepareAffine, mulAdd: blocks(64, true, mulAddGFNI), stripe: 16 << 10,
			packed: packedGFNI(packAVX512, unpackAVX512, mulAddRowsGFNI512),
		})
	}

	if gfni {
		ks = append(ks, &kernel{
			name: "gfni", prepare: prepareAffine, mulAdd: blocks(64, true, mulAddGFNI), stripe: 16 << 10,
			packed: packedGFNI(packAVX2, unpackAVX2, mulAddRowsGFNI256),
		})
	}

	if cpu.X86.HasAVX2 {
		ks = append(ks, &kernel{name: "avx2", prepare: prepareSplit, mulAdd: blocks(64, false, mulAddAVX2), stripe: 8 << 10})
	}

	if cpu.X86.HasSSSE3 {
		ks = append(ks, &kernel{name: "ssse3", prepare: prepareSplit, mulAdd: blocks(32, false, mulAddSSSE3), stripe: 8 << 10})
	}

	return ks
}
