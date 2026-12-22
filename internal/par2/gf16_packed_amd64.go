package par2

// The AVX-512 routines work on whole blocks: n is a positive multiple of
// blockSize, and the caller has checked that the memory is there.

//go:noescape
func packAVX512(dst *byte, stride int, src *byte, n int)

//go:noescape
func unpackAVX512(dst, src *byte, n int)

//go:noescape
func mulAddRowsGFNI512(dst *byte, pitch, rows int, src *byte, n int, mat *uint64)

//go:noescape
func packAVX2(dst *byte, stride int, src *byte, n int)

//go:noescape
func unpackAVX2(dst, src *byte, n int)

//go:noescape
func mulAddRowsGFNI256(dst *byte, pitch, rows int, src *byte, n int, mat *uint64)

// prefetchLines asks for the cache lines of n bytes at p.
//
//go:noescape
func prefetchLines(p *byte, n int)

// gfniGroup is how many inputs the packed routines take: on 512-bit
// registers their 24 matrices and the 8 working registers are the 32 there
// are, and the 256-bit routine keeps to the same number so that the two
// share everything around them.
const gfniGroup = 6

// packedGFNI is the packed form of a GFNI kernel, given the routines for
// its register width. Both keep the same layout.
func packedGFNI(
	pack func(dst *byte, stride int, src *byte, n int),
	unpack func(dst, src *byte, n int),
	mulAdd func(dst *byte, pitch, rows int, src *byte, n int, mat *uint64),
) *packedKernel {
	return &packedKernel{
		group: gfniGroup,
		// Six inputs of 2 KiB and the output passing through are half of
		// the smallest first-level cache these processors have (32 KiB;
		// 48 KiB on most). The outputs of a tile share the second-level
		// cache (512 KiB a core at least) with the matrices. Measured on a
		// 48 KiB and 2 MiB Xeon with 120 outputs: tiles of 2 and 4 KiB are
		// as fast as each other, 1 KiB and 8 KiB about a fifth slower.
		maxTile: 2 << 10,
		cache:   256 << 10,
		pack: func(dst []byte, stride int, src []byte) {
			n := len(src)
			_ = dst[(n/blockSize-1)*stride+blockSize-1]

			pack(&dst[0], stride, &src[0], n)
		},
		unpack: func(dst, src []byte) {
			n := len(src)
			_ = dst[n-1]

			unpack(&dst[0], &src[0], n)
		},
		mulAdd: func(dst []byte, pitch, rows int, src []byte, n int, mat []uint64) {
			_ = dst[(rows-1)*pitch+n-1]
			_ = src[gfniGroup*n-1]
			_ = mat[rows*gfniGroup*4-1]

			mulAdd(&dst[0], pitch, rows, &src[0], n, &mat[0])
		},
		prefetch: func(b []byte) { prefetchLines(&b[0], len(b)) },
	}
}
