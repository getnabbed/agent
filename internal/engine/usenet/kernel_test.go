package usenet

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/cpu"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/testsize"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// checkKernel calls kernel k on src from pos and checks its contract: what
// it consumed is what the byte-wise reader decodes from the state the two
// bytes before pos imply, it left the reader in the state its last two
// bytes imply, and it stayed inside dst.
func checkKernel(t testing.TB, k *kernel, src []byte, pos int) (nSrc int) {
	t.Helper()

	const guard = 32

	room := len(src) - pos + kernelRoom
	dst := bytes.Repeat([]byte{0xA5}, room+guard)

	nSrc, nDst, nCR := k.decode(dst[:room], src, pos)
	if nSrc < 0 || nSrc > len(src)-pos || nDst < 0 || nDst > nSrc || nCR < 0 || nCR > nSrc {
		t.Fatalf("kernel %s: consumed %d of %d, wrote %d, %d CRs\n src %q pos %d", k.name, nSrc, len(src)-pos, nDst, nCR, src, pos)
	}

	for i, c := range dst[room:] {
		if c != 0xA5 {
			t.Fatalf("kernel %s wrote %d bytes past its room\n src %q pos %d", k.name, i+1, src, pos)
		}
	}

	if nSrc == 0 {
		if nDst != 0 || nCR != 0 {
			t.Fatalf("kernel %s consumed nothing but reports %d bytes, %d CRs\n src %q pos %d", k.name, nDst, nCR, src, pos)
		}

		return 0
	}

	a := &articleReader{part: &Part{}, mode: modeData, st: inferState(src[pos-2], src[pos-1])}

	for i, c := range src[pos : pos+nSrc] {
		a.raw(c)

		if a.mode != modeData || a.err != nil || a.yErr != nil {
			t.Fatalf("kernel %s consumed %d bytes, but byte %d is not plain data\n src %q pos %d", k.name, nSrc, i, src, pos)
		}
	}

	if !bytes.Equal(a.part.Data, dst[:nDst]) {
		t.Fatalf("kernel %s decoded %d bytes to\n %q, want\n %q\n src %q pos %d", k.name, nSrc, dst[:nDst], a.part.Data, src, pos)
	}

	if a.unstuffed != nSrc-nCR {
		t.Fatalf("kernel %s consumed %d bytes with %d CRs, want %d unstuffed bytes\n src %q pos %d", k.name, nSrc, nCR, a.unstuffed, src, pos)
	}

	if want := inferState(src[pos+nSrc-2], src[pos+nSrc-1]); a.st != want {
		t.Fatalf("kernel %s stopped after %d bytes in state %+v, which its last bytes give as %+v\n src %q pos %d", k.name, nSrc, a.st, want, src, pos)
	}

	return nSrc
}

// TestKernelContract checks every kernel on generated data lines, started
// at every offset of short inputs.
func TestKernelContract(t *testing.T) {
	inputs, seed := diffCases(t, 4000), diffSeed()

	for _, k := range kernels {
		consumed, total := 0, 0

		for i := range inputs {
			rng := rand.New(rand.NewPCG(seed+2, uint64(i)))
			src := genSoup(rng, nil, rng.IntN(1+rng.IntN(400)), []int{0, 1, 2, 5, 15, 40}[rng.IntN(6)])

			pos := 2
			if len(src) > 2 && rng.IntN(3) > 0 {
				pos = 2 + rng.IntN(len(src)-1)
			}

			if len(src) < pos {
				continue
			}

			consumed += checkKernel(t, k, src, pos)
			total += len(src) - pos
		}

		t.Logf("kernel %s consumed %d of %d bytes", k.name, consumed, total)
	}
}

