package par2

import (
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"math/rand/v2"
	"testing"
)

// Two streams fed in pieces of every size, alone and side by side, match
// crypto/md5.
func TestMD5StreamsMatchStandardLibrary(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 12))

	for round := range 3000 {
		na, nb := rng.IntN(700), rng.IntN(700)
		if round%50 == 0 {
			na, nb = rng.IntN(200000), rng.IntN(200000)
		}

		da, db := make([]byte, na), make([]byte, nb)
		fill(rng, da)
		fill(rng, db)

		var a, b md5Stream

		a.reset()
		b.reset()

		for ra, rb := da, db; len(ra) > 0 || len(rb) > 0; {
			ca, cb := min(len(ra), rng.IntN(300)), min(len(rb), rng.IntN(300))
			md5Write2(&a, ra[:ca], &b, rb[:cb])
			ra, rb = ra[ca:], rb[cb:]
		}

		if got, want := a.sum(), md5.Sum(da); got != want { //nolint:gosec // see import
			t.Fatalf("round %d lane a, %d bytes: got %x, want %x", round, na, got, want)
		}

		if got, want := b.sum(), md5.Sum(db); got != want { //nolint:gosec // see import
			t.Fatalf("round %d lane b, %d bytes: got %x, want %x", round, nb, got, want)
		}
	}
}

// Every length around the padding boundaries, both lanes over the same
// memory.
func TestMD5StreamsAtEveryShortLength(t *testing.T) {
	data := make([]byte, 300)
	fill(rand.New(rand.NewPCG(13, 14)), data)

	for n := range len(data) {
		var a, b md5Stream

		a.reset()
		b.reset()
		md5Write2(&a, data[:n], &b, data[:n])

		want := md5.Sum(data[:n]) //nolint:gosec // see import
		if ga, gb := a.sum(), b.sum(); ga != want || gb != want {
			t.Fatalf("%d bytes: got %x and %x, want %x", n, ga, gb, want)
		}
	}
}

// The portable block function is the reference the assembly is checked
// against where crypto/md5 cannot be: from arbitrary states.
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

func BenchmarkMD5(b *testing.B) {
	data := make([]byte, 1<<20)
	fill(rand.New(rand.NewPCG(17, 18)), data)

	b.Run("stdlib", func(b *testing.B) {
		b.SetBytes(int64(len(data)))

		for b.Loop() {
			md5.Sum(data) //nolint:gosec // see import
		}
	})

	// Bytes per second counts both streams.
	b.Run("two", func(b *testing.B) {
		b.SetBytes(2 * int64(len(data)))

		var x, y md5Stream

		for b.Loop() {
			x.reset()
			y.reset()
			md5Write2(&x, data, &y, data)
		}
	})

	b.Run("generic", func(b *testing.B) {
		b.SetBytes(int64(len(data)))

		s := md5Init
		for b.Loop() {
			md5BlockGeneric(&s, data)
		}
	})
}
