#include "textflag.h"

// Two MD5 streams side by side; see md5x2_amd64.s for why. Lane A is
// R4 R5 R6 R7 with R8 and R9 as scratch and R1 as data; lane B is
// R10 R11 R12 R13 with R14, R15 and R3.

#define F1(a, b, c, d, t, x, p, k, s, T) \
	MOVWU (k*4)(p), x; \
	EORW  c, d, t; \
	ADDW  $T, a; \
	ADDW  x, a; \
	ANDW  b, t; \
	EORW  d, t; \
	ADDW  t, a; \
	RORW  $(32-s), a; \
	ADDW  b, a

#define F2(a, b, c, d, t, x, p, k, s, T) \
	MOVWU (k*4)(p), x; \
	BICW  d, c, t; \
	ADDW  $T, a; \
	ADDW  x, a; \
	ADDW  t, a; \
	ANDW  b, d, t; \
	ADDW  t, a; \
	RORW  $(32-s), a; \
	ADDW  b, a

#define F3(a, b, c, d, t, x, p, k, s, T) \
	MOVWU (k*4)(p), x; \
	EORW  c, d, t; \
	ADDW  $T, a; \
	ADDW  x, a; \
	EORW  b, t; \
	ADDW  t, a; \
	RORW  $(32-s), a; \
	ADDW  b, a

#define F4(a, b, c, d, t, x, p, k, s, T) \
	MOVWU (k*4)(p), x; \
	ORNW  d, b, t; \
	ADDW  $T, a; \
	ADDW  x, a; \
	EORW  c, t; \
	ADDW  t, a; \
	RORW  $(32-s), a; \
	ADDW  b, a

#define STEP1(a, b, c, d, e, f, g, h, k, s, T) \
	F1(a, b, c, d, R8, R9, R1, k, s, T); \
	F1(e, f, g, h, R14, R15, R3, k, s, T)

#define STEP2(a, b, c, d, e, f, g, h, k, s, T) \
	F2(a, b, c, d, R8, R9, R1, k, s, T); \
	F2(e, f, g, h, R14, R15, R3, k, s, T)

#define STEP3(a, b, c, d, e, f, g, h, k, s, T) \
	F3(a, b, c, d, R8, R9, R1, k, s, T); \
	F3(e, f, g, h, R14, R15, R3, k, s, T)

#define STEP4(a, b, c, d, e, f, g, h, k, s, T) \
	F4(a, b, c, d, R8, R9, R1, k, s, T); \
	F4(e, f, g, h, R14, R15, R3, k, s, T)

// func md5Block2(sa *[4]uint32, pa *byte, sb *[4]uint32, pb *byte, n int)
TEXT ·md5Block2(SB), NOSPLIT, $0-40
	MOVD sa+0(FP), R0
	MOVD pa+8(FP), R1
	MOVD sb+16(FP), R2
	MOVD pb+24(FP), R3
	MOVD n+32(FP), R19

	LDPW (0*8)(R0), (R4, R5)
	LDPW (1*8)(R0), (R6, R7)
	LDPW (0*8)(R2), (R10, R11)
	LDPW (1*8)(R2), (R12, R13)

