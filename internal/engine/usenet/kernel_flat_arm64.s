#include "textflag.h"

// The block rule of kernel_amd64.s on 16-byte blocks, laid out for the
// small ARM cores: a Cortex-A72 has two vector pipelines, takes in three
// operations a cycle and pays about fifteen cycles for a branch it
// guessed wrong.
//
// One block in three holds an '=', a CR or an LF, at random, so a branch
// on that is guessed wrong most of the times it is taken. Every block
// therefore goes the same way: its bytes are decoded, the ones to drop
// are squeezed out of each half with a table lookup, and both halves are
// stored. Nothing in the loop is decided by the data except stopping.
//
// The bytes before each byte come from the compares of the block before,
// kept in registers, and not from two more loads and four more compares.
// The loop is two blocks long so that the registers swap roles and nothing
// has to be moved.

// TEST loads a block into V0 and leaves in R5 whether it may hold
// something the kernel leaves alone. eq, cr and lf receive the compares
// of this block and peq, pcr and plf hold those of the block before. V6
// is left with the bytes that follow an '=', V1 with those that follow an
// LF, and V9 with the bytes to drop.
//
// The test is wider than the rule in one place: it takes any '=' at the
// start of a line for a control line. EXACT settles those.
#define TEST(eq, cr, lf, peq, pcr, plf) \
	VLD1.P 16(R1), [V0.B16]           \
	VCMEQ  V16.B16, V0.B16, eq.B16    \
	VCMEQ  V17.B16, V0.B16, cr.B16    \
	VCMEQ  V18.B16, V0.B16, lf.B16    \
	VCMEQ  V19.B16, V0.B16, V8.B16    \ // '.'
	VEXT   $15, eq.B16, peq.B16, V6.B16 \
	VEXT   $15, cr.B16, pcr.B16, V7.B16 \
	VEXT   $15, lf.B16, plf.B16, V1.B16 \
	VORR   eq.B16, cr.B16, V9.B16     \
	VORR   V9.B16, lf.B16, V9.B16     \
	VEOR   V7.B16, lf.B16, V7.B16     \ // a CR without its LF, or an LF without its CR
	VAND   V6.B16, V9.B16, V10.B16    \ // an escaped '=', CR or LF
	VORR   V8.B16, eq.B16, V8.B16     \
	VAND   V1.B16, V8.B16, V8.B16     \ // a line that starts with '.' or '='
	VORR   V7.B16, V10.B16, V7.B16    \
	VORR   V7.B16, V8.B16, V7.B16     \
	VSHRN  $4, V7.H8, V8.B8           \
	FMOVD  F8, R5

// EXACT follows a TEST that found something and leaves in R5 whether the
// block really is ruled out: a line that starts with '=' is, only if a
// 'y' follows. Where the '=' is the block's last byte the 'y' would be in
// the next block, so that block is ruled out whatever follows.
#define EXACT(eq, cr, lf, peq, pcr, plf) \
	VEXT  $15, cr.B16, pcr.B16, V7.B16 \
	VEOR  V7.B16, lf.B16, V7.B16      \
	VAND  V6.B16, V9.B16, V10.B16     \
	VORR  V7.B16, V10.B16, V7.B16     \
	VCMEQ V19.B16, V0.B16, V8.B16     \
	VAND  V1.B16, V8.B16, V8.B16      \ // a stuffed dot
	VORR  V7.B16, V8.B16, V7.B16      \
	VEXT  $14, lf.B16, plf.B16, V8.B16 \ // two bytes after an LF
	VCMEQ V20.B16, V0.B16, V10.B16    \
	VAND  V8.B16, V10.B16, V10.B16    \
	VAND  V6.B16, V10.B16, V10.B16    \ // "=y" at the start of a line
	VORR  V7.B16, V10.B16, V7.B16     \
	VAND  V1.B16, eq.B16, V8.B16      \
	VEXT  $15, V24.B16, V8.B16, V8.B16 \ // '=' starts a line in the last byte
	VORR  V7.B16, V8.B16, V7.B16      \
	VSHRN $4, V7.H8, V8.B8            \
	FMOVD F8, R5

