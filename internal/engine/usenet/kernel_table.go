//go:build amd64 || arm64

package usenet

// A vector kernel drops bytes from a 16-byte block by shuffling each 8-byte
// half to move its kept bytes to its front.

// yencCompact maps an 8-bit mask of bytes to drop from an 8-byte half to
// the shuffle that moves the kept bytes to the front, one index per byte,
// lowest first. Entries 256 to 511 are the same for the second half of a
// 16-byte block: indices 8 to 15.
var yencCompact = func() (t [512]uint64) { //nolint:unused // read by the assembly kernels
	for m := range 256 {
		n := 0

		for i := range 8 {
			if m>>i&1 == 0 {
				t[m] |= uint64(i) << (8 * n)
				t[256+m] |= uint64(8+i) << (8 * n)
				n++
			}
		}

		// The rest is not output: an index with the high bit set yields zero.
		for ; n < 8; n++ {
			t[m] |= 0x80 << (8 * n)
			t[256+m] |= 0x80 << (8 * n)
		}
	}

	return t
}()
