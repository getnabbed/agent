package par2

import "golang.org/x/sys/cpu"

// md5Lanes is how many streams md5Block16 advances at once.
const md5Lanes = 16

// md5Wide says md5WriteMany hashes many streams in about the time of one,
// which is so with AVX-512. Tests switch it off to cover the other path.
var md5Wide = cpu.X86.HasAVX512F

// md5Block16 advances sixteen MD5 states by n blocks each. s holds them a
// word at a time, s[w][lane], and p[lane] points at the lane's blocks.
//
//go:noescape
func md5Block16(s *[4][16]uint32, p *[16]*byte, n int)

// md5WriteMany appends ps[i] to ms[i] for every i, hashing the streams side
// by side for as many blocks as three or more of them have. There are at
// most md5Lanes streams, and any ps[i] may be empty.
func md5WriteMany(ms []*md5Stream, ps [][]byte) {
	if !md5Wide {
		md5WritePairs(ms, ps)
		return
	}

	var (
		rest [md5Lanes][]byte
		st   [4][md5Lanes]uint32
		ptr  [md5Lanes]*byte
	)

	for i, m := range ms {
		rest[i] = m.head(ps[i])
	}

	for {
		// As many blocks as every lane that has any has, so that lanes
		// drop out as they run dry.
		n, lanes, first := 0, 0, 0

		for i := range ms {
			if b := len(rest[i]) / 64; b > 0 {
				if lanes == 0 || b < n {
					n = b
				}

				if lanes == 0 {
					first = i
				}

				lanes++
			}
		}

		if lanes < 3 {
			break
		}

		// A lane with nothing to hash reads a live lane's blocks into a
		// state that is thrown away.
		for i := range ptr {
			ptr[i] = &rest[first][0]

			if i < len(ms) && len(rest[i]) >= 64 {
				ptr[i] = &rest[i][0]

				for w := range st {
					st[w][i] = ms[i].s[w]
				}
			}
		}

		md5Block16(&st, &ptr, n)

		for i, m := range ms {
			if len(rest[i]) >= 64 {
				for w := range st {
					m.s[w] = st[w][i]
				}

				rest[i] = rest[i][64*n:]
			}
		}
	}

	// One or two lanes are left with whole blocks, and any may have part
	// of a block. head counted the bytes already.
	var a, b *md5Stream

	var pa, pb []byte

	for i, m := range ms {
		switch whole := rest[i][:len(rest[i])&^63]; {
		case len(whole) == 0:
		case a == nil:
			a, pa = m, whole
		default:
			b, pb = m, whole
		}

		if tail := rest[i][len(rest[i])&^63:]; len(tail) > 0 {
			m.nx = copy(m.x[:], tail)
		}
	}

	if a != nil && b != nil {
		n := min(len(pa), len(pb)) / 64
		md5Block2(&a.s, &pa[0], &b.s, &pb[0], n)
		pa, pb = pa[64*n:], pb[64*n:]
	}

	if len(pa) > 0 {
		md5Block1(&a.s, pa)
	}

	if len(pb) > 0 {
		md5Block1(&b.s, pb)
	}
}
