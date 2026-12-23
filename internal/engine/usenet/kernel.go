package usenet

import (
	"encoding/binary"
	"math/bits"
	"os"
	"sync"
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

// yencEnv selects the decoder kernel: "auto" or unset for the fastest the
// CPU supports, "portable" for the pure Go one, "scalar" for none, or the
// name of a vector kernel.
const yencEnv = "NABBED_YENC"

var portableKernel = &kernel{name: "portable", decode: decodeSWAR, minLen: 16, skip: 2}

// kernels lists the kernels this CPU can run, fastest first. Vector kernels
// are added by the architecture files.
var kernels = []*kernel{portableKernel}

// kernelByName returns the named kernel. "scalar" is the byte-wise reader
// alone, so its kernel is nil.
func kernelByName(name string) (k *kernel, ok bool) {
	switch name {
	case "", "auto":
		return kernels[0], true
	case "scalar":
		return nil, true
	}

	for _, k := range kernels {
		if k.name == name {
			return k, true
		}
	}

	return nil, false
}

// selectKernel returns the kernel a value of yencEnv names.
func selectKernel(name string) *kernel {
	k, ok := kernelByName(name)
	if !ok {
		// An unknown or unsupported name must not change results, only speed.
		return portableKernel
	}

	return k
}

// activeKernel is the kernel the environment selects. It is chosen at the
// first call and not when the package's variables are set: the
// architecture files add their kernels in init functions, which run later.
var activeKernel = sync.OnceValue(func() *kernel { return selectKernel(os.Getenv(yencEnv)) })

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