// TestKernelEveryPosition puts every special sequence at every position of
// an otherwise ordinary stretch, so that it meets every boundary of a
// kernel's blocks, the start and the end of the input.
func TestKernelEveryPosition(t *testing.T) {
	plain := make([]byte, 150)
	for i := range plain {
		plain[i] = byte('A' + i%26)
	}

	tokens := append([]string{"=", "\r", "\n", ".", "y", "\r\n", "=J", "\r\n=J", "=\r\n", "\r\n\r\n", "\r\n.x", "\r\n..x", "\r\n=yx", "\r\n=\r\n"}, soupTokens...)

	// Every sequence at every position is checked with three lengths of
	// input from three starting points: nine calls, fewer where the
	// sequence does not fit the shorter inputs. Under the race detector
	// with coverage (testsize), where the byte-wise reader that each call
	// is checked against takes microseconds a byte, every seventh call is
	// made. Seven is less than nine and shares no factor with it or with a
	// block's 16 or 32 bytes: every sequence is still put at every
	// position where all nine fit, and every position is still met with
	// each length and each starting point, by other sequences in turn.
	// Nothing here runs on a second goroutine, so the race detector loses
	// nothing.
	every, calls := testsize.Pick(1, 7), 0

	for _, k := range kernels {
		for _, tok := range tokens {
			for _, tok2 := range []string{"", "=", "\r\n", "\r\n."} {
				for at := 0; at+len(tok)+len(tok2) <= 110; at++ {
					src := bytes.Clone(plain)
					copy(src[at:], tok)
					copy(src[at+len(tok):], tok2)

					for _, n := range []int{len(src), 2 + 64, 2 + 37} {
						for _, pos := range []int{2, 3, 9} {
							if at+len(tok)+len(tok2) > n {
								continue
							}

							if calls++; calls%every == 0 {
								checkKernel(t, k, src[:n], pos)
							}
						}
					}
				}
			}
		}
	}
}

// TestKernelProgress checks that a kernel gets through well-formed data
// lines without help: a correct kernel that stops too often is slow.
func TestKernelProgress(t *testing.T) {
	payload := benchPayload()

	var enc bytes.Buffer
	yencDataLines(&enc, payload, 128)

	for _, k := range kernels {
		a := &articleReader{kern: k}
		a.reset()
		a.mode, a.st = modeData, lineState{dot: dotBegin, start: true}

		calls, byKernel := 0, 0
		a.kern = &kernel{name: k.name, minLen: k.minLen, skip: k.skip, decode: func(dst, src []byte, pos int) (int, int, int) {
			nSrc, nDst, nCR := k.decode(dst, src, pos)
			calls++
			byKernel += nSrc

			return nSrc, nDst, nCR
		}}

		wire := stuffDots(enc.Bytes())
		if n := a.feed(wire); n != len(wire) || !bytes.Equal(a.part.Data, payload) {
			t.Fatalf("kernel %s: consumed %d of %d bytes, decoded data equal: %v", k.name, n, len(wire), bytes.Equal(a.part.Data, payload))
		}

		t.Logf("kernel %s: %d calls took %.2f%% of %d bytes", k.name, calls, 100*float64(byKernel)/float64(len(wire)), len(wire))

		if byKernel < len(wire)*9/10 {
			t.Errorf("kernel %s took only %d of %d bytes", k.name, byKernel, len(wire))
		}

		a.part.Release()
	}
}

// TestKernelSelection checks which kernel an engine's connections get:
// the portable one with the fast path off, the fastest the CPU has with
// it on, and the one named whichever it is.
func TestKernelSelection(t *testing.T) {
	log := slog.New(slog.DiscardHandler)

	choose := func(on bool, name string) *kernel {
		k, failed := chooseKernel(on, name, log)
		if len(failed) != 0 {
			t.Fatalf("kernels %v failed their self-test", failed)
		}

		return k
	}

	for _, name := range []string{"", "auto", "no such kernel"} {
		if got := choose(true, name); got != kernels[0] {
			t.Fatalf("got kernel %s for %q with the fast path on, want the fastest, %s", kernelName(got), name, kernels[0].name)
		}

		if got := choose(false, name); got != nil {
			t.Fatalf("got kernel %s for %q with the fast path off, want none: the byte-wise reader", kernelName(got), name)
		}
	}

	for _, on := range []bool{false, true} {
		if got := choose(on, "scalar"); got != nil {
			t.Fatalf("got kernel %s for scalar, want none", got.name)
		}

		for _, k := range kernels {
			if got := choose(on, k.name); got != k {
				t.Fatalf("got kernel %s for %q (fast path %v)", kernelName(got), k.name, on)
			}
		}
	}

	// The vector kernels must be in the list by the time one is chosen.
	fastest := "portable"

	switch {
	case runtime.GOARCH == "arm64":
		fastest = "neon"
	case runtime.GOARCH == "amd64" && cpu.X86.HasAVX2 && cpu.X86.HasPOPCNT:
		fastest = "avx2"
	case runtime.GOARCH == "amd64" && cpu.X86.HasSSSE3 && cpu.X86.HasSSE41 && cpu.X86.HasPOPCNT:
		fastest = "sse4"
	}

	if kernels[0].name != fastest {
		t.Fatalf("got %s as the fastest kernel on this CPU, want %s", kernels[0].name, fastest)
	}

	if names := KernelNames(); names[0] != fastest || names[len(names)-1] != "scalar" || len(names) != len(kernels)+1 {
		t.Fatalf("got kernel names %v", names)
	}
}

