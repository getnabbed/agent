#include "textflag.h"

// Sixteen MD5 streams side by side, four to a vector register, the four
// vectors in step.
//
// One vector of four lanes would gain little on the small cores this is
// for. On a Cortex-A72 every vector operation takes three cycles or more
// and a step of MD5 is a chain of five of them, so a single vector does
// four streams in about the time the integer unit does one and a half.
// The two vector pipelines are idle most of that time: four vectors in
// step fill them, and the sixteen lanes cost little more than four.
//
// Lane l of the streams is lane l%4 of vector l/4. V0 to V15 hold the
// states, a b c d of each vector in turn; V16 to V19 are one working
// register for each vector and V20 the step's constant. R0 to R15 point
// into the lanes' data, and R20 at the sixteen words of the block being
// hashed, transposed: word k of vector g's four lanes is the 16 bytes at
// 256*g + 16*k.

// XT adds word k of the block and the step's constant to a of each vector.
#define XT(a0, a1, a2, a3, k) \
	FMOVQ   (k*16)(R20), F16 \
	FMOVQ   (256+k*16)(R20), F17 \
	FMOVQ   (512+k*16)(R20), F18 \
	FMOVQ   (768+k*16)(R20), F19 \
	VLD1.P  16(R19), [V20.S4] \
	VADD    V16.S4, a0.S4, a0.S4 \
	VADD    V17.S4, a1.S4, a1.S4 \
	VADD    V18.S4, a2.S4, a2.S4 \
	VADD    V19.S4, a3.S4, a3.S4 \
	VADD    V20.S4, a0.S4, a0.S4 \
	VADD    V20.S4, a1.S4, a1.S4 \
	VADD    V20.S4, a2.S4, a2.S4 \
	VADD    V20.S4, a3.S4, a3.S4

// ROT finishes a step: with the round's function of b, c and d in the
// working registers, a = b + rotl(a + f, s). The two halves of the
// rotation have no bit in common, so the second is added.
#define ROT(a0, b0, a1, b1, a2, b2, a3, b3, s) \
	VADD    V16.S4, a0.S4, a0.S4 \
	VADD    V17.S4, a1.S4, a1.S4 \
	VADD    V18.S4, a2.S4, a2.S4 \
	VADD    V19.S4, a3.S4, a3.S4 \
	VSHL    $s, a0.S4, V16.S4 \
	VSHL    $s, a1.S4, V17.S4 \
	VSHL    $s, a2.S4, V18.S4 \
	VSHL    $s, a3.S4, V19.S4 \
	VUSRA   $(32-s), a0.S4, V16.S4 \
	VUSRA   $(32-s), a1.S4, V17.S4 \
	VUSRA   $(32-s), a2.S4, V18.S4 \
	VUSRA   $(32-s), a3.S4, V19.S4 \
	VADD    b0.S4, V16.S4, a0.S4 \
	VADD    b1.S4, V17.S4, a1.S4 \
	VADD    b2.S4, V18.S4, a2.S4 \
	VADD    b3.S4, V19.S4, a3.S4

// Round 1: f = (b AND c) OR (NOT b AND d), d with c's bits where b is set.
#define R1(a0, b0, c0, d0, a1, b1, c1, d1, a2, b2, c2, d2, a3, b3, c3, d3, k, s) \
	XT(a0, a1, a2, a3, k) \
	VMOV    d0.B16, V16.B16 \
	VMOV    d1.B16, V17.B16 \
	VMOV    d2.B16, V18.B16 \
	VMOV    d3.B16, V19.B16 \
	VBIT    b0.B16, c0.B16, V16.B16 \
	VBIT    b1.B16, c1.B16, V17.B16 \
	VBIT    b2.B16, c2.B16, V18.B16 \
	VBIT    b3.B16, c3.B16, V19.B16 \
	ROT(a0, b0, a1, b1, a2, b2, a3, b3, s)

// Round 2: g = (b AND d) OR (c AND NOT d), c with b's bits where d is set.
#define R2(a0, b0, c0, d0, a1, b1, c1, d1, a2, b2, c2, d2, a3, b3, c3, d3, k, s) \
	XT(a0, a1, a2, a3, k) \
	VMOV    c0.B16, V16.B16 \
	VMOV    c1.B16, V17.B16 \
	VMOV    c2.B16, V18.B16 \
	VMOV    c3.B16, V19.B16 \
	VBIT    d0.B16, b0.B16, V16.B16 \
	VBIT    d1.B16, b1.B16, V17.B16 \
	VBIT    d2.B16, b2.B16, V18.B16 \
	VBIT    d3.B16, b3.B16, V19.B16 \
	ROT(a0, b0, a1, b1, a2, b2, a3, b3, s)

