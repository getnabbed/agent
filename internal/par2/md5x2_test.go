package par2

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"math/rand/v2"
	"testing"
	"testing/iotest"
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

			// A clone carries on where the original was, and the original
			// is none the wiser.
			if rng.IntN(20) == 0 {
				c := a.clone()
				c.write(ra)

				if got, want := c.sum(), md5.Sum(da); got != want { //nolint:gosec // see import
					t.Fatalf("round %d clone: got %x, want %x", round, got, want)
				}
			}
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

// md5Two hashes two readers of different lengths, either of which may end
// before its declared size.
func TestMD5TwoMatchesStandardLibrary(t *testing.T) {
	rng := rand.New(rand.NewPCG(19, 20))

	for round := range rounds(60) {
		da, db := make([]byte, rng.IntN(3<<20)), make([]byte, rng.IntN(3<<20))
		fill(rng, da)
		fill(rng, db)

		// Declared sizes: exact, shorter than the data, or longer.
		sa, sb := len(da), len(db)
		if round%3 == 1 {
			sa, sb = rng.IntN(sa+1), sb+1000
		}

		sums, _, err := md5Two(context.Background(), bytes.NewReader(da), int64(sa), bytes.NewReader(db), int64(sb))
		if err != nil {
			t.Fatal(err)
		}

		wa, wb := md5.Sum(da[:min(sa, len(da))]), md5.Sum(db[:min(sb, len(db))]) //nolint:gosec // see import
		if sums[0] != wa || sums[1] != wb {
			t.Fatalf("round %d: got %x %x, want %x %x", round, sums[0], sums[1], wa, wb)
		}
	}

	boom := errors.New("boom")

	if _, failed, err := md5Two(context.Background(), bytes.NewReader(make([]byte, 10)), 10, iotest.ErrReader(boom), 10); !errors.Is(err, boom) || failed != 1 {
		t.Fatalf("got %v from reader %d, want the second reader's error", err, failed)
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

}
