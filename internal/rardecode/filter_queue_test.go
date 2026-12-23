package rardecode

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/getnabbed/agent/internal/testsize"
)

// The tests here drive decodeReader with a decoder that follows a
// script: it writes given bytes to the window and queues filters where
// the script says. What comes out is compared with the script worked
// out without a window: each filter over its block, where the block is
// in the file. Blocks lie across the end of the window, filters are
// queued for blocks windows away, several filters share a block, and
// files follow each other in one window as in a solid archive.

// scriptFilter is a filter a script queues.
type scriptFilter struct {
	// at is the file position the decoder has written up to when it
	// queues the filter, and start and length are the filter's block.
	at, start, length int
	id                byte
}

// scriptFile is one file of a script.
type scriptFile struct {
	data    []byte
	filters []scriptFilter
}

// scriptTransform is what a script's filter does to its block. Two of
// them over one block give a different result in the other order.
func scriptTransform(id byte, b []byte, offset int64) {
	for i := range b {
		b[i] = b[i]*5 + id + byte(offset>>3) + byte(i)
	}
}

// want returns the file as it must come out.
func (f *scriptFile) want() []byte {
	out := bytes.Clone(f.data)
	for _, fl := range f.filters {
		scriptTransform(fl.id, out[fl.start:fl.start+fl.length], int64(fl.start))
	}

	return out
}

// scriptDecoder is a decoder that writes a script's file.
type scriptDecoder struct {
	file *scriptFile
	pos  int // bytes of the file written
	next int // filters queued
	// misplaced counts filters that ran at another offset than their
	// block's.
	misplaced int
}

func (s *scriptDecoder) version() int                       { return decode29Ver }
func (s *scriptDecoder) init(archiveFile, bool, int64, int) {}

func (s *scriptDecoder) fill(dr *decodeReader) error {
	for dr.notFull() {
		stop := len(s.file.data)

		for s.next < len(s.file.filters) {
			fl := s.file.filters[s.next]
			if fl.at > s.pos {
				stop = fl.at
				break
			}

			s.next++

			err := dr.queueFilter(&filterBlock{
				offset: fl.start - fl.at,
				length: fl.length,
				filter: func(b []byte, offset int64) ([]byte, error) {
					if offset != int64(fl.start) || len(b) != fl.length {
						s.misplaced++
					}

					scriptTransform(fl.id, b, offset)

					return b, nil
				},
			})
			if err != nil {
				return err
			}
		}

		if s.pos == len(s.file.data) {
			return io.EOF
		}

		n := copy(dr.win[dr.w:], s.file.data[s.pos:stop])
		dr.w += n
		s.pos += n
	}

	return nil
}

// runScript decodes the files through one decodeReader, the first with
// a new window and the rest as the files of a solid archive, and
// returns what came out of each.
func runScript(files []*scriptFile, window int, byRead bool, readSize int) ([][]byte, error) {
	dec := &scriptDecoder{}
	dr := &decodeReader{dec: dec}

	var out [][]byte

	for i, f := range files {
		dec.file, dec.pos, dec.next = f, 0, 0

		if err := dr.init(nil, decode29Ver, window, i == 0, true, int64(len(f.data))); err != nil {
			return out, err
		}

		var (
			got bytes.Buffer
			err error
		)

		if byRead {
			_, err = io.CopyBuffer(&got, readerOnly{dr}, make([]byte, readSize))
		} else {
			_, err = dr.WriteTo(&got)
		}

		out = append(out, got.Bytes())

		if err != nil {
			return out, err
		}
	}

	if dec.misplaced != 0 {
		return out, fmt.Errorf("%d filters ran at the wrong offset", dec.misplaced)
	}

	return out, nil
}

// randomScript makes a file of the given size with filters over it:
// blocks in order, apart or back to back, sometimes two or three
// filters over one block, each queued up to ahead bytes before its
// block and never before the filter in front of it.
func randomScript(rng *rand.Rand, size, ahead int) *scriptFile {
	f := &scriptFile{data: make([]byte, size)}
	for i := range f.data {
		f.data[i] = byte(rng.Uint32())
	}

	gaps := []int{0, 0, 1, 16, 300, 5000, 70000, 300000, 600000}
	lengths := []int{1, 5, 300, 4096, 65536, 65536, 70000, 200000}

	pos, at := 0, 0

	for {
		start := pos + rng.IntN(1+gaps[rng.IntN(len(gaps))])
		length := 1 + rng.IntN(lengths[rng.IntN(len(lengths))])

		if start+length > size {
			return f
		}

		// Queued from anywhere between the filter before and the block,
		// often from the start of a stretch of 64 KiB or 256 KiB of the
		// file as rar does, and no further ahead than the window allows.
		lo := max(at, start-ahead)

		switch rng.IntN(4) {
		case 0:
			at = start
		case 1:
			at = max(lo, start&^0xffff)
		case 2:
			at = max(lo, start&^0x3ffff)
		default:
			at = lo + rng.IntN(start-lo+1)
		}

		for range 1 + max(0, rng.IntN(8)-5) {
			f.filters = append(f.filters, scriptFilter{at: at, start: start, length: length, id: byte(rng.Uint32())})
		}

		pos = start + length
	}
}

