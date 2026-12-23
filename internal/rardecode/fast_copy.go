package rardecode

import "encoding/binary"

// copyMatch copies n bytes within win from src to dst, front to back, as
// an LZ match is defined: a byte the copy has written may be read by it
// again when the ranges overlap. Both ranges must lie within win, and
// eight bytes more after dst+n. It changes exactly n bytes: the bytes
// after dst+n are older data a later match may still reach, so words that
// reach past the end are merged with what is there.
func copyMatch(win []byte, dst, src, n int) {
	if n == 0 {
		return
	}

	gap := dst - src

	// With src behind dst by less than a word, the copy repeats the gap
	// bytes before dst. Copy bytes until a multiple of that period that is
	// at least a word lies behind dst, and go on from there in words.
	if gap > 0 && gap < 8 {
		head := min(n, 16)
		for i := range head {
			win[dst+i] = win[src+i]
		}

		if n == head {
			return
		}

		dst += head
		n -= head
		gap *= (7 + gap) / gap
		src = dst - gap
	}

	// Without room for whole words at the source, byte by byte.
	if src+n+8 > len(win) {
		for i := range n {
			win[dst+i] = win[src+i]
		}

		return
	}

	if n >= 64 && (gap >= n || -gap >= n) {
		copy(win[dst:dst+n], win[src:src+n])
		return
	}

	for ; n >= 8; n -= 8 {
		binary.LittleEndian.PutUint64(win[dst:], binary.LittleEndian.Uint64(win[src:]))
		dst += 8
		src += 8
	}

	if n > 0 {
		m := uint64(1)<<(uint(n)*8) - 1
		binary.LittleEndian.PutUint64(win[dst:],
			binary.LittleEndian.Uint64(win[src:])&m|binary.LittleEndian.Uint64(win[dst:])&^m)
	}
}
