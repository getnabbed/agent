package par2

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"io"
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

// eachMD5Width runs f with md5WriteMany's wide path on, where there is one,
// and off.
func eachMD5Width(t *testing.T, f func(t *testing.T)) {
	t.Helper()

	old := md5Wide

	t.Cleanup(func() { md5Wide = old })

	for _, wide := range []bool{old, false} {
		md5Wide = wide

		f(t)
	}
}

// Up to sixteen streams of unlike lengths, fed in pieces of every size with
// some pieces empty, match crypto/md5: streams join and leave the lanes
// block by block.
func TestMD5ManyStreamsMatchStandardLibrary(t *testing.T) {
	eachMD5Width(t, func(t *testing.T) {
		rng := rand.New(rand.NewPCG(33, 34))

		for round := range rounds(600) {
			lanes := 1 + rng.IntN(md5Lanes)
			data := make([][]byte, lanes)
			rest := make([][]byte, lanes)
			ms := make([]*md5Stream, lanes)
			ps := make([][]byte, lanes)

			for i := range data {
				data[i] = make([]byte, rng.IntN(3000))
				if round%40 == 0 {
					data[i] = make([]byte, rng.IntN(150000))
				}

				fill(rng, data[i])

				rest[i] = data[i]
				ms[i] = &md5Stream{}
				ms[i].reset()
			}

			for busy := true; busy; {
				busy = false

				for i := range rest {
					n := min(len(rest[i]), rng.IntN(700)*rng.IntN(2))
					if round%3 == 0 {
						n = min(len(rest[i]), 64*rng.IntN(20))
					}

					ps[i], rest[i] = rest[i][:n], rest[i][n:]
					busy = busy || len(rest[i]) > 0
				}

				md5WriteMany(ms, ps)
			}

			for i, m := range ms {
				if got, want := m.sum(), md5.Sum(data[i]); got != want { //nolint:gosec // see import
					t.Fatalf("round %d, wide %v, stream %d of %d, %d bytes: got %x, want %x", round, md5Wide, i, lanes, len(data[i]), got, want)
				}
			}
		}
	})
}

// Every length around the padding boundaries, in every lane at once.
func TestMD5ManyAtEveryShortLength(t *testing.T) {
	eachMD5Width(t, func(t *testing.T) {
		data := make([]byte, 300+md5Lanes)
		fill(rand.New(rand.NewPCG(35, 36)), data)

		for n := range 300 {
			ms := make([]*md5Stream, md5Lanes)
			ps := make([][]byte, md5Lanes)

			for i := range ms {
				ms[i] = &md5Stream{}
				ms[i].reset()
				ps[i] = data[i : i+n]
			}

			md5WriteMany(ms, ps)

			for i, m := range ms {
				if got, want := m.sum(), md5.Sum(data[i:i+n]); got != want { //nolint:gosec // see import
					t.Fatalf("%d bytes, wide %v, lane %d: got %x, want %x", n, md5Wide, i, got, want)
				}
			}
		}
	})
}

// md5Many hashes readers of different lengths, any of which may end before
// its declared size or be declared shorter than it is, and names the reader
// that failed.
func TestMD5ManyMatchesStandardLibrary(t *testing.T) {
	eachMD5Width(t, func(t *testing.T) {
		rng := rand.New(rand.NewPCG(37, 38))

		for round := range rounds(40) {
			lanes := 1 + rng.IntN(md5Lanes)
			data := make([][]byte, lanes)
			rs := make([]io.Reader, lanes)
			sizes := make([]int64, lanes)

			for i := range data {
				data[i] = make([]byte, rng.IntN(5*manyBlock))
				fill(rng, data[i])

				// Declared sizes: exact, shorter than the data, or longer.
				switch sizes[i] = int64(len(data[i])); (round + i) % 3 {
				case 1:
					sizes[i] = rng.Int64N(sizes[i] + 1)
				case 2:
					sizes[i] += 1000
				}

				// io.ReadFull has to ask some of them more than once.
				rs[i] = bytes.NewReader(data[i])
				if i%2 == 1 {
					rs[i] = iotest.HalfReader(rs[i])
				}
			}

			sums, _, err := md5Many(context.Background(), rs, sizes)
			if err != nil {
				t.Fatal(err)
			}

			for i := range data {
				if want := md5.Sum(data[i][:min(sizes[i], int64(len(data[i])))]); sums[i] != want { //nolint:gosec // see import
					t.Fatalf("round %d, wide %v, reader %d: got %x, want %x", round, md5Wide, i, sums[i], want)
				}
			}
		}

		boom := errors.New("boom")
		rs := []io.Reader{bytes.NewReader(make([]byte, 10)), bytes.NewReader(nil), iotest.ErrReader(boom), bytes.NewReader(make([]byte, 99))}

		if _, failed, err := md5Many(context.Background(), rs, []int64{10, 10, 10, 99}); !errors.Is(err, boom) || failed != 2 {
			t.Fatalf("got %v from reader %d, want the third reader's error", err, failed)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, _, err := md5Many(ctx, rs[:2], []int64{10, 10}); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want the context's error", err)
		}
	})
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

	// Bytes per second counts every stream.
	b.Run("many", func(b *testing.B) {
		b.SetBytes(md5Lanes * manyBlock)

		ms := make([]*md5Stream, md5Lanes)
		ps := make([][]byte, md5Lanes)

		for i := range ms {
			ms[i] = &md5Stream{}
			ps[i] = data[i*4096:][:manyBlock]
		}

		for b.Loop() {
			for _, m := range ms {
				m.reset()
			}

			md5WriteMany(ms, ps)
		}
	})
}
