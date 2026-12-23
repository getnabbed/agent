package rardecode

import (
	"errors"
	"io"
	"math"
)

const (
	minWindowSize    = 0x40000
	maxQueuedFilters = 8192

	// manyQueuedFilters is how many filters may wait before the RAR 5
	// decoder stops filling the window to let the reader run them
	// (filtersWaiting).
	manyQueuedFilters = maxQueuedFilters / 2
)

var (
	ErrTooManyFilters     = errors.New("rardecode: too many filters")
	ErrInvalidFilter      = errors.New("rardecode: invalid filter")
	ErrUnsupportedDecoder = errors.New("rardecode: unsupported decoder version")
	ErrUnknownDecoder     = errors.New("rardecode: unknown decoder version")
	ErrMultipleDecoders   = errors.New("rardecode: multiple decoders in a single archive not supported")
)

// filter functions take a byte slice, the current output offset and
// returns transformed data.
type filter func(b []byte, offset int64) ([]byte, error)

// filterBlock is a block of data to be processed by a filter.
type filterBlock struct {
	length int    // length of block
	offset int    // bytes to be read before start of block
	filter filter // filter function
}

// decoder is the interface for decoding compressed data
type decoder interface {
	init(f archiveFile, reset bool, size int64, ver int) // initialize decoder for current file
	fill(dr *decodeReader) error                         // fill window with decoded data
	version() int                                        // decoder version
}

type invalidDecoder int

func (d invalidDecoder) version() int                                        { return int(d) }
func (d invalidDecoder) init(f archiveFile, reset bool, size int64, ver int) {}
func (d invalidDecoder) fill(dr *decodeReader) error {
	if d == decodeUnknownVer {
		return ErrUnknownDecoder
	}
	return ErrUnsupportedDecoder
}

// decodeReader implements io.Reader for decoding compressed data in RAR archives.
type decodeReader struct {
	archiveFile
	tot    int64          // total bytes read from window
	outbuf []byte         // buffered output
	buf    []byte         // filter buffer
	fl     []*filterBlock // list of filters each with offset relative to previous in list
	dec    decoder        // decoder being used to unpack file
	err    error          // current decoder error output
	solid  bool           // archive is solid

	win  []byte // sliding window buffer
	size int    // win length
	r    int    // index in win for reads (beginning)
	w    int    // index in win for writes (end)
	off  int    // offset for copyBytes overflow
	len  int    // length of copyBytes overflow

	// taken is how much of the first queued filter's block bufBytes has
	// moved out of the window while it fills the window for the rest.
	// The read index is that far past the start of the block then.
	taken int
}

func (d *decodeReader) init(f archiveFile, ver int, size int, reset, arcSolid bool, unPackedSize int64) error {
	d.outbuf = nil
	d.tot = 0
	d.err = nil
	d.solid = arcSolid
	d.len = 0
	d.taken = 0
	if reset {
		d.fl = nil
	}
	d.archiveFile = f

	// initialize window
	size = max(size, minWindowSize)
	if size > len(d.win) {
		b := make([]byte, size)
		if reset {
			d.w = 0
		} else if len(d.win) > 0 {
			n := copy(b, d.win[d.w:])
			n += copy(b[n:], d.win[:d.w])
			d.w = n
		}
		d.win = b
		d.size = size
	} else if reset {
		clear(d.win[:])
		d.w = 0
	}
	d.r = d.w

	// initialize decoder
	if d.dec == nil {
		switch ver {
		case decode15Ver:
			d.dec = invalidDecoder(decode15Ver)
		case decode29Ver:
			d.dec = new(decoder29)
		case decode50Ver, decode70Ver:
			d.dec = new(decoder50)
		case decode20Ver:
			d.dec = new(decoder20)
		default:
			d.dec = invalidDecoder(decodeUnknownVer)
		}
	} else if d.dec.version() != ver {
		return ErrMultipleDecoders
	}
	d.dec.init(f, reset, unPackedSize, ver)
	return nil
}

// notFull returns if the window is not full
func (d *decodeReader) notFull() bool { return d.w < d.size }

// writeByte writes c to the end of the window
func (d *decodeReader) writeByte(c byte) {
	d.win[d.w] = c
	d.w++
}

// copyBytes copies len bytes at off distance from the end
// to the end of the window.
func (d *decodeReader) copyBytes(length, offset int) {
	length = (d.size + length) % d.size
	wend := min(d.w+length, d.size)
	i := (d.w - offset) % d.size
	if i < 0 {
		// offset can exceed d.size+d.w for a corrupt archive,
		// which makes the modulo negative; wrap it back into
		// the circular window so we never index out of range.
		i += d.size
	}
	if i == d.w {
		length -= wend - d.w
		d.w = wend
		i = 0
	} else if i > d.w {
		n := copy(d.win[d.w:wend], d.win[i:])
		d.w += n
		length -= n
		i = 0
	}
	for d.w < wend {
		n := copy(d.win[d.w:wend], d.win[i:d.w])
		d.w += n
		length -= n
		i += n
	}
	// save possible overflow for later fill()
	d.len = length
	d.off = offset
}

