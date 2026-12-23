package par2

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

const (
	// maxGroup is how many buffers combineStripe keeps in the cache beside
	// the one it is streaming. Sixteen stripes of 8 KiB and the one they
	// are combined with stay well inside the 256 KiB a core has to itself
	// on the smallest machines this runs on (four Cortex-A72 cores share
	// 1 MiB).
	maxGroup = 16
	// minTile is the least a packed kernel is given of each buffer at a
	// time: below it, loading an output's matrices costs as much as using
	// them.
	minTile = 4 * blockSize
	// matrixBytes is the size of one constant's matrices in a combiner's
	// table.
	matrixBytes = 32
)

// grid holds rows of width bytes a tile at a time: tile t is bytes
// [t*tile, (t+1)*tile) of every row, one row after another. Repair's
// accumulators are far larger than any cache, and every input slice is
// added to all of them; laid out this way, the part of them that one core
// is working on is one run of memory that fits its cache and stays there
// while a whole batch of inputs passes, instead of being fetched from
// memory and written back once for every few inputs.
//
// With a packed kernel the whole blocks of a row are in the packed layout,
// and what follows a row's last whole block is as it is in a file.
type grid struct {
	data  []byte
	rows  int
	width int
	tile  int
}

func (g *grid) tiles() int { return (g.width + g.tile - 1) / g.tile }

// at returns tile t, which holds w bytes of each row.
func (g *grid) at(t int) (b []byte, w int) {
	w = min(g.tile, g.width-t*g.tile)
	off := t * g.tile * g.rows

	return g.data[off : off+w*g.rows], w
}

// source is the input side of combine: rows as wide as the grid they are
// combined into. One of the two fields is set.
type source struct {
	// bufs holds a row per buffer, with its words as they are in a file.
	bufs [][]byte
	// grid holds the rows in the kernel's layout, in tiles of the
	// destination's size.
	grid *grid
}

func (s source) rows() int {
	if s.grid != nil {
		return s.grid.rows
	}

	return len(s.bufs)
}

// combiner multiplies and adds many buffers into a grid on several
// goroutines. One call runs at a time; it keeps its scratch memory between
// calls.
type combiner struct {
	k       *kernel
	workers int
	// table bounds the matrices held for a packed kernel, in bytes. Inputs
	// are taken as many at a time as it has room for.
	table int
	mats  []uint64
	work  []*scratch
}

// scratch is what one goroutine of a combiner needs.
type scratch struct {
	tab       tables
	stage     []byte
	outs, ins [][]byte
	// sums and consts are a deferred kernel's unreduced sums of a tile and
	// the constants of the group of inputs it is adding to them.
	sums   []byte
	consts []uint16
}

// tileSize is how many bytes of each row a tile of a grid of rows rows
// holds for k.
func tileSize(k *kernel, rows int) int {
	if d := k.deferred; d != nil {
		return d.tileSize(rows)
	}

	p := k.packed
	if p == nil {
		return k.stripe
	}

	t := p.cache / max(rows, 1) &^ (blockSize - 1)

	return min(max(t, minTile), p.maxTile)
}

// tableSize is how many bytes of matrices combining a rows of inputs with b
// rows of outputs, or the other way round, needs to take every input at
// once.
func tableSize(k *kernel, a, b int) int {
	p := k.packed
	if p == nil {
		return 0
	}

	up := func(n int) int { return (n + p.group - 1) / p.group * p.group }

	return up(a) * up(b) * matrixBytes
}

