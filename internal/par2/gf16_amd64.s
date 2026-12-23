#include "textflag.h"

DATA nibbleMask<>+0(SB)/8, $0x0f0f0f0f0f0f0f0f
DATA nibbleMask<>+8(SB)/8, $0x0f0f0f0f0f0f0f0f
GLOBL nibbleMask<>(SB), RODATA|NOPTR, $16

DATA lowByteMask<>+0(SB)/8, $0x00ff00ff00ff00ff
DATA lowByteMask<>+8(SB)/8, $0x00ff00ff00ff00ff
GLOBL lowByteMask<>(SB), RODATA|NOPTR, $16

// func cpuid7() uint32
TEXT ·cpuid7(SB), NOSPLIT, $0-4
	MOVL $7, AX
	XORL CX, CX
	CPUID
	MOVL CX, ret+0(FP)
	RET

// func mulAddAVX2(dst, src *byte, n int, t *tables)
//
// Split 4-bit tables with VPSHUFB, 32 words a round. The tables are the
// first 128 bytes of t: the low bytes of c*(nibble<<4k) for k = 0..3, then
// the high bytes. VPACKUSWB gathers the low and the high bytes of two
// vectors of words (within each 128-bit lane), and VPUNPCK[LH]BW puts the
// product bytes back in the same order.
TEXT ·mulAddAVX2(SB), NOSPLIT, $0-32
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVQ t+24(FP), DX

	VBROADCASTI128 0(DX), Y8
	VBROADCASTI128 16(DX), Y9
	VBROADCASTI128 32(DX), Y10
	VBROADCASTI128 48(DX), Y11
	VBROADCASTI128 64(DX), Y12
	VBROADCASTI128 80(DX), Y13
	VBROADCASTI128 96(DX), Y14
	VBROADCASTI128 112(DX), Y15
	VBROADCASTI128 lowByteMask<>(SB), Y6
	VBROADCASTI128 nibbleMask<>(SB), Y7

avx2loop:
	VMOVDQU (SI), Y0
	VMOVDQU 32(SI), Y1

	VPAND     Y6, Y0, Y2
	VPAND     Y6, Y1, Y3
	VPACKUSWB Y3, Y2, Y2 // low bytes
	VPSRLW    $8, Y0, Y0
	VPSRLW    $8, Y1, Y1
	VPACKUSWB Y1, Y0, Y0 // high bytes

	VPSRLW $4, Y2, Y3
	VPAND  Y7, Y3, Y3 // nibble 1
	VPAND  Y7, Y2, Y2 // nibble 0
	VPSRLW $4, Y0, Y1
	VPAND  Y7, Y1, Y1 // nibble 3
	VPAND  Y7, Y0, Y0 // nibble 2

	VPSHUFB Y2, Y8, Y4
	VPSHUFB Y2, Y12, Y5
	VPSHUFB Y3, Y9, Y2
	VPSHUFB Y3, Y13, Y3
	VPXOR   Y2, Y4, Y4
	VPXOR   Y3, Y5, Y5
	VPSHUFB Y0, Y10, Y2
	VPSHUFB Y0, Y14, Y3
	VPXOR   Y2, Y4, Y4
	VPXOR   Y3, Y5, Y5
	VPSHUFB Y1, Y11, Y2
	VPSHUFB Y1, Y15, Y3
	VPXOR   Y2, Y4, Y4 // low bytes of the products
	VPXOR   Y3, Y5, Y5 // high bytes

	VPUNPCKLBW Y5, Y4, Y0
	VPUNPCKHBW Y5, Y4, Y1
	VPXOR      (DI), Y0, Y0
	VPXOR      32(DI), Y1, Y1
	VMOVDQU    Y0, (DI)
	VMOVDQU    Y1, 32(DI)

	ADDQ $64, SI
	ADDQ $64, DI
	SUBQ $64, CX
	JNZ  avx2loop

	VZEROUPPER
	RET

// func mulAddGFNI(dst, src *byte, n int, t *tables)
//
// Multiplication by c is linear over GF(2), so it is a 16x16 bit matrix:
// four 8x8 matrices from the low and high byte of a word to the low and
// high byte of the product, which VGF2P8AFFINEQB applies to every byte. The
// matrices are t.affine, at offset 128.
TEXT ·mulAddGFNI(SB), NOSPLIT, $0-32
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVQ t+24(FP), DX

	VPBROADCASTQ   128(DX), Y8  // low to low
	VPBROADCASTQ   136(DX), Y9  // high to low
	VPBROADCASTQ   144(DX), Y10 // low to high
	VPBROADCASTQ   152(DX), Y11 // high to high
	VBROADCASTI128 lowByteMask<>(SB), Y6