// filtersWaiting tells the RAR 5 decoder, which has just queued a
// filter, to stop filling the window: many filters wait and there are
// bytes for the reader to work on.
//
// Upstream fills the whole window before it runs a filter and gives up
// with ErrTooManyFilters at maxQueuedFilters. rar sets a filter for
// every few KiB of data that changes kind often, some 200 for a MiB of
// tables and sound in pieces of 2 KiB, so a file of 40 MiB of it with a
// dictionary of 64 MiB has more than that in one window, and unrar
// reads it. rar 5.00 to 7.00 name a RAR 5 filter at most two blocks of
// 64 KiB before its data, so once the reader has run the filters whose
// data is there, few are left. The limit stays for an archive that
// queues filters and never gives them their data.
//
// RAR 3 and 4 archives need no such thing: their window is 4 MiB at
// most, and the most rar 3.00 to 6.24 queued for one was 836.
func (d *decodeReader) filtersWaiting() bool {
	return len(d.fl) >= manyQueuedFilters && d.w > d.r && !upstreamFilterPositions
}

// queueFilter adds a filterBlock to the end decodeReader's filters.
//
// A filter's offset says how far past the write index its block starts.
// The list keeps the first filter's offset from the read index and every
// other filter's from the start of the filter before it. Upstream v2.4.6
// gets two things wrong here, and both make it fail on archives that
// rar wrote and unrar reads (upstreamFilterPositions has the details);
// the tests keep its way of counting to compare against it.
func (d *decodeReader) queueFilter(f *filterBlock) error {
	if len(d.fl) >= maxQueuedFilters {
		return ErrTooManyFilters
	}
	if upstreamFilterPositions {
		return d.queueFilterUpstream(f)
	}
	// offset & length must be < window size
	f.offset %= d.size
	if f.offset < 0 {
		f.offset += d.size
	}
	f.length %= d.size
	if f.length < 0 {
		f.length += d.size
	}
	// make offset relative to the start of the first filter's block if
	// part of that block has left the window, to the read index if not
	// (from write index)
	off := int64(f.offset) + int64(d.w-d.r) + int64(d.taken)
	// make offset relative to previous filter in list
	for _, fb := range d.fl {
		if off < int64(fb.offset) {
			// filter block must not start before previous filter
			return ErrInvalidFilter
		}
		off -= int64(fb.offset)
	}
	if off > math.MaxInt {
		// only where int has 32 bits, and the window is near 2GB
		return ErrInvalidFilter
	}
	f.offset = int(off)
	d.fl = append(d.fl, f)
	return nil
}

// upstreamFilterPositions makes queueFilter count as upstream v2.4.6
// does. It differs in two ways, and each is a fault that shows on
// archives made by rar:
//
//   - Upstream takes the read index to be where the first queued filter's
//     offset counts from. That is not so while bufBytes collects that
//     filter's block and has to fill the window for the rest of it, which
//     happens when the block lies across the end of the window: the read
//     index is then inside the block. A filter queued during that fill
//     gets an offset too small by the part of the block already taken,
//     and is refused as invalid when its turn comes if the offset went
//     below zero, or else run over the wrong bytes. Blocks lie across
//     the end of the window in solid archives, where a file starts
//     anywhere in the window and rar cuts filter blocks at multiples of
//     64 KiB of the file.
//   - Upstream reduces the offset modulo the window size after it has
//     made it relative to the read index or the filter before. The
//     distance from there can be more than a window: the unread data may
//     be most of a window, and the block may start most of a window past
//     the write index. The filter then runs a whole window early. rar
//     3.93 announces a filter for the start of the next window from a
//     few hundred bytes before the end of this one.
//
// Only tests set it.
var upstreamFilterPositions = false

// queueFilterUpstream is queueFilter as upstream v2.4.6 has it.
func (d *decodeReader) queueFilterUpstream(f *filterBlock) error {
	// make offset relative to read index (from write index)
	f.offset += d.w - d.r
	// make offset relative to previous filter in list
	for _, fb := range d.fl {
		if f.offset < fb.offset {
			// filter block must not start before previous filter
			return ErrInvalidFilter
		}
		f.offset -= fb.offset
	}
	// offset & length must be < window size
	f.offset %= d.size
	if f.offset < 0 {
		f.offset += d.size
	}
	f.length %= d.size
	if f.length < 0 {
		f.length += d.size
	}
	d.fl = append(d.fl, f)
	return nil
}

