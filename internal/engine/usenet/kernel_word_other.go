//go:build !arm.7

package usenet

import "encoding/binary"

// word32 returns the four bytes at b[i:] as a little-endian word.
func word32(b []byte, i int) uint32 { return binary.LittleEndian.Uint32(b[i:]) }

// putWord32 stores w at b[i:], little-endian.
func putWord32(b []byte, i int, w uint32) { binary.LittleEndian.PutUint32(b[i:], w) }