gfniloop:
	VMOVDQU (SI), Y0
	VMOVDQU 32(SI), Y1

	VPAND     Y6, Y0, Y2
	VPAND     Y6, Y1, Y3
	VPACKUSWB Y3, Y2, Y2 // low bytes
	VPSRLW    $8, Y0, Y0
	VPSRLW    $8, Y1, Y1
	VPACKUSWB Y1, Y0, Y0 // high bytes

	VGF2P8AFFINEQB $0, Y8, Y2, Y4
	VGF2P8AFFINEQB $0, Y9, Y0, Y3
	VGF2P8AFFINEQB $0, Y10, Y2, Y5
	VGF2P8AFFINEQB $0, Y11, Y0, Y1
	VPXOR          Y3, Y4, Y4 // low bytes of the products
	VPXOR          Y1, Y5, Y5 // high bytes

	VPUNPCKLBW Y5, Y4, Y0
	VPUNPCKHBW Y5, Y4, Y1
	VPXOR      (DI), Y0, Y0
	VPXOR      32(DI), Y1, Y1
	VMOVDQU    Y0, (DI)
	VMOVDQU    Y1, 32(DI)

	ADDQ $64, SI
	ADDQ $64, DI
	SUBQ $64, CX
	JNZ  gfniloop

	VZEROUPPER
	RET

// func mulAddSSSE3(dst, src *byte, n int, t *tables)
//
// The AVX2 routine with 128-bit registers, 16 words a round, for
// processors without AVX2 (Atom-class Celerons, older Core).
TEXT ·mulAddSSSE3(SB), NOSPLIT, $0-32
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVQ t+24(FP), DX

	MOVOU 0(DX), X8
	MOVOU 16(DX), X9
	MOVOU 32(DX), X10
	MOVOU 48(DX), X11
	MOVOU 64(DX), X12
	MOVOU 80(DX), X13
	MOVOU 96(DX), X14
	MOVOU 112(DX), X15
	MOVOU lowByteMask<>(SB), X6
	MOVOU nibbleMask<>(SB), X7

ssse3loop:
	MOVOU (SI), X0
	MOVOU 16(SI), X1

	MOVOA    X0, X2
	MOVOA    X1, X3
	PAND     X6, X2
	PAND     X6, X3
	PACKUSWB X3, X2 // low bytes
	PSRLW    $8, X0
	PSRLW    $8, X1
	PACKUSWB X1, X0 // high bytes

	MOVOA X2, X3
	PSRLW $4, X3
	PAND  X7, X3 // nibble 1
	PAND  X7, X2 // nibble 0
	MOVOA X0, X1
	PSRLW $4, X1
	PAND  X7, X1 // nibble 3
	PAND  X7, X0 // nibble 2

	MOVOA  X8, X4
	PSHUFB X2, X4
	MOVOA  X12, X5
	PSHUFB X2, X5
	MOVOA  X9, X2
	PSHUFB X3, X2
	PXOR   X2, X4
	MOVOA  X13, X2
	PSHUFB X3, X2
	PXOR   X2, X5
	MOVOA  X10, X2
	PSHUFB X0, X2
	PXOR   X2, X4
	MOVOA  X14, X2
	PSHUFB X0, X2
	PXOR   X2, X5
	MOVOA  X11, X2
	PSHUFB X1, X2
	PXOR   X2, X4 // low bytes of the products
	MOVOA  X15, X2
	PSHUFB X1, X2
	PXOR   X2, X5 // high bytes

	MOVOA     X4, X0
	PUNPCKLBW X5, X0
	PUNPCKHBW X5, X4
	MOVOU     (DI), X1
	MOVOU     16(DI), X2
	PXOR      X1, X0
	PXOR      X2, X4
	MOVOU     X0, (DI)
	MOVOU     X4, 16(DI)

	ADDQ $32, SI
	ADDQ $32, DI
	SUBQ $32, CX
	JNZ  ssse3loop

	RET
