package rardecode

import (
	"encoding/binary"
	"hash"
	"math/bits"
)

// BLAKE2sp is the checksum rar stores for a file when asked for BLAKE2
// (-htb) in place of CRC32. It is BLAKE2s run as a tree: eight leaves
// that take the 64-byte blocks of the input in turn, and a root over the
// eight leaf digests. Written from RFC 7693 (BLAKE2s) and the tree
// parameters of the BLAKE2 paper (Aumasson, Neves, Wilcox-O'Hearn,
// Winnerlein, section 2.10 and the BLAKE2sp definition in its appendix);
// golang.org/x/crypto/blake2s does not offer the tree parameters.

const (
	blake2sBlock  = 64
	blake2sSize   = 32
	blake2spLanes = 8
)

var blake2sIV = [8]uint32{
	0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
	0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
}

// blake2sSigma is the message word schedule of the ten rounds.
var blake2sSigma = [10][16]uint8{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
	{11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4},
	{7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8},
	{9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13},
	{2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9},
	{12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11},
	{13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10},
	{6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5},
	{10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0},
}

// blake2sNode is one BLAKE2s computation with tree parameters: a leaf
// or the root of BLAKE2sp, or with fanout and depth of one the plain
// hash.
type blake2sNode struct {
	h        [8]uint32
	t        uint64 // bytes compressed, the last block included
	buf      [blake2sBlock]byte
	n        int  // bytes held in buf
	lastNode bool // the last leaf of its level, or the root
}

// init sets the node up for a 32-byte digest without a key. The
// parameter block is, in bytes: digest length, key length, fanout,
// depth, leaf length (4), node offset (6), node depth, inner length,
// salt (8), personalization (8). It is XORed into the IV word by word.
func (s *blake2sNode) init(fanout, depth uint8, offset uint32, nodeDepth, inner uint8, lastNode bool) {
	*s = blake2sNode{h: blake2sIV, lastNode: lastNode}
	s.h[0] ^= blake2sSize | uint32(fanout)<<16 | uint32(depth)<<24
	s.h[2] ^= offset
	s.h[3] ^= uint32(nodeDepth)<<16 | uint32(inner)<<24
}

// compress mixes one block in. count is how many of its bytes are
// input, which is fewer than the block for a last block cut short.
func (s *blake2sNode) compress(block []byte, count int, last bool) {
	var m [16]uint32
	for i := range m {
		m[i] = binary.LittleEndian.Uint32(block[4*i:])
	}

	s.t += uint64(count)

	v0, v1, v2, v3, v4, v5, v6, v7 := s.h[0], s.h[1], s.h[2], s.h[3], s.h[4], s.h[5], s.h[6], s.h[7]
	v8, v9, v10, v11 := blake2sIV[0], blake2sIV[1], blake2sIV[2], blake2sIV[3]
	v12, v13, v14, v15 := blake2sIV[4]^uint32(s.t), blake2sIV[5]^uint32(s.t>>32), blake2sIV[6], blake2sIV[7]

	if last {
		v14 = ^v14

		if s.lastNode {
			v15 = ^v15
		}
	}

	for r := range blake2sSigma {
		sg := &blake2sSigma[r]

		v0 += v4 + m[sg[0]]
		v12 = bits.RotateLeft32(v12^v0, -16)
		v8 += v12
		v4 = bits.RotateLeft32(v4^v8, -12)
		v0 += v4 + m[sg[1]]
		v12 = bits.RotateLeft32(v12^v0, -8)
		v8 += v12
		v4 = bits.RotateLeft32(v4^v8, -7)

		v1 += v5 + m[sg[2]]
		v13 = bits.RotateLeft32(v13^v1, -16)
		v9 += v13
		v5 = bits.RotateLeft32(v5^v9, -12)
		v1 += v5 + m[sg[3]]
		v13 = bits.RotateLeft32(v13^v1, -8)
		v9 += v13
		v5 = bits.RotateLeft32(v5^v9, -7)

		v2 += v6 + m[sg[4]]
		v14 = bits.RotateLeft32(v14^v2, -16)
		v10 += v14
		v6 = bits.RotateLeft32(v6^v10, -12)
		v2 += v6 + m[sg[5]]
		v14 = bits.RotateLeft32(v14^v2, -8)
		v10 += v14
		v6 = bits.RotateLeft32(v6^v10, -7)

		v3 += v7 + m[sg[6]]
		v15 = bits.RotateLeft32(v15^v3, -16)
		v11 += v15
		v7 = bits.RotateLeft32(v7^v11, -12)
		v3 += v7 + m[sg[7]]
		v15 = bits.RotateLeft32(v15^v3, -8)
		v11 += v15
		v7 = bits.RotateLeft32(v7^v11, -7)

		v0 += v5 + m[sg[8]]
		v15 = bits.RotateLeft32(v15^v0, -16)
		v10 += v15
		v5 = bits.RotateLeft32(v5^v10, -12)
		v0 += v5 + m[sg[9]]
		v15 = bits.RotateLeft32(v15^v0, -8)
		v10 += v15
		v5 = bits.RotateLeft32(v5^v10, -7)

		v1 += v6 + m[sg[10]]
		v12 = bits.RotateLeft32(v12^v1, -16)
		v11 += v12
		v6 = bits.RotateLeft32(v6^v11, -12)
		v1 += v6 + m[sg[11]]
		v12 = bits.RotateLeft32(v12^v1, -8)
		v11 += v12
		v6 = bits.RotateLeft32(v6^v11, -7)

		v2 += v7 + m[sg[12]]
		v13 = bits.RotateLeft32(v13^v2, -16)
		v8 += v13
		v7 = bits.RotateLeft32(v7^v8, -12)
		v2 += v7 + m[sg[13]]
		v13 = bits.RotateLeft32(v13^v2, -8)
		v8 += v13
		v7 = bits.RotateLeft32(v7^v8, -7)

		v3 += v4 + m[sg[14]]
		v14 = bits.RotateLeft32(v14^v3, -16)
		v9 += v14
		v4 = bits.RotateLeft32(v4^v9, -12)
		v3 += v4 + m[sg[15]]
		v14 = bits.RotateLeft32(v14^v3, -8)
		v9 += v14
		v4 = bits.RotateLeft32(v4^v9, -7)
	}

	s.h[0] ^= v0 ^ v8
	s.h[1] ^= v1 ^ v9
	s.h[2] ^= v2 ^ v10
	s.h[3] ^= v3 ^ v11
	s.h[4] ^= v4 ^ v12
	s.h[5] ^= v5 ^ v13
	s.h[6] ^= v6 ^ v14
	s.h[7] ^= v7 ^ v15
}

