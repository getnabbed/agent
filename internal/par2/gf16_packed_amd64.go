package par2

// The AVX-512 routines work on whole blocks: n is a positive multiple of
// blockSize, and the caller has checked that the memory is there.

//go:noescape
func packAVX512(dst *byte, stride int, src *byte, n int)

//go:noescape
func unpackAVX512(dst, src *byte, n int)

//go:noescape
func mulAddRowsGFNI512(dst *byte, pitch, rows int, src *byte, n int, mat *uint64)

// prefetchLines asks for the cache lines of n bytes at p.
//
//go:noescape
func prefetchLines(p *byte, n int)

// gfni512Group is how many inputs mulAddRowsGFNI512 takes: their 24
// matrices and the 8 working registers are the 32 there are.
const gfni512Group = 6

// gfni512Packed is the packed form of the GFNI kernel for processors with
// AVX-512.
var gfni512Packed = &packedKernel{
	group: gfni512Group,
	// Six inputs of 4 KiB are half of the smallest first-level cache these
	// processors have (32 KiB; 48 KiB on most), which leaves room for the
	// output passing through. The outputs of a tile share the second-level
	// cache (1 MiB a core at least) with the matrices.
	maxTile: 4 << 10,
	cache:   512 << 10,
	pack: func(dst []byte, stride int, src []byte) {
		n := len(src)
		_ = dst[(n/blockSize-1)*stride+blockSize-1]

		packAVX512(&dst[0], stride, &src[0], n)
	},
	unpack: func(dst, src []byte) {
		n := len(src)
		_ = dst[n-1]

		unpackAVX512(&dst[0], &src[0], n)
	},
	mulAdd: func(dst []byte, pitch, rows int, src []byte, n int, mat []uint64) {
		_ = dst[(rows-1)*pitch+n-1]
		_ = src[gfni512Group*n-1]
		_ = mat[rows*gfni512Group*4-1]

		mulAddRowsGFNI512(&dst[0], pitch, rows, &src[0], n, &mat[0])
	},
	prefetch: func(b []byte) { prefetchLines(&b[0], len(b)) },
}
