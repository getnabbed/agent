#include "textflag.h"

// Multiplication by carry-less multiply of bytes, with the reduction put
// off. A word w = lo + hi*x^8 times a constant c = cl + ch*x^8 is, before
// reduction,
//
//	lo*cl + (lo*ch + hi*cl)*x^8 + hi*ch*x^16
//
// and the middle term is (lo+hi)*(cl+ch) + lo*cl + hi*ch (Karatsuba), so
// three 8x8 multiplies make a product. PMULL on bytes does eight of them
// at once and is part of Advanced SIMD itself: it needs no extension, the
// 64-bit PMULL does. The three partial products are sums of 15-bit
// polynomials, and sums of them over many inputs are still 15 bits a
// lane, so every input is added to three planes of 16-bit lanes and one
// reduction at the end serves them all.
//
// A unit is 16 words. Staged, it is 48 bytes: the low bytes of the words,
// their high bytes, and the two XORed. Summed, it is 96 bytes: the planes
// lo*cl, (lo+hi)*(cl+ch) and hi*ch, each as the products of words 0 to 7
// and then of words 8 to 15.

// func stageCLMUL(dst *byte, stride int, src *byte, units int)
//
// Stages units units of src, stride bytes apart.
TEXT ·stageCLMUL(SB), NOSPLIT, $0-32
	MOVD dst+0(FP), R0
	MOVD stride+8(FP), R1
	MOVD src+16(FP), R2
	MOVD units+24(FP), R3

stage:
	VLD2.P 32(R2), [V0.B16, V1.B16]
	VEOR   V0.B16, V1.B16, V2.B16
	VST1   [V0.B16, V1.B16, V2.B16], (R0)
	ADD    R1, R0
	SUBS   $1, R3, R3
	BNE    stage

	RET

// CONST loads the constant at R3 into cl, ch and cx: its low byte, its
// high byte and the two XORed, in every lane.
#define CONST(cl, ch, cx) \
	VLD1R.P 1(R3), [cl.B16] \
	VLD1R.P 1(R3), [ch.B16] \
	VEOR    cl.B16, ch.B16, cx.B16

// INPUT adds the next staged input times the constant in cl, ch and cx to
// the planes in V18 to V23.
#define INPUT(cl, ch, cx) \
	VLD1.P  48(R2), [V24.B16, V25.B16, V26.B16] \
	VPMULL  cl.B8, V24.B8, V27.H8 \
	VPMULL2 cl.B16, V24.B16, V28.H8 \
	VPMULL  cx.B8, V26.B8, V29.H8 \
	VPMULL2 cx.B16, V26.B16, V30.H8 \
	VEOR    V27.B16, V18.B16, V18.B16 \
	VEOR    V28.B16, V19.B16, V19.B16 \
	VPMULL  ch.B8, V25.B8, V27.H8 \
	VPMULL2 ch.B16, V25.B16, V28.H8 \
	VEOR    V29.B16, V20.B16, V20.B16 \
	VEOR    V30.B16, V21.B16, V21.B16 \
	VEOR    V27.B16, V22.B16, V22.B16 \
	VEOR    V28.B16, V23.B16, V23.B16

// func mulAddRowsCLMUL(sums *byte, rows int, stage *byte, units int, consts *uint16)
//
// For each of rows rows of sums, units units long and one after another,
// adds six staged inputs, interleaved a unit at a time in stage, each
// times its constant: consts holds six for each row.
TEXT ·mulAddRowsCLMUL(SB), NOSPLIT, $0-40
	MOVD sums+0(FP), R0
	MOVD rows+8(FP), R6
	MOVD stage+16(FP), R1
	MOVD units+24(FP), R7
	MOVD consts+32(FP), R3

row:
	CONST(V0, V1, V2)
	CONST(V3, V4, V5)
	CONST(V6, V7, V8)
	CONST(V9, V10, V11)
	CONST(V12, V13, V14)
	CONST(V15, V16, V17)

	MOVD R1, R2
	MOVD R7, R4
	MOVD R0, R5

unit:
	VLD1.P 64(R0), [V18.B16, V19.B16, V20.B16, V21.B16]
	VLD1.P 32(R0), [V22.B16, V23.B16]

	INPUT(V0, V1, V2)
	INPUT(V3, V4, V5)
	INPUT(V6, V7, V8)
	INPUT(V9, V10, V11)
	INPUT(V12, V13, V14)
	INPUT(V15, V16, V17)

	VST1.P [V18.B16, V19.B16, V20.B16, V21.B16], 64(R5)
	VST1.P [V22.B16, V23.B16], 32(R5)

	SUBS $1, R4, R4
	BNE  unit

	SUBS $1, R6, R6
	BNE  row

	RET

