package par2

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"fmt"
	"log/slog"
	"runtime"
	"slices"

	"golang.org/x/sys/cpu"
)

// Options choose what Verify, Repair and the Hashers run on. The zero
// value is the way the package started: the scalar multiply loop, one
// MD5 stream to a goroutine, files and slices one after another.
type Options struct {
	// Fast turns on the vector GF(2^16) kernels, MD5 on several lanes and
	// work on every core.
	Fast bool
	// Hasher says a Hasher will be used, which hashes on the package's own
	// MD5 routine where there is one: it is then checked too.
	Hasher bool
	// Kernel names the GF(2^16) kernel to use, whatever Fast says: one of
	// the names bench/armcheck prints, "portable" or "scalar". Empty or
	// "auto" leaves the choice to Fast. It is for diagnosis: every kernel
	// gives the same bytes.
	Kernel string
	// Log is told of a kernel that fails its check. Nil means
	// slog.Default.
	Log *slog.Logger
}

// Selection is what Configure chose.
type Selection struct {
	// Kernel is the GF(2^16) kernel repair runs on.
	Kernel string
	// MD5Lanes is how many MD5 streams are hashed in step: 1, 2 or 16.
	MD5Lanes int
	// Workers is how many goroutines verification and repair use when
	// their options do not say.
	Workers int
	// Failed names the kernels that gave a wrong answer when checked and
	// were passed over.
	Failed []string
	// HasherOK is false when the MD5 routine a Hasher runs on failed its
	// check: files must then not be hashed while they are written.
	HasherOK bool
}

// current is what Configure last chose.
var current = Selection{Kernel: scalarKernel.name, MD5Lanes: 1, Workers: 1, HasherOK: true}

// Current returns what Configure last chose: the scalar path until it is
// called.
func Current() Selection {
	out := current
	out.Failed = slices.Clone(out.Failed)

	return out
}

// serial makes verification and repair use one goroutine when their
// options do not ask for more. Configure sets it.
var serial = true

// selfTestFault, when set, is asked before each check of a kernel that
// cannot be replaced by another function (the MD5 routines are assembly
// called by name). Answering true spoils what the kernel computed, as a
// broken one would. Tests use it.
var selfTestFault func(kernel string) bool

// Configure chooses the implementations the package uses from now on and
// returns the choice. Call it once, before the first Verify, Repair or
// Hasher; it is not safe to call while any of them runs.
//
// Each vector kernel it selects is first run on a few kilobytes of fixed
// input and compared with the scalar code. One that differs is logged as
// an error, with the processor's features, and the next that passes is
// used instead; the scalar code is the last resort.
func Configure(o Options) Selection {
	current = choose(o)

	return Current()
}

// choose is Configure without the record of what was chosen.
func choose(o Options) Selection {
	log := o.Log
	if log == nil {
		log = slog.Default()
	}

	sel := Selection{MD5Lanes: 1, Workers: 1, HasherOK: true}

	serial = !o.Fast
	if o.Fast {
		sel.Workers = runtime.GOMAXPROCS(0)
	}

	active = scalarKernel

	for _, k := range candidates(o, log) {
		if err := checkKernel(k); err != nil {
			log.Error("par2 kernel failed its self-test; not using it", "kernel", k.name, "err", err, "cpu", cpuFeatures())
			sel.Failed = append(sel.Failed, k.name)

			continue
		}

		active = k

		break
	}

	sel.Kernel = active.name
	md5Paired, md5Wide = false, false

	if !hasMD5Block2 || (!o.Fast && !o.Hasher) {
		return sel
	}

	if err := checkMD5Pairs(); err != nil {
		log.Error("par2 kernel failed its self-test; not using it", "kernel", md5PairName, "err", err, "cpu", cpuFeatures())
		sel.Failed = append(sel.Failed, md5PairName)
		sel.HasherOK = false

		return sel
	}

	if !o.Fast {
		return sel
	}

	md5Paired, sel.MD5Lanes = true, 2

	if !md5WideCPU {
		return sel
	}

	if err := checkMD5Wide(); err != nil {
		log.Error("par2 kernel failed its self-test; not using it", "kernel", md5WideName, "err", err, "cpu", cpuFeatures())
		sel.Failed = append(sel.Failed, md5WideName)

		return sel
	}

	md5Wide, sel.MD5Lanes = true, md5Lanes

	return sel
}

