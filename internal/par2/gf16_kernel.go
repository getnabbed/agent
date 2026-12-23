package par2

import (
	"crypto/subtle"
	"encoding/binary"
	"math/bits"
)

// Region multiplication: dst ^= c*src over buffers of 16-bit little-endian
// words, the inner loop of repair. The scalar code in gf16.go stays the
// reference; every kernel here is tested against it.
//
// The vector kernels use split 4-bit tables (Plank, Greenan and Miller,
// "Screaming Fast Galois Field Arithmetic Using Intel SIMD Instructions",
// FAST 2013): a word is four nibbles, c*word is the XOR of one 16-entry
// lookup per nibble, and a byte shuffle (PSHUFB, TBL) does sixteen or
// thirty-two such lookups at once. The low and high bytes of the words are
// separated first so each lookup yields one byte of the product.

// tables is what the kernels need to multiply by one constant. A kernel's
// prepare fills the part its mulAdd reads.
type tables struct {
	// split[k][n] is the low byte and split[4+k][n] the high byte of
	// c*(n<<4k), for the vector kernels and every kernel's tail.
	split [8][16]byte
	// affine holds c as four 8x8 bit matrices in GF2P8AFFINEQB's layout:
	// low byte to low byte, high to low, low to high, high to high.
	affine [4]uint64
	// wide is the 256-entry form the portable kernel reads.
	wide mulTable
	c    uint16
}

// kernel is one implementation of region multiplication.
type kernel struct {
	name    string
	prepare func(c uint16, t *tables)
	// mulAdd adds c*src to dst for the t prepared for c. Both are the same
	// even length and either the same memory or disjoint.
	mulAdd func(dst, src []byte, t *tables)
	// stripe is how many bytes of each buffer the kernel should be given at
	// a time when many buffers are combined: large enough that preparing a
	// constant is cheap beside using it, small enough to stay in the cache.
	stripe int
	// packed, when not nil, is a faster way to combine many buffers, which
	// combine uses in place of mulAdd.
	packed *packedKernel
	// deferred, when not nil, is another faster way to combine many
	// buffers. A kernel has at most one of the two.
	deferred *deferredKernel
}

// deferredKernel multiplies several inputs into one output at a time and
// leaves the reduction for later: products are summed unreduced, three
// times the size of the words they come from, and one reduction at the end
// of a batch of inputs serves them all. Buffers keep their words as they
// are in a file. What is left of a buffer after its last whole unit is
// left to the kernel's mulAdd.
type deferredKernel struct {
	// group is how many inputs mulAdd takes.
	group int
	// unit is how many bytes of a buffer the kernel works on at a time,
	// staged the bytes of a unit staged for mulAdd and sums the bytes of
	// its unreduced sums.
	unit, staged, sums int
	// l1 and l2 are the bytes of first and second-level cache a goroutine
	// may count on, from which the tile is sized.
	l1, l2 int
	// stage writes the units of src to dst as mulAdd reads them, stride
	// bytes apart.
	stage func(dst []byte, stride int, src []byte)
	// mulAdd adds group inputs, each times a constant, to each of rows
	// rows of sums, a row after another, each of units units. The inputs
	// lie interleaved a unit at a time in stage, and consts holds group
	// constants for each row.
	mulAdd func(sums []byte, rows int, stage []byte, units int, consts []uint16)
	// reduce adds the reduced sums to dst, a whole number of units.
	reduce func(dst, sums []byte)
	// prefetch asks for b to be brought into the cache.
	prefetch func(b []byte)
}

// blockSize is the unit of the packed layout: the low bytes of 64 words
// followed by their high bytes. With the two kinds of byte apart, a kernel
// multiplies without separating them first and putting them back after,
// which costs more than the multiplication itself.
const blockSize = 128