// An engine's connections decode with the kernel its options chose: over
// a real connection to the fake server, not only in the reader's field.
func TestEngineConnectionsUseTheChosenKernel(t *testing.T) {
	s := newFakeNNTP(t, "", "")

	for _, tc := range []struct {
		opts []Option
		want string
	}{
		{nil, "scalar"},
		{[]Option{WithFast(fast.None)}, "scalar"},
		{[]Option{WithFast(fast.All &^ fast.YEnc)}, "scalar"},
		{[]Option{WithYEncKernel("portable")}, "portable"},
		{[]Option{WithFast(fast.YEnc)}, kernels[0].name},
		{[]Option{WithYEncKernel("scalar")}, "scalar"},
		{[]Option{WithFast(fast.YEnc), WithYEncKernel("portable")}, "portable"},
		{[]Option{WithYEncKernel(kernels[0].name)}, kernels[0].name},
	} {
		e := New(slog.New(slog.DiscardHandler), tc.opts...)
		e.SetProvider("p", s.provider("", "", 2))

		if got, failed := e.YEncKernel(); got != tc.want || len(failed) != 0 {
			t.Fatalf("got kernel %s (failed %v), want %s", got, failed, tc.want)
		}

		c, err := e.pool("p").dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}

		if got := kernelName(c.articles.kern); got != tc.want {
			t.Fatalf("got kernel %s on a connection, want %s", got, tc.want)
		}

		_ = c.close()
		_ = e.Close()
	}
}

// brokenYEnc is k with one decoded byte in a thousand wrong.
func brokenYEnc(k *kernel) *kernel {
	bad := *k
	bad.name = "broken-" + k.name
	calls := 0

	bad.decode = func(dst, src []byte, pos int) (nSrc, nDst, nCR int) {
		nSrc, nDst, nCR = k.decode(dst, src, pos)

		if calls++; nDst > 0 && calls%3 == 0 {
			dst[nDst-1] ^= 0x20
		}

		return nSrc, nDst, nCR
	}

	return &bad
}