// combine adds coef[o*src.rows()+i] times row i of src to row o of dst, for
// every o and i. If fresh, dst is taken to be zeros, whatever it holds.
//
// The work is done a tile at a time, and the goroutines share the tiles
// out, so no two of them write to the same memory. Within a tile a plain
// kernel works as combineStripe does. A packed kernel takes the inputs a
// group at a time: it copies the group's part of the tile next to one
// another in the packed layout, which also brings it into the first-level
// cache, and then updates every output from there, loading and storing each
// output once for the whole group.
func (c *combiner) combine(ctx context.Context, dst *grid, src source, coef []uint16, fresh bool) error {
	ni := src.rows()
	if dst.rows == 0 || dst.width == 0 {
		return nil
	}

	if c.k.deferred != nil && ni > 0 {
		return c.tiles(ctx, dst, func(t int, s *scratch) { c.deferredTile(dst, src, coef, t, s, fresh) })
	}

	p := c.k.packed
	if p == nil || ni == 0 {
		return c.tiles(ctx, dst, func(t int, s *scratch) { c.plainTile(dst, src, coef, t, s, fresh) })
	}

	groups := max(c.table/(matrixBytes*p.group*dst.rows), 1)

	for i0 := 0; i0 < ni; i0 += groups * p.group {
		i1 := min(i0+groups*p.group, ni)

		if err := c.matrices(ctx, dst.rows, ni, i0, i1, coef); err != nil {
			return err
		}

		first := fresh && i0 == 0

		err := c.tiles(ctx, dst, func(t int, s *scratch) { c.packedTile(dst, src, coef, i0, i1, t, s, first) })
		if err != nil {
			return err
		}
	}

	return nil
}

// matrices fills c.mats for inputs [i0, i1) of ni: for each group of
// inputs, for each output, the matrices of the group's constants. A last
// group that is short is filled up with zeros, which add nothing.
func (c *combiner) matrices(ctx context.Context, rows, ni, i0, i1 int, coef []uint16) error {
	g := c.k.packed.group
	groups := (i1 - i0 + g - 1) / g

	if n := groups * rows * g * 4; cap(c.mats) < n {
		c.mats = make([]uint64, n)
	} else {
		c.mats = c.mats[:n]
	}

	mats := c.mats

	return forEach(ctx, rows, c.workers, func(_ context.Context, o int) error {
		for grp := range groups {
			m := mats[(grp*rows+o)*g*4:][:g*4]

			for j := range g {
				var a [4]uint64

				if i := i0 + grp*g + j; i < i1 {
					a = affineMatrices(coef[o*ni+i])
				}

				copy(m[4*j:], a[:])
			}
		}

		return nil
	})
}

// packedTile is combine for tile t and inputs [i0, i1) with a packed
// kernel, whose matrices are in c.mats.
func (c *combiner) packedTile(dst *grid, src source, coef []uint16, i0, i1, t int, s *scratch, fresh bool) {
	p := c.k.packed
	g := p.group
	tile, w := dst.at(t)
	a := t * dst.tile
	whole := w &^ (blockSize - 1)

	if fresh {
		clear(tile)
	}

	var from []byte
	if src.grid != nil {
		from, _ = src.grid.at(t)
	}

	if whole > 0 && len(s.stage) < g*whole {
		s.stage = make([]byte, g*dst.tile)
	}

	for g0 := i0; g0 < i1 && whole > 0; g0 += g {
		for j := 0; j < g && g0+j < i1; j++ {
			i := g0 + j

			if from != nil {
				spread(s.stage[j*blockSize:], g*blockSize, from[i*w:i*w+whole])
			} else {
				p.pack(s.stage[j*blockSize:], g*blockSize, src.bufs[i][a:a+whole])
			}
		}

		// The next group's part of the tile is a few kilobytes in each of
		// as many buffers, too short a run for the processor to see coming.
		// Asking now has it arrive while this group is being multiplied.
		for i := g0 + g; from == nil && i < min(g0+2*g, i1); i++ {
			p.prefetch(src.bufs[i][a : a+whole])
		}

		// Where the last group is short, the stage still holds an earlier
		// group's blocks, and their matrices are zeros.
		p.mulAdd(tile, w, dst.rows, s.stage, whole, c.mats[(g0-i0)/g*dst.rows*g*4:])
	}

	if whole == w {
		return
	}

	// What follows the last whole block is in the file's layout on both
	// sides, and short.
	ni := src.rows()

	for o := range dst.rows {
		out := tile[o*w+whole : o*w+w]

		for i := i0; i < i1; i++ {
			var in []byte

			if from != nil {
				in = from[i*w+whole : i*w+w]
			} else {
				in = src.bufs[i][a+whole : a+w]
			}

			mulAddRegion(c.k, out, in, coef[o*ni+i], &s.tab)
		}
	}
}

