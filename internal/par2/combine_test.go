package par2

import (
	"bytes"
	"context"
	"math/rand/v2"
	"testing"
)

// combineReference is combine on plain buffers with the scalar reference:
// coef[o*len(ins)+i] times ins[i] is added to outs[o].
func combineReference(outs, ins [][]byte, coef []uint16) {
	for o, out := range outs {
		for i, in := range ins {
			mulAddReference(out, in, coef[o*len(ins)+i])
		}
	}
}

// eachPacked runs f for every kernel of this CPU that has a packed form.
func eachPacked(t *testing.T, f func(t *testing.T, k *kernel)) {
	t.Helper()

	for _, k := range kernels {
		if k.packed != nil {
			t.Run(k.name, func(t *testing.T) { f(t, k) })
		}
	}
}

// Packing and unpacking are inverses at every alignment and stride, in
// place too, and write nothing beyond the blocks they are given.
func TestPackRoundTrip(t *testing.T) {
	eachPacked(t, func(t *testing.T, k *kernel) {
		p := k.packed
		rng := rand.New(rand.NewPCG(21, 22))

		for round := range 2000 {
			n := blockSize * (1 + rng.IntN(5))
			so, do := rng.IntN(64), rng.IntN(64)
			stride := blockSize * (1 + round%4)

			src := make([]byte, so+n)
			fill(rng, src)

			packed := make([]byte, do+(n/blockSize-1)*stride+blockSize+64)
			fill(rng, packed)
			guard := bytes.Clone(packed)

			p.pack(packed[do:], stride, src[so:])

			// The layout itself: low bytes, then high bytes, of each block.
			for b := range n / blockSize {
				blk := packed[do+b*stride:][:blockSize]
				copy(guard[do+b*stride:], blk)

				for w := range blockSize / 2 {
					if blk[w] != src[so+b*blockSize+2*w] || blk[blockSize/2+w] != src[so+b*blockSize+2*w+1] {
						t.Fatalf("n=%d src+%d dst+%d stride=%d: got word %d of block %d out of place", n, so, do, stride, w, b)
					}
				}
			}

			if !bytes.Equal(packed, guard) {
				t.Fatalf("n=%d src+%d dst+%d stride=%d: pack wrote outside its blocks", n, so, do, stride)
			}

			dense := make([]byte, do+n+64)
			p.pack(dense[do:], blockSize, src[so:])

			back := make([]byte, so+n+64)
			fill(rng, back)
			guard = bytes.Clone(back)

			p.unpack(back[so:so+n], dense[do:do+n])
			copy(guard[so:], src[so:])

			if !bytes.Equal(back, guard) {
				t.Fatalf("n=%d src+%d dst+%d: unpack did not undo pack, or wrote outside dst", n, so, do)
			}

			p.unpack(dense[do:do+n], dense[do:do+n])

			if !bytes.Equal(dense[do:do+n], src[so:]) {
				t.Fatalf("n=%d dst+%d: unpack in place did not undo pack", n, do)
			}
		}
	})
}

// Every multiplier in every input position of the packed multiply, on
// buffers of one to three blocks at odd alignments, against the scalar
// reference, with the bytes between the outputs checked.
func TestPackedKernelsMatchReferenceForEveryMultiplier(t *testing.T) {
	eachPacked(t, func(t *testing.T, k *kernel) {
		const rows = 2

		p := k.packed
		g := p.group
		rng := rand.New(rand.NewPCG(23, 24))
		ins := buffers(g, 3*blockSize)
		outs := buffers(rows, 3*blockSize)
		mats := make([]uint64, rows*g*4)
		coef := make([]uint16, rows*g)

		for c := 0; c < 1<<16; c += stride() {
			n := blockSize * (1 + c%3)
			so, do := c>>2&63, c>>5&63
			pitch := n + blockSize*(c>>8&1) + 8*(c>>9&7)

			stage := make([]byte, so+g*n)
			dst := make([]byte, do+rows*pitch+64)
			fill(rng, dst)
			want := bytes.Clone(dst)

			// As c runs through the multipliers, so does every position.
			for r := range rows {
				for j := range g {
					coef[r*g+j] = uint16(c + j*10923 + r*32768)
					a := affineMatrices(coef[r*g+j])
					copy(mats[(r*g+j)*4:], a[:])
				}
			}

			for j, in := range ins {
				fill(rng, in[:n])
				p.pack(stage[so+j*blockSize:], g*blockSize, in[:n])
			}

			for r := range rows {
				fill(rng, outs[r][:n])
				p.pack(dst[do+r*pitch:], blockSize, outs[r][:n])
				copy(want[do+r*pitch:], dst[do+r*pitch:][:n])

				for j, in := range ins {
					mulAddReference(outs[r][:n], in[:n], coef[r*g+j])
				}
			}

			p.mulAdd(dst[do:], pitch, rows, stage[so:], n, mats)

			for r := range rows {
				got := make([]byte, n)
				p.unpack(got, dst[do+r*pitch:][:n])

				if !bytes.Equal(got, outs[r][:n]) {
					t.Fatalf("c=%d n=%d row %d: got a sum differing from the reference", c, n, r)
				}

				copy(dst[do+r*pitch:][:n], want[do+r*pitch:][:n])
			}

			if !bytes.Equal(dst, want) {
				t.Fatalf("c=%d n=%d pitch=%d: the packed multiply wrote outside its outputs", c, n, pitch)
			}
		}
	})
}

