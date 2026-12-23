#include "textflag.h"

// The block rule is the one in kernel_amd64.s, on 16-byte blocks.

// func yencBlocksNEON(dst, src *byte, blocks int) (done, nDst, nCR int)
TEXT ·yencBlocksNEON(SB), NOSPLIT, $0-48
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD blocks+16(FP), R2
	MOVD R0, R12
	MOVD R2, R13
	SUB $1, R1, R3
	SUB $2, R1, R4
	MOVD $·yencCompact(SB), R9
	MOVD $·yencKept(SB), R10
	MOVD $·yencBits(SB), R11
	VLD1 (R11), [V23.B16]

	MOVD $0x3d, R5
	VDUP R5, V16.B16 // '='
	MOVD $0x0d, R5
	VDUP R5, V17.B16 // CR
	MOVD $0x0a, R5
	VDUP R5, V18.B16 // LF
	MOVD $0x2e, R5
	VDUP R5, V19.B16 // '.'
	MOVD $0x79, R5
	VDUP R5, V20.B16 // 'y'
	MOVD $42, R5
	VDUP R5, V21.B16
	MOVD $64, R5
	VDUP R5, V22.B16
	MOVD $8, R5
	VDUP R5, V24.B16
	VEOR V25.B16, V25.B16, V25.B16 // CRs, a count per byte lane

loop:
	VLD1.P 16(R1), [V0.B16]        // V
	VLD1.P 16(R3), [V1.B16]        // P1
	VLD1.P 16(R4), [V2.B16]        // P2
	VCMEQ V16.B16, V0.B16, V3.B16  // V is '='
	VCMEQ V17.B16, V0.B16, V4.B16  // V is CR
	VCMEQ V18.B16, V0.B16, V5.B16  // V is LF
	VCMEQ V16.B16, V1.B16, V6.B16  // P1 is '='
	VCMEQ V17.B16, V1.B16, V7.B16  // P1 is CR
	VCMEQ V18.B16, V1.B16, V1.B16  // P1 is LF
	VORR V3.B16, V4.B16, V3.B16
	VORR V3.B16, V5.B16, V3.B16    // rm
	VEOR V7.B16, V5.B16, V7.B16    // P1 is CR xor V is LF
	VAND V6.B16, V3.B16, V8.B16    // P1 is '=' and V in rm
	VORR V7.B16, V8.B16, V7.B16
	VCMEQ V19.B16, V0.B16, V8.B16  // V is '.'
	VAND V1.B16, V8.B16, V8.B16    // after LF
	VORR V7.B16, V8.B16, V7.B16
	VCMEQ V18.B16, V2.B16, V2.B16  // P2 is LF
	VCMEQ V20.B16, V0.B16, V8.B16  // V is 'y'
	VAND V2.B16, V8.B16, V8.B16
	VAND V6.B16, V8.B16, V8.B16    // "=y" at the start of a line
	VORR V7.B16, V8.B16, V7.B16
	VSHRN $4, V7.H8, V8.B8
	FMOVD F8, R5
	CBNZ R5, done

	VAND V6.B16, V22.B16, V6.B16   // 64 where the byte is escaped
	VSUB V21.B16, V0.B16, V0.B16
	VSUB V6.B16, V0.B16, V0.B16    // decoded
	VSUB V4.B16, V25.B16, V25.B16  // one more CR in each lane that has one

	// A 16-bit mask of the rm bytes.
	VAND V3.B16, V23.B16, V3.B16
	VEXT $8, V3.B16, V3.B16, V8.B16
	VZIP1 V8.B16, V3.B16, V3.B16
	VADDV V3.H8, V3
	FMOVD F3, R5
	CBNZ R5, compact

	VST1 [V0.B16], (R0)
	ADD $16, R0

next:
	SUBS $1, R2, R2
	BNE loop
	B done

compact:
	// Two groups of eight bytes, each shuffled to drop its rm bytes and
	// stored where the group before it ended.
	AND $0xff, R5, R6
	LSR $8, R5, R7
	FMOVD (R9)(R6<<3), F4
	FMOVD (R9)(R7<<3), F5
	VADD V24.B16, V5.B16, V5.B16
	VTBL V4.B16, [V0.B16], V4.B16
	VTBL V5.B16, [V0.B16], V5.B16
	FMOVD F4, (R0)
	MOVBU (R10)(R6), R8
	ADD R8, R0
	FMOVD F5, (R0)
	MOVBU (R10)(R7), R8
	ADD R8, R0
	B next

done:
	SUB R2, R13, R13
	MOVD R13, done+24(FP)
	SUB R12, R0, R0
	MOVD R0, nDst+32(FP)
	VUADDLV V25.B16, V25
	FMOVD F25, R5
	MOVD R5, nCR+40(FP)
	RET
