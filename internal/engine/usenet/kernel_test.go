package usenet

import (
	"bytes"
	"math/rand/v2"
	"os"
	"runtime"
	"testing"

	"golang.org/x/sys/cpu"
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

	for _, k := range kernels {
		for _, tok := range tokens {
			for _, tok2 := range []string{"", "=", "\r\n", "\r\n."} {
				for at := 0; at+len(tok)+len(tok2) <= 110; at++ {
					src := bytes.Clone(plain)
					copy(src[at:], tok)
					copy(src[at+len(tok):], tok2)

					for _, n := range []int{len(src), 2 + 64, 2 + 37} {
						for _, pos := range []int{2, 3, 9} {
							if at+len(tok)+len(tok2) <= n {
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

// TestKernelSelection checks which kernel a connection's reader gets: the
// fastest one the CPU has unless the environment names another, and the
// portable one for a name that is unknown here.
func TestKernelSelection(t *testing.T) {
	if got := selectKernel(""); got != kernels[0] {
		t.Fatalf("got kernel %s by default, want the fastest, %s", kernelName(got), kernels[0].name)
	}

	if got := selectKernel("auto"); got != kernels[0] {
		t.Fatalf("got kernel %s for auto, want the fastest, %s", kernelName(got), kernels[0].name)
	}

	if got := selectKernel("scalar"); got != nil {
		t.Fatalf("got kernel %s for scalar, want none", got.name)
	}

	for _, name := range []string{"portable", "no such kernel"} {
		if got := selectKernel(name); got != portableKernel {
			t.Fatalf("got kernel %s for %q, want portable", kernelName(got), name)
		}
	}

	for _, k := range kernels {
		if got := selectKernel(k.name); got != k {
			t.Fatalf("got kernel %s for %q", kernelName(got), k.name)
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

	// What a new connection decodes with is what the environment selects.
	want := selectKernel(os.Getenv(yencEnv))
	if got := newArticleReader().kern; got != want {
		t.Fatalf("got kernel %s in a new reader, want %s", kernelName(got), kernelName(want))
	}
}