// EMIT decodes the block TEST loaded and stores what is kept of it. The
// bytes to drop become one bit each in their half's eight bytes, and a
// multiplication adds the eight bytes up in the top one: the index of the
// shuffle that moves the half's kept bytes to its front.
#define EMIT(cr) \
	VADD  V21.B16, V0.B16, V0.B16   \ // minus 42
	VAND  V6.B16, V22.B16, V6.B16   \
	VADD  V6.B16, V0.B16, V0.B16    \ // and minus 64 after an '='
	VSUB  cr.B16, V25.B16, V25.B16  \ // one more CR in each lane that has one
	VAND  V9.B16, V23.B16, V9.B16   \
	FMOVD F9, R5                    \
	VMOV  V9.D[1], R6               \
	MUL   R14, R5, R5               \
	MUL   R14, R6, R6               \
	LSR   $56, R5, R5               \
	LSR   $56, R6, R6               \
	FMOVD (R9)(R5<<3), F11           \
	FMOVD (R11)(R6<<3), F12          \
	VTBL  V11.B8, [V0.B16], V11.B8    \
	VTBL  V12.B8, [V0.B16], V12.B8    \
	MOVBU (R10)(R5), R7             \
	MOVBU (R10)(R6), R8             \
	FMOVD F11, (R0)                  \
	ADD   R7, R0                    \
	FMOVD F12, (R0)                  \
	ADD   R8, R0

// func yencFlatNEON(dst, src *byte, blocks int) (done, nDst, nCR int)
TEXT ·yencFlatNEON(SB), NOSPLIT, $0-48
	MOVD dst+0(FP), R0
	MOVD src+8(FP), R1
	MOVD blocks+16(FP), R2
	MOVD R0, R12
	MOVD R2, R13
	MOVD $·yencCompact(SB), R9
	ADD  $2048, R9, R11             // the shuffles of the second half
	MOVD $·yencKept(SB), R10
	MOVD $·yencBits(SB), R5
	VLD1 (R5), [V23.B16]
	MOVD $0x0101010101010101, R14

	MOVD $0x3d, R5
	VDUP R5, V16.B16                // '='
	MOVD $0x0d, R5
	VDUP R5, V17.B16                // CR
	MOVD $0x0a, R5
	VDUP R5, V18.B16                // LF
	MOVD $0x2e, R5
	VDUP R5, V19.B16                // '.'
	MOVD $0x79, R5
	VDUP R5, V20.B16                // 'y'
	MOVD $214, R5
	VDUP R5, V21.B16                // minus 42
	MOVD $192, R5
	VDUP R5, V22.B16                // minus 64
	VEOR V24.B16, V24.B16, V24.B16
	VEOR V25.B16, V25.B16, V25.B16  // CRs, a count per byte lane

	// The two bytes before src stand in for the block before the first.
	// After an '=' that starts a line the first byte decides whether this
	// is a control line, which the loop settles one block earlier: leave
	// that block alone.
	MOVHU -2(R1), R5
	CMP   $0x3d0a, R5
	BEQ   done
	VEOR  V1.B16, V1.B16, V1.B16
	VMOV  R5, V1.H[7]
	VCMEQ V16.B16, V1.B16, V26.B16
	VCMEQ V17.B16, V1.B16, V27.B16
	VCMEQ V18.B16, V1.B16, V28.B16

loop:
	TEST(V3, V4, V5, V26, V27, V28)
	CBNZ R5, rareA

emitA:
	EMIT(V4)
	SUBS $1, R2, R2
	BEQ  done

	TEST(V26, V27, V28, V3, V4, V5)
	CBNZ R5, rareB

emitB:
	EMIT(V27)
	SUBS $1, R2, R2
	BNE  loop
	B    done

rareA:
	EXACT(V3, V4, V5, V26, V27, V28)
	CBZ R5, emitA
	B   done

rareB:
	EXACT(V26, V27, V28, V3, V4, V5)
	CBZ R5, emitB

done:
	SUB      R2, R13, R13
	MOVD     R13, done+24(FP)
	SUB      R12, R0, R0
	MOVD     R0, nDst+32(FP)
	VUADDLV  V25.B16, V25
	FMOVD    F25, R5
	MOVD     R5, nCR+40(FP)
	RET
