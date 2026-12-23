//go:build amd64 || arm64

package par2

// md5Lanes is how many streams md5Block16 advances at once.
const md5Lanes = 16

// md5WriteMany appends ps[i] to ms[i] for every i, hashing the streams side
// by side for as many blocks as md5WideMin or more of them have. There are
// at most md5Lanes streams, and any ps[i] may be empty.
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

		if lanes < md5WideMin {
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

	// A few lanes are left with whole blocks, and any may have part of a
	// block. head counted the bytes already. The whole blocks go two
	// lanes at a time.
	var a *md5Stream

	var pa []byte

	for i, m := range ms {
		whole := rest[i][:len(rest[i])&^63]

		if tail := rest[i][len(whole):]; len(tail) > 0 {
			m.nx = copy(m.x[:], tail)
		}

		switch {
		case len(whole) == 0:
		case a == nil:
			a, pa = m, whole
		default:
			n := min(len(pa), len(whole)) / 64
			md5Block2(&a.s, &pa[0], &m.s, &whole[0], n)

			// The longer of the two goes on with the next lane.
			if pa, whole = pa[64*n:], whole[64*n:]; len(whole) > 0 {
				a, pa = m, whole
			} else if len(pa) == 0 {
				a = nil
			}
		}
	}

	if a != nil {
		md5Block1(&a.s, pa)
	}
}
