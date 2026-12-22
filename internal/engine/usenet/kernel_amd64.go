package usenet

import "golang.org/x/sys/cpu"

// yencBlocksAVX2 decodes up to blocks 32-byte blocks from src to dst and
// stops in front of the first block the kernel contract rules out. It
// reads two bytes before src and writes at most 32 bytes per block.
//
//go:noescape
func yencBlocksAVX2(dst, src *byte, blocks int) (done, nDst, nCR int)

func decodeAVX2(dst, src []byte, pos int) (nSrc, nDst, nCR int) {
	blocks := (len(src) - pos) / 32
	if blocks == 0 {
		return 0, 0, 0
	}

	done, nDst, nCR := yencBlocksAVX2(&dst[0], &src[pos], blocks)

	return done * 32, nDst, nCR
}

func init() {
	if cpu.X86.HasAVX2 && cpu.X86.HasPOPCNT {
		kernels = append([]*kernel{{name: "avx2", decode: decodeAVX2, minLen: 32, skip: 32}}, kernels...)
	}
}
