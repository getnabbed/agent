//go:build amd64 || arm64

package par2

import (
	"math/rand/v2"
	"testing"
)

// Sixteen lanes from sixteen arbitrary states, over memory at sixteen
// different alignments, each match the reference block function.
func TestMD5Block16MatchesGenericFromAnyState(t *testing.T) {
	if !md5Wide {
		t.Skip("this processor has no wide MD5 kernel")
	}

	rng := rand.New(rand.NewPCG(31, 32))

	for range rounds(2000) {
		n := 1 + rng.IntN(5)

		var (
			st, want [4][md5Lanes]uint32
			ptr      [md5Lanes]*byte
		)

		for lane := range md5Lanes {
			data := make([]byte, 64*n+64)
			fill(rng, data)
			data = data[rng.IntN(64):][:64*n]

			var s [4]uint32
			for w := range s {
				s[w] = rng.Uint32()
				st[w][lane] = s[w]
			}

			md5BlockGeneric(&s, data)

			for w := range s {
				want[w][lane] = s[w]
			}

			ptr[lane] = &data[0]
		}

		md5Block16(&st, &ptr, n)

		if st != want {
			t.Fatalf("got states %x, want %x", st, want)
		}
	}
}