loop:
	MOVW R4, R20
	MOVW R5, R21
	MOVW R6, R22
	MOVW R7, R23
	MOVW R10, R24
	MOVW R11, R25
	MOVW R12, R16
	MOVW R13, R17

	STEP1(R4, R5, R6, R7, R10, R11, R12, R13,  0,  7, 0xd76aa478)
	STEP1(R7, R4, R5, R6, R13, R10, R11, R12,  1, 12, 0xe8c7b756)
	STEP1(R6, R7, R4, R5, R12, R13, R10, R11,  2, 17, 0x242070db)
	STEP1(R5, R6, R7, R4, R11, R12, R13, R10,  3, 22, 0xc1bdceee)
	STEP1(R4, R5, R6, R7, R10, R11, R12, R13,  4,  7, 0xf57c0faf)
	STEP1(R7, R4, R5, R6, R13, R10, R11, R12,  5, 12, 0x4787c62a)
	STEP1(R6, R7, R4, R5, R12, R13, R10, R11,  6, 17, 0xa8304613)
	STEP1(R5, R6, R7, R4, R11, R12, R13, R10,  7, 22, 0xfd469501)
	STEP1(R4, R5, R6, R7, R10, R11, R12, R13,  8,  7, 0x698098d8)
	STEP1(R7, R4, R5, R6, R13, R10, R11, R12,  9, 12, 0x8b44f7af)
	STEP1(R6, R7, R4, R5, R12, R13, R10, R11, 10, 17, 0xffff5bb1)
	STEP1(R5, R6, R7, R4, R11, R12, R13, R10, 11, 22, 0x895cd7be)
	STEP1(R4, R5, R6, R7, R10, R11, R12, R13, 12,  7, 0x6b901122)
	STEP1(R7, R4, R5, R6, R13, R10, R11, R12, 13, 12, 0xfd987193)
	STEP1(R6, R7, R4, R5, R12, R13, R10, R11, 14, 17, 0xa679438e)
	STEP1(R5, R6, R7, R4, R11, R12, R13, R10, 15, 22, 0x49b40821)

	STEP2(R4, R5, R6, R7, R10, R11, R12, R13,  1,  5, 0xf61e2562)
	STEP2(R7, R4, R5, R6, R13, R10, R11, R12,  6,  9, 0xc040b340)
	STEP2(R6, R7, R4, R5, R12, R13, R10, R11, 11, 14, 0x265e5a51)
	STEP2(R5, R6, R7, R4, R11, R12, R13, R10,  0, 20, 0xe9b6c7aa)
	STEP2(R4, R5, R6, R7, R10, R11, R12, R13,  5,  5, 0xd62f105d)
	STEP2(R7, R4, R5, R6, R13, R10, R11, R12, 10,  9, 0x02441453)
	STEP2(R6, R7, R4, R5, R12, R13, R10, R11, 15, 14, 0xd8a1e681)
	STEP2(R5, R6, R7, R4, R11, R12, R13, R10,  4, 20, 0xe7d3fbc8)
	STEP2(R4, R5, R6, R7, R10, R11, R12, R13,  9,  5, 0x21e1cde6)
	STEP2(R7, R4, R5, R6, R13, R10, R11, R12, 14,  9, 0xc33707d6)
	STEP2(R6, R7, R4, R5, R12, R13, R10, R11,  3, 14, 0xf4d50d87)
	STEP2(R5, R6, R7, R4, R11, R12, R13, R10,  8, 20, 0x455a14ed)
	STEP2(R4, R5, R6, R7, R10, R11, R12, R13, 13,  5, 0xa9e3e905)
	STEP2(R7, R4, R5, R6, R13, R10, R11, R12,  2,  9, 0xfcefa3f8)
	STEP2(R6, R7, R4, R5, R12, R13, R10, R11,  7, 14, 0x676f02d9)
	STEP2(R5, R6, R7, R4, R11, R12, R13, R10, 12, 20, 0x8d2a4c8a)

	STEP3(R4, R5, R6, R7, R10, R11, R12, R13,  5,  4, 0xfffa3942)
	STEP3(R7, R4, R5, R6, R13, R10, R11, R12,  8, 11, 0x8771f681)
	STEP3(R6, R7, R4, R5, R12, R13, R10, R11, 11, 16, 0x6d9d6122)
	STEP3(R5, R6, R7, R4, R11, R12, R13, R10, 14, 23, 0xfde5380c)
	STEP3(R4, R5, R6, R7, R10, R11, R12, R13,  1,  4, 0xa4beea44)
	STEP3(R7, R4, R5, R6, R13, R10, R11, R12,  4, 11, 0x4bdecfa9)
	STEP3(R6, R7, R4, R5, R12, R13, R10, R11,  7, 16, 0xf6bb4b60)
	STEP3(R5, R6, R7, R4, R11, R12, R13, R10, 10, 23, 0xbebfbc70)
	STEP3(R4, R5, R6, R7, R10, R11, R12, R13, 13,  4, 0x289b7ec6)
	STEP3(R7, R4, R5, R6, R13, R10, R11, R12,  0, 11, 0xeaa127fa)
	STEP3(R6, R7, R4, R5, R12, R13, R10, R11,  3, 16, 0xd4ef3085)
	STEP3(R5, R6, R7, R4, R11, R12, R13, R10,  6, 23, 0x04881d05)
	STEP3(R4, R5, R6, R7, R10, R11, R12, R13,  9,  4, 0xd9d4d039)
	STEP3(R7, R4, R5, R6, R13, R10, R11, R12, 12, 11, 0xe6db99e5)
	STEP3(R6, R7, R4, R5, R12, R13, R10, R11, 15, 16, 0x1fa27cf8)
	STEP3(R5, R6, R7, R4, R11, R12, R13, R10,  2, 23, 0xc4ac5665)

	STEP4(R4, R5, R6, R7, R10, R11, R12, R13,  0,  6, 0xf4292244)
	STEP4(R7, R4, R5, R6, R13, R10, R11, R12,  7, 10, 0x432aff97)
	STEP4(R6, R7, R4, R5, R12, R13, R10, R11, 14, 15, 0xab9423a7)
	STEP4(R5, R6, R7, R4, R11, R12, R13, R10,  5, 21, 0xfc93a039)
	STEP4(R4, R5, R6, R7, R10, R11, R12, R13, 12,  6, 0x655b59c3)
	STEP4(R7, R4, R5, R6, R13, R10, R11, R12,  3, 10, 0x8f0ccc92)
	STEP4(R6, R7, R4, R5, R12, R13, R10, R11, 10, 15, 0xffeff47d)
	STEP4(R5, R6, R7, R4, R11, R12, R13, R10,  1, 21, 0x85845dd1)
	STEP4(R4, R5, R6, R7, R10, R11, R12, R13,  8,  6, 0x6fa87e4f)
	STEP4(R7, R4, R5, R6, R13, R10, R11, R12, 15, 10, 0xfe2ce6e0)
	STEP4(R6, R7, R4, R5, R12, R13, R10, R11,  6, 15, 0xa3014314)
	STEP4(R5, R6, R7, R4, R11, R12, R13, R10, 13, 21, 0x4e0811a1)
	STEP4(R4, R5, R6, R7, R10, R11, R12, R13,  4,  6, 0xf7537e82)
	STEP4(R7, R4, R5, R6, R13, R10, R11, R12, 11, 10, 0xbd3af235)
	STEP4(R6, R7, R4, R5, R12, R13, R10, R11,  2, 15, 0x2ad7d2bb)
	STEP4(R5, R6, R7, R4, R11, R12, R13, R10,  9, 21, 0xeb86d391)

	ADDW R20, R4
	ADDW R21, R5
	ADDW R22, R6
	ADDW R23, R7
	ADDW R24, R10
	ADDW R25, R11
	ADDW R16, R12
	ADDW R17, R13

	ADD  $64, R1
	ADD  $64, R3
	SUBS $1, R19
	BNE  loop

	STPW (R4, R5), (0*8)(R0)
	STPW (R6, R7), (1*8)(R0)
	STPW (R10, R11), (0*8)(R2)
	STPW (R12, R13), (1*8)(R2)

	RET

