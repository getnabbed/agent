package par2

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"testing"
)

// mulAddReference adds c*src to dst with the scalar code of gf16.go: the
// log tables, field.table and the word loop the package started with.
func mulAddReference(dst, src []byte, c uint16) {
	g := gf()

	var tab mulTable
	g.table(c, &tab)

	n := min(len(dst), len(src)) / 2
	d, s := make([]uint16, n), make([]uint16, n)

	for i := range n {
		d[i] = binary.LittleEndian.Uint16(dst[2*i:])
		s[i] = binary.LittleEndian.Uint16(src[2*i:])
	}

	mulAdd(d, s, &tab)

	for i, w := range d {
		binary.LittleEndian.PutUint16(dst[2*i:], w)
	}
}

// stride is the step through the multipliers: all of them, or every fifth
// under the race detector.
func stride() int {
	if raceBuild {
		return 5
	}

	return 1
}

// rounds is n, or a fifth of it under the race detector.
func rounds(n int) int {
	if raceBuild {
		return max(1, n/5)
	}

	return n
}

// useKernel makes k the active kernel for the rest of the test.
func useKernel(t *testing.T, k *kernel) {
	t.Helper()

	old := active
	active = k

	t.Cleanup(func() { active = old })
}

// eachKernel runs f once per kernel this CPU supports.
func eachKernel(t *testing.T, f func(t *testing.T, k *kernel)) {
	t.Helper()

	for _, k := range kernels {
		t.Run(k.name, func(t *testing.T) { f(t, k) })
	}
}

func TestKernelsIncludePortable(t *testing.T) {
	if kernels[len(kernels)-1] != portableKernel {
		t.Fatal("got no portable kernel at the end of the list")
	}

	names := make([]string, len(kernels))
	for i, k := range kernels {
		names[i] = k.name
	}

	t.Logf("kernels: %v, active: %s", names, active.name)
}

// The tables built by doubling equal the ones built from the log tables.
func TestPrepareMatchesFieldTable(t *testing.T) {
	g := gf()

	var (
		want mulTable
		got  tables
	)

	for c := range 1 << 16 {
		g.table(uint16(c), &want)

		prepareWide(uint16(c), &got)
		if got.wide != want {
			t.Fatalf("c=%d: got a wide table differing from field.table", c)
		}

		prepareSplit(uint16(c), &got)
		prepareAffine(uint16(c), &got)

		for k := range 4 {
			for n := range 16 {
				w := g.mul(uint16(c), uint16(n)<<(4*k))
				if got.split[k][n] != byte(w) || got.split[4+k][n] != byte(w>>8) {
					t.Fatalf("c=%d: got split table %d entry %d = %02x%02x, want %04x", c, k, n, got.split[4+k][n], got.split[k][n], w)
				}
			}
		}

		// Apply the bit matrices as GF2P8AFFINEQB would to a few words.
		for _, w := range []uint16{1, 0x8000, 0x1234, 0xffff, uint16(c)} {
			lo, hi := byte(w), byte(w>>8)
			pl := affineByte(got.affine[0], lo) ^ affineByte(got.affine[1], hi)
			ph := affineByte(got.affine[2], lo) ^ affineByte(got.affine[3], hi)

			if p := g.mul(uint16(c), w); pl != byte(p) || ph != byte(p>>8) {
				t.Fatalf("c=%d: got %d*c = %02x%02x by bit matrix, want %04x", c, w, ph, pl, p)
			}
		}
	}
}

// affineByte is GF2P8AFFINEQB for one byte, as Intel's manual defines it:
// result bit i is the parity of x AND byte 7-i of the matrix.
func affineByte(m uint64, x byte) byte {
	var r byte

	for i := range 8 {
		row := byte(m >> (8 * (7 - i)))
		r |= byte(bits.OnesCount8(row&x)&1) << i
	}

	return r
}

// Every multiplier, on buffers short enough to try them all, at every
// length around the kernels' block sizes and at odd alignments.
func TestKernelsMatchReferenceForEveryMultiplier(t *testing.T) {
	eachKernel(t, func(t *testing.T, k *kernel) {
		rng := rand.New(rand.NewPCG(1, 2))
		lengths := []int{0, 2, 4, 6, 30, 32, 34, 62, 64, 66, 94, 96, 126, 128, 130, 190, 258}

		src := make([]byte, 512)
		dst := make([]byte, 512)
		want := make([]byte, 512)

		var tab tables

		for c := 0; c < 1<<16; c += stride() {
			n := lengths[c%len(lengths)]
			so, do := c>>4&7, c>>7&7

			fill(rng, src)
			fill(rng, dst)
			copy(want, dst)

			mulAddReference(want[do:do+n], src[so:so+n], uint16(c))
			mulAddRegion(k, dst[do:do+n], src[so:so+n], uint16(c), &tab)

			if !bytes.Equal(dst, want) {
				t.Fatalf("c=%d n=%d src+%d dst+%d: got a product differing from the reference (or a write outside dst)", c, n, so, do)
			}
		}
	})
}

