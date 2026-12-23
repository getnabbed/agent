//go:build arm.7

package usenet

import "unsafe"

// On 32-bit ARM the compiler reads and writes a word a byte at a time,
// because before ARMv7 a word that is not aligned may not be read whole.
// ARMv7 reads it whole, and this build is for nothing older, so the
// portable kernel's inner loop does: it is the only vector-free path
// there is on a 32-bit Raspberry Pi OS.

// word32 returns the four bytes at b[i:] as a little-endian word.
func word32(b []byte, i int) uint32 {
	_ = b[i+3]

	return *(*uint32)(unsafe.Pointer(&b[i]))
}

// putWord32 stores w at b[i:], little-endian.
func putWord32(b []byte, i int, w uint32) {
	_ = b[i+3]

	*(*uint32)(unsafe.Pointer(&b[i])) = w
}
