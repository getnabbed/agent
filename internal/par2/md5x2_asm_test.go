//go:build amd64 || arm64

package par2

import (
	"encoding/binary"
	"math/bits"
	"math/rand/v2"
	"testing"
)

// md5Shift and md5Sine are RFC 1321's per-step rotations and constants.
var (
	md5Shift = [4][4]int{{7, 12, 17, 22}, {5, 9, 14, 20}, {4, 11, 16, 23}, {6, 10, 15, 21}}
	md5Sine  = [64]uint32{
		0xd76aa478, 0xe8c7b756, 0x242070db, 0xc1bdceee, 0xf57c0faf, 0x4787c62a, 0xa8304613, 0xfd469501,
		0x698098d8, 0x8b44f7af, 0xffff5bb1, 0x895cd7be, 0x6b901122, 0xfd987193, 0xa679438e, 0x49b40821,
		0xf61e2562, 0xc040b340, 0x265e5a51, 0xe9b6c7aa, 0xd62f105d, 0x02441453, 0xd8a1e681, 0xe7d3fbc8,
		0x21e1cde6, 0xc33707d6, 0xf4d50d87, 0x455a14ed, 0xa9e3e905, 0xfcefa3f8, 0x676f02d9, 0x8d2a4c8a,
		0xfffa3942, 0x8771f681, 0x6d9d6122, 0xfde5380c, 0xa4beea44, 0x4bdecfa9, 0xf6bb4b60, 0xbebfbc70,
		0x289b7ec6, 0xeaa127fa, 0xd4ef3085, 0x04881d05, 0xd9d4d039, 0xe6db99e5, 0x1fa27cf8, 0xc4ac5665,
		0xf4292244, 0x432aff97, 0xab9423a7, 0xfc93a039, 0x655b59c3, 0x8f0ccc92, 0xffeff47d, 0x85845dd1,
		0x6fa87e4f, 0xfe2ce6e0, 0xa3014314, 0x4e0811a1, 0xf7537e82, 0xbd3af235, 0x2ad7d2bb, 0xeb86d391,
	}
)

// md5BlockGeneric is RFC 1321's block function, written for clarity: the
// reference the assembly is checked against from arbitrary states, where
// crypto/md5 cannot be.
func md5BlockGeneric(s *[4]uint32, p []byte) {
	for ; len(p) >= 64; p = p[64:] {
		var x [16]uint32
		for i := range x {
			x[i] = binary.LittleEndian.Uint32(p[4*i:])
		}

		a, b, c, d := s[0], s[1], s[2], s[3]

		for i := range 64 {
			var f uint32

			var k int

			switch i / 16 {
			case 0:
				f, k = b&c|^b&d, i
			case 1:
				f, k = b&d|c&^d, (5*i+1)%16
			case 2:
				f, k = b^c^d, (3*i+5)%16
			default:
				f, k = c^(b|^d), 7*i%16
			}

			a, b, c, d = d, b+bits.RotateLeft32(a+f+x[k]+md5Sine[i], md5Shift[i/16][i%4]), b, c
		}

		s[0] += a
		s[1] += b
		s[2] += c
		s[3] += d
	}
}

func TestMD5Block2MatchesGenericFromAnyState(t *testing.T) {
	rng := rand.New(rand.NewPCG(15, 16))

	for range 2000 {
		n := 1 + rng.IntN(5)
		da, db := make([]byte, 64*n), make([]byte, 64*n)
		fill(rng, da)
		fill(rng, db)

		sa := [4]uint32{rng.Uint32(), rng.Uint32(), rng.Uint32(), rng.Uint32()}
		sb := [4]uint32{rng.Uint32(), rng.Uint32(), rng.Uint32(), rng.Uint32()}
		wa, wb := sa, sb

		md5BlockGeneric(&wa, da)
		md5BlockGeneric(&wb, db)
		md5Block2(&sa, &da[0], &sb, &db[0], n)

		if sa != wa || sb != wb {
			t.Fatalf("got states %x %x, want %x %x", sa, sb, wa, wb)
		}
	}
}

// One stream alone, from an arbitrary state and at every alignment,
// matches the reference block function. On arm64 this is its own routine.
func TestMD5Block1MatchesGenericFromAnyState(t *testing.T) {
	rng := rand.New(rand.NewPCG(19, 20))

	for range 2000 {
		n := 1 + rng.IntN(5)
		data := make([]byte, 64*n+16)
		fill(rng, data)
		data = data[rng.IntN(16):][:64*n]

		s := [4]uint32{rng.Uint32(), rng.Uint32(), rng.Uint32(), rng.Uint32()}
		want := s

		md5BlockGeneric(&want, data)
		md5Block1(&s, data)

		if s != want {
			t.Fatalf("got state %x, want %x", s, want)
		}
	}
}