// Round 3: h = b XOR c XOR d.
#define R3(a0, b0, c0, d0, a1, b1, c1, d1, a2, b2, c2, d2, a3, b3, c3, d3, k, s) \
	XT(a0, a1, a2, a3, k) \
	VEOR    c0.B16, d0.B16, V16.B16 \
	VEOR    c1.B16, d1.B16, V17.B16 \
	VEOR    c2.B16, d2.B16, V18.B16 \
	VEOR    c3.B16, d3.B16, V19.B16 \
	VEOR    b0.B16, V16.B16, V16.B16 \
	VEOR    b1.B16, V17.B16, V17.B16 \
	VEOR    b2.B16, V18.B16, V18.B16 \
	VEOR    b3.B16, V19.B16, V19.B16 \
	ROT(a0, b0, a1, b1, a2, b2, a3, b3, s)

// Round 4: i = c XOR (b OR NOT d).
#define R4(a0, b0, c0, d0, a1, b1, c1, d1, a2, b2, c2, d2, a3, b3, c3, d3, k, s) \
	XT(a0, a1, a2, a3, k) \
	VORN    d0.B16, b0.B16, V16.B16 \
	VORN    d1.B16, b1.B16, V17.B16 \
	VORN    d2.B16, b2.B16, V18.B16 \
	VORN    d3.B16, b3.B16, V19.B16 \
	VEOR    c0.B16, V16.B16, V16.B16 \
	VEOR    c1.B16, V17.B16, V17.B16 \
	VEOR    c2.B16, V18.B16, V18.B16 \
	VEOR    c3.B16, V19.B16, V19.B16 \
	ROT(a0, b0, a1, b1, a2, b2, a3, b3, s)

// WORDS reads words 2*p and 2*p+1 of four lanes' blocks and stores them
// transposed at off. Each lane gives eight bytes: lanes A and C fill one
// register and B and D another, and TRN1 and TRN2 pick the first and the
// second word of all four.
#define WORDS(ra, rb, rc, rd, off) \
	FMOVD.P 8(ra), F16 \
	FMOVD.P 8(rb), F17 \
	VLD1.P  8(rc), V16.D[1] \
	VLD1.P  8(rd), V17.D[1] \
	VTRN1   V17.S4, V16.S4, V18.S4 \
	VTRN2   V17.S4, V16.S4, V19.S4 \
	FMOVQ   F18, (off)(R20) \
	FMOVQ   F19, (off+16)(R20)

// CHAIN adds the state the block started from, which is still in memory,
// to the one it ended with, and stores the sum.
#define CHAIN(v, f, off) \
	FMOVQ   (off)(R16), F16 \
	VADD    V16.S4, v.S4, v.S4 \
	FMOVQ   f, (off)(R16)

// func md5Block16NEON(s *[4][16]uint32, p *[16]*byte, n int, x *[1024]byte)
TEXT ·md5Block16NEON(SB), NOSPLIT, $0-32
	MOVD s+0(FP), R16
	MOVD p+8(FP), R17
	MOVD x+24(FP), R20

	LDP (0*16)(R17), (R0, R1)
	LDP (1*16)(R17), (R2, R3)
	LDP (2*16)(R17), (R4, R5)
	LDP (3*16)(R17), (R6, R7)
	LDP (4*16)(R17), (R8, R9)
	LDP (5*16)(R17), (R10, R11)
	LDP (6*16)(R17), (R12, R13)
	LDP (7*16)(R17), (R14, R15)
	MOVD n+16(FP), R17

	FMOVQ (0)(R16), F0
	FMOVQ (64)(R16), F1
	FMOVQ (128)(R16), F2
	FMOVQ (192)(R16), F3
	FMOVQ (16)(R16), F4
	FMOVQ (80)(R16), F5
	FMOVQ (144)(R16), F6
	FMOVQ (208)(R16), F7
	FMOVQ (32)(R16), F8
	FMOVQ (96)(R16), F9
	FMOVQ (160)(R16), F10
	FMOVQ (224)(R16), F11
	FMOVQ (48)(R16), F12
	FMOVQ (112)(R16), F13
	FMOVQ (176)(R16), F14
	FMOVQ (240)(R16), F15