// Names of the MD5 routines in logs and in Selection.Failed.
const (
	md5PairName = "md5x2"
	md5WideName = "md5x16"
)

// candidates returns the kernels to try, in order, ahead of the scalar
// one.
func candidates(o Options, log *slog.Logger) []*kernel {
	if o.Kernel != "" && o.Kernel != "auto" {
		k, ok := kernelByName(o.Kernel)
		switch {
		case ok && k == scalarKernel:
			return nil
		case ok:
			// The named one, then the slower ones after it.
			return kernels[slices.Index(kernels, k):]
		}

		log.Warn("unknown par2 kernel named; ignoring it", "kernel", o.Kernel)
	}

	if o.Fast {
		return kernels
	}

	return nil
}

// KernelNames returns the GF(2^16) kernels this processor can run,
// fastest first.
func KernelNames() []string {
	out := make([]string, 0, len(kernels)+1)
	for _, k := range kernels {
		out = append(out, k.name)
	}

	return append(out, scalarKernel.name)
}

// cpuFeatures names the processor features the kernels are chosen by, for
// the log line of a failed check.
func cpuFeatures() string {
	var has []string

	for _, f := range []struct {
		name string
		on   bool
	}{
		{"ssse3", cpu.X86.HasSSSE3}, {"avx2", cpu.X86.HasAVX2},
		{"avx512f", cpu.X86.HasAVX512F}, {"avx512bw", cpu.X86.HasAVX512BW}, {"avx512vbmi", cpu.X86.HasAVX512VBMI},
		{"asimd", cpu.ARM64.HasASIMD}, {"pmull", cpu.ARM64.HasPMULL},
	} {
		if f.on {
			has = append(has, f.name)
		}
	}

	return fmt.Sprintf("%s %v, kernels %v", runtime.GOARCH, has, KernelNames())
}

// The self-test's shape: more inputs than any kernel takes at a time, two
// outputs, and a width of several whole blocks and a tail, in tiles of two
// blocks.
const (
	testInputs = 7
	testRows   = 2
	testWidth  = 5*blockSize + 38
	testTile   = 2 * blockSize
)

// testBytes fills b from a fixed sequence, with runs of zeros and of ones
// among it.
func testBytes(b []byte, seed uint32) {
	for i := range b {
		seed = seed*1664525 + 1013904223
		b[i] = byte(seed >> 24)
	}

	if len(b) >= 96 {
		clear(b[16:48])

		for i := 64; i < 96; i++ {
			b[i] = 0xff
		}
	}
}

// testCoef are the constants the self-test multiplies by: the special
// ones, the ends of the field and ordinary ones.
var testCoef = [testRows * testInputs]uint16{
	0, 1, 2, 0xffff, 0x8000, 0x1234, 0x100b,
	0xabcd, 3, 0x00ff, 0xff00, 1, 0x4321, 0,
}

