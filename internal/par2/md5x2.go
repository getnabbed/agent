package par2

import (
	"encoding/binary"
	"math/bits"
)

// md5Stream is an MD5 in progress, kept here rather than in crypto/md5 so
// that two of them can be advanced together by md5Block2.
type md5Stream struct {
	s   [4]uint32
	x   [64]byte
	nx  int
	len uint64
}

var md5Init = [4]uint32{0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476}

func (m *md5Stream) reset() {
	m.s = md5Init
	m.nx = 0
	m.len = 0
}

// md5Scratch absorbs the idle lane when only one stream has blocks.
type md5Scratch struct {
	s [4]uint32
	x [64]byte
}

// md5Write2 appends pa to a and pb to b, hashing both at once for as many
// blocks as both have. Either may be empty.
func md5Write2(a *md5Stream, pa []byte, b *md5Stream, pb []byte) {
	pa = a.head(pa)
	pb = b.head(pb)

	na, nb := len(pa)/64, len(pb)/64

	if n := min(na, nb); n > 0 {
		md5Block2(&a.s, &pa[0], &b.s, &pb[0], n)
		pa, pb = pa[64*n:], pb[64*n:]
		na, nb = na-n, nb-n
	}

	if na > 0 {
		md5Block1(&a.s, pa[:64*na])
		pa = pa[64*na:]
	}

	if nb > 0 {
		md5Block1(&b.s, pb[:64*nb])
		pb = pb[64*nb:]
	}

	// What is left starts on a block boundary, so the stream holds nothing.
	if len(pa) > 0 {
		a.nx = copy(a.x[:], pa)
	}

	if len(pb) > 0 {
		b.nx = copy(b.x[:], pb)
	}
}

// head counts p and completes the block m holds part of, if any. It
// returns what is left of p, which starts on a block boundary; m.x is then
// empty unless p ran out.
func (m *md5Stream) head(p []byte) []byte {
	m.len += uint64(len(p))

	if m.nx == 0 {
		return p
	}

	n := copy(m.x[m.nx:], p)
	m.nx += n

	if m.nx < 64 {
		return nil
	}

	md5Block1(&m.s, m.x[:])
	m.nx = 0

	return p[n:]
}

// sum finishes the stream and returns its digest. The stream must be
// reset before it is used again.
func (m *md5Stream) sum() (out [16]byte) {
	var pad [72]byte

	pad[0] = 0x80
	n := 56 - m.nx
	if n <= 0 {
		n += 64
	}

	binary.LittleEndian.PutUint64(pad[n:], m.len<<3)

	var none md5Stream
	md5Write2(m, pad[:n+8], &none, nil)

	for i, v := range m.s {
		binary.LittleEndian.PutUint32(out[4*i:], v)
	}

	return out
}

// md5Block1 hashes whole blocks of one stream: on the two-lane routine
// with the other lane idle where there is one, since crypto/md5 cannot
// continue from a state.
func md5Block1(s *[4]uint32, p []byte) {
	if !hasMD5Block2 {
		md5BlockGeneric(s, p)
		return
	}

	var idle md5Scratch

	for ; len(p) >= 64; p = p[64:] {
		md5Block2(s, &p[0], &idle.s, &idle.x[0], 1)
	}
}

// md5Shift and md5Sine are RFC 1321's per-step rotations and constants.
var (
	md5Shift = [4][4]int{{7, 12, 17, 22}, {5, 9, 14, 20}, {4, 11, 16, 23}, {6, 10, 15, 21}}
	md5Sine  = [64]uint32{
		0xd76aa478, 0xe8c7b756, 0x242070db, 0xc1bdceee, 0xf57c0faf, 0x4787c62a, 0xa8304613, 0xfd469501,
		0x698098d8, 0x8b44f7af, 0xffff5bb1, 0x895cd7be, 0x6b901122, 0xfd987193, 0xa679438e, 0x49b40821,
		0xf61e2562, 0xc040b340, 0x265e5a51, 0xe9b6c7aa, 0xd62f105d, 0x02441453, 0xd8a1e681, 0xe7d3fbc8,
		0x21e1cde6, 0xc33707d6, 0xf4d50d87, 0x455a14ed, 0xa9e3e905, 0xfcefa3f8, 0x676f02d9, 0x8d2a4c8a,
		0xfffa3942, 0x8771f681, 0x6d9d6122, 0xfde5380c, 0xa4beea44, 0x4bdecfa9, 0xf6bb4b60, 0xbebfbc70,
		0x289b7ec6, 0xeaa127fa, 0xd4ef3085, 0x04881d05, 0xd9d4d039, 0xe6db99e5, 0x1fa27cf8, 0xc4ac5665,
		0xf4292244, 0x432aff97, 0xab9423a7, 0xfc93a039, 0x655b59c3, 0x8f0ccc92, 0xffeff47d, 0x85845dd1,
		0x6fa87e4f, 0xfe2ce6e0, 0xa3014314, 0x4e0811a1, 0xf7537e82, 0xbd3af235, 0x2ad7d2bb, 0xeb86d391,
	}
)

// md5BlockGeneric is RFC 1321's block function, written for clarity: it is
// the reference for the assembly and the fallback where there is none.
func md5BlockGeneric(s *[4]uint32, p []byte) {
	for ; len(p) >= 64; p = p[64:] {
		var x [16]uint32
		for i := range x {
			x[i] = binary.LittleEndian.Uint32(p[4*i:])
		}

		a, b, c, d := s[0], s[1], s[2], s[3]

		for i := range 64 {
			var f uint32

			var k int

			switch i / 16 {
			case 0:
				f, k = b&c|^b&d, i
			case 1:
				f, k = b&d|c&^d, (5*i+1)%16
			case 2:
				f, k = b^c^d, (3*i+5)%16
			default:
				f, k = c^(b|^d), 7*i%16
			}

			a, b, c, d = d, b+bits.RotateLeft32(a+f+x[k]+md5Sine[i], md5Shift[i/16][i%4]), b, c
		}

		s[0] += a
		s[1] += b
		s[2] += c
		s[3] += d
	}
}