// packedKernel multiplies in the packed layout, several inputs into one
// output at a time. Every length it is given is a positive multiple of
// blockSize; what is left of a buffer after its last whole block stays as
// it is in the file and is left to the kernel's mulAdd.
type packedKernel struct {
	// group is how many inputs mulAdd takes.
	group int
	// maxTile is the most bytes of each buffer to work on at a time: a
	// group of inputs that long stays in the first-level cache. cache is
	// how many bytes of outputs to keep at hand while inputs pass.
	maxTile, cache int
	// pack writes the blocks of src to dst in the packed layout, stride
	// bytes apart.
	pack func(dst []byte, stride int, src []byte)
	// unpack is the inverse of pack with a stride of blockSize. dst may be
	// src.
	unpack func(dst, src []byte)
	// mulAdd adds group inputs, each times a constant, to each of rows
	// outputs: output r is the n bytes at dst[r*pitch:]. The inputs lie
	// interleaved a block at a time in src, and mat holds four matrices
	// (affineMatrices) for each input of each output, an output after
	// another.
	mulAdd func(dst []byte, pitch, rows int, src []byte, n int, mat []uint64)
	// prefetch asks for b to be brought into the cache.
	prefetch func(b []byte)
}

// basis returns c*2^j for j below 16: the columns of multiplication by c
// as a bit matrix. Doubling needs no log tables.
func basis(c uint16) (b [16]uint16) {
	x := uint32(c)

	for j := range b {
		b[j] = uint16(x)
		x <<= 1
		x ^= gfPoly & -(x >> 16)
	}

	return b
}

// Multiplying a byte by these spreads it to the table entries whose index
// has bit 0, 1, 2 or (in the second half) 3 set.
const (
	spread0 = 0x0100010001000100
	spread1 = 0x0101000001010000
	spread2 = 0x0101010100000000
	spread3 = 0x0101010101010101
)

// prepareSplit fills t.split for c.
func prepareSplit(c uint16, t *tables) {
	b := basis(c)
	t.c = c

	for k := range 4 {
		b0, b1, b2, b3 := b[4*k], b[4*k+1], b[4*k+2], b[4*k+3]

		lo := uint64(b0&0xff)*spread0 ^ uint64(b1&0xff)*spread1 ^ uint64(b2&0xff)*spread2
		hi := uint64(b0>>8)*spread0 ^ uint64(b1>>8)*spread1 ^ uint64(b2>>8)*spread2

		binary.LittleEndian.PutUint64(t.split[k][0:], lo)
		binary.LittleEndian.PutUint64(t.split[k][8:], lo^uint64(b3&0xff)*spread3)
		binary.LittleEndian.PutUint64(t.split[4+k][0:], hi)
		binary.LittleEndian.PutUint64(t.split[4+k][8:], hi^uint64(b3>>8)*spread3)
	}
}

// prepareAffine fills t.affine for c. GF2P8AFFINEQB computes bit i of each
// result byte as the parity of the input byte ANDed with byte 7-i of the
// matrix, so each matrix is a block of the basis, transposed from columns
// to rows, with its bytes reversed.
func prepareAffine(c uint16, t *tables) {
	t.c = c
	t.affine = affineMatrices(c)
}

// affineMatrices returns multiplication by c as the four matrices of
// tables.affine.
func affineMatrices(c uint16) [4]uint64 {
	b := basis(c)

	var lo, hi [2]uint64 // low and high bytes of b[0..7] and b[8..15]

	for j := range 8 {
		lo[0] |= uint64(b[j]&0xff) << (8 * j)
		hi[0] |= uint64(b[j]>>8) << (8 * j)
		lo[1] |= uint64(b[8+j]&0xff) << (8 * j)
		hi[1] |= uint64(b[8+j]>>8) << (8 * j)
	}

	return [4]uint64{
		bits.ReverseBytes64(transpose8(lo[0])),
		bits.ReverseBytes64(transpose8(lo[1])),
		bits.ReverseBytes64(transpose8(hi[0])),
		bits.ReverseBytes64(transpose8(hi[1])),
	}
}

// transpose8 transposes an 8x8 bit matrix held one row per byte, by three
// rounds of swapping blocks across the diagonal (Hacker's Delight, 7-3).
func transpose8(x uint64) uint64 {
	t := (x ^ x>>7) & 0x00aa00aa00aa00aa
	x ^= t ^ t<<7
	t = (x ^ x>>14) & 0x0000cccc0000cccc
	x ^= t ^ t<<14
	t = (x ^ x>>28) & 0x00000000f0f0f0f0
	x ^= t ^ t<<28

	return x
}

