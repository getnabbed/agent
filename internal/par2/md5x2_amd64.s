#include "textflag.h"

// Two MD5 streams side by side. MD5 is a chain: each of its 64 steps needs
// the one before, so one stream leaves most of a modern core idle. Two
// independent streams interleaved fill it, and cost little more than one.
// Verification hashes every byte twice (the file's MD5 and its slice's), so
// this halves its work.
//
// The steps are RFC 1321's, each written so that as little as possible
// waits on the previous step's result: the message word and constant are
// added first, and the round function is split where that shortens the
// chain (G as two disjoint terms added separately).

// Lane A is AX BX CX DX with R12 as scratch and SI as data; lane B is
// R8 R9 R10 R11 with R13 and DI.

#define F1(a, b, c, d, t, p, k, s, T) \
	MOVL c, t; \
	ADDL (k*4)(p), a; \
	XORL d, t; \
	ADDL $T, a; \
	ANDL b, t; \
	XORL d, t; \
	ADDL t, a; \
	ROLL $s, a; \
	ADDL b, a

#define F2(a, b, c, d, t, p, k, s, T) \
	MOVL d, t; \
	ADDL (k*4)(p), a; \
	NOTL t; \
	ADDL $T, a; \
	ANDL c, t; \
	ADDL t, a; \
	MOVL d, t; \
	ANDL b, t; \
	ADDL t, a; \
	ROLL $s, a; \
	ADDL b, a

#define F3(a, b, c, d, t, p, k, s, T) \
	MOVL c, t; \
	ADDL (k*4)(p), a; \
	XORL d, t; \
	ADDL $T, a; \
	XORL b, t; \
	ADDL t, a; \
	ROLL $s, a; \
	ADDL b, a

#define F4(a, b, c, d, t, p, k, s, T) \
	MOVL d, t; \
	ADDL (k*4)(p), a; \
	NOTL t; \
	ADDL $T, a; \
	ORL  b, t; \
	XORL c, t; \
	ADDL t, a; \
	ROLL $s, a; \
	ADDL b, a

#define STEP1(a, b, c, d, e, f, g, h, k, s, T) \
	F1(a, b, c, d, R12, SI, k, s, T); \
	F1(e, f, g, h, R13, DI, k, s, T)

#define STEP2(a, b, c, d, e, f, g, h, k, s, T) \
	F2(a, b, c, d, R12, SI, k, s, T); \
	F2(e, f, g, h, R13, DI, k, s, T)

#define STEP3(a, b, c, d, e, f, g, h, k, s, T) \
	F3(a, b, c, d, R12, SI, k, s, T); \
	F3(e, f, g, h, R13, DI, k, s, T)

#define STEP4(a, b, c, d, e, f, g, h, k, s, T) \
	F4(a, b, c, d, R12, SI, k, s, T); \
	F4(e, f, g, h, R13, DI, k, s, T)

// func md5Block2(sa *[4]uint32, pa *byte, sb *[4]uint32, pb *byte, n int)
TEXT ·md5Block2(SB), NOSPLIT, $0-40
	MOVQ pa+8(FP), SI
	MOVQ pb+24(FP), DI
	MOVQ n+32(FP), R14

	MOVQ sa+0(FP), R12
	MOVL 0(R12), AX
	MOVL 4(R12), BX
	MOVL 8(R12), CX
	MOVL 12(R12), DX

	MOVQ sb+16(FP), R13
	MOVL 0(R13), R8
	MOVL 4(R13), R9
	MOVL 8(R13), R10
	MOVL 12(R13), R11

