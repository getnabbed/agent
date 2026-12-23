package rardecode

import "io"

// This file and the other fast_*.go files are not part of upstream
// rardecode; doc.go lists what they change.

// inputSize is how much packed data a decoder reads from the archive at a
// time.
const inputSize = 128 << 10

// fastDecode turns the fast decoding loops on. Tests turn it off to run
// the original symbol-at-a-time decoders over the same input.
var fastDecode = true

// input holds packed data read ahead of a decoder, so that the decoder
// takes bytes from a slice and not one at a time through the chain of
// readers under it (decryption, file blocks, volumes, the buffered volume
// file).
//
// An error from the reader is kept until the bytes read before it are
// used up, so a decoder sees every byte and then the error, as it does
// when reading a byte at a time.
type input struct {
	r    byteReader
	buf  []byte
	i, n int
	err  error
}

// reset drops what is buffered and reads from r from now on.
func (b *input) reset(r byteReader) {
	b.r = r
	b.i = 0
	b.n = 0
	b.err = nil
}

// more moves the unread bytes to the start of the buffer and reads after
// them. It reports whether any byte was added; when none was, b.err says
// why.
func (b *input) more() bool {
	if b.err != nil {
		return false
	}

	if b.buf == nil {
		b.buf = make([]byte, inputSize)
	}

	if b.i > 0 {
		b.n = copy(b.buf, b.buf[b.i:b.n])
		b.i = 0
	}

	if b.n == len(b.buf) {
		return false
	}

	for range maxEmptyReads {
		n, err := b.r.Read(b.buf[b.n:])
		if n < 0 {
			b.err = ErrNegativeRead
			return false
		}

		b.n += n
		if err != nil {
			b.err = err
			return n > 0
		}

		if n > 0 {
			return true
		}
	}

	b.err = io.ErrNoProgress

	return false
}

// ReadByte returns the next byte of packed data.
func (b *input) ReadByte() (byte, error) {
	if b.i == b.n && !b.more() {
		return 0, b.err
	}

	c := b.buf[b.i]
	b.i++

	return c, nil
}

// Read copies buffered packed data into p, reading more first when there
// is none.
func (b *input) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	if b.i == b.n && !b.more() {
		return 0, b.err
	}

	n := copy(p, b.buf[b.i:b.n])
	b.i += n

	return n, nil
}
