package gen

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"os"
)

// mixedWords are what the text stretches of a mixed payload are made of.
var mixedWords = []string{
	"the", "of", "and", "archive", "volume", "recovery", "packet", "slice", "download", "usenet", "article", "segment",
	"checksum", "window", "dictionary", "literal", "match", "offset", "length", "filter", "stream", "buffer", "reader",
	"writer", "release", "group", "server", "connection", "verify", "repair", "extract", "import", "library", "episode",
}

// writeMixedPayload fills path with size bytes that pack to a little over
// half their size: stretches of random bytes, of bytes from a small
// skewed alphabet, of text, of tables of slowly growing numbers, and of
// repeats of what came before, near and far. It is what a release of
// programs, images and data looks like to a compressor, as a compressed
// release needs: the random payload of writePayload does not pack at all.
// The bytes depend only on size and seed. It returns the SHA-256 in hex.
func writeMixedPayload(path string, size int64, seed uint64) (string, error) {
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}

	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(f, h), 4<<20)
	m := mixer{rng: rand.New(rand.NewPCG(seed, 0x6d69786564))}

	for left := size; left > 0; {
		p := m.next()
		if int64(len(p)) > left {
			p = p[:left]
		}

		if _, err := bw.Write(p); err != nil {
			_ = f.Close()
			return "", err
		}

		left -= int64(len(p))
	}

	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return "", err
	}

	if err := f.Close(); err != nil {
		return "", err
	}

	if err := os.Chtimes(path, postDate, postDate); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// mixerHistory is how far back a repeat can reach: further than the
// default RAR 4 dictionary, well inside the RAR 5 one.
const mixerHistory = 8 << 20

// mixer makes a mixed payload one stretch at a time.
type mixer struct {
	rng  *rand.Rand
	hist []byte
}

func (m *mixer) next() []byte {
	n := 32<<10 + m.rng.IntN(1<<20)
	p := make([]byte, n)

	switch k := m.rng.IntN(100); {
	case k < 38:
		for i := 0; i+8 <= n; i += 8 {
			binary.LittleEndian.PutUint64(p[i:], m.rng.Uint64())
		}
	case k < 58:
		alphabet := 2 << m.rng.IntN(6)

		for i := range p {
			v := m.rng.IntN(alphabet)
			if m.rng.IntN(3) > 0 {
				v = m.rng.IntN(1 + alphabet/8)
			}

			p[i] = byte(v * 7)
		}
	case k < 70:
		for i := 0; i < n; {
			i += copy(p[i:], mixedWords[m.rng.IntN(len(mixedWords))])
			if i < n {
				p[i] = " \n"[m.rng.IntN(12)/11]
				i++
			}
		}
	case k < 76:
		var a, b uint32 = 1000, 1 << 20

		for i := 0; i+8 <= n; i += 8 {
			a += uint32(m.rng.IntN(40))
			b += uint32(m.rng.IntN(4096))
			binary.LittleEndian.PutUint32(p[i:], a)
			binary.LittleEndian.PutUint32(p[i+4:], b)
		}
	default:
		if len(m.hist) < n {
			return m.next()
		}

		// Two repeats in three are from the last megabytes.
		reach := len(m.hist) - n
		if m.rng.IntN(3) > 0 {
			reach = min(reach, 2<<20)
		}

		from := len(m.hist) - n - m.rng.IntN(reach+1)
		copy(p, m.hist[from:from+n])

		// A repeat with a change every so often, as versions of a file have.
		if step := 64 << m.rng.IntN(8); m.rng.IntN(2) == 0 {
			for i := m.rng.IntN(step); i < n; i += 1 + m.rng.IntN(2*step) {
				p[i] ^= byte(1 + m.rng.IntN(255))
			}
		}
	}

	m.hist = append(m.hist, p...)
	if len(m.hist) > 2*mixerHistory {
		m.hist = append(m.hist[:0], m.hist[len(m.hist)-mixerHistory:]...)
	}

	return p
}