loop:
	STEP1(AX, BX, CX, DX, R8, R9, R10, R11,  0,  7, 0xd76aa478)
	STEP1(DX, AX, BX, CX, R11, R8, R9, R10,  1, 12, 0xe8c7b756)
	STEP1(CX, DX, AX, BX, R10, R11, R8, R9,  2, 17, 0x242070db)
	STEP1(BX, CX, DX, AX, R9, R10, R11, R8,  3, 22, 0xc1bdceee)
	STEP1(AX, BX, CX, DX, R8, R9, R10, R11,  4,  7, 0xf57c0faf)
	STEP1(DX, AX, BX, CX, R11, R8, R9, R10,  5, 12, 0x4787c62a)
	STEP1(CX, DX, AX, BX, R10, R11, R8, R9,  6, 17, 0xa8304613)
	STEP1(BX, CX, DX, AX, R9, R10, R11, R8,  7, 22, 0xfd469501)
	STEP1(AX, BX, CX, DX, R8, R9, R10, R11,  8,  7, 0x698098d8)
	STEP1(DX, AX, BX, CX, R11, R8, R9, R10,  9, 12, 0x8b44f7af)
	STEP1(CX, DX, AX, BX, R10, R11, R8, R9, 10, 17, 0xffff5bb1)
	STEP1(BX, CX, DX, AX, R9, R10, R11, R8, 11, 22, 0x895cd7be)
	STEP1(AX, BX, CX, DX, R8, R9, R10, R11, 12,  7, 0x6b901122)
	STEP1(DX, AX, BX, CX, R11, R8, R9, R10, 13, 12, 0xfd987193)
	STEP1(CX, DX, AX, BX, R10, R11, R8, R9, 14, 17, 0xa679438e)
	STEP1(BX, CX, DX, AX, R9, R10, R11, R8, 15, 22, 0x49b40821)

	STEP2(AX, BX, CX, DX, R8, R9, R10, R11,  1,  5, 0xf61e2562)
	STEP2(DX, AX, BX, CX, R11, R8, R9, R10,  6,  9, 0xc040b340)
	STEP2(CX, DX, AX, BX, R10, R11, R8, R9, 11, 14, 0x265e5a51)
	STEP2(BX, CX, DX, AX, R9, R10, R11, R8,  0, 20, 0xe9b6c7aa)
	STEP2(AX, BX, CX, DX, R8, R9, R10, R11,  5,  5, 0xd62f105d)
	STEP2(DX, AX, BX, CX, R11, R8, R9, R10, 10,  9, 0x02441453)
	STEP2(CX, DX, AX, BX, R10, R11, R8, R9, 15, 14, 0xd8a1e681)
	STEP2(BX, CX, DX, AX, R9, R10, R11, R8,  4, 20, 0xe7d3fbc8)
	STEP2(AX, BX, CX, DX, R8, R9, R10, R11,  9,  5, 0x21e1cde6)
	STEP2(DX, AX, BX, CX, R11, R8, R9, R10, 14,  9, 0xc33707d6)
	STEP2(CX, DX, AX, BX, R10, R11, R8, R9,  3, 14, 0xf4d50d87)
	STEP2(BX, CX, DX, AX, R9, R10, R11, R8,  8, 20, 0x455a14ed)
	STEP2(AX, BX, CX, DX, R8, R9, R10, R11, 13,  5, 0xa9e3e905)
	STEP2(DX, AX, BX, CX, R11, R8, R9, R10,  2,  9, 0xfcefa3f8)
	STEP2(CX, DX, AX, BX, R10, R11, R8, R9,  7, 14, 0x676f02d9)
	STEP2(BX, CX, DX, AX, R9, R10, R11, R8, 12, 20, 0x8d2a4c8a)

	STEP3(AX, BX, CX, DX, R8, R9, R10, R11,  5,  4, 0xfffa3942)
	STEP3(DX, AX, BX, CX, R11, R8, R9, R10,  8, 11, 0x8771f681)
	STEP3(CX, DX, AX, BX, R10, R11, R8, R9, 11, 16, 0x6d9d6122)
	STEP3(BX, CX, DX, AX, R9, R10, R11, R8, 14, 23, 0xfde5380c)
	STEP3(AX, BX, CX, DX, R8, R9, R10, R11,  1,  4, 0xa4beea44)
	STEP3(DX, AX, BX, CX, R11, R8, R9, R10,  4, 11, 0x4bdecfa9)
	STEP3(CX, DX, AX, BX, R10, R11, R8, R9,  7, 16, 0xf6bb4b60)
	STEP3(BX, CX, DX, AX, R9, R10, R11, R8, 10, 23, 0xbebfbc70)
	STEP3(AX, BX, CX, DX, R8, R9, R10, R11, 13,  4, 0x289b7ec6)
	STEP3(DX, AX, BX, CX, R11, R8, R9, R10,  0, 11, 0xeaa127fa)
	STEP3(CX, DX, AX, BX, R10, R11, R8, R9,  3, 16, 0xd4ef3085)
	STEP3(BX, CX, DX, AX, R9, R10, R11, R8,  6, 23, 0x04881d05)
	STEP3(AX, BX, CX, DX, R8, R9, R10, R11,  9,  4, 0xd9d4d039)
	STEP3(DX, AX, BX, CX, R11, R8, R9, R10, 12, 11, 0xe6db99e5)
	STEP3(CX, DX, AX, BX, R10, R11, R8, R9, 15, 16, 0x1fa27cf8)
	STEP3(BX, CX, DX, AX, R9, R10, R11, R8,  2, 23, 0xc4ac5665)

	STEP4(AX, BX, CX, DX, R8, R9, R10, R11,  0,  6, 0xf4292244)
	STEP4(DX, AX, BX, CX, R11, R8, R9, R10,  7, 10, 0x432aff97)
	STEP4(CX, DX, AX, BX, R10, R11, R8, R9, 14, 15, 0xab9423a7)
	STEP4(BX, CX, DX, AX, R9, R10, R11, R8,  5, 21, 0xfc93a039)
	STEP4(AX, BX, CX, DX, R8, R9, R10, R11, 12,  6, 0x655b59c3)
	STEP4(DX, AX, BX, CX, R11, R8, R9, R10,  3, 10, 0x8f0ccc92)
	STEP4(CX, DX, AX, BX, R10, R11, R8, R9, 10, 15, 0xffeff47d)
	STEP4(BX, CX, DX, AX, R9, R10, R11, R8,  1, 21, 0x85845dd1)
	STEP4(AX, BX, CX, DX, R8, R9, R10, R11,  8,  6, 0x6fa87e4f)
	STEP4(DX, AX, BX, CX, R11, R8, R9, R10, 15, 10, 0xfe2ce6e0)
	STEP4(CX, DX, AX, BX, R10, R11, R8, R9,  6, 15, 0xa3014314)
	STEP4(BX, CX, DX, AX, R9, R10, R11, R8, 13, 21, 0x4e0811a1)
	STEP4(AX, BX, CX, DX, R8, R9, R10, R11,  4,  6, 0xf7537e82)
	STEP4(DX, AX, BX, CX, R11, R8, R9, R10, 11, 10, 0xbd3af235)
	STEP4(CX, DX, AX, BX, R10, R11, R8, R9,  2, 15, 0x2ad7d2bb)
	STEP4(BX, CX, DX, AX, R9, R10, R11, R8,  9, 21, 0xeb86d391)

	MOVQ sa+0(FP), R12
	ADDL 0(R12), AX
	ADDL 4(R12), BX
	ADDL 8(R12), CX
	ADDL 12(R12), DX
	MOVL AX, 0(R12)
	MOVL BX, 4(R12)
	MOVL CX, 8(R12)
	MOVL DX, 12(R12)

	MOVQ sb+16(FP), R13
	ADDL 0(R13), R8
	ADDL 4(R13), R9
	ADDL 8(R13), R10
	ADDL 12(R13), R11
	MOVL R8, 0(R13)
	MOVL R9, 4(R13)
	MOVL R10, 8(R13)
	MOVL R11, 12(R13)

	ADDQ $64, SI
	ADDQ $64, DI
	DECQ R14
	JNZ  loop

	RET
