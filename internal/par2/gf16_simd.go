//go:build amd64 || arm64

package par2

// mulAddSplitTail is the scalar form of the split-table kernels, for the
// bytes left over after their last whole block.
func mulAddSplitTail(dst, src []byte, t *tables) {
	s := &t.split

	for i := 0; i+1 < len(src) && i+1 < len(dst); i += 2 {
		lo, hi := src[i], src[i+1]
		dst[i] ^= s[0][lo&15] ^ s[1][lo>>4] ^ s[2][hi&15] ^ s[3][hi>>4]
		dst[i+1] ^= s[4][lo&15] ^ s[5][lo>>4] ^ s[6][hi&15] ^ s[7][hi>>4]
	}
}

// blocks wraps an assembly routine that handles whole blocks of size bytes
// into a kernel mulAdd, finishing with the scalar tail. A kernel whose
// prepare does not fill t.split sets lazySplit, and the tail fills it.
func blocks(size int, lazySplit bool, asm func(dst, src *byte, n int, t *tables)) func(dst, src []byte, t *tables) {
	return func(dst, src []byte, t *tables) {
		n := min(len(dst), len(src)) &^ 1
		whole := n &^ (size - 1)

		if whole > 0 {
			asm(&dst[0], &src[0], whole, t)
		}

		if whole < n {
			if lazySplit {
				prepareSplit(t.c, t)
			}

			mulAddSplitTail(dst[whole:n], src[whole:n], t)
		}
	}
}