// minDeferredTile is the least a deferred kernel is given of each buffer at
// a time, in units: below it, loading a row's constants costs as much as
// using them.
const minDeferredTile = 4

// tileSize is how many bytes of each row a tile of a grid of rows rows
// holds. The unreduced sums of a tile's rows are to stay in the core's
// share of the second-level cache while a batch of inputs passes, and a
// staged group of inputs with one row's sums and the row itself in the
// first.
func (d *deferredKernel) tileSize(rows int) int {
	units := min(d.l2/(max(rows, 1)*d.sums), d.l1/(d.group*d.staged+d.sums+d.unit))

	return max(units, minDeferredTile) * d.unit
}

// deferredTile is combine for tile t with a deferred kernel. The inputs
// are taken a group at a time: the group's part of the tile is staged,
// which also brings it into the first-level cache, and added unreduced to
// the sums of every output. When every input has passed, each output's
// sums are reduced and added to it, once.
func (c *combiner) deferredTile(dst *grid, src source, coef []uint16, t int, s *scratch, fresh bool) {
	d := c.k.deferred
	g := d.group
	tile, w := dst.at(t)
	a := t * dst.tile
	units := w / d.unit
	whole := units * d.unit
	ni := src.rows()

	if fresh {
		clear(tile)
	}

	var from []byte
	if src.grid != nil {
		from, _ = src.grid.at(t)
	}

	in := func(i int) []byte {
		if from != nil {
			return from[i*w : (i+1)*w]
		}

		return src.bufs[i][a : a+w]
	}

	if units > 0 {
		stride := g * d.staged

		if len(s.stage) < units*stride {
			s.stage = make([]byte, dst.tile/d.unit*stride)
		}

		if len(s.sums) < dst.rows*units*d.sums {
			s.sums = make([]byte, dst.rows*(dst.tile/d.unit)*d.sums)
		}

		if len(s.consts) < dst.rows*g {
			s.consts = make([]uint16, dst.rows*g)
		}

		sums := s.sums[:dst.rows*units*d.sums]
		clear(sums)

		for g0 := 0; g0 < ni; g0 += g {
			g1 := min(g0+g, ni)

			for i := g0; i < g1; i++ {
				d.stage(s.stage[(i-g0)*d.staged:], stride, in(i)[:whole])
			}

			// As for a packed kernel: the next group's part of the tile
			// is too short a run for the processor to see coming.
			for i := g1; from == nil && i < min(g1+g, ni); i++ {
				d.prefetch(src.bufs[i][a : a+whole])
			}

			// Where the last group is short, the stage still holds an
			// earlier group's units, and their constants are zeros.
			for o := range dst.rows {
				row := s.consts[o*g : o*g+g]
				clear(row[copy(row, coef[o*ni+g0:o*ni+g1]):])
			}

			d.mulAdd(sums, dst.rows, s.stage, units, s.consts)
		}

		for o := range dst.rows {
			d.reduce(tile[o*w:o*w+whole], sums[o*units*d.sums:(o+1)*units*d.sums])
		}
	}

	if whole == w {
		return
	}

	for o := range dst.rows {
		out := tile[o*w+whole : o*w+w]

		for i := range ni {
			mulAddRegion(c.k, out, in(i)[whole:], coef[o*ni+i], &s.tab)
		}
	}
}

// spread copies the blocks of src to dst, stride bytes apart.
func spread(dst []byte, stride int, src []byte) {
	for b := 0; b*blockSize < len(src); b++ {
		copy(dst[b*stride:b*stride+blockSize], src[b*blockSize:])
	}
}

// plainTile is combine for tile t with a kernel that has no packed form.
func (c *combiner) plainTile(dst *grid, src source, coef []uint16, t int, s *scratch, fresh bool) {
	tile, w := dst.at(t)
	a := t * dst.tile

	if fresh {
		clear(tile)
	}

	s.outs, s.ins = s.outs[:0], s.ins[:0]

	for o := range dst.rows {
		s.outs = append(s.outs, tile[o*w:(o+1)*w])
	}

	if src.grid != nil {
		from, _ := src.grid.at(t)

		for i := range src.grid.rows {
			s.ins = append(s.ins, from[i*w:(i+1)*w])
		}
	}

	for _, b := range src.bufs {
		s.ins = append(s.ins, b[a:a+w])
	}

	if len(s.ins) > 0 {
		combineStripe(c.k, s.outs, s.ins, coef, 0, w, &s.tab)
	}
}