block:
	WORDS(R0, R1, R2, R3, 0)
	WORDS(R4, R5, R6, R7, 256)
	WORDS(R8, R9, R10, R11, 512)
	WORDS(R12, R13, R14, R15, 768)
	WORDS(R0, R1, R2, R3, 32)
	WORDS(R4, R5, R6, R7, 288)
	WORDS(R8, R9, R10, R11, 544)
	WORDS(R12, R13, R14, R15, 800)
	WORDS(R0, R1, R2, R3, 64)
	WORDS(R4, R5, R6, R7, 320)
	WORDS(R8, R9, R10, R11, 576)
	WORDS(R12, R13, R14, R15, 832)
	WORDS(R0, R1, R2, R3, 96)
	WORDS(R4, R5, R6, R7, 352)
	WORDS(R8, R9, R10, R11, 608)
	WORDS(R12, R13, R14, R15, 864)
	WORDS(R0, R1, R2, R3, 128)
	WORDS(R4, R5, R6, R7, 384)
	WORDS(R8, R9, R10, R11, 640)
	WORDS(R12, R13, R14, R15, 896)
	WORDS(R0, R1, R2, R3, 160)
	WORDS(R4, R5, R6, R7, 416)
	WORDS(R8, R9, R10, R11, 672)
	WORDS(R12, R13, R14, R15, 928)
	WORDS(R0, R1, R2, R3, 192)
	WORDS(R4, R5, R6, R7, 448)
	WORDS(R8, R9, R10, R11, 704)
	WORDS(R12, R13, R14, R15, 960)
	WORDS(R0, R1, R2, R3, 224)
	WORDS(R4, R5, R6, R7, 480)
	WORDS(R8, R9, R10, R11, 736)
	WORDS(R12, R13, R14, R15, 992)

	MOVD $·md5Sines(SB), R19

	R1(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 0, 7)
	R1(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 1, 12)
	R1(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 2, 17)
	R1(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 3, 22)
	R1(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 4, 7)
	R1(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 5, 12)
	R1(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 6, 17)
	R1(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 7, 22)
	R1(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 8, 7)
	R1(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 9, 12)
	R1(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 10, 17)
	R1(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 11, 22)
	R1(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 12, 7)
	R1(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 13, 12)
	R1(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 14, 17)
	R1(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 15, 22)

	R2(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 1, 5)
	R2(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 6, 9)
	R2(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 11, 14)
	R2(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 0, 20)
	R2(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 5, 5)
	R2(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 10, 9)
	R2(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 15, 14)
	R2(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 4, 20)
	R2(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 9, 5)
	R2(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 14, 9)
	R2(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 3, 14)
	R2(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 8, 20)
	R2(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 13, 5)
	R2(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 2, 9)
	R2(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 7, 14)
	R2(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 12, 20)

	R3(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 5, 4)
	R3(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 8, 11)
	R3(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 11, 16)
	R3(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 14, 23)
	R3(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 1, 4)
	R3(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 4, 11)
	R3(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 7, 16)
	R3(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 10, 23)
	R3(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 13, 4)
	R3(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 0, 11)
	R3(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 3, 16)
	R3(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 6, 23)
	R3(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 9, 4)
	R3(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 12, 11)
	R3(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 15, 16)
	R3(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 2, 23)

	R4(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 0, 6)
	R4(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 7, 10)
	R4(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 14, 15)
	R4(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 5, 21)
	R4(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 12, 6)
	R4(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 3, 10)
	R4(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 10, 15)
	R4(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 1, 21)
	R4(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 8, 6)
	R4(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 15, 10)
	R4(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 6, 15)
	R4(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 13, 21)
	R4(V0, V1, V2, V3, V4, V5, V6, V7, V8, V9, V10, V11, V12, V13, V14, V15, 4, 6)
	R4(V3, V0, V1, V2, V7, V4, V5, V6, V11, V8, V9, V10, V15, V12, V13, V14, 11, 10)
	R4(V2, V3, V0, V1, V6, V7, V4, V5, V10, V11, V8, V9, V14, V15, V12, V13, 2, 15)
	R4(V1, V2, V3, V0, V5, V6, V7, V4, V9, V10, V11, V8, V13, V14, V15, V12, 9, 21)

	CHAIN(V0, F0, 0)
	CHAIN(V1, F1, 64)
	CHAIN(V2, F2, 128)
	CHAIN(V3, F3, 192)
	CHAIN(V4, F4, 16)
	CHAIN(V5, F5, 80)
	CHAIN(V6, F6, 144)
	CHAIN(V7, F7, 208)
	CHAIN(V8, F8, 32)
	CHAIN(V9, F9, 96)
	CHAIN(V10, F10, 160)
	CHAIN(V11, F11, 224)
	CHAIN(V12, F12, 48)
	CHAIN(V13, F13, 112)
	CHAIN(V14, F14, 176)
	CHAIN(V15, F15, 240)

	SUBS $1, R17, R17
	BNE  block

	RET
