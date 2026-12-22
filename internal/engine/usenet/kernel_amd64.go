package usenet

import "golang.org/x/sys/cpu"

// yencBlocksAVX2 decodes src in 32-byte blocks, at most blocks of them, to
// dst, and stops in front of the first sequence the kernel contract rules
// out. It reads two bytes before src and writes at most 32 bytes per
// block. It returns the bytes consumed, the bytes written and the CRs
// dropped.
//
//go:noescape
func yencBlocksAVX2(dst, src *byte, blocks int) (nSrc, nDst, nCR int)

// yencBlocksSSE4 is yencBlocksAVX2 on 16-byte blocks, for CPUs without
// AVX2.
//
//go:noescape
func yencBlocksSSE4(dst, src *byte, blocks int) (nSrc, nDst, nCR int)

// yencJoin maps the number of bytes dropped from the first half of a
// 16-byte block to the shuffle that moves the second half up against the
// kept bytes of the first, so a block is stored once.
var yencJoin = func() (t [9][16]byte) { //nolint:unused // read by kernel_amd64.s
	for dropped := range t {
		kept := 8 - dropped

		for i := range 16 {
			switch {
			case i < kept:
				t[dropped][i] = byte(i)
			case i < kept+8:
				t[dropped][i] = byte(8 + i - kept)
			default:
				t[dropped][i] = 0x80
			}
		}
	}

	return t
}()

func decodeAVX2(dst, src []byte, pos int) (nSrc, nDst, nCR int) {
	blocks := (len(src) - pos) / 32
	if blocks == 0 {
		return 0, 0, 0
	}

	return yencBlocksAVX2(&dst[0], &src[pos], blocks)
}

func decodeSSE4(dst, src []byte, pos int) (nSrc, nDst, nCR int) {
	blocks := (len(src) - pos) / 16
	if blocks == 0 {
		return 0, 0, 0
	}

	return yencBlocksSSE4(&dst[0], &src[pos], blocks)
}

func init() {
	var vector []*kernel

	if cpu.X86.HasAVX2 && cpu.X86.HasPOPCNT {
		vector = append(vector, &kernel{name: "avx2", decode: decodeAVX2, minLen: 32, skip: 2})
	}

	if cpu.X86.HasSSSE3 && cpu.X86.HasSSE41 && cpu.X86.HasPOPCNT {
		vector = append(vector, &kernel{name: "sse4", decode: decodeSSE4, minLen: 16, skip: 2})
	}

	kernels = append(vector, kernels...)
}
