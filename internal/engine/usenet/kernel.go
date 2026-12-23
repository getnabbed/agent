package usenet

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"math/bits"
	"runtime"
	"slices"
	"sync"

	"golang.org/x/sys/cpu"
)

// A kernel decodes the common sequences of yEnc data lines as they arrive
// from the server, dot-stuffed and with CRLF line ends, and leaves the rest
// to the byte-wise reader in article.go.
//
// decode reads src from pos, with at least two bytes before pos, and writes
// decoded bytes to dst, which has room for len(src)-pos+kernelRoom bytes.
// The reader's state at pos is the one inferState gives for the two bytes
// before it. decode consumes nSrc bytes, stops wherever it likes, and
// returns the bytes written and the CRs it dropped as part of CRLF. Where
// it stops, the state must again be what inferState gives for the last two
// bytes. What it consumed must decode as the byte-wise reader would
// decode it: it never consumes a stuffed dot, a line starting with "=y", a
// CR or LF outside a CRLF pair, or an escape before '=', CR or LF.
type kernel struct {
	name   string
	decode func(dst, src []byte, pos int) (nSrc, nDst, nCR int)
	// minLen is the least input worth a call.
	minLen int
	// skip is how many bytes the byte-wise reader takes after a call that
	// consumed nothing, to get past what stopped it.
	skip int
}

var portableKernel = &kernel{name: "portable", decode: decodeSWAR, minLen: 16, skip: 2}

// kernels lists the kernels this CPU can run, fastest first. Vector kernels
// are added by the architecture files.
var kernels = []*kernel{portableKernel}

// baseKernel is the kernel of a reader made outside an engine, which is
// how tests and benchmarks make them: none, so a byte at a time, unless a
// test sets one. An engine gives its connections the kernel its options
// chose.
var baseKernel *kernel

// scalarName names the byte-wise reader alone, with no kernel.
const scalarName = "scalar"

// kernelName is k's name, or scalarName for none.
func kernelName(k *kernel) string {
	if k == nil {
		return scalarName
	}

	return k.name
}

// KernelNames returns the yEnc kernels this processor can run, fastest
// first, ending with "scalar": the byte-wise reader alone.
func KernelNames() []string {
	out := make([]string, 0, len(kernels)+1)
	for _, k := range kernels {
		out = append(out, k.name)
	}

	return append(out, scalarName)
}

// kernelChecks remembers which kernels passed selfTestKernel, so that the
// engines of one process check each once.
var kernelChecks sync.Map // *kernel -> error

// chooseKernel returns the kernel articles are decoded with, and the
// names of those that failed their check and were passed over.
//
// With the fast path on it is the fastest kernel the processor has: a
// vector one, or the portable one, a word at a time in Go, where there is
// none. With it off there is no kernel: the reader decodes a byte at a
// time, as the agent did before it had kernels. name, when it is not
// empty or "auto", overrides both: a kernel of KernelNames. It is for
// diagnosis; every kernel decodes to the same bytes. A name unknown here
// is logged and ignored.
//
// Every kernel is checked before use: it decodes a few kilobytes of fixed
// input, which the byte-wise reader decodes too. One that differs is
// logged as an error with the processor's features, and the next slower
// one is tried; the byte-wise reader alone is the last resort.
func chooseKernel(on bool, name string, log *slog.Logger) (k *kernel, failed []string) {
	var try []*kernel
	if on {
		try = kernels
	}

	switch i := slices.IndexFunc(kernels, func(k *kernel) bool { return k.name == name }); {
	case name == "", name == "auto":
	case name == scalarName:
		return nil, nil
	case i >= 0:
		try = kernels[i:]
	default:
		log.Warn("unknown yenc kernel named; ignoring it", "kernel", name, "known", KernelNames())
	}

	for _, k := range try {
		err, checked := kernelChecks.Load(k)
		if !checked {
			err, _ = kernelChecks.LoadOrStore(k, selfTestKernel(k))
		}

		if err == nil {
			return k, failed
		}

		log.Error("yenc kernel failed its self-test; not using it", "kernel", k.name, "err", err, "cpu", cpuFeatures())
		failed = append(failed, k.name)
	}

	return nil, failed
}

