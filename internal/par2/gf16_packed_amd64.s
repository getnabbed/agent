#include "textflag.h"

// Byte indexes for VPERMI2B over a block held in two registers: its even
// bytes, its odd bytes, and the two halves of their interleaving.
DATA packLow<>+0(SB)/8, $0x0e0c0a0806040200
DATA packLow<>+8(SB)/8, $0x1e1c1a1816141210
DATA packLow<>+16(SB)/8, $0x2e2c2a2826242220
DATA packLow<>+24(SB)/8, $0x3e3c3a3836343230
DATA packLow<>+32(SB)/8, $0x4e4c4a4846444240
DATA packLow<>+40(SB)/8, $0x5e5c5a5856545250
DATA packLow<>+48(SB)/8, $0x6e6c6a6866646260
DATA packLow<>+56(SB)/8, $0x7e7c7a7876747270
GLOBL packLow<>(SB), RODATA|NOPTR, $64

DATA packHigh<>+0(SB)/8, $0x0f0d0b0907050301
DATA packHigh<>+8(SB)/8, $0x1f1d1b1917151311
DATA packHigh<>+16(SB)/8, $0x2f2d2b2927252321
DATA packHigh<>+24(SB)/8, $0x3f3d3b3937353331
DATA packHigh<>+32(SB)/8, $0x4f4d4b4947454341
DATA packHigh<>+40(SB)/8, $0x5f5d5b5957555351
DATA packHigh<>+48(SB)/8, $0x6f6d6b6967656361
DATA packHigh<>+56(SB)/8, $0x7f7d7b7977757371
GLOBL packHigh<>(SB), RODATA|NOPTR, $64

DATA unpackFirst<>+0(SB)/8, $0x4303420241014000
DATA unpackFirst<>+8(SB)/8, $0x4707460645054404
DATA unpackFirst<>+16(SB)/8, $0x4b0b4a0a49094808
DATA unpackFirst<>+24(SB)/8, $0x4f0f4e0e4d0d4c0c
DATA unpackFirst<>+32(SB)/8, $0x5313521251115010
DATA unpackFirst<>+40(SB)/8, $0x5717561655155414
DATA unpackFirst<>+48(SB)/8, $0x5b1b5a1a59195818
DATA unpackFirst<>+56(SB)/8, $0x5f1f5e1e5d1d5c1c
GLOBL unpackFirst<>(SB), RODATA|NOPTR, $64

DATA unpackSecond<>+0(SB)/8, $0x6323622261216020
DATA unpackSecond<>+8(SB)/8, $0x6727662665256424
DATA unpackSecond<>+16(SB)/8, $0x6b2b6a2a69296828
DATA unpackSecond<>+24(SB)/8, $0x6f2f6e2e6d2d6c2c
DATA unpackSecond<>+32(SB)/8, $0x7333723271317030
DATA unpackSecond<>+40(SB)/8, $0x7737763675357434
DATA unpackSecond<>+48(SB)/8, $0x7b3b7a3a79397838
DATA unpackSecond<>+56(SB)/8, $0x7f3f7e3e7d3d7c3c
GLOBL unpackSecond<>(SB), RODATA|NOPTR, $64

// func packAVX512(dst *byte, stride int, src *byte, n int)
//
// Splits each 128-byte block of src into the low bytes of its 64 words and
// then their high bytes, and writes the blocks stride bytes apart.
TEXT ·packAVX512(SB), NOSPLIT, $0-32
	MOVQ dst+0(FP), DI
	MOVQ stride+8(FP), BX
	MOVQ src+16(FP), SI
	MOVQ n+24(FP), CX

	VMOVDQU64 packLow<>(SB), Z4
	VMOVDQU64 packHigh<>(SB), Z5

packloop:
	VMOVDQU64 (SI), Z0
	VMOVDQU64 64(SI), Z1
	VMOVDQA64 Z4, Z2
	VMOVDQA64 Z5, Z3
	VPERMI2B  Z1, Z0, Z2
	VPERMI2B  Z1, Z0, Z3
	VMOVDQU64 Z2, (DI)
	VMOVDQU64 Z3, 64(DI)

	ADDQ $128, SI
	ADDQ BX, DI
	SUBQ $128, CX
	JNZ  packloop

	VZEROUPPER
	RET

// func unpackAVX512(dst, src *byte, n int)
//
// The inverse of packAVX512 with a stride of one block. dst may be src.
TEXT ·unpackAVX512(SB), NOSPLIT, $0-24
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX

	VMOVDQU64 unpackFirst<>(SB), Z4
	VMOVDQU64 unpackSecond<>(SB), Z5

unpackloop:
	VMOVDQU64 (SI), Z0
	VMOVDQU64 64(SI), Z1
	VMOVDQA64 Z4, Z2
	VMOVDQA64 Z5, Z3
	VPERMI2B  Z1, Z0, Z2
	VPERMI2B  Z1, Z0, Z3
	VMOVDQU64 Z2, (DI)
	VMOVDQU64 Z3, 64(DI)

	ADDQ $128, SI
	ADDQ $128, DI
	SUBQ $128, CX
	JNZ  unpackloop

	VZEROUPPER
	RET

// func mulAddRowsGFNI512(dst *byte, pitch, rows int, src *byte, n int, mat *uint64)
//
// Adds six packed inputs, each times its own constant, to each of rows
// packed outputs of n bytes that lie pitch bytes apart. The inputs are
// interleaved a block at a time at src. With the low and the high bytes of
// the words in registers of their own, a product is four VGF2P8AFFINEQB and
// no shuffles, and an output is loaded and stored once for the six inputs.
// The 24 matrices of an output fill Z8 to Z31; an output's are the 192
// bytes after the previous output's.
TEXT ·mulAddRowsGFNI512(SB), NOSPLIT, $0-48
	MOVQ dst+0(FP), R8
	MOVQ pitch+8(FP), R9
	MOVQ rows+16(FP), R10
	MOVQ src+24(FP), R11
	MOVQ n+32(FP), R12
	MOVQ mat+40(FP), DX