// func md5Block1Lane(s *[4]uint32, p *byte, n int)
//
// One stream alone: lane A of md5Block2 without lane B. A core with two
// integer pipelines, a Cortex-A72 for one, has nothing to spare for a
// second lane whose result nobody reads.
TEXT ·md5Block1Lane(SB), NOSPLIT, $0-24
	MOVD s+0(FP), R0
	MOVD p+8(FP), R1
	MOVD n+16(FP), R19

	LDPW (0*8)(R0), (R4, R5)
	LDPW (1*8)(R0), (R6, R7)

one:
	MOVW R4, R20
	MOVW R5, R21
	MOVW R6, R22
	MOVW R7, R23


	F1(R4, R5, R6, R7, R8, R9, R1,  0,  7, 0xd76aa478)
	F1(R7, R4, R5, R6, R8, R9, R1,  1, 12, 0xe8c7b756)
	F1(R6, R7, R4, R5, R8, R9, R1,  2, 17, 0x242070db)
	F1(R5, R6, R7, R4, R8, R9, R1,  3, 22, 0xc1bdceee)
	F1(R4, R5, R6, R7, R8, R9, R1,  4,  7, 0xf57c0faf)
	F1(R7, R4, R5, R6, R8, R9, R1,  5, 12, 0x4787c62a)
	F1(R6, R7, R4, R5, R8, R9, R1,  6, 17, 0xa8304613)
	F1(R5, R6, R7, R4, R8, R9, R1,  7, 22, 0xfd469501)
	F1(R4, R5, R6, R7, R8, R9, R1,  8,  7, 0x698098d8)
	F1(R7, R4, R5, R6, R8, R9, R1,  9, 12, 0x8b44f7af)
	F1(R6, R7, R4, R5, R8, R9, R1, 10, 17, 0xffff5bb1)
	F1(R5, R6, R7, R4, R8, R9, R1, 11, 22, 0x895cd7be)
	F1(R4, R5, R6, R7, R8, R9, R1, 12,  7, 0x6b901122)
	F1(R7, R4, R5, R6, R8, R9, R1, 13, 12, 0xfd987193)
	F1(R6, R7, R4, R5, R8, R9, R1, 14, 17, 0xa679438e)
	F1(R5, R6, R7, R4, R8, R9, R1, 15, 22, 0x49b40821)

	F2(R4, R5, R6, R7, R8, R9, R1,  1,  5, 0xf61e2562)
	F2(R7, R4, R5, R6, R8, R9, R1,  6,  9, 0xc040b340)
	F2(R6, R7, R4, R5, R8, R9, R1, 11, 14, 0x265e5a51)
	F2(R5, R6, R7, R4, R8, R9, R1,  0, 20, 0xe9b6c7aa)
	F2(R4, R5, R6, R7, R8, R9, R1,  5,  5, 0xd62f105d)
	F2(R7, R4, R5, R6, R8, R9, R1, 10,  9, 0x02441453)
	F2(R6, R7, R4, R5, R8, R9, R1, 15, 14, 0xd8a1e681)
	F2(R5, R6, R7, R4, R8, R9, R1,  4, 20, 0xe7d3fbc8)
	F2(R4, R5, R6, R7, R8, R9, R1,  9,  5, 0x21e1cde6)
	F2(R7, R4, R5, R6, R8, R9, R1, 14,  9, 0xc33707d6)
	F2(R6, R7, R4, R5, R8, R9, R1,  3, 14, 0xf4d50d87)
	F2(R5, R6, R7, R4, R8, R9, R1,  8, 20, 0x455a14ed)
	F2(R4, R5, R6, R7, R8, R9, R1, 13,  5, 0xa9e3e905)
	F2(R7, R4, R5, R6, R8, R9, R1,  2,  9, 0xfcefa3f8)
	F2(R6, R7, R4, R5, R8, R9, R1,  7, 14, 0x676f02d9)
	F2(R5, R6, R7, R4, R8, R9, R1, 12, 20, 0x8d2a4c8a)

	F3(R4, R5, R6, R7, R8, R9, R1,  5,  4, 0xfffa3942)
	F3(R7, R4, R5, R6, R8, R9, R1,  8, 11, 0x8771f681)
	F3(R6, R7, R4, R5, R8, R9, R1, 11, 16, 0x6d9d6122)
	F3(R5, R6, R7, R4, R8, R9, R1, 14, 23, 0xfde5380c)
	F3(R4, R5, R6, R7, R8, R9, R1,  1,  4, 0xa4beea44)
	F3(R7, R4, R5, R6, R8, R9, R1,  4, 11, 0x4bdecfa9)
	F3(R6, R7, R4, R5, R8, R9, R1,  7, 16, 0xf6bb4b60)
	F3(R5, R6, R7, R4, R8, R9, R1, 10, 23, 0xbebfbc70)
	F3(R4, R5, R6, R7, R8, R9, R1, 13,  4, 0x289b7ec6)
	F3(R7, R4, R5, R6, R8, R9, R1,  0, 11, 0xeaa127fa)
	F3(R6, R7, R4, R5, R8, R9, R1,  3, 16, 0xd4ef3085)
	F3(R5, R6, R7, R4, R8, R9, R1,  6, 23, 0x04881d05)
	F3(R4, R5, R6, R7, R8, R9, R1,  9,  4, 0xd9d4d039)
	F3(R7, R4, R5, R6, R8, R9, R1, 12, 11, 0xe6db99e5)
	F3(R6, R7, R4, R5, R8, R9, R1, 15, 16, 0x1fa27cf8)
	F3(R5, R6, R7, R4, R8, R9, R1,  2, 23, 0xc4ac5665)

	F4(R4, R5, R6, R7, R8, R9, R1,  0,  6, 0xf4292244)
	F4(R7, R4, R5, R6, R8, R9, R1,  7, 10, 0x432aff97)
	F4(R6, R7, R4, R5, R8, R9, R1, 14, 15, 0xab9423a7)
	F4(R5, R6, R7, R4, R8, R9, R1,  5, 21, 0xfc93a039)
	F4(R4, R5, R6, R7, R8, R9, R1, 12,  6, 0x655b59c3)
	F4(R7, R4, R5, R6, R8, R9, R1,  3, 10, 0x8f0ccc92)
	F4(R6, R7, R4, R5, R8, R9, R1, 10, 15, 0xffeff47d)
	F4(R5, R6, R7, R4, R8, R9, R1,  1, 21, 0x85845dd1)
	F4(R4, R5, R6, R7, R8, R9, R1,  8,  6, 0x6fa87e4f)
	F4(R7, R4, R5, R6, R8, R9, R1, 15, 10, 0xfe2ce6e0)
	F4(R6, R7, R4, R5, R8, R9, R1,  6, 15, 0xa3014314)
	F4(R5, R6, R7, R4, R8, R9, R1, 13, 21, 0x4e0811a1)
	F4(R4, R5, R6, R7, R8, R9, R1,  4,  6, 0xf7537e82)
	F4(R7, R4, R5, R6, R8, R9, R1, 11, 10, 0xbd3af235)
	F4(R6, R7, R4, R5, R8, R9, R1,  2, 15, 0x2ad7d2bb)
	F4(R5, R6, R7, R4, R8, R9, R1,  9, 21, 0xeb86d391)

	ADDW R20, R4
	ADDW R21, R5
	ADDW R22, R6
	ADDW R23, R7

	ADD  $64, R1
	SUBS $1, R19
	BNE  one

	STPW (R4, R5), (0*8)(R0)
	STPW (R6, R7), (1*8)(R0)

	RET