// func reduceCLMUL(dst, sums *byte, units int, t *tables)
//
// Reduces units units of sums and adds them to dst, whose words are as
// they are in a file. With p the middle product, the planes make a low
// word L = s0 + (p << 8) and a high word H = s2 + (p >> 8), and the
// product is L + H*x^16. In the field x^16 is the constant t was prepared
// for, so the high words are multiplied by it with the split tables, as
// mulAddNEON multiplies.
TEXT ·reduceCLMUL(SB), NOSPLIT, $0-32
	MOVD dst+0(FP), R0
	MOVD sums+8(FP), R1
	MOVD units+16(FP), R2
	MOVD t+24(FP), R3

	VLD1.P 64(R3), [V16.B16, V17.B16, V18.B16, V19.B16]
	VLD1   (R3), [V20.B16, V21.B16, V22.B16, V23.B16]
	VMOVI  $15, V31.B16

reduce:
	VLD1.P 64(R1), [V0.B16, V1.B16, V2.B16, V3.B16] // s0, s0', k, k'
	VLD1.P 32(R1), [V4.B16, V5.B16]                 // s2, s2'

	VEOR V0.B16, V2.B16, V2.B16
	VEOR V1.B16, V3.B16, V3.B16
	VEOR V4.B16, V2.B16, V2.B16 // p
	VEOR V5.B16, V3.B16, V3.B16 // p'

	VSHL  $8, V2.H8, V6.H8
	VSHL  $8, V3.H8, V7.H8
	VUSHR $8, V2.H8, V2.H8
	VUSHR $8, V3.H8, V3.H8
	VEOR  V6.B16, V0.B16, V0.B16 // L
	VEOR  V7.B16, V1.B16, V1.B16 // L'
	VEOR  V2.B16, V4.B16, V4.B16 // H
	VEOR  V3.B16, V5.B16, V5.B16 // H'

	VUZP1 V1.B16, V0.B16, V6.B16 // low bytes of L
	VUZP2 V1.B16, V0.B16, V7.B16 // high bytes of L
	VUZP1 V5.B16, V4.B16, V0.B16 // low bytes of H
	VUZP2 V5.B16, V4.B16, V1.B16 // high bytes of H

	VAND  V31.B16, V0.B16, V2.B16 // nibble 0
	VUSHR $4, V0.B16, V3.B16      // nibble 1
	VAND  V31.B16, V1.B16, V4.B16 // nibble 2
	VUSHR $4, V1.B16, V5.B16      // nibble 3

	VTBL V2.B16, [V16.B16], V24.B16
	VTBL V2.B16, [V20.B16], V25.B16
	VTBL V3.B16, [V17.B16], V26.B16
	VTBL V3.B16, [V21.B16], V27.B16
	VTBL V4.B16, [V18.B16], V28.B16
	VTBL V4.B16, [V22.B16], V29.B16
	VTBL V5.B16, [V19.B16], V2.B16
	VTBL V5.B16, [V23.B16], V3.B16

	VLD2 (R0), [V0.B16, V1.B16]

	VEOR V24.B16, V26.B16, V24.B16
	VEOR V25.B16, V27.B16, V25.B16
	VEOR V28.B16, V2.B16, V28.B16
	VEOR V29.B16, V3.B16, V29.B16
	VEOR V24.B16, V6.B16, V6.B16
	VEOR V25.B16, V7.B16, V7.B16
	VEOR V28.B16, V6.B16, V6.B16
	VEOR V29.B16, V7.B16, V7.B16
	VEOR V6.B16, V0.B16, V0.B16
	VEOR V7.B16, V1.B16, V1.B16

	VST2.P [V0.B16, V1.B16], 32(R0)

	SUBS $1, R2, R2
	BNE  reduce

	RET

// func prefetchLines(p *byte, n int)
//
// Asks for the cache lines of n bytes at p.
TEXT ·prefetchLines(SB), NOSPLIT, $0-16
	MOVD p+0(FP), R0
	MOVD n+8(FP), R1
	ADD  R0, R1

fetch:
	PRFM (R0), PLDL1KEEP
	ADD  $64, R0
	CMP  R1, R0
	BLO  fetch

	RET
