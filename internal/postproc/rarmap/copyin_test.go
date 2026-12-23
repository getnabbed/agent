package rarmap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"
)

// eagerEOF is a reader that reports io.EOF together with the last bytes
// of its source, as io.ReaderAt allows, and not on a read after them.
type eagerEOF []byte

func (r eagerEOF) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(r)) {
		return 0, io.EOF
	}

	n := copy(p, r[off:])
	if off+int64(n) == int64(len(r)) {
		return n, io.EOF
	}

	return n, nil
}

// failingAt is a reader whose source cannot be read from byte bad on: a
// read that reaches it returns the bytes before it together with err.
type failingAt struct {
	data []byte
	bad  int64
	err  error
}

func (r failingAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= r.bad {
		return 0, r.err
	}

	n := copy(p, r.data[off:r.bad])
	if n < len(p) {
		return n, r.err
	}

	return n, nil
}

// oneFileMapping maps a volume of size bytes that holds head bytes of
// headers and then one stored file to its end.
func oneFileMapping(t *testing.T, size, head int64) *Mapping {
	t.Helper()

	m := &Mapping{
		Version: MappingVersion,
		Format:  FormatRAR5,
		Files: []File{{
			Name: "movie.mkv", Size: size - head, HasCRC32: true, Complete: true,
			Extents: []Extent{{VolOff: head, Len: size - head}},
		}},
		Volumes: []VolumeMap{{
			State: VolumeMapped, Size: size, SidecarSize: head,
			Segments: []Segment{{Len: head, File: Sidecar}, {Off: head, Len: size - head}},
		}},
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}

	return m
}

func randomBytes(n int64, seed uint64) []byte {
	rng := rand.New(rand.NewPCG(seed, 59))
	out := make([]byte, n)

	for i := range out {
		out[i] = byte(rng.Uint32())
	}

	return out
}

// copied checks that st holds exactly the bytes [off, off+n) of the
// volume data, each in its place, and nothing else.
func copied(t *testing.T, m *Mapping, st *stores, data []byte, off, n int64) {
	t.Helper()

	want := newStores(m)
	if err := m.Split(0, off, data[off:off+n], want.write(0)); err != nil {
		t.Fatal(err)
	}

	if !st.equal(want) {
		t.Fatalf("stores differ from the volume's bytes %d+%d put in place", off, n)
	}
}

// TestCopyInAcceptsEOFWithTheLastBytes copies from a reader that returns
// io.EOF along with the last bytes of the volume file. That read is whole
// and its bytes must reach the files, whether the last piece copied fills
// the copy buffer or not.
func TestCopyInAcceptsEOFWithTheLastBytes(t *testing.T) {
	const head = 100

	for _, size := range []int64{
		1000,               // one piece, shorter than the buffer
		copyBuffer,         // one piece that fills the buffer
		2 * copyBuffer,     // the last piece fills the buffer
		2*copyBuffer + 123, // the last piece does not
		3*copyBuffer - 1,
	} {
		data := randomBytes(size, uint64(size))
		m := oneFileMapping(t, size, head)

		ranges := []Range{
			{Off: 0, Len: size},       // the whole volume
			{Off: 37, Len: size - 37}, // ends with the volume, pieces off the buffer's grid
			{Off: size - 1, Len: 1},   // the last byte alone
			{Off: 0, Len: size - 1},   // stops short of the end: no io.EOF comes
			{Off: size, Len: 0},       // nothing, at the end
		}
		if size > copyBuffer {
			// Ends with the volume after exactly one buffer.
			ranges = append(ranges, Range{Off: size - copyBuffer, Len: copyBuffer})
		}

		if size > copyBuffer && size%copyBuffer != 0 {
			// Ends with the volume after a whole number of buffers.
			ranges = append(ranges, Range{Off: size % copyBuffer, Len: size - size%copyBuffer})
		}

		for _, r := range ranges {
			t.Run(fmt.Sprintf("volume of %d bytes, range %d+%d", size, r.Off, r.Len), func(t *testing.T) {
				st := newStores(m)

				if err := m.CopyIn(0, eagerEOF(data), r.Off, r.Len, st.write(0)); err != nil {
					t.Fatalf("CopyIn from a reader that returns io.EOF with the last bytes: %v", err)
				}

				copied(t, m, st, data, r.Off, r.Len)

				// The same from a reader that keeps io.EOF for the read
				// after the last byte.
				st = newStores(m)

				if err := m.CopyIn(0, bytes.NewReader(data), r.Off, r.Len, st.write(0)); err != nil {
					t.Fatalf("CopyIn: %v", err)
				}

				copied(t, m, st, data, r.Off, r.Len)
			})
		}
	}
}

// TestCopyInUsesBytesReadBeforeAnError reads from sources that give out
// in the middle of a piece: the bytes that came with the error are good
// and go to their place, and the error is reported.
func TestCopyInUsesBytesReadBeforeAnError(t *testing.T) {
	const head = 100

	broken := errors.New("disk gave out")

	for _, size := range []int64{1000, 2*copyBuffer + 123} {
		data := randomBytes(size, uint64(size))
		m := oneFileMapping(t, size, head)

		for _, bad := range []int64{1, head, head + 1, size / 2, size - 1} {
			// A read error part of the way through.
			st := newStores(m)

			err := m.CopyIn(0, failingAt{data: data, bad: bad, err: broken}, 0, size, st.write(0))
			if !errors.Is(err, broken) {
				t.Fatalf("volume of %d bytes failing at %d: CopyIn = %v, want the reader's error", size, bad, err)
			}

			copied(t, m, st, data, 0, bad)

			// A volume file that is shorter than the volume: the reader
			// says io.EOF, which here means bytes are missing.
			st = newStores(m)

			err = m.CopyIn(0, bytes.NewReader(data[:bad]), 0, size, st.write(0))
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("volume of %d bytes cut to %d: CopyIn = %v, want io.ErrUnexpectedEOF", size, bad, err)
			}

			copied(t, m, st, data, 0, bad)

			st = newStores(m)

			err = m.CopyIn(0, eagerEOF(data[:bad]), 0, size, st.write(0))
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("volume of %d bytes cut to %d, io.EOF with its last bytes: CopyIn = %v, want io.ErrUnexpectedEOF", size, bad, err)
			}

			copied(t, m, st, data, 0, bad)
		}
	}
}
