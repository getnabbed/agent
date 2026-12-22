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
// A block with any stop bit is left to the caller. Otherwise out is
// written without its rm bytes.

// func yencBlocksAVX2(dst, src *byte, blocks int) (done, nDst, nCR int)
TEXT ·yencBlocksAVX2(SB), NOSPLIT, $0-48
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ blocks+16(FP), CX
	MOVQ DI, R13
	XORQ R9, R9
	LEAQ ·yencCompact(SB), R8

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
	VPOR Y6, Y7, Y6
	VPTEST Y6, Y6
	JNZ done

	VPAND Y5, Y14, Y5     // 64 where the byte is escaped
	VPSUBB Y13, Y0, Y0
	VPSUBB Y5, Y0, Y0     // decoded
	VPMOVMSKB Y3, BX
	VPMOVMSKB Y2, AX
	POPCNTL BX, BX
	ADDQ BX, R9
	TESTL AX, AX
	JNZ compact

	VMOVDQU Y0, (DI)
	ADDQ $32, DI

next:
	ADDQ $32, SI
	DECQ CX
	JNZ loop
	JMP done

compact:
	// Four groups of eight bytes, each shuffled to drop its rm bytes and
	// stored where the group before it ended.
	VEXTRACTI128 $1, Y0, X1
	MOVBLZX AX, BX
	VMOVQ (R8)(BX*8), X2
	VPSHUFB X2, X0, X3
	VMOVQ X3, (DI)
	POPCNTL BX, R10

	VPSRLDQ $8, X0, X0
	MOVL AX, BX
	SHRL $8, BX
	MOVBLZX BX, BX
	VMOVQ (R8)(BX*8), X2
	VPSHUFB X2, X0, X3
	MOVQ DI, R11
	SUBQ R10, R11
	VMOVQ X3, 8(R11)
	POPCNTL BX, BX
	ADDQ BX, R10

	MOVL AX, BX
	SHRL $16, BX
	MOVBLZX BX, BX
	VMOVQ (R8)(BX*8), X2
	VPSHUFB X2, X1, X3
	MOVQ DI, R11
	SUBQ R10, R11
	VMOVQ X3, 16(R11)
	POPCNTL BX, BX
	ADDQ BX, R10

	VPSRLDQ $8, X1, X1
	SHRL $24, AX
	VMOVQ (R8)(AX*8), X2
	VPSHUFB X2, X1, X3
	MOVQ DI, R11
	SUBQ R10, R11
	VMOVQ X3, 24(R11)
	POPCNTL AX, AX
	ADDQ AX, R10

	ADDQ $32, DI
	SUBQ R10, DI
	JMP next

done:
	VZEROUPPER
	MOVQ blocks+16(FP), AX
	SUBQ CX, AX
	MOVQ AX, done+24(FP)
	SUBQ R13, DI
	MOVQ DI, nDst+32(FP)
	MOVQ R9, nCR+40(FP)
	RET
