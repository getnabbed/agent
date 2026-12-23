package par2

import "github.com/getnabbed/agent/internal/cpucache"

// The carry-less multiply routines work on whole units of 16 words, and
// the caller has checked that the memory is there.

//go:noescape
func stageCLMUL(dst *byte, stride int, src *byte, units int)

//go:noescape
func mulAddRowsCLMUL(sums *byte, rows int, stage *byte, units int, consts *uint16)

//go:noescape
func reduceCLMUL(dst, sums *byte, units int, t *tables)

// prefetchLines asks for the cache lines of n bytes at p.
//
//go:noescape
func prefetchLines(p *byte, n int)

const (
	// clmulGroup is how many inputs mulAddRowsCLMUL takes: their eighteen
	// constants, the six sums and the eight working registers are the 32
	// there are.
	clmulGroup = 6
	// clmulUnit is the 16 words the routines work on at a time, staged as
	// their low bytes, their high bytes and the two XORed, and summed as
	// three products of 16 bits a word.
	clmulUnit   = 32
	clmulStaged = 48
	clmulSums   = 96
)

// clmulReduce holds the split tables of x^16, which reduceCLMUL multiplies
// the high words of the sums by.
var clmulReduce = func() *tables {
	var t tables

	prepareSplit(uint16(gfPoly&0xffff), &t)

	return &t
}()

// deferredCLMUL is the deferred form of the kernel that multiplies bytes
// without carries, sized for caches of c.
func deferredCLMUL(c cpucache.Sizes) *deferredKernel {
	return &deferredKernel{
		group:  clmulGroup,
		unit:   clmulUnit,
		staged: clmulStaged,
		sums:   clmulSums,
		// Half of each: the rest of the first level is for the output
		// passing through and whatever else the core is doing, and the
		// rest of a core's share of the second for the inputs on their
		// way in and the accumulators on their way out.
		l1: c.L1D / 2,
		l2: c.L2PerCore() / 2,
		stage: func(dst []byte, stride int, src []byte) {
			units := len(src) / clmulUnit
			_ = dst[(units-1)*stride+clmulStaged-1]

			stageCLMUL(&dst[0], stride, &src[0], units)
		},
		mulAdd: func(sums []byte, rows int, stage []byte, units int, consts []uint16) {
			_ = sums[rows*units*clmulSums-1]
			_ = stage[units*clmulGroup*clmulStaged-1]
			_ = consts[rows*clmulGroup-1]

			mulAddRowsCLMUL(&sums[0], rows, &stage[0], units, &consts[0])
		},
		reduce: func(dst, sums []byte) {
			units := len(dst) / clmulUnit
			_ = sums[units*clmulSums-1]

			reduceCLMUL(&dst[0], &sums[0], units, clmulReduce)
		},
		prefetch: func(b []byte) { prefetchLines(&b[0], len(b)) },
	}
}
