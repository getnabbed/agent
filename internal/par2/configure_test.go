package par2

import (
	"bytes"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// With no options the package works as it started: the scalar loop, one
// MD5 stream to a goroutine, one goroutine.
func TestConfigureOffIsTheScalarPath(t *testing.T) {
	sel := configure(t, Options{})

	if sel.Kernel != "scalar" || sel.MD5Lanes != 1 || sel.Workers != 1 || len(sel.Failed) != 0 || !sel.HasherOK {
		t.Fatalf("got %+v, want the scalar kernel, one lane, one worker", sel)
	}

	if active != scalarKernel || md5Paired || md5Wide || defaultWorkers() != 1 {
		t.Fatalf("got kernel %s, paired %v, wide %v, %d workers", active.name, md5Paired, md5Wide, defaultWorkers())
	}

	if got := NewSliceHasher(1<<20, 1<<20).lanes; got != 1 {
		t.Fatalf("got a slice hasher of %d lanes, want 1", got)
	}

	// Repair, entered the way the agent enters it, runs on that kernel.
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

	if len(used) != 1 || used[0] != scalarKernel {
		t.Fatalf("got repair on %v, want the scalar kernel once", used)
	}
}

func TestConfigureFastTakesTheFirstKernel(t *testing.T) {
	sel := configure(t, Options{Fast: true})

	if sel.Kernel != kernels[0].name || active != kernels[0] || len(sel.Failed) != 0 || !sel.HasherOK {
		t.Fatalf("got %+v on %s, want %s and no failure", sel, active.name, kernels[0].name)
	}

	if sel.Workers != runtime.GOMAXPROCS(0) || defaultWorkers() != sel.Workers {
		t.Fatalf("got %d workers, want every core", sel.Workers)
	}

	wantLanes := 1

	switch {
	case hasMD5Block2 && md5WideCPU:
		wantLanes = md5Lanes
	case hasMD5Block2:
		wantLanes = 2
	}

	if sel.MD5Lanes != wantLanes || md5Paired != hasMD5Block2 || md5Wide != (hasMD5Block2 && md5WideCPU) {
		t.Fatalf("got %d lanes (paired %v, wide %v), want %d", sel.MD5Lanes, md5Paired, md5Wide, wantLanes)
	}
}

// A named kernel is used whether the fast path is on or off; a name
// nobody knows changes nothing.
func TestConfigureByName(t *testing.T) {
	for _, name := range KernelNames() {
		for _, fast := range []bool{false, true} {
			if sel := configure(t, Options{Fast: fast, Kernel: name}); sel.Kernel != name || active.name != name {
				t.Fatalf("got kernel %s for the name %s (fast %v)", sel.Kernel, name, fast)
			}
		}
	}

	var buf bytes.Buffer

	log := slog.New(slog.NewTextHandler(&buf, nil))

	if sel := configure(t, Options{Kernel: "no-such-kernel", Log: log}); sel.Kernel != "scalar" {
		t.Fatalf("got kernel %s for an unknown name with the fast path off, want scalar", sel.Kernel)
	}

	if sel := configure(t, Options{Fast: true, Kernel: "no-such-kernel", Log: log}); sel.Kernel != kernels[0].name {
		t.Fatalf("got kernel %s for an unknown name, want the default %s", sel.Kernel, kernels[0].name)
	}

	if sel := configure(t, Options{Fast: true, Kernel: "auto"}); sel.Kernel != kernels[0].name {
		t.Fatalf("got kernel %s for auto, want %s", sel.Kernel, kernels[0].name)
	}

	if !strings.Contains(buf.String(), "no-such-kernel") {
		t.Fatalf("an unknown kernel name was not logged:\n%s", buf.String())
	}
}

// brokenKernel is like the kernel it wraps, with one bit wrong: in the
// one-buffer form, or only in the form that combines many buffers.
func brokenKernel(k *kernel, combined bool) *kernel {
	bad := *k
	bad.name = "broken-" + k.name

	// Added to, not flipped: a routine called twice on the same memory
	// must not undo its own damage.
	flip := func(dst []byte) {
		if len(dst) > 40 {
			dst[40]++
		}
	}

	switch {
	case !combined:
		bad.mulAdd = func(dst, src []byte, t *tables) {
			k.mulAdd(dst, src, t)
			flip(dst)
		}
	case k.packed != nil:
		p := *k.packed
		p.mulAdd = func(dst []byte, pitch, rows int, src []byte, n int, mat []uint64) {
			k.packed.mulAdd(dst, pitch, rows, src, n, mat)
			flip(dst)
		}
		bad.packed = &p
	case k.deferred != nil:
		d := *k.deferred
		d.reduce = func(dst, sums []byte) {
			k.deferred.reduce(dst, sums)
			flip(dst)
		}
		bad.deferred = &d
	default:
		return nil
	}

	return &bad
}

// A kernel that computes wrongly is caught when the agent starts, logged
// with the processor's features, and the next one that passes is used.
func TestSelfTestStepsDownFromABrokenKernel(t *testing.T) {
	old := kernels

	t.Cleanup(func() {
		kernels = old

		Configure(testOptions())
	})

	for _, k := range old {
		for _, combined := range []bool{false, true} {
			bad := brokenKernel(k, combined)
			if bad == nil {
				continue
			}

			kernels = append([]*kernel{bad}, old...)

			var buf bytes.Buffer

			sel := Configure(Options{Fast: true, Log: slog.New(slog.NewTextHandler(&buf, nil))})

			if sel.Kernel != old[0].name || !slices.Equal(sel.Failed, []string{bad.name}) {
				t.Fatalf("%s (combined %v): got %+v, want %s after one failure", bad.name, combined, sel, old[0].name)
			}

			logged := buf.String()
			if !strings.Contains(logged, "level=ERROR") || !strings.Contains(logged, "kernel="+bad.name) || !strings.Contains(logged, runtime.GOARCH) {
				t.Fatalf("%s: failure not logged as an error with the kernel and processor:\n%s", bad.name, logged)
			}
		}
	}

	// Every kernel broken: the scalar code is what is left.
	var all []*kernel
	for _, k := range old {
		all = append(all, brokenKernel(k, false))
	}

	kernels = all

	sel := Configure(Options{Fast: true, Log: slog.New(slog.DiscardHandler)})
	if sel.Kernel != "scalar" || len(sel.Failed) != len(all) || active != scalarKernel {
		t.Fatalf("got %+v, want the scalar kernel after %d failures", sel, len(all))
	}

	// A broken kernel that was named steps down the same way.
	kernels = append([]*kernel{brokenKernel(old[0], false)}, old...)

	sel = Configure(Options{Kernel: kernels[0].name, Log: slog.New(slog.DiscardHandler)})
	if sel.Kernel != old[0].name || len(sel.Failed) != 1 {
		t.Fatalf("got %+v for a named broken kernel, want %s", sel, old[0].name)
	}
}

// The MD5 routines are assembly and cannot be swapped, so the hook spoils
// their answer.
func TestSelfTestStepsDownFromBrokenMD5(t *testing.T) {
	if !hasMD5Block2 {
		t.Skip("no MD5 routine of the package's own on this architecture")
	}

	t.Cleanup(func() {
		selfTestFault = nil

		Configure(testOptions())
	})

	var buf bytes.Buffer

	log := slog.New(slog.NewTextHandler(&buf, nil))

	if md5WideCPU {
		selfTestFault = func(name string) bool { return name == md5WideName }

		sel := Configure(Options{Fast: true, Hasher: true, Log: log})
		if sel.MD5Lanes != 2 || md5Wide || !md5Paired || !sel.HasherOK || !slices.Equal(sel.Failed, []string{md5WideName}) {
			t.Fatalf("got %+v (wide %v, paired %v), want two lanes after the sixteen failed", sel, md5Wide, md5Paired)
		}

		if !strings.Contains(buf.String(), "level=ERROR") || !strings.Contains(buf.String(), "kernel="+md5WideName) {
			t.Fatalf("failure not logged:\n%s", buf.String())
		}
	}

	buf.Reset()

	selfTestFault = func(name string) bool { return name == md5PairName }

	for _, o := range []Options{{Fast: true, Log: log}, {Hasher: true, Log: log}} {
		sel := Configure(o)
		if sel.MD5Lanes != 1 || md5Wide || md5Paired || sel.HasherOK || !slices.Equal(sel.Failed, []string{md5PairName}) {
			t.Fatalf("%+v: got %+v (wide %v, paired %v), want one lane and no hasher", o, sel, md5Wide, md5Paired)
		}
	}

	if !strings.Contains(buf.String(), "kernel="+md5PairName) {
		t.Fatalf("failure not logged:\n%s", buf.String())
	}

	// With neither the fast path nor a hasher, the routine is not used and
	// not checked.
	if sel := Configure(Options{Log: log}); !sel.HasherOK || len(sel.Failed) != 0 {
		t.Fatalf("got %+v with nothing to check", sel)
	}
}

// Every kernel passes its check, and the whole of it is quick: it runs
// each time the agent starts.
func TestSelfTestPassesAndIsQuick(t *testing.T) {
	gf() // the field's tables are built once, on first use

	for _, k := range kernels {
		if err := checkKernel(k); err != nil {
			t.Fatalf("%s: %v", k.name, err)
		}
	}

	if hasMD5Block2 {
		if err := checkMD5Pairs(); err != nil {
			t.Fatal(err)
		}
	}

	if md5WideCPU {
		if err := checkMD5Wide(); err != nil {
			t.Fatal(err)
		}
	}

	best := time.Hour

	for range 5 {
		start := time.Now()

		Configure(Options{Fast: true, Hasher: true})

		best = min(best, time.Since(start))
	}

	Configure(testOptions())

	t.Logf("self-test with the fast path on: %v (best of 5)", best)

	if !raceBuild && best > 20*time.Millisecond {
		t.Fatalf("self-test took %v, want well under 20 ms", best)
	}
}