// prepareWide fills t.wide for c, as field.table does.
func prepareWide(c uint16, t *tables) {
	b := basis(c)
	t.c = c
	w := &t.wide
	w.lo[0], w.hi[0] = 0, 0

	for k := range 8 {
		lo, hi := b[k], b[k+8]

		for i := range 1 << k {
			w.lo[1<<k+i] = lo ^ w.lo[i]
			w.hi[1<<k+i] = hi ^ w.hi[i]
		}
	}
}

// mulAddWide is the portable kernel: two 256-entry lookups per word, a
// machine word of input at a time.
func mulAddWide(dst, src []byte, t *tables) {
	w := &t.wide
	n := min(len(dst), len(src)) &^ 1
	dst, src = dst[:n], src[:n]
	i := 0

	if bits.UintSize == 64 {
		for ; i+8 <= n; i += 8 {
			s := binary.LittleEndian.Uint64(src[i:])
			r := uint64(w.lo[s&0xff]^w.hi[s>>8&0xff]) |
				uint64(w.lo[s>>16&0xff]^w.hi[s>>24&0xff])<<16 |
				uint64(w.lo[s>>32&0xff]^w.hi[s>>40&0xff])<<32 |
				uint64(w.lo[s>>48&0xff]^w.hi[s>>56])<<48
			binary.LittleEndian.PutUint64(dst[i:], binary.LittleEndian.Uint64(dst[i:])^r)
		}
	}

	for ; i+4 <= n; i += 4 {
		s := binary.LittleEndian.Uint32(src[i:])
		r := uint32(w.lo[s&0xff]^w.hi[s>>8&0xff]) |
			uint32(w.lo[s>>16&0xff]^w.hi[s>>24])<<16
		binary.LittleEndian.PutUint32(dst[i:], binary.LittleEndian.Uint32(dst[i:])^r)
	}

	for ; i < n; i += 2 {
		r := w.lo[src[i]] ^ w.hi[src[i+1]]
		dst[i] ^= byte(r)
		dst[i+1] ^= byte(r >> 8)
	}
}

var portableKernel = &kernel{name: "portable", prepare: prepareWide, mulAdd: mulAddWide, stripe: 32 << 10}

// kernels lists the kernels this CPU can run, fastest first. The portable
// one is always last.
var kernels = append(archKernels(), portableKernel)

// scalarKernel is the loop the package started with: a word at a time
// through the 256-entry tables that field.table fills from the log
// tables. It is what repair runs on with the fast path off, and what the
// other kernels are checked against when the agent starts.
var scalarKernel = &kernel{name: "scalar", prepare: prepareScalar, mulAdd: mulAddScalar, stripe: 32 << 10}

// prepareScalar fills t.wide for c with the field's own table.
func prepareScalar(c uint16, t *tables) {
	t.c = c
	gf().table(c, &t.wide)
}

// mulAddScalar is mulAdd of gf16.go on bytes: one word at a time.
func mulAddScalar(dst, src []byte, t *tables) {
	w := &t.wide
	n := min(len(dst), len(src)) &^ 1

	for i := 0; i < n; i += 2 {
		r := w.lo[src[i]] ^ w.hi[src[i+1]]
		dst[i] ^= byte(r)
		dst[i+1] ^= byte(r >> 8)
	}
}

// kernelByName returns the kernel called name, if the processor can run
// it. "scalar" is always there.
func kernelByName(name string) (*kernel, bool) {
	if name == scalarKernel.name {
		return scalarKernel, true
	}

	for _, k := range kernels {
		if k.name == name {
			return k, true
		}
	}

	return nil, false
}

// active is the kernel repair uses. Configure chooses it; until it is
// called, and with the fast path off, it is the scalar one. Tests replace
// it to run every kernel through the same code.
var active = scalarKernel

// mulAddRegion adds c*src to dst with k. The words are 16-bit little
// endian; dst and src are the same even length (a trailing odd byte is left
// alone) and either the same memory or disjoint. t is scratch.
func mulAddRegion(k *kernel, dst, src []byte, c uint16, t *tables) {
	switch c {
	case 0:
	case 1:
		n := min(len(dst), len(src)) &^ 1
		subtle.XORBytes(dst[:n], dst[:n], src[:n])
	default:
		k.prepare(c, t)
		k.mulAdd(dst, src, t)
	}
}