// load copies bufs, whose words are as they are in a file, into rows first
// and up of g, in the kernel's layout.
func (c *combiner) load(ctx context.Context, g *grid, first int, bufs [][]byte) error {
	return c.tiles(ctx, g, func(t int, _ *scratch) {
		tile, w := g.at(t)
		a := t * g.tile
		whole := c.whole(w)

		for r, b := range bufs {
			row := tile[(first+r)*w:][:w]

			if whole > 0 {
				c.k.packed.pack(row, blockSize, b[a:a+whole])
			}

			copy(row[whole:], b[a+whole:a+w])
		}
	})
}

// unload copies the first rows of g into bufs, with their words as they are
// in a file.
func (c *combiner) unload(ctx context.Context, g *grid, bufs [][]byte) error {
	return c.tiles(ctx, g, func(t int, _ *scratch) {
		tile, w := g.at(t)
		a := t * g.tile
		whole := c.whole(w)

		for r, b := range bufs {
			row := tile[r*w:][:w]

			if whole > 0 {
				c.k.packed.unpack(b[a:a+whole], row[:whole])
			}

			copy(b[a+whole:a+w], row[whole:])
		}
	})
}

// whole is how many of a tile's w bytes of a row are in the packed layout.
func (c *combiner) whole(w int) int {
	if c.k.packed == nil {
		return 0
	}

	return w &^ (blockSize - 1)
}

// tiles calls f for every tile of g, on c.workers goroutines, each with
// scratch of its own.
func (c *combiner) tiles(ctx context.Context, g *grid, f func(t int, s *scratch)) error {
	n := g.tiles()
	workers := max(1, min(c.workers, n))

	for len(c.work) < workers {
		c.work = append(c.work, &scratch{})
	}

	var next atomic.Int64

	run := func(s *scratch) {
		for ctx.Err() == nil {
			t := int(next.Add(1)) - 1
			if t >= n {
				return
			}

			f(t, s)
		}
	}

	if workers == 1 {
		run(c.work[0])
		return ctx.Err()
	}

	var wg sync.WaitGroup

	for _, s := range c.work[:workers] {
		wg.Go(func() { run(s) })
	}

	wg.Wait()

	return ctx.Err()
}

// combineStripe adds coef[o*len(ins)+i]*ins[i] to outs[o] for every o and
// i, over bytes [a, b) of every buffer, which is few enough for all the
// buffers of one side to stay in the cache. The smaller side (inputs or
// outputs) is taken maxGroup buffers at a time, which stay in the cache
// while each buffer of the other side passes once. That loads and stores a
// buffer once per group rather than once per multiplication.
func combineStripe(k *kernel, outs, ins [][]byte, coef []uint16, a, b int, t *tables) {
	ni := len(ins)

	if ni <= len(outs) {
		for i0 := 0; i0 < ni; i0 += maxGroup {
			i1 := min(i0+maxGroup, ni)

			for o, out := range outs {
				row := coef[o*ni : o*ni+ni]

				for i := i0; i < i1; i++ {
					mulAddRegion(k, out[a:b], ins[i][a:b], row[i], t)
				}
			}
		}

		return
	}

	for o0 := 0; o0 < len(outs); o0 += maxGroup {
		o1 := min(o0+maxGroup, len(outs))

		for i, in := range ins {
			for o := o0; o < o1; o++ {
				mulAddRegion(k, outs[o][a:b], in[a:b], coef[o*ni+i], t)
			}
		}
	}
}

// defaultWorkers is how many goroutines repair and verification use when
// the caller does not say: every core with the fast path on, one without.
func defaultWorkers() int {
	if serial {
		return 1
	}

	return runtime.GOMAXPROCS(0)
}