// write takes input. The last block is kept back, full or not, because
// it is compressed differently and only sum knows which block it is.
func (s *blake2sNode) write(p []byte) {
	for len(p) > 0 {
		if s.n == blake2sBlock {
			s.compress(s.buf[:], blake2sBlock, false)
			s.n = 0
		}

		// Whole blocks with more input after them, straight from p.
		for s.n == 0 && len(p) > blake2sBlock {
			s.compress(p, blake2sBlock, false)
			p = p[blake2sBlock:]
		}

		k := copy(s.buf[s.n:], p)
		s.n += k
		p = p[k:]
	}
}

// sum returns the node's digest. The node is used up.
func (s *blake2sNode) sum() [blake2sSize]byte {
	clear(s.buf[s.n:])
	s.compress(s.buf[:], s.n, true)

	var out [blake2sSize]byte
	for i, w := range s.h {
		binary.LittleEndian.PutUint32(out[4*i:], w)
	}

	return out
}

// blake2sp is BLAKE2sp without a key, as a hash.Hash.
type blake2sp struct {
	leaves [blake2spLanes]blake2sNode
	// buf holds input until there is a block for a leaf; n is how much.
	buf [blake2sBlock]byte
	n   int
	// lane is the leaf the next block goes to.
	lane int
}

// newBlake2sp returns a BLAKE2sp hash of 32 bytes.
func newBlake2sp() hash.Hash {
	h := new(blake2sp)
	h.Reset()

	return h
}

func (h *blake2sp) Reset() {
	for i := range h.leaves {
		h.leaves[i].init(blake2spLanes, 2, uint32(i), 0, blake2sSize, i == blake2spLanes-1)
	}

	h.n, h.lane = 0, 0
}

func (h *blake2sp) Size() int      { return blake2sSize }
func (h *blake2sp) BlockSize() int { return blake2sBlock * blake2spLanes }

func (h *blake2sp) Write(p []byte) (int, error) {
	written := len(p)

	if h.n > 0 {
		k := copy(h.buf[h.n:], p)
		h.n += k
		p = p[k:]

		if h.n < blake2sBlock {
			return written, nil
		}

		h.leaves[h.lane].write(h.buf[:])
		h.lane = (h.lane + 1) % blake2spLanes
		h.n = 0
	}

	for len(p) >= blake2sBlock {
		h.leaves[h.lane].write(p[:blake2sBlock])
		h.lane = (h.lane + 1) % blake2spLanes
		p = p[blake2sBlock:]
	}

	h.n = copy(h.buf[:], p)

	return written, nil
}

// Sum appends the digest of what was written so far. The hash can be
// written to further.
func (h *blake2sp) Sum(b []byte) []byte {
	// Copies of the leaves, since a node's sum uses it up.
	leaves := h.leaves
	leaves[h.lane].write(h.buf[:h.n])

	var root blake2sNode

	root.init(blake2spLanes, 2, 0, 1, blake2sSize, true)

	for i := range leaves {
		digest := leaves[i].sum()
		root.write(digest[:])
	}

	digest := root.sum()

	return append(b, digest[:]...)
}