// checkKernel runs k in every form repair uses it and compares what it
// computes with the scalar kernel: one buffer added to another, buffers
// combined into accumulators that are zero and that are not, and a grid
// combined into another.
func checkKernel(k *kernel) error {
	if k == scalarKernel {
		return nil
	}

	var (
		ins  = make([][]byte, testInputs)
		want = make([][]byte, testRows)
		tab  tables
	)

	for i := range ins {
		ins[i] = make([]byte, testWidth)
		testBytes(ins[i], uint32(i+1))
	}

	// One buffer, at a length that ends inside a block and off its start.
	for _, c := range testCoef {
		got, ref := make([]byte, testWidth), make([]byte, testWidth)
		testBytes(got, 99)
		testBytes(ref, 99)

		mulAddRegion(k, got[2:], ins[0][:testWidth-2], c, &tab)
		mulAddRegion(scalarKernel, ref[2:], ins[0][:testWidth-2], c, &tab)

		if !bytes.Equal(got, ref) {
			return fmt.Errorf("multiply-add by %#04x differs from the scalar code", c)
		}
	}

	for o := range want {
		want[o] = make([]byte, testWidth)
		testBytes(want[o], uint32(50+o))
	}

	start := [][]byte{bytes.Clone(want[0]), bytes.Clone(want[1])}

	for o := range want {
		for i, in := range ins {
			mulAddRegion(scalarKernel, want[o], in, testCoef[o*testInputs+i], &tab)
		}
	}

	ctx := context.Background()
	c := &combiner{k: k, workers: 1, table: tableSize(k, testInputs, testRows)}
	acc := &grid{data: make([]byte, testRows*testWidth), rows: testRows, width: testWidth, tile: testTile}

	if err := c.load(ctx, acc, 0, start); err != nil {
		return err
	}

	if err := c.combine(ctx, acc, source{bufs: ins}, testCoef[:], false); err != nil {
		return err
	}

	got := [][]byte{make([]byte, testWidth), make([]byte, testWidth)}
	if err := c.unload(ctx, acc, got); err != nil {
		return err
	}

	if !bytes.Equal(got[0], want[0]) || !bytes.Equal(got[1], want[1]) {
		return fmt.Errorf("combining %d buffers differs from the scalar code", testInputs)
	}

	// The same from a grid into zeros, as lost slices are rebuilt.
	src := &grid{data: make([]byte, testInputs*testWidth), rows: testInputs, width: testWidth, tile: testTile}
	if err := c.load(ctx, src, 0, ins); err != nil {
		return err
	}

	if err := c.combine(ctx, acc, source{grid: src}, testCoef[:], true); err != nil {
		return err
	}

	if err := c.unload(ctx, acc, got); err != nil {
		return err
	}

	for o := range want {
		clear(want[o])

		for i, in := range ins {
			mulAddRegion(scalarKernel, want[o], in, testCoef[o*testInputs+i], &tab)
		}

		if !bytes.Equal(got[o], want[o]) {
			return fmt.Errorf("combining a grid of %d rows differs from the scalar code", testInputs)
		}
	}

	return nil
}

// md5TestLens are the lengths of the streams the MD5 checks hash: around
// the block and padding boundaries, empty, and long enough for several
// blocks in step.
var md5TestLens = [md5Lanes]int{0, 1, 55, 56, 63, 64, 65, 119, 120, 128, 191, 256, 257, 640, 1000, 2048}

// checkMD5 hashes md5TestLens streams with write, in two pieces each, and
// compares the digests with crypto/md5's.
func checkMD5(name string, lanes int, write func(ms []*md5Stream, ps [][]byte)) error {
	var (
		data = make([]byte, 2048)
		ms   = make([]*md5Stream, lanes)
		ps   = make([][]byte, lanes)
	)

	testBytes(data, 7)

	for i := range ms {
		ms[i] = &md5Stream{}
		ms[i].reset()
	}

	// First about a third of each stream, then the rest: a stream holds
	// part of a block between the two.
	for _, part := range [2]func(n int) (int, int){
		func(n int) (int, int) { return 0, n / 3 },
		func(n int) (int, int) { return n / 3, n },
	} {
		for i := range ps {
			lo, hi := part(md5TestLens[(i*5)%md5Lanes])
			ps[i] = data[lo:hi]
		}

		write(ms, ps)
	}

	for i, m := range ms {
		n := md5TestLens[(i*5)%md5Lanes]
		got := m.sum()

		if selfTestFault != nil && selfTestFault(name) {
			got[0] ^= 1
		}

		if got != md5.Sum(data[:n]) { //nolint:gosec // see import
			return fmt.Errorf("md5 of %d bytes in lane %d of %d differs from crypto/md5", n, i, lanes)
		}
	}

	return nil
}

// checkMD5Pairs checks the routine every md5Stream runs on, two streams
// at a time and one alone.
func checkMD5Pairs() error {
	if err := checkMD5(md5PairName, 2, func(ms []*md5Stream, ps [][]byte) { md5Write2(ms[0], ps[0], ms[1], ps[1]) }); err != nil {
		return err
	}

	return checkMD5(md5PairName, 1, func(ms []*md5Stream, ps [][]byte) { ms[0].write(ps[0]) })
}

// checkMD5Wide checks the sixteen-lane routine with every lane in use
// and with a few, which leaves the rest idle.
func checkMD5Wide() error {
	old := md5Wide
	md5Wide = true

	defer func() { md5Wide = old }()

	for _, lanes := range []int{md5Lanes, md5WideMin + 1} {
		if err := checkMD5(md5WideName, lanes, md5WriteMany); err != nil {
			return err
		}
	}

	return nil
}
