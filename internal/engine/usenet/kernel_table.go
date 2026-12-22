//go:build amd64 || arm64

package usenet

// yencCompact maps an 8-bit mask of bytes to drop from an 8-byte group to
// the shuffle that moves the kept bytes to the front, one index per byte,
// lowest first. The vector kernels use it.
var yencCompact = func() (t [256]uint64) {
	for m := range t {
		n := 0

		for i := range 8 {
			if m>>i&1 == 0 {
				t[m] |= uint64(i) << (8 * n)
				n++
			}
		}

		// Bytes past the kept ones are overwritten by the next group.
		for ; n < 8; n++ {
			t[m] |= 0x80 << (8 * n)
		}
	}

	return t
}()