func TestFilterQueue(t *testing.T) {
	rounds := 150
	if testing.Short() || raceEnabled {
		rounds = 20
	}

	// Where coverage is counted under the race detector as well
	// (testsize), 8: the package's tests reach the same blocks there
	// with 8 as with 20.
	if testsize.Reduced() {
		rounds = 8
	}

	for round := range rounds {
		rng := rand.New(rand.NewPCG(uint64(round), 11))
		window := minWindowSize << rng.IntN(3)

		if rng.IntN(3) == 0 {
			// As for a file smaller than the dictionary: not a power of two.
			window += rng.IntN(window)
		}

		// A block starts less than a window past the write index.
		ahead := []int{0, 300, 65536, window - 1}[rng.IntN(4)]

		var (
			files []*scriptFile
			want  [][]byte
		)

		for range 1 + rng.IntN(4) {
			f := randomScript(rng, rng.IntN(5*window), ahead)
			files = append(files, f)
			want = append(want, f.want())
		}

		byRead := round%2 == 0

		got, err := runScript(files, window, byRead, 1+rng.IntN(100000))
		if err != nil {
			t.Fatalf("round %d: window %d, filters up to %d ahead, %d files: %v", round, window, ahead, len(files), err)
		}

		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("round %d: window %d, filters up to %d ahead: file %d of %d differs from the script", round, window, ahead, i, len(files))
			}
		}
	}
}

// TestFilterAcrossWindowEnd is the first of upstream's two faults in
// queueFilter, as small as it gets: a filter block lies across the end
// of the window, and the filter for the block after it is queued while
// the window is filled for the rest of the first.
func TestFilterAcrossWindowEnd(t *testing.T) {
	const window = minWindowSize

	f := &scriptFile{data: bytes.Repeat([]byte("0123456789abcdef"), (window+4096)/16)}
	f.filters = []scriptFilter{
		{at: window - 1000, start: window - 1000, length: 2000, id: 1},
		{at: window + 1000, start: window + 1000, length: 500, id: 2},
	}

	got, err := runScript([]*scriptFile{f}, window, false, 0)
	if err != nil || !bytes.Equal(got[0], f.want()) {
		t.Fatalf("got err = %v and %d bytes, want the script's %d bytes", err, len(got[0]), len(f.data))
	}

	upstreamFilterPositions = true

	defer func() { upstreamFilterPositions = false }()

	if _, err := runScript([]*scriptFile{f}, window, false, 0); !errors.Is(err, ErrInvalidFilter) {
		t.Fatalf("placing filters as upstream: got err = %v, want ErrInvalidFilter, the fault this test is for", err)
	}
}

// TestFilterWindowAhead is the second: a filter queued near the end of
// one window for a block in the next, with a window of unread data and
// no other filter in between. Upstream runs it a window early.
func TestFilterWindowAhead(t *testing.T) {
	const window = minWindowSize

	f := &scriptFile{data: bytes.Repeat([]byte("0123456789abcdef"), (window+4096)/16)}
	f.filters = []scriptFilter{{at: window - 267, start: window + 56, length: 1000, id: 1}}

	got, err := runScript([]*scriptFile{f}, window, false, 0)
	if err != nil || !bytes.Equal(got[0], f.want()) {
		t.Fatalf("got err = %v and %d bytes, want the script's %d bytes", err, len(got[0]), len(f.data))
	}

	upstreamFilterPositions = true

	defer func() { upstreamFilterPositions = false }()

	if _, err := runScript([]*scriptFile{f}, window, false, 0); err == nil {
		t.Fatal("placing filters as upstream: the filter ran where it belongs, want it a window early, the fault this test is for")
	}
}

// TestFilterLimit is the limit on waiting filters, which stays for an
// archive that queues filters and never gives them their data: with one
// fewer than maxQueuedFilters waiting a filter is queued, and the one
// after it is refused.
func TestFilterLimit(t *testing.T) {
	dr := &decodeReader{dec: &scriptDecoder{}}
	if err := dr.init(nil, decode29Ver, minWindowSize, true, true, 1<<20); err != nil {
		t.Fatal(err)
	}

	// Filters over no bytes at the read index, set down here and not
	// queued one by one: queueFilter goes through the list for each.
	for range maxQueuedFilters - 1 {
		dr.fl = append(dr.fl, &filterBlock{})
	}

	if err := dr.queueFilter(&filterBlock{offset: 16, length: 16}); err != nil {
		t.Fatalf("filter %d: got err = %v, want it queued", maxQueuedFilters, err)
	}

	if err := dr.queueFilter(&filterBlock{offset: 32, length: 16}); !errors.Is(err, ErrTooManyFilters) {
		t.Fatalf("filter %d: got err = %v, want ErrTooManyFilters", maxQueuedFilters+1, err)
	}
}
