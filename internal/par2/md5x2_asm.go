//go:build amd64 || arm64

package par2

import "encoding/binary"

// hasMD5Block2 says md5Block2 is assembly that runs two streams in about
// the time of one.
const hasMD5Block2 = true

// md5Block2 advances two MD5 states by n blocks each, read from pa and pb.
//
//go:noescape
func md5Block2(sa *[4]uint32, pa *byte, sb *[4]uint32, pb *byte, n int)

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

	m.write(pad[:n+8])

	for i, v := range m.s {
		binary.LittleEndian.PutUint32(out[4*i:], v)
	}

	return out
}

// md5Block1 hashes whole blocks of one stream, on the two-lane routine with
// the other lane idle: crypto/md5 cannot continue from a state. It is for
// the odd block; long runs of one stream belong in crypto/md5.
func md5Block1(s *[4]uint32, p []byte) {
	var idle md5Scratch

	for ; len(p) >= 64; p = p[64:] {
		md5Block2(s, &p[0], &idle.s, &idle.x[0], 1)
	}
}

// write appends p to m alone.
func (m *md5Stream) write(p []byte) {
	var none md5Stream

	md5Write2(m, p, &none, nil)
}

// clone returns a copy of m that can be continued separately.
func (m *md5Stream) clone() md5Stream { return *m }