// combineCase is one call of combine, described so that the test and the
// fuzz target share it.
type combineCase struct {
	rows, inputs, width, tile, workers, table int
	fresh, fromGrid                           bool
}

// run does the case's combine on k with data from rng and checks it against
// the reference.
func (cc combineCase) run(t *testing.T, k *kernel, rng *rand.Rand) {
	t.Helper()

	ctx := context.Background()
	c := &combiner{k: k, workers: cc.workers, table: cc.table}
	ins := buffers(cc.inputs, int64(cc.width))
	start := buffers(cc.rows, int64(cc.width))
	coef := make([]uint16, cc.rows*cc.inputs)

	for _, b := range ins {
		fill(rng, b)
	}

	for _, b := range start {
		fill(rng, b)
	}

	for i := range coef {
		// Zero and one are special to the kernels; give them their share.
		if coef[i] = uint16(rng.Uint32()); rng.IntN(8) == 0 {
			coef[i] = uint16(rng.IntN(3))
		}
	}

	dst := &grid{data: make([]byte, cc.rows*cc.width), rows: cc.rows, width: cc.width, tile: cc.tile}
	if err := c.load(ctx, dst, 0, start); err != nil {
		t.Fatal(err)
	}

	src := source{bufs: ins}

	if cc.fromGrid {
		src = source{grid: &grid{data: make([]byte, cc.inputs*cc.width), rows: cc.inputs, width: cc.width, tile: cc.tile}}

		// In two parts, to cover loading at a row other than the first.
		half := cc.inputs / 2
		if err := c.load(ctx, src.grid, 0, ins[:half]); err != nil {
			t.Fatal(err)
		}

		if err := c.load(ctx, src.grid, half, ins[half:]); err != nil {
			t.Fatal(err)
		}
	}

	if err := c.combine(ctx, dst, src, coef, cc.fresh); err != nil {
		t.Fatal(err)
	}

	got := buffers(cc.rows, int64(cc.width))
	if err := c.unload(ctx, dst, got); err != nil {
		t.Fatal(err)
	}

	want := start
	if cc.fresh {
		want = buffers(cc.rows, int64(cc.width))
	}

	combineReference(want, ins, coef)

	for o := range want {
		if !bytes.Equal(got[o], want[o]) {
			t.Fatalf("%s %+v: got row %d with %d bytes differing from the reference", k.name, cc, o, diff(got[o], want[o]))
		}
	}
}

// Combining random buffers gives what the scalar reference gives, for every
// kernel, with widths that end inside a block, tiles of every size down to
// one block, more goroutines than tiles, tables too small for all the
// inputs at once, outputs taken as zeros, and inputs that are a grid.
func TestCombineMatchesReference(t *testing.T) {
	eachKernel(t, func(t *testing.T, k *kernel) {
		rng := rand.New(rand.NewPCG(25, 26))

		for round := range rounds(400) {
			cc := combineCase{
				rows:     1 + rng.IntN(20),
				inputs:   rng.IntN(30),
				width:    2 * (1 + rng.IntN(700)),
				workers:  1 + rng.IntN(5),
				fresh:    round%3 == 0,
				fromGrid: round%4 >= 2,
			}

			switch round % 5 {
			case 0:
				cc.width = blockSize * (1 + rng.IntN(12))
			case 1:
				cc.rows, cc.inputs = 1+rng.IntN(3), 30+rng.IntN(30)
			}

			cc.tile = tileSize(k, cc.rows)
			cc.table = tableSize(k, cc.inputs, cc.rows)

			if round%2 == 1 {
				cc.tile = blockSize * (1 + rng.IntN(4))
			}

			if round%7 == 3 {
				cc.table = rng.IntN(cc.table + 1)
			}

			cc.run(t, k, rng)
		}
	})
}

func FuzzCombine(f *testing.F) {
	f.Add(uint64(1), uint8(3), uint8(7), uint16(300), uint8(1), uint8(2), uint16(0), false, false)
	f.Add(uint64(2), uint8(20), uint8(13), uint16(1024), uint8(4), uint8(4), uint16(100), true, true)
	f.Add(uint64(3), uint8(1), uint8(0), uint16(2), uint8(0), uint8(1), uint16(9), true, false)

	f.Fuzz(func(t *testing.T, seed uint64, rows, inputs uint8, width uint16, tile, workers uint8, table uint16, fresh, fromGrid bool) {
		cc := combineCase{
			rows:     1 + int(rows%24),
			inputs:   int(inputs % 40),
			width:    2 * (1 + int(width%2000)),
			tile:     blockSize * (1 + int(tile%8)),
			workers:  1 + int(workers%6),
			table:    int(table) * matrixBytes,
			fresh:    fresh,
			fromGrid: fromGrid,
		}

		for _, k := range kernels {
			cc.run(t, k, rand.New(rand.NewPCG(seed, 27)))
		}
	})
}