rowloop:
	VPBROADCASTQ 0(DX), Z8
	VPBROADCASTQ 8(DX), Z9
	VPBROADCASTQ 16(DX), Z10
	VPBROADCASTQ 24(DX), Z11
	VPBROADCASTQ 32(DX), Z12
	VPBROADCASTQ 40(DX), Z13
	VPBROADCASTQ 48(DX), Z14
	VPBROADCASTQ 56(DX), Z15
	VPBROADCASTQ 64(DX), Z16
	VPBROADCASTQ 72(DX), Z17
	VPBROADCASTQ 80(DX), Z18
	VPBROADCASTQ 88(DX), Z19
	VPBROADCASTQ 96(DX), Z20
	VPBROADCASTQ 104(DX), Z21
	VPBROADCASTQ 112(DX), Z22
	VPBROADCASTQ 120(DX), Z23
	VPBROADCASTQ 128(DX), Z24
	VPBROADCASTQ 136(DX), Z25
	VPBROADCASTQ 144(DX), Z26
	VPBROADCASTQ 152(DX), Z27
	VPBROADCASTQ 160(DX), Z28
	VPBROADCASTQ 168(DX), Z29
	VPBROADCASTQ 176(DX), Z30
	VPBROADCASTQ 184(DX), Z31

	MOVQ R8, DI
	MOVQ R11, SI
	MOVQ R12, CX

blockloop:
	VMOVDQU64 (DI), Z0
	VMOVDQU64 64(DI), Z1

	VMOVDQU64      0(SI), Z2
	VMOVDQU64      64(SI), Z3
	VGF2P8AFFINEQB $0, Z8, Z2, Z4
	VGF2P8AFFINEQB $0, Z9, Z3, Z5
	VGF2P8AFFINEQB $0, Z10, Z2, Z6
	VGF2P8AFFINEQB $0, Z11, Z3, Z7
	VPTERNLOGQ     $0x96, Z4, Z5, Z0
	VPTERNLOGQ     $0x96, Z6, Z7, Z1

	VMOVDQU64      128(SI), Z2
	VMOVDQU64      192(SI), Z3
	VGF2P8AFFINEQB $0, Z12, Z2, Z4
	VGF2P8AFFINEQB $0, Z13, Z3, Z5
	VGF2P8AFFINEQB $0, Z14, Z2, Z6
	VGF2P8AFFINEQB $0, Z15, Z3, Z7
	VPTERNLOGQ     $0x96, Z4, Z5, Z0
	VPTERNLOGQ     $0x96, Z6, Z7, Z1

	VMOVDQU64      256(SI), Z2
	VMOVDQU64      320(SI), Z3
	VGF2P8AFFINEQB $0, Z16, Z2, Z4
	VGF2P8AFFINEQB $0, Z17, Z3, Z5
	VGF2P8AFFINEQB $0, Z18, Z2, Z6
	VGF2P8AFFINEQB $0, Z19, Z3, Z7
	VPTERNLOGQ     $0x96, Z4, Z5, Z0
	VPTERNLOGQ     $0x96, Z6, Z7, Z1

	VMOVDQU64      384(SI), Z2
	VMOVDQU64      448(SI), Z3
	VGF2P8AFFINEQB $0, Z20, Z2, Z4
	VGF2P8AFFINEQB $0, Z21, Z3, Z5
	VGF2P8AFFINEQB $0, Z22, Z2, Z6
	VGF2P8AFFINEQB $0, Z23, Z3, Z7
	VPTERNLOGQ     $0x96, Z4, Z5, Z0
	VPTERNLOGQ     $0x96, Z6, Z7, Z1

	VMOVDQU64      512(SI), Z2
	VMOVDQU64      576(SI), Z3
	VGF2P8AFFINEQB $0, Z24, Z2, Z4
	VGF2P8AFFINEQB $0, Z25, Z3, Z5
	VGF2P8AFFINEQB $0, Z26, Z2, Z6
	VGF2P8AFFINEQB $0, Z27, Z3, Z7
	VPTERNLOGQ     $0x96, Z4, Z5, Z0
	VPTERNLOGQ     $0x96, Z6, Z7, Z1

	VMOVDQU64      640(SI), Z2
	VMOVDQU64      704(SI), Z3
	VGF2P8AFFINEQB $0, Z28, Z2, Z4
	VGF2P8AFFINEQB $0, Z29, Z3, Z5
	VGF2P8AFFINEQB $0, Z30, Z2, Z6
	VGF2P8AFFINEQB $0, Z31, Z3, Z7
	VPTERNLOGQ     $0x96, Z4, Z5, Z0
	VPTERNLOGQ     $0x96, Z6, Z7, Z1

	VMOVDQU64 Z0, (DI)
	VMOVDQU64 Z1, 64(DI)

	ADDQ $768, SI
	ADDQ $128, DI
	SUBQ $128, CX
	JNZ  blockloop

	ADDQ R9, R8
	ADDQ $192, DX
	DECQ R10
	JNZ  rowloop

	VZEROUPPER
	RET

// func prefetchLines(p *byte, n int)
TEXT ·prefetchLines(SB), NOSPLIT, $0-16
	MOVQ p+0(FP), SI
	MOVQ n+8(FP), CX

prefetchloop:
	PREFETCHT0 (SI)
	ADDQ       $64, SI
	SUBQ       $64, CX
	JG         prefetchloop

	RET