// Every length from 0 to a few blocks, at every alignment of source and
// destination within a word of memory, with the bytes around dst checked.
func TestKernelsMatchReferenceForEveryLength(t *testing.T) {
	eachKernel(t, func(t *testing.T, k *kernel) {
		rng := rand.New(rand.NewPCG(3, 4))

		src := make([]byte, 400)
		dst := make([]byte, 400)
		want := make([]byte, 400)

		var tab tables

		for n := 0; n <= 300; n++ {
			for align := range 16 {
				so, do := align&3, align>>2
				c := uint16(rng.Uint32())

				fill(rng, src)
				fill(rng, dst)
				copy(want, dst)

				// An odd length leaves its last byte alone.
				mulAddReference(want[do:do+n], src[so:so+n], c)
				mulAddRegion(k, dst[do:do+n], src[so:so+n], c, &tab)

				if !bytes.Equal(dst, want) {
					t.Fatalf("c=%d n=%d src+%d dst+%d: got a product differing from the reference (or a write outside dst)", c, n, so, do)
				}
			}
		}
	})
}

// Long random buffers, the multipliers 0 and 1 included, and dst == src,
// which doubles as multiplication by c+1.
func TestKernelsMatchReferenceOnLongBuffers(t *testing.T) {
	eachKernel(t, func(t *testing.T, k *kernel) {
		rng := rand.New(rand.NewPCG(5, 6))

		var tab tables

		for round := range rounds(200) {
			n := 2 * rng.IntN(70000)
			c := uint16(rng.Uint32())

			switch round % 10 {
			case 0:
				c = 0
			case 1:
				c = 1
			case 2:
				n = 1 << 17
			}

			src := make([]byte, n)
			dst := make([]byte, n)
			fill(rng, src)
			fill(rng, dst)

			want := bytes.Clone(dst)
			mulAddReference(want, src, c)
			mulAddRegion(k, dst, src, c, &tab)

			if !bytes.Equal(dst, want) {
				t.Fatalf("c=%d n=%d: got a product differing from the reference", c, n)
			}

			want = bytes.Clone(src)
			mulAddReference(want, bytes.Clone(src), c)
			mulAddRegion(k, src, src, c, &tab)

			if !bytes.Equal(src, want) {
				t.Fatalf("c=%d n=%d in place: got a product differing from the reference", c, n)
			}
		}
	})
}

func fill(rng *rand.Rand, b []byte) {
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
}

func FuzzKernels(f *testing.F) {
	f.Add([]byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef!!"), uint16(2), uint8(0))
	f.Add(bytes.Repeat([]byte{0xff, 0x80, 0x01}, 100), uint16(0x100b), uint8(3))
	f.Add([]byte{1, 2, 3}, uint16(65535), uint8(1))

	f.Fuzz(func(t *testing.T, data []byte, c uint16, skew uint8) {
		// The first half is the source and the second the destination,
		// each started a few bytes in to vary the alignment.
		half := len(data) / 2
		so, do := int(skew&7), int(skew>>3&7)

		if half < so || half < do {
			return
		}

		n := half - max(so, do)
		src := data[so : so+n]

		var tab tables

		want := bytes.Clone(data[half:])
		mulAddReference(want[do:do+n], src, c)

		for _, k := range kernels {
			got := bytes.Clone(data[half:])
			mulAddRegion(k, got[do:do+n], src, c, &tab)

			if !bytes.Equal(got, want) {
				t.Fatalf("%s: c=%d n=%d: got a product differing from the reference", k.name, c, n)
			}
		}
	})
}

func BenchmarkKernels(b *testing.B) {
	for _, k := range kernels {
		for _, size := range []int{8 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/%dK", k.name, size>>10), func(b *testing.B) {
				src := make([]byte, size)
				dst := make([]byte, size)
				fill(rand.New(rand.NewPCG(7, 8)), src)

				var tab tables
				k.prepare(12345, &tab)

				b.SetBytes(int64(size))

				for b.Loop() {
					k.mulAdd(dst, src, &tab)
				}
			})
		}
	}
}

func BenchmarkPrepare(b *testing.B) {
	for _, k := range kernels {
		b.Run(k.name, func(b *testing.B) {
			var tab tables

			c := uint16(1)
			for b.Loop() {
				c += 7
				k.prepare(c, &tab)
			}
		})
	}
}

// BenchmarkCombine is repair's inner work: 16 input slices of 768,000 bytes
// combined into 28 accumulators, as for a 1 GiB set with 2% of its slices
// lost. The rate counts every multiplication's bytes. "flat" is the same
// work done a whole slice at a time, the way repair started out.
func BenchmarkCombine(b *testing.B) {
	const size, nin, nout = 768000, 16, 28

	rng := rand.New(rand.NewPCG(9, 10))
	ins, outs := buffers(nin, size), buffers(nout, size)

	for _, in := range ins {
		fill(rng, in)
	}

	coef := make([]uint16, nin*nout)
	for i := range coef {
		coef[i] = uint16(2 + rng.IntN(65000))
	}

	for _, k := range kernels {
		for _, workers := range []int{1, defaultWorkers()} {
			b.Run(fmt.Sprintf("%s/workers=%d", k.name, workers), func(b *testing.B) {
				b.SetBytes(size * nin * nout)

				for b.Loop() {
					if err := combine(context.Background(), k, outs, ins, coef, workers); err != nil {
						b.Fatal(err)
					}
				}
			})
		}

		b.Run(k.name+"/flat", func(b *testing.B) {
			b.SetBytes(size * nin * nout)

			var t tables

			for b.Loop() {
				for i, in := range ins {
					for o, out := range outs {
						mulAddRegion(k, out, in, coef[o*nin+i], &t)
					}
				}
			}
		})
	}
}