// A kernel that decodes wrongly is caught when the engine is made, logged
// as an error with the processor's features, and the next one that passes
// is used; with none left the byte-wise reader works alone. The download
// says so on its timeline.
func TestSelfTestStepsDownFromABrokenKernel(t *testing.T) {
	old := kernels

	t.Cleanup(func() { kernels = old })

	for _, k := range old {
		if err := selfTestKernel(k); err != nil {
			t.Fatalf("kernel %s fails its self-test: %v", k.name, err)
		}

		bad := brokenYEnc(k)
		kernels = append([]*kernel{bad}, old...)

		var buf bytes.Buffer

		got, failed := chooseKernel(true, "", slog.New(slog.NewTextHandler(&buf, nil)))
		if got != old[0] || !slices.Equal(failed, []string{bad.name}) {
			t.Fatalf("got kernel %s after %v failed, want %s after %s", kernelName(got), failed, old[0].name, bad.name)
		}

		logged := buf.String()
		if !strings.Contains(logged, "level=ERROR") || !strings.Contains(logged, "kernel="+bad.name) || !strings.Contains(logged, runtime.GOARCH) {
			t.Fatalf("failure not logged as an error with the kernel and processor:\n%s", logged)
		}

		// Named, it steps down the same way.
		if got, failed := chooseKernel(false, bad.name, slog.New(slog.DiscardHandler)); got != old[0] || len(failed) != 1 {
			t.Fatalf("got kernel %s (failed %v) for a named broken kernel", kernelName(got), failed)
		}
	}

	var all []*kernel
	for _, k := range old {
		all = append(all, brokenYEnc(k))
	}

	kernels = all

	if got, failed := chooseKernel(true, "", slog.New(slog.DiscardHandler)); got != nil || len(failed) != len(all) {
		t.Fatalf("got kernel %s after %d of %d failed, want the byte-wise reader alone", kernelName(got), len(failed), len(all))
	}

	// A download with the broken kernel first still gets every byte right,
	// and its note names the kernel that failed.
	kernels = append([]*kernel{brokenYEnc(old[0])}, old...)

	s := newFakeNNTP(t, "", "")
	job, files := buildJob(t, s, map[string][]byte{"movie.mkv": randBytes(300_000)}, 50_000, nil)
	job.Notes = &engine.Notes{}

	e := New(slog.New(slog.DiscardHandler), WithFast(fast.YEnc))
	t.Cleanup(func() { _ = e.Close() })
	e.SetProvider("p", s.provider("", "", 2))

	if _, err := e.Download(context.Background(), job, func(engine.Progress) {}); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(job.Dir, "data", "movie.mkv"))
	if err != nil || !bytes.Equal(got, files["movie.mkv"]) {
		t.Fatalf("downloaded file differs (%v)", err)
	}

	note := pathsNote(t, job.Notes.Drain())
	if note == nil || note.GetSeverity() != pb.Severity_SEVERITY_WARNING || note.GetAttrs()["gave_up"] != "yenc" ||
		!strings.Contains(note.GetAttrs()["reasons"], kernels[0].name+" failed its self-test") || note.GetAttrs()["detail.yenc"] != old[0].name {
		t.Fatalf("got note %v, want a warning that names the failed kernel and the one used", note)
	}
}

// The check itself is quick: it runs whenever an engine is made. Its cost is
// a fixed amount of decoding, so the bound is counted in byte-wise decodes of
// the same payload on this machine, not in milliseconds: an emulated or busy
// machine is slow at both, and one that is slow at the self-test alone fails.
func TestSelfTestIsQuick(t *testing.T) {
	// The self-test costs 4 to 12 decodes wherever it was measured (amd64,
	// 386, with the race detector and with coverage).
	const limit = 50

	payload := selfTestPayload()
	wire := append(stuffDots(EncodeYEnc("selftest.bin", int64(len(payload)), 1, payload, 1, 1)), ".\r\n"...)
	br := bufio.NewReaderSize(nil, readBufBytes)
	one, best := time.Hour, time.Hour

	for range 5 {
		start := time.Now()

		if _, err := decodeWith(nil, br, wire, len(wire)); err != nil {
			t.Fatal(err)
		}

		one = min(one, time.Since(start))
		start = time.Now()

		for _, k := range kernels[:1] {
			if err := selfTestKernel(k); err != nil {
				t.Fatal(err)
			}
		}

		best = min(best, time.Since(start))
	}

	t.Logf("self-test of %s: %v, one byte-wise decode of its payload: %v (each the best of 5)", kernels[0].name, best, one)

	if best > limit*one {
		t.Fatalf("self-test took %v, want at most %d byte-wise decodes of its payload (%v each)", best, limit, one)
	}
}

// pathsNote returns the fast.paths note among notes, or nil.
func pathsNote(t *testing.T, notes []*pb.Note) *pb.Note {
	t.Helper()

	var found *pb.Note

	for _, n := range notes {
		if n.GetCode() == engine.CodeFastPaths {
			if found != nil {
				t.Fatalf("got two fast.paths notes: %v and %v", found, n)
			}

			found = n
		}
	}

	return found
}

// otherNotes returns notes without the fast.paths note, for the tests
// that are about the others.
func otherNotes(notes []*pb.Note) []*pb.Note {
	return slices.DeleteFunc(notes, func(n *pb.Note) bool { return n.GetCode() == engine.CodeFastPaths })
}