// cpuFeatures names the processor features the kernels are chosen by, for
// the log line of a failed check.
func cpuFeatures() string {
	var has []string

	for _, f := range []struct {
		name string
		on   bool
	}{
		{"ssse3", cpu.X86.HasSSSE3}, {"sse4.1", cpu.X86.HasSSE41}, {"popcnt", cpu.X86.HasPOPCNT},
		{"avx2", cpu.X86.HasAVX2}, {"asimd", cpu.ARM64.HasASIMD},
	} {
		if f.on {
			has = append(has, f.name)
		}
	}

	return fmt.Sprintf("%s %v, kernels %v", runtime.GOARCH, has, KernelNames())
}

// selfTestPayload is what selfTestKernel decodes: every byte value, so every
// escape, runs of the bytes that encode to dots, CR, LF and '=', and
// pseudo-random bytes between them.
func selfTestPayload() []byte {
	out := make([]byte, 0, 6<<10)

	for i := range 256 {
		out = append(out, byte(i))
	}

	// 0x04 encodes to '.', 0x13 to '=', 0xd6 to NUL, 0xe0 to LF, 0xe3 to CR.
	for _, c := range []byte{0x04, 0x13, 0xd6, 0xe0, 0xe3} {
		for range 70 {
			out = append(out, c)
		}

		out = append(out, 0x04, c, 0x04, 0x13, c)
	}

	seed := uint32(42)
	for len(out) < cap(out) {
		seed = seed*1664525 + 1013904223
		out = append(out, byte(seed>>24))
	}

	return out
}

// selfTestKernel decodes a fixed article with k and with the byte-wise
// reader alone and reports the first difference. The article is decoded
// from three offsets of the payload, which moves every line break and
// escape against the kernel's blocks, and fed whole and in pieces of two
// sizes, which starts the kernel in the middle of lines and escapes.
func selfTestKernel(k *kernel) error {
	payload := selfTestPayload()
	br := bufio.NewReaderSize(nil, readBufBytes)

	for _, off := range []int{0, 1, 7} {
		data := payload[off:]

		// The article as it is on the wire, dots stuffed.
		var wire []byte

		for line := range bytes.SplitAfterSeq(EncodeYEnc("selftest.bin", int64(len(data)), 1, data, 1, 1), []byte("\n")) {
			if len(line) > 0 && line[0] == '.' {
				wire = append(wire, '.')
			}

			wire = append(wire, line...)
		}

		wire = append(wire, ".\r\n"...)

		want, err := decodeWith(nil, br, wire, len(wire))
		if err != nil || !bytes.Equal(want, data) {
			return fmt.Errorf("the byte-wise reader failed on the article at offset %d: %w", off, err)
		}

		for _, piece := range []int{len(wire), 1000, 37} {
			got, err := decodeWith(k, br, wire, piece)
			if err != nil {
				return fmt.Errorf("article at offset %d in pieces of %d: %w", off, piece, err)
			}

			if !bytes.Equal(got, want) {
				return fmt.Errorf("article at offset %d in pieces of %d decodes differently from the byte-wise reader", off, piece)
			}
		}
	}

	return nil
}

// decodeWith reads the article wire through br, piece bytes at a time,
// with k and returns what it decodes to.
func decodeWith(k *kernel, br *bufio.Reader, wire []byte, piece int) ([]byte, error) {
	br.Reset(&pieceReader{data: wire, piece: piece})

	part, err := readArticle(br, &articleReader{kern: k})
	if err != nil {
		return nil, err
	}

	defer part.Release()

	return bytes.Clone(part.Data), nil
}

// pieceReader reads data at most piece bytes at a time.
type pieceReader struct {
	data  []byte
	piece int
}

func (r *pieceReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}

	n := copy(p[:min(len(p), r.piece)], r.data)
	r.data = r.data[n:]

	return n, nil
}

