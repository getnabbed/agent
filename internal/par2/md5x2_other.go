//go:build !amd64 && !arm64

package par2

import (
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"encoding"
	"hash"
)

// hasMD5Block2 says md5Write2 runs two streams in about the time of one.
// Here it does not: the streams are crypto/md5's, one after the other.
const hasMD5Block2 = false

// md5Stream is an MD5 in progress.
type md5Stream struct {
	h hash.Hash
}

func (m *md5Stream) reset() {
	if m.h == nil {
		m.h = md5.New() //nolint:gosec // see import
		return
	}

	m.h.Reset()
}

// md5Write2 appends pa to a and pb to b. Either may be empty.
func md5Write2(a *md5Stream, pa []byte, b *md5Stream, pb []byte) {
	a.write(pa)
	b.write(pb)
}

// write appends p to m alone.
func (m *md5Stream) write(p []byte) {
	if len(p) > 0 {
		m.h.Write(p)
	}
}

// sum finishes the stream and returns its digest. The stream must be
// reset before it is used again.
func (m *md5Stream) sum() (out [16]byte) {
	m.h.Sum(out[:0])

	return out
}

// clone returns a copy of m that can be continued separately.
func (m *md5Stream) clone() md5Stream {
	c := md5Stream{h: md5.New()} //nolint:gosec // see import
	if m.h == nil {
		return c
	}

	// crypto/md5 documents that its digests marshal; the error paths are
	// for other hashes.
	state, err := m.h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		panic(err)
	}

	if err := c.h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		panic(err)
	}

	return c
}
