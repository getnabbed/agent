#include "textflag.h"

// The block rule, for V = the block, P1 and P2 = the same bytes one and
// two positions earlier:
//
//	rm   = V is '=', CR or LF          (bytes that produce no output)
//	stop = P1 is '=' and V is in rm    ("==", or an escape before a line end)
//	     | P1 is CR xor V is LF        (CR or LF outside a CRLF pair)
//	     | P1 is LF and V is '.'       (stuffed dot, or the end of the article)
//	     | P2 is LF, P1 is '=', V is 'y' (control line)
//	out  = V - 42, and a further - 64 where P1 is '='
//
// out is written without its rm bytes. A block with a stop bit is written
// up to the first one, and the kernel returns.

// LANE drops the bytes in the low 16 bits of AX from the 16 bytes in X and
// stores what is left at DI, which it advances. R8 holds yencCompact and
// R12 yencJoin.
#define LANE(X) \
	MOVBLZX AX, R10 \
	MOVL AX, R11 \
	SHRL $8, R11 \
	MOVBLZX R11, R11 \
	VMOVQ (R8)(R10*8), X2 \
	VPINSRQ $1, 2048(R8)(R11*8), X2, X2 \
	VPSHUFB X2, X, X3 \
	POPCNTL R10, R10 \
	SHLQ $4, R10 \
	VPSHUFB (R12)(R10*1), X3, X3 \
	VMOVDQU X3, (DI) \
	MOVWLZX AX, R11 \
	POPCNTL R11, R11 \
	ADDQ $16, DI \
	SUBQ R11, DI

// func yencBlocksAVX2(dst, src *byte, blocks int) (nSrc, nDst, nCR int)
TEXT ·yencBlocksAVX2(SB), NOSPLIT, $0-48
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ blocks+16(FP), DX
	MOVQ DI, R13
	XORQ R9, R9
	LEAQ ·yencCompact(SB), R8
	LEAQ ·yencJoin(SB), R12

	MOVL $0x3d, AX
	VMOVD AX, X8
	VPBROADCASTB X8, Y8   // '='
	MOVL $0x0d, AX
	VMOVD AX, X9
	VPBROADCASTB X9, Y9   // CR
	MOVL $0x0a, AX
	VMOVD AX, X10
	VPBROADCASTB X10, Y10 // LF
	MOVL $0x2e, AX
	VMOVD AX, X11
	VPBROADCASTB X11, Y11 // '.'
	MOVL $0x79, AX
	VMOVD AX, X12
	VPBROADCASTB X12, Y12 // 'y'
	MOVL $42, AX
	VMOVD AX, X13
	VPBROADCASTB X13, Y13
	MOVL $64, AX
	VMOVD AX, X14
	VPBROADCASTB X14, Y14

loop:
	VMOVDQU (SI), Y0      // V
	VMOVDQU -1(SI), Y1    // P1
	VPCMPEQB Y8, Y0, Y2   // V is '='
	VPCMPEQB Y9, Y0, Y3   // V is CR
	VPCMPEQB Y10, Y0, Y4  // V is LF
	VPCMPEQB Y8, Y1, Y5   // P1 is '='
	VPCMPEQB Y9, Y1, Y6   // P1 is CR
	VPCMPEQB Y10, Y1, Y1  // P1 is LF
	VPOR Y2, Y3, Y2
	VPOR Y2, Y4, Y2       // rm
	VPXOR Y6, Y4, Y6      // P1 is CR xor V is LF
	VPAND Y5, Y2, Y7      // P1 is '=' and V in rm
	VPOR Y6, Y7, Y6
	VPCMPEQB Y11, Y0, Y7  // V is '.'
	VPAND Y1, Y7, Y7      // after LF
	VPOR Y6, Y7, Y6
	VMOVDQU -2(SI), Y7    // P2
	VPCMPEQB Y10, Y7, Y7  // P2 is LF
	VPCMPEQB Y12, Y0, Y1  // V is 'y'
	VPAND Y7, Y1, Y7
	VPAND Y7, Y5, Y7      // "=y" at the start of a line
	VPOR Y6, Y7, Y6       // stop
	VPAND Y5, Y14, Y5     // 64 where the byte is escaped
	VPSUBB Y13, Y0, Y0
	VPSUBB Y5, Y0, Y0     // decoded
	VPMOVMSKB Y2, AX
	VPMOVMSKB Y3, BX
	VPTEST Y6, Y6
	JNZ stop

	POPCNTL BX, BX
	ADDQ BX, R9
	LANE(X0)
	VEXTRACTI128 $1, Y0, X1
	SHRL $16, AX
	LANE(X1)
	ADDQ $32, SI
	DECQ DX
	JNZ loop
	JMP done