const (
	swarOnes  = 0x0101010101010101
	swarHighs = 0x8080808080808080
)

// swarSpecial has the high bit set in every byte of w that is '=', CR or
// LF. Bytes above the first match may be marked falsely.
func swarSpecial(w uint64) uint64 {
	a := w ^ swarOnes*'='
	b := w ^ swarOnes*'\n'
	c := w ^ swarOnes*'\r'

	return ((a-swarOnes)&^a | (b-swarOnes)&^b | (c-swarOnes)&^c) & swarHighs
}

// swarSub42 subtracts 42 from every byte of w.
func swarSub42(w uint64) uint64 {
	return ((w | swarHighs) - swarOnes*42) ^ (^w & swarHighs)
}

// swarSpecialNarrow is swarSpecial on four bytes.
func swarSpecialNarrow(w uint32) uint32 {
	const ones, highs = swarOnes & 0xffffffff, swarHighs & 0xffffffff

	a := w ^ ones*'='
	b := w ^ ones*'\n'
	c := w ^ ones*'\r'

	return ((a-ones)&^a | (b-ones)&^b | (c-ones)&^c) & highs
}

// swarSub42Narrow is swarSub42 on four bytes.
func swarSub42Narrow(w uint32) uint32 {
	const ones, highs = swarOnes & 0xffffffff, swarHighs & 0xffffffff

	return ((w | highs) - ones*42) ^ (^w & highs)
}

// decodeSWAR is the portable kernel: a machine word at a time while none
// of its bytes is '=', CR or LF, and the plain cases of those three inline.
func decodeSWAR(dst, src []byte, pos int) (nSrc, nDst, nCR int) {
	i, j, n := pos, 0, len(src)
	if n-i < 8 {
		return 0, 0, 0
	}

	// The state on entry, from the two bytes before pos.
	lineStart := false

	switch src[i-1] {
	case '=':
		c := src[i]
		if c == '=' || c == '\r' || c == '\n' || (c == 'y' && src[i-2] == '\n') {
			return 0, 0, 0
		}

		dst[0] = c - 64 - 42
		i, j = i+1, 1
	case '\r':
		if src[i] != '\n' {
			return 0, 0, 0
		}

		i++
		lineStart = true
	case '\n':
		lineStart = true
	}

	for {
		if lineStart {
			// A stuffed dot, a control line and a bare LF are not for the kernel.
			if n-i < 2 {
				break
			}

			c := src[i]
			if c == '.' || c == '\n' || (c == '=' && src[i+1] == 'y') {
				break
			}

			lineStart = false
		}

		// Words of the machine's size: on a 32-bit processor a 64-bit word
		// is two registers and every operation on it two instructions or
		// more, with too few registers to hold them. Both loops stop at
		// the first '=', CR or LF, or with fewer than eight bytes left.
		if bits.UintSize == 64 {
			for n-i >= 8 {
				w := binary.LittleEndian.Uint64(src[i:])
				binary.LittleEndian.PutUint64(dst[j:], swarSub42(w))

				if m := swarSpecial(w); m != 0 {
					k := bits.TrailingZeros64(m) >> 3
					i, j = i+k, j+k

					break
				}

				i, j = i+8, j+8
			}
		} else {
			for n-i >= 8 {
				w := word32(src, i)
				putWord32(dst, j, swarSub42Narrow(w))

				if m := swarSpecialNarrow(w); m != 0 {
					k := bits.TrailingZeros32(m) >> 3
					i, j = i+k, j+k

					break
				}

				i, j = i+4, j+4
			}
		}

		// src[i] is '=', CR or LF, unless the input ran out.
		if n-i < 8 {
			break
		}

		c := src[i]
		if c == '=' {
			e := src[i+1]
			if e == '=' || e == '\r' || e == '\n' {
				break
			}

			dst[j] = e - 64 - 42
			i, j = i+2, j+1

			continue
		}

		if c != '\r' || src[i+1] != '\n' {
			break
		}

		i += 2
		nCR++
		lineStart = true
	}

	return i - pos, j, nCR
}
