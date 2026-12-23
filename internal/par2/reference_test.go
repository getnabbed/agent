package par2

import (
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/getnabbed/agent/internal/testsize"
)

// refTable is field.table of gf16.go, statement for statement, in a test
// file.
//
// The references the kernels are compared with multiply megabytes. Done
// with the package's own table and word loop, coverage counts every entry
// and every word, and under the race detector each count is a
// synchronised atomic: that was most of what this package's tests took
// there. A test file is not counted. TestReferenceIsTheScalarCode holds
// the copies to the originals.
func refTable(f *field, c uint16, t *mulTable) {
	t.lo[0], t.hi[0] = 0, 0

	for k := range 8 {
		lo, hi := f.mul(c, 1<<k), f.mul(c, 1<<(k+8))

		for b := range 1 << k {
			t.lo[1<<k+b] = lo ^ t.lo[b]
			t.hi[1<<k+b] = hi ^ t.hi[b]
		}
	}
}

// refMulAdd is mulAdd of gf16.go in a test file: see refTable.
func refMulAdd(dst, src []uint16, t *mulTable) {
	dst = dst[:len(src)]
	for i, w := range src {
		dst[i] ^= t.lo[w&0xff] ^ t.hi[w>>8]
	}
}

// The reference's table and word loop are the package's: the same table
// for every multiplier, and the same sums on words of every value.
func TestReferenceIsTheScalarCode(t *testing.T) {
	g := gf()
	rng := rand.New(rand.NewPCG(31, 32))

	src := make([]uint16, 1<<16+7)
	for i := range src {
		src[i] = uint16(i)
	}

	rng.Shuffle(len(src), func(i, j int) { src[i], src[j] = src[j], src[i] })

	var got, want mulTable

	// Every multiplier, or every fifth under the race detector with
	// coverage (testsize): one goroutine, tables against tables.
	for c := 0; c < 1<<16; c += testsize.Pick(1, 5) {
		refTable(g, uint16(c), &got)
		g.table(uint16(c), &want)

		if got != want {
			t.Fatalf("c=%d: got a reference table differing from field.table", c)
		}

		// Every word value under a share of the multipliers.
		if c%4085 != 0 {
			continue
		}

		a := make([]uint16, len(src))
		for i := range a {
			a[i] = uint16(rng.Uint32())
		}

		b := slices.Clone(a)

		refMulAdd(a, src, &got)
		mulAdd(b, src, &want)

		if !slices.Equal(a, b) {
			t.Fatalf("c=%d: got sums from the reference's word loop differing from mulAdd's", c)
		}
	}
}