stop:
	// Take the bytes before the first stop bit: the rest of the block
	// counts as dropped.
	VPMOVMSKB Y6, R10
	BSFL R10, CX
	JZ done
	TESTL CX, CX
	JZ done
	MOVL $-1, R11
	SHLL CX, R11
	ORL R11, AX
	NOTL R11
	ANDL R11, BX
	POPCNTL BX, BX
	ADDQ BX, R9
	LANE(X0)
	VEXTRACTI128 $1, Y0, X1
	SHRL $16, AX
	LANE(X1)
	ADDQ CX, SI

done:
	VZEROUPPER
	SUBQ src+8(FP), SI
	MOVQ SI, nSrc+24(FP)
	SUBQ R13, DI
	MOVQ DI, nDst+32(FP)
	MOVQ R9, nCR+40(FP)
	RET

// LANESSE is LANE without VEX encodings. It leaves the result in X3.
#define LANESSE \
	MOVBLZX AX, R10 \
	MOVL AX, R11 \
	SHRL $8, R11 \
	MOVBLZX R11, R11 \
	MOVQ (R8)(R10*8), X2 \
	MOVHPS 2048(R8)(R11*8), X2 \
	MOVO X0, X3 \
	PSHUFB X2, X3 \
	POPCNTL R10, R10 \
	SHLQ $4, R10 \
	MOVOU (R12)(R10*1), X2 \
	PSHUFB X2, X3 \
	MOVOU X3, (DI) \
	MOVWLZX AX, R11 \
	POPCNTL R11, R11 \
	ADDQ $16, DI \
	SUBQ R11, DI

// func yencBlocksSSE4(dst, src *byte, blocks int) (nSrc, nDst, nCR int)
TEXT ·yencBlocksSSE4(SB), NOSPLIT, $0-48
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ blocks+16(FP), DX
	MOVQ DI, R13
	XORQ R9, R9
	LEAQ ·yencCompact(SB), R8
	LEAQ ·yencJoin(SB), R12

	PXOR X15, X15
	MOVL $0x3d, AX
	MOVD AX, X8
	PSHUFB X15, X8  // '='
	MOVL $0x0d, AX
	MOVD AX, X9
	PSHUFB X15, X9  // CR
	MOVL $0x0a, AX
	MOVD AX, X10
	PSHUFB X15, X10 // LF
	MOVL $0x2e, AX
	MOVD AX, X11
	PSHUFB X15, X11 // '.'
	MOVL $0x79, AX
	MOVD AX, X12
	PSHUFB X15, X12 // 'y'
	MOVL $42, AX
	MOVD AX, X13
	PSHUFB X15, X13
	MOVL $64, AX
	MOVD AX, X14
	PSHUFB X15, X14

loop16:
	MOVOU (SI), X0   // V
	MOVOU -1(SI), X1 // P1
	MOVO X0, X2
	PCMPEQB X8, X2   // V is '='
	MOVO X0, X3
	PCMPEQB X9, X3   // V is CR
	MOVO X0, X4
	PCMPEQB X10, X4  // V is LF
	MOVO X1, X5
	PCMPEQB X8, X5   // P1 is '='
	MOVO X1, X6
	PCMPEQB X9, X6   // P1 is CR
	PCMPEQB X10, X1  // P1 is LF
	POR X3, X2
	POR X4, X2       // rm
	PXOR X4, X6      // P1 is CR xor V is LF
	MOVO X5, X7
	PAND X2, X7      // P1 is '=' and V in rm
	POR X7, X6
	MOVO X0, X7
	PCMPEQB X11, X7  // V is '.'
	PAND X1, X7      // after LF
	POR X7, X6
	MOVOU -2(SI), X7 // P2
	PCMPEQB X10, X7  // P2 is LF
	MOVO X0, X1
	PCMPEQB X12, X1  // V is 'y'
	PAND X7, X1
	PAND X5, X1      // "=y" at the start of a line
	POR X1, X6       // stop
	PAND X14, X5     // 64 where the byte is escaped
	PSUBB X13, X0
	PSUBB X5, X0     // decoded
	PMOVMSKB X2, AX
	PMOVMSKB X3, BX
	PMOVMSKB X6, R10
	TESTL R10, R10
	JNZ stop16

	POPCNTL BX, BX
	ADDQ BX, R9
	LANESSE
	ADDQ $16, SI
	DECQ DX
	JNZ loop16
	JMP done16

stop16:
	BSFL R10, CX
	TESTL CX, CX
	JZ done16
	MOVL $-1, R11
	SHLL CX, R11
	ORL R11, AX
	NOTL R11
	ANDL R11, BX
	POPCNTL BX, BX
	ADDQ BX, R9
	LANESSE
	ADDQ CX, SI

done16:
	SUBQ src+8(FP), SI
	MOVQ SI, nSrc+24(FP)
	SUBQ R13, DI
	MOVQ DI, nDst+32(FP)
	MOVQ R9, nCR+40(FP)
	RET
