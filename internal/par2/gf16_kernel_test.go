package par2

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/testsize"
)

// mulAddReference adds c*src to dst with the scalar code of gf16.go: the
// log tables, field.table and the word loop the package started with, the
// last two in the copies refTable and refMulAdd.
func mulAddReference(dst, src []byte, c uint16) {
	g := gf()

	var tab mulTable
	refTable(g, c, &tab)

	n := min(len(dst), len(src)) / 2
	d, s := make([]uint16, n), make([]uint16, n)

	for i := range n {
		d[i] = binary.LittleEndian.Uint16(dst[2*i:])
		s[i] = binary.LittleEndian.Uint16(src[2*i:])
	}

	refMulAdd(d, s, &tab)

	for i, w := range d {
		binary.LittleEndian.PutUint16(dst[2*i:], w)
	}
}

// stride is the step through the multipliers: all of them, every fifth
// under the race detector, and every 25th when coverage is counted there
// as well (testsize), where the same arithmetic costs several times more
// again. 25 shares no factor with the lengths, alignments and block
// sizes the tests derive from the multiplier, so each of those still
// takes every value.
func stride() int {
	switch {
	case testsize.Reduced():
		return 25
	case raceBuild:
		return 5
	}

	return 1
}

// rounds is n, a fifth of it under the race detector, and a 25th when
// coverage is counted there as well: see stride.
func rounds(n int) int {
	switch {
	case testsize.Reduced():
		return max(1, n/25)
	case raceBuild:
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

// eachKernel runs f once per kernel this CPU supports, the scalar one
// included.
func eachKernel(t *testing.T, f func(t *testing.T, k *kernel)) {
	t.Helper()

	for _, k := range append(slices.Clip(kernels), scalarKernel) {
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

	// Every multiplier, or every fifth under the race detector with
	// coverage (testsize): one goroutine, tables against tables.
	for c := 0; c < 1<<16; c += testsize.Pick(1, 5) {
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

// buffers makes n buffers of size bytes.
func buffers(n int, size int64) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, size)
	}

	return out
}

// BenchmarkCombine is repair's inner work at two shapes: 16 input slices of
// 768,000 bytes combined into 28 accumulators, as for a 1 GiB set with 2%
// of its slices lost, and one batch of a 4 GiB release in 100 MiB volumes
// that lost 120 articles. The rate counts every multiplication's bytes.
// "flat" is the same work done a whole slice at a time, the way repair
// started out.
func BenchmarkCombine(b *testing.B) {
	shapes := []struct {
		name            string
		size, nin, nout int
	}{
		{"28x16", 768000, 16, 28},
		{"120x125", 716800, 125, 120},
	}

	for _, sh := range shapes {
		rng := rand.New(rand.NewPCG(9, 10))
		ins := buffers(sh.nin, int64(sh.size))

		for _, in := range ins {
			fill(rng, in[:4096])

			for done := 4096; done < len(in); done *= 2 {
				copy(in[done:], in[:done])
			}
		}

		coef := make([]uint16, sh.nin*sh.nout)
		for i := range coef {
			coef[i] = uint16(2 + rng.IntN(65000))
		}

		work := int64(sh.size) * int64(sh.nin) * int64(sh.nout)

		for _, k := range kernels {
			for _, workers := range []int{1, defaultWorkers()} {
				b.Run(fmt.Sprintf("%s/%s/workers=%d", sh.name, k.name, workers), func(b *testing.B) {
					b.SetBytes(work)

					c := &combiner{k: k, workers: workers, table: tableSize(k, sh.nin, sh.nout)}
					dst := &grid{data: make([]byte, sh.nout*sh.size), rows: sh.nout, width: sh.size, tile: tileSize(k, sh.nout)}

					for b.Loop() {
						if err := c.combine(context.Background(), dst, source{bufs: ins}, coef, false); err != nil {
							b.Fatal(err)
						}
					}
				})
			}

			if sh.nout > 28 {
				continue
			}

			b.Run(sh.name+"/"+k.name+"/flat", func(b *testing.B) {
				b.SetBytes(work)

				outs := buffers(sh.nout, int64(sh.size))

				var t tables

				for b.Loop() {
					for i, in := range ins {
						for o, out := range outs {
							mulAddRegion(k, out, in, coef[o*sh.nin+i], &t)
						}
					}
				}
			})
		}
	}
}

// cpuFlags returns the flags line of /proc/cpuinfo as a set, or nil where
// there is none.
func cpuFlags() map[string]bool {
	raw, err := os.ReadFile("/proc/cpuinfo")
	if err != nil {
		return nil
	}

	for line := range strings.SplitSeq(string(raw), "\n") {
		name, list, ok := strings.Cut(line, ":")
		if !ok || (strings.TrimSpace(name) != "flags" && strings.TrimSpace(name) != "Features") {
			continue
		}

		flags := map[string]bool{}
		for f := range strings.FieldsSeq(list) {
			flags[f] = true
		}

		return flags
	}

	return nil
}

// Repair, entered the way the agent enters it, runs on the fastest kernel
// this processor has. What the processor has is read from the operating
// system rather than from the detection under test, so a kernel that is
// never registered, or registered after the choice is made, fails here.
func TestRepairUsesTheFastestKernel(t *testing.T) {
	if name := os.Getenv(kernelEnv); name != "" && name != "auto" {
		t.Skipf("%s=%s chose the kernel", kernelEnv, name)
	}

	configure(t, Options{Fast: true})

	var used []*kernel

	repairKernelHook = func(k *kernel) { used = append(used, k) }

	t.Cleanup(func() { repairKernelHook = nil })

	fx := smallSet()
	dir := fx.layout(t)
	set := fx.load(t, dir)
	damage(t, dir, "movie.mkv", 4096, 2)

	if _, err := repairDir(t, dir, set, fx.names(), RepairOptions{}); err != nil {
		t.Fatal(err)
	}

	if len(used) != 1 {
		t.Fatalf("got %d repairs reporting a kernel, want 1", len(used))
	}

	if used[0] != kernels[0] {
		t.Fatalf("got repair on kernel %q, want the first of the list, %q", used[0].name, kernels[0].name)
	}

	flags := cpuFlags()
	if flags == nil {
		t.Skip("no /proc/cpuinfo to check the list of kernels against")
	}

	has := func(names ...string) bool {
		for _, n := range names {
			if !flags[n] {
				return false
			}
		}

		return true
	}

	want := "portable"

	switch runtime.GOARCH {
	case "amd64":
		switch {
		case has("gfni", "avx2", "avx512f", "avx512bw", "avx512vbmi"):
			want = "gfni512"
		case has("gfni", "avx2"):
			want = "gfni"
		case has("avx2"):
			want = "avx2"
		case has("ssse3"):
			want = "ssse3"
		}
	case "arm64":
		if has("asimd") {
			want = "neon-clmul"
		}
	}

	if used[0].name != want {
		t.Fatalf("got repair on kernel %q, want %q for a processor with these features", used[0].name, want)
	}

	if want == "gfni512" && used[0].packed == nil {
		t.Fatal("got the gfni512 kernel without its packed form")
	}
}