func (d *decodeReader) readErr() error {
	err := d.err
	d.err = nil
	return err
}

// fill the decodeReader window
func (d *decodeReader) fill() error {
	if d.err != nil {
		return d.readErr()
	}
	if d.w == d.size {
		// wrap to beginning of buffer
		d.r = 0
		d.w = 0
		if d.len > 0 {
			d.copyBytes(d.len, d.off)
		}
	}
	d.err = d.dec.fill(d) // fill window using decoder
	if d.w == d.r {
		return d.readErr()
	}
	return nil
}

// bufBytes returns n bytes from the window in a new buffer.
func (d *decodeReader) bufBytes(n int) ([]byte, error) {
	if cap(d.buf) < n {
		d.buf = make([]byte, n)
	}
	// copy into buffer
	ns := 0
	for {
		nn := copy(d.buf[ns:n], d.win[d.r:d.w])
		d.r += nn
		ns += nn
		if ns == n {
			break
		}
		// filters queued by this fill count from the start of the block
		d.taken = ns
		err := d.fill()
		d.taken = 0
		if err != nil {
			return nil, err
		}
	}
	return d.buf[:n], nil
}

// processFilters processes any filters valid at the current read index
// and returns the output in outbuf.
func (d *decodeReader) processFilters() ([]byte, error) {
	f := d.fl[0]
	flen := f.length

	// get filter input
	b, err := d.bufBytes(flen)
	if err != nil {
		return nil, err
	}
	for {
		d.fl = d.fl[1:]
		// run filter passing buffer and total bytes read so far
		b, err = f.filter(b, d.tot)
		if err != nil {
			return nil, err
		}
		if len(d.fl) == 0 {
			d.fl = nil
			return b, nil
		}
		// get next filter
		f = d.fl[0]
		if f.offset != 0 {
			// next filter not at current offset
			f.offset -= flen
			return b, nil
		}
		if f.length != len(b) {
			return nil, ErrInvalidFilter
		}
	}
}

// decode fills the window, processes filters and sets outbuf to the current valid output.
func (d *decodeReader) decode() error {
	// fill window if needed
	if d.w == d.r {
		err := d.fill()
		if err != nil {
			return err
		}
	}
	n := d.w - d.r

	// return current unread bytes if there are no filters
	if len(d.fl) == 0 {
		d.outbuf = d.win[d.r:d.w]
		d.r = d.w
		d.tot += int64(n)
		return nil
	}

	// check filters
	f := d.fl[0]
	if f.offset < 0 {
		return ErrInvalidFilter
	}
	if f.offset > 0 {
		// filter not at current read index, output bytes before it
		n = min(f.offset, n)
		d.outbuf = d.win[d.r : d.r+n]
		d.r += n
		f.offset -= n
		d.tot += int64(n)
		return nil
	}

	// process filters at current index
	var err error
	d.outbuf, err = d.processFilters()
	if err != nil {
		return err
	}
	if cap(d.outbuf) > cap(d.buf) {
		// filter returned a larger buffer, cache it
		d.buf = d.outbuf
	}
	d.tot += int64(len(d.outbuf))
	return nil
}

// Read decodes data and stores it in p.
func (d *decodeReader) Read(p []byte) (int, error) {
	if len(d.outbuf) == 0 {
		err := d.decode()
		if err != nil {
			return 0, err
		}
	}
	n := copy(p, d.outbuf)
	d.outbuf = d.outbuf[n:]
	return n, nil
}

func (d *decodeReader) ReadByte() (byte, error) {
	if len(d.outbuf) == 0 {
		err := d.decode()
		if err != nil {
			return 0, err
		}
	}
	b := d.outbuf[0]
	d.outbuf = d.outbuf[1:]
	return b, nil
}

func (d *decodeReader) writeToN(w io.Writer, n int64) (int64, error) {
	if n == 0 {
		return 0, nil
	}
	var tot int64
	var err error
	for tot != n && err == nil {
		if len(d.outbuf) == 0 {
			err = d.decode()
			if err != nil {
				break
			}
		}
		buf := d.outbuf
		if n > 0 {
			todo := n - tot
			if todo < int64(len(buf)) {
				buf = buf[:todo]
			}
		}
		var l int
		l, err = w.Write(buf)
		tot += int64(l)
		d.outbuf = d.outbuf[l:]
	}
	if n < 0 && err == io.EOF {
		err = nil
	}
	return tot, err
}

func (d *decodeReader) WriteTo(w io.Writer) (int64, error) {
	return d.writeToN(w, -1)
}

func (d *decodeReader) nextFile() (*fileBlockList, error) {
	if d.solid {
		_, err := io.Copy(io.Discard, d)
		if err != nil {
			return nil, err
		}
	}
	return d.archiveFile.nextFile()
}
