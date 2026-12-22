#include "textflag.h"

// func mulAddNEON(dst, src *byte, n int, t *tables)
//
// Split 4-bit tables with TBL. LD2 separates the low and high bytes of 16
// words on load and ST2 interleaves them again on store. The tables are the
// first 128 bytes of t: the low bytes of c*(nibble<<4k) for k = 0..3, then
// the high bytes.
TEXT ·mulAddNEON(SB), NOSPLIT, $0-32
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD n+16(FP), R2
	MOVD t+24(FP), R3

	VLD1.P 64(R3), [V16.B16, V17.B16, V18.B16, V19.B16]
	VLD1   (R3), [V20.B16, V21.B16, V22.B16, V23.B16]
	VMOVI  $15, V31.B16

loop:
	VLD2.P 32(R1), [V0.B16, V1.B16] // V0: low bytes, V1: high bytes
	VLD2   (R0), [V2.B16, V3.B16]

	VAND  V31.B16, V0.B16, V4.B16 // nibble 0
	VUSHR $4, V0.B16, V5.B16      // nibble 1
	VAND  V31.B16, V1.B16, V6.B16 // nibble 2
	VUSHR $4, V1.B16, V7.B16      // nibble 3

	VTBL V4.B16, [V16.B16], V24.B16
	VTBL V4.B16, [V20.B16], V25.B16
	VTBL V5.B16, [V17.B16], V26.B16
	VTBL V5.B16, [V21.B16], V27.B16
	VTBL V6.B16, [V18.B16], V28.B16
	VTBL V6.B16, [V22.B16], V29.B16
	VTBL V7.B16, [V19.B16], V4.B16
	VTBL V7.B16, [V23.B16], V5.B16

	VEOR V24.B16, V26.B16, V24.B16
	VEOR V25.B16, V27.B16, V25.B16
	VEOR V28.B16, V4.B16, V28.B16
	VEOR V29.B16, V5.B16, V29.B16
	VEOR V24.B16, V28.B16, V24.B16
	VEOR V25.B16, V29.B16, V25.B16
	VEOR V24.B16, V2.B16, V2.B16
	VEOR V25.B16, V3.B16, V3.B16

	VST2.P [V2.B16, V3.B16], 32(R0)

	SUBS $32, R2, R2
	BNE  loop

	RET
