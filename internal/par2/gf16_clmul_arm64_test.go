package par2

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/getnabbed/agent/internal/cpucache"
)

// clmulRows runs the three routines as deferredTile does, on rows outputs
// of units units and one group of inputs, and returns what they wrote
// around the outputs too. Every buffer starts at an odd offset.
func clmulRows(t *testing.T, d *deferredKernel, outs, ins [][]byte, coef []uint16, off int) {
	t.Helper()

	g := d.group
	rows := len(outs)
	n := len(outs[0])
	units := n / d.unit
	stride := g * d.staged

	stage := make([]byte, off+units*stride+64)
	sums := make([]byte, off+rows*units*d.sums+64)
	consts := make([]uint16, rows*g)

	for i := range stage {
		stage[i] = 0xa5
	}

	guard := bytes.Clone(sums)

	for i, in := range ins {
		d.stage(stage[off+i*d.staged:], stride, in)
	}

	// The staged form itself: low bytes, high bytes, and the two XORed.
	for i, in := range ins {
		for u := range units {
			st := stage[off+u*stride+i*d.staged:][:d.staged]

			for w := range d.unit / 2 {
				lo, hi := in[u*d.unit+2*w], in[u*d.unit+2*w+1]
				if st[w] != lo || st[16+w] != hi || st[32+w] != lo^hi {
					t.Fatalf("got word %d of unit %d of input %d staged out of place", w, u, i)
				}
			}
		}
	}

	for i := off + units*stride; i < len(stage); i++ {
		if stage[i] != 0xa5 {
			t.Fatalf("stage wrote %d bytes past its last unit", i-off-units*stride+1)
		}
	}

	for o := range rows {
		copy(consts[o*g:], coef[o*len(ins):(o+1)*len(ins)])
	}

	d.mulAdd(sums[off:], rows, stage[off:], units, consts)

	if !bytes.Equal(sums[:off], guard[:off]) || !bytes.Equal(sums[off+rows*units*d.sums:], guard[off+rows*units*d.sums:]) {
		t.Fatal("the multiply wrote outside its sums")
	}

	for o, out := range outs {
		d.reduce(out, sums[off+o*units*d.sums:][:units*d.sums])
	}
}

// Every multiplier in every input position of the carry-less multiply, on
// buffers of one to five units at odd alignments, against the scalar
// reference, with the bytes around the outputs checked.
func TestCLMULMatchesReferenceForEveryMultiplier(t *testing.T) {
	const rows = 2

	d := deferredCLMUL(cpucache.Get())
	g := d.group
	rng := rand.New(rand.NewPCG(31, 32))
	coef := make([]uint16, rows*g)

	for c := 0; c < 1<<16; c += stride() {
		n := d.unit * (1 + c%5)
		off := c >> 3 & 63

		ins := make([][]byte, g)
		for i := range ins {
			ins[i] = make([]byte, off+n)[off:]
			fill(rng, ins[i])
		}

		// The words that stress a multiply: all ones, one bit, and the
		// multiplier itself.
		for w, v := range []uint16{0xffff, 0x8000, 1, uint16(c), 0x00ff, 0xff00} {
			ins[w%g][2*w], ins[w%g][2*w+1] = byte(v), byte(v>>8)
		}

		// As c runs through the multipliers, so does every position.
		for r := range rows {
			for j := range g {
				coef[r*g+j] = uint16(c + j*10923 + r*32768)
			}
		}

		got := make([][]byte, rows)
		want := make([][]byte, rows)
		whole := make([][]byte, rows)

		for r := range rows {
			buf := make([]byte, off+n+64)
			fill(rng, buf)

			whole[r] = buf
			got[r] = buf[off : off+n]
			want[r] = bytes.Clone(buf)
		}

		for r := range rows {
			for j := range g {
				mulAddReference(want[r][off:off+n], ins[j], coef[r*g+j])
			}
		}

		clmulRows(t, d, got, ins, coef, off)

		for r := range rows {
			if !bytes.Equal(whole[r], want[r]) {
				t.Fatalf("c=%d n=%d off=%d: got row %d with %d bytes differing from the reference, or bytes written outside it",
					c, n, off, r, diff(whole[r], want[r]))
			}
		}
	}
}

// One input at a time through the deferred routines, so that a wrong
// product cannot hide behind another input's: every multiplier times
// every single bit and a few whole words.
func TestCLMULEveryMultiplierTimesEveryBit(t *testing.T) {
	d := deferredCLMUL(cpucache.Get())
	g := d.group
	gfield := gf()

	in := make([]byte, d.unit)
	words := []uint16{0xffff, 0x1234, 0x100b, 0x8001}

	for b := range 16 {
		words = append(words, 1<<b)
	}

	for c := 0; c < 1<<16; c += stride() {
		pos := c % g

		for at := 0; at < len(words); at += 16 {
			for w := range 16 {
				v := words[(at+w)%len(words)]
				in[2*w], in[2*w+1] = byte(v), byte(v>>8)
			}

			ins := make([][]byte, g)
			for i := range ins {
				ins[i] = make([]byte, d.unit)
			}

			copy(ins[pos], in)

			coef := make([]uint16, g)
			for j := range coef {
				coef[j] = uint16(c ^ 0x5555) // times zeros: nothing
			}

			coef[pos] = uint16(c)
			out := make([]byte, d.unit)

			clmulRows(t, d, [][]byte{out}, ins, coef, 0)

			for w := range 16 {
				v := words[(at+w)%len(words)]
				got := uint16(out[2*w]) | uint16(out[2*w+1])<<8

				if want := gfield.mul(uint16(c), v); got != want {
					t.Fatalf("got %#04x * %#04x = %#04x in position %d, want %#04x", c, v, got, pos, want)
				}
			}
		}
	}
}

