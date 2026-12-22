package usenet

import "golang.org/x/sys/cpu"

// neonMaxBlocks bounds one call: the kernel counts CRs in byte lanes.
const neonMaxBlocks = 255

// yencBits gives each byte of a vector half its bit in an 8-bit mask.
var yencBits = [16]byte{1, 2, 4, 8, 16, 32, 64, 128, 1, 2, 4, 8, 16, 32, 64, 128}

// yencKept is how many bytes of an 8-byte group remain after dropping
// those in the mask.
var yencKept = func() (t [256]uint8) {
	for m := range t {
		t[m] = 8

		for i := range 8 {
			t[m] -= uint8(m >> i & 1)
		}
	}

	return t
}()

// yencBlocksNEON decodes up to blocks 16-byte blocks from src to dst and
// stops in front of the first block the kernel contract rules out. It
// reads two bytes before src and writes at most 16 bytes per block. blocks
// is at most neonMaxBlocks.
//
//go:noescape
func yencBlocksNEON(dst, src *byte, blocks int) (done, nDst, nCR int)

func decodeNEON(dst, src []byte, pos int) (nSrc, nDst, nCR int) {
	blocks := min((len(src)-pos)/16, neonMaxBlocks)
	if blocks == 0 {
		return 0, 0, 0
	}

	done, nDst, nCR := yencBlocksNEON(&dst[0], &src[pos], blocks)

	return done * 16, nDst, nCR
}

func init() {
	if cpu.ARM64.HasASIMD {
		kernels = append([]*kernel{{name: "neon", decode: decodeNEON, minLen: 16, skip: 16}}, kernels...)
	}
}