// Sums stay within their 16 bits however many inputs are added: a tile is
// reduced once for a whole batch. Sixty groups of the words and constants
// with every bit set are the worst there is.
func TestCLMULSumsOfManyGroups(t *testing.T) {
	d := deferredCLMUL(cpucache.Get())
	g := d.group
	rng := rand.New(rand.NewPCG(33, 34))

	const (
		n      = 5 * clmulUnit
		groups = 61
	)

	units := n / d.unit
	sums := make([]byte, units*d.sums)
	stage := make([]byte, units*g*d.staged)
	want := make([]byte, n)
	consts := make([]uint16, g)

	for grp := range groups {
		for j := range g {
			in := make([]byte, n)
			fill(rng, in)

			consts[j] = uint16(rng.Uint32())

			if grp%2 == 0 {
				consts[j] = 0xffff

				for i := range in {
					in[i] = 0xff
				}
			}

			d.stage(stage[j*d.staged:], g*d.staged, in)
			mulAddReference(want, in, consts[j])
		}

		d.mulAdd(sums, 1, stage, units, consts)
	}

	got := make([]byte, n)
	d.reduce(got, sums)

	if !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes differing from the reference after %d groups", diff(got, want), groups)
	}
}

// The tile is cut to the caches it is told of, and never below what the
// routines need.
func TestDeferredTileSize(t *testing.T) {
	pi4 := deferredCLMUL(cpucache.Sizes{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4})
	pi5 := deferredCLMUL(cpucache.Sizes{L1D: 64 << 10, L2: 512 << 10, L2Shared: 1})

	for _, rows := range []int{0, 1, 2, 28, 120, 500, 5000, 32768} {
		for _, d := range []*deferredKernel{pi4, pi5} {
			tile := d.tileSize(rows)
			units := tile / d.unit

			switch {
			case tile%d.unit != 0 || units < minDeferredTile:
				t.Fatalf("rows=%d: got a tile of %d bytes, want whole units and at least %d", rows, tile, minDeferredTile)
			case units > minDeferredTile && max(rows, 1)*units*d.sums > d.l2:
				t.Fatalf("rows=%d: got a tile of %d bytes, whose sums do not fit in %d", rows, tile, d.l2)
			case units*(d.group*d.staged+d.sums+d.unit) > d.l1 && units > minDeferredTile:
				t.Fatalf("rows=%d: got a tile of %d bytes, whose group does not fit in %d", rows, tile, d.l1)
			}
		}
	}

	// A Raspberry Pi 4: 28 lost slices are bounded by the first level, 120
	// by a core's quarter of the second.
	if got := pi4.tileSize(28); got != 1248 {
		t.Fatalf("got a tile of %d bytes for 28 rows on a Raspberry Pi 4, want 1248", got)
	}

	if got := pi4.tileSize(120); got != 352 {
		t.Fatalf("got a tile of %d bytes for 120 rows on a Raspberry Pi 4, want 352", got)
	}
}

// The deferred kernel is the one repair gets, and it is built on nothing
// the processor may lack.
func TestDeferredKernelIsFirst(t *testing.T) {
	if kernels[0].deferred == nil || kernels[0].name != "neon-clmul" {
		t.Fatalf("got %q first among the kernels, want neon-clmul with its deferred form", kernels[0].name)
	}

	// With the fast path on, repair gets the first kernel, unless
	// NABBED_PAR2 names another for this run of the tests.
	o := testOptions()
	o.Fast = true

	want := kernels[0]
	if k, ok := kernelByName(o.Kernel); ok {
		want = k
	}

	configure(t, o)

	if active != want {
		t.Fatalf("got %q active with %s=%q, want %q", active.name, kernelEnv, o.Kernel, want.name)
	}
}

// A whole combine on tiles of every size the caches of the processors this
// is built for give, against the reference.
func TestDeferredCombineAtEveryCacheSize(t *testing.T) {
	rng := rand.New(rand.NewPCG(35, 36))

	for _, c := range []cpucache.Sizes{
		{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4},
		{L1D: 32 << 10, L2: 512 << 10, L2Shared: 4},
		{L1D: 64 << 10, L2: 512 << 10, L2Shared: 1},
		{L1D: 8 << 10, L2: 64 << 10, L2Shared: 1},
	} {
		k := &kernel{name: "neon-clmul", prepare: prepareSplit, mulAdd: kernels[0].mulAdd, stripe: 8 << 10, deferred: deferredCLMUL(c)}

		for _, sh := range [][3]int{{1, 1, 5000}, {3, 7, 4098}, {28, 16, 2500}, {120, 13, 1000}, {7, 40, 62}} {
			cc := combineCase{rows: sh[0], inputs: sh[1], width: sh[2], tile: tileSize(k, sh[0]), workers: 3}
			cc.run(t, k, rng)

			cc.fresh, cc.fromGrid = true, true
			cc.run(t, k, rng)
		}
	}

}
