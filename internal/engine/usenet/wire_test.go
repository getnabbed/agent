package usenet

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"net"
	"testing"
	"time"
)

// yencDataLines encodes data as yEnc lines of lineLen characters ending in
// CRLF. Unlike EncodeYEnc it leaves a leading '.' alone, as most posting
// programs do, so the NNTP layer has dots to stuff.
func yencDataLines(b *bytes.Buffer, data []byte, lineLen int) {
	col := 0

	for _, c := range data {
		e := c + 42

		switch e {
		case 0, '\n', '\r', '=':
			b.WriteByte('=')
			e += 64
			col++
		}

		b.WriteByte(e)
		col++

		if col >= lineLen {
			b.WriteString("\r\n")
			col = 0
		}
	}

	if col > 0 {
		b.WriteString("\r\n")
	}
}

// postedArticle is EncodeYEnc for the articles the tests post, byte for
// byte (TestPostedArticleIsEncodeYEnc). The tests post hundreds of megabytes,
// and EncodeYEnc, being part of the package, is counted by coverage for
// every byte it encodes: under the race detector that made posting the
// longest part of many tests, none of which is about the encoder.
func postedArticle(name string, fileSize, begin int64, data []byte, part, total int) []byte {
	b := make([]byte, 0, len(data)+len(data)/32+len(name)+160)

	b = fmt.Appendf(b, "=ybegin part=%d total=%d line=128 size=%d name=%s\r\n", part, total, fileSize, name)
	b = fmt.Appendf(b, "=ypart begin=%d end=%d\r\n", begin, begin+int64(len(data))-1)

	col := 0
	for _, c := range data {
		e := c + 42

		if e == 0 || e == '\n' || e == '\r' || e == '=' || (e == '.' && col == 0) {
			b = append(b, '=')
			e += 64
			col++
		}

		b = append(b, e)
		col++

		if col >= 128 {
			b = append(b, '\r', '\n')
			col = 0
		}
	}

	if col > 0 {
		b = append(b, '\r', '\n')
	}

	return fmt.Appendf(b, "=yend size=%d part=%d pcrc32=%08x\r\n", len(data), part, crc32.ChecksumIEEE(data))
}

// The articles the tests post are EncodeYEnc's, whatever the data: every
// byte value at the start of a line, in the middle and at the end, and
// parts that end on a line's last column or anywhere else.
func TestPostedArticleIsEncodeYEnc(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 9))

	for i := range 600 {
		data := make([]byte, rng.IntN(1+rng.IntN(1200)))

		for j := range data {
			if data[j] = byte(rng.Uint32()); rng.IntN(4) == 0 {
				// The bytes that are escaped, or are at the start of a line.
				data[j] = []byte{214, 224, 227, 19, 4}[rng.IntN(5)]
			}
		}

		name := fmt.Sprintf("f%d.bin", i)
		begin := int64(rng.IntN(1 << 20))

		got := postedArticle(name, begin+int64(len(data))+7, begin+1, data, 2+i, 9+i)
		if want := EncodeYEnc(name, begin+int64(len(data))+7, begin+1, data, 2+i, 9+i); !bytes.Equal(got, want) {
			t.Fatalf("got\n%q\nfor %d bytes, EncodeYEnc gives\n%q", got, len(data), want)
		}
	}
}

// stuffDots doubles a '.' at the start of every line, as an NNTP server
// does when it sends a body.
func stuffDots(body []byte) []byte {
	out := make([]byte, 0, len(body)+len(body)/64)
	start := true

	for _, c := range body {
		if start && c == '.' {
			out = append(out, '.')
		}

		out = append(out, c)
		start = c == '\n'
	}

	return out
}

// wireArticle is one article as a server sends it after the status line:
// =ybegin, =ypart, data lines, =yend, dot-stuffed, then the ".\r\n" end.
func wireArticle(name string, fileSize, begin int64, data []byte, part, total, lineLen int) []byte {
	var b bytes.Buffer

	fmt.Fprintf(&b, "=ybegin part=%d total=%d line=%d size=%d name=%s\r\n", part, total, lineLen, fileSize, name)
	fmt.Fprintf(&b, "=ypart begin=%d end=%d\r\n", begin, begin+int64(len(data))-1)
	yencDataLines(&b, data, lineLen)
	fmt.Fprintf(&b, "=yend size=%d part=%d pcrc32=%08x\r\n", len(data), part, crc32.ChecksumIEEE(data))

	return append(stuffDots(b.Bytes()), ".\r\n"...)
}

// benchPayload is the article the benchmarks use: 716,800 bytes of random
// data, about 5,700 lines of 128 characters. About 1.6% of the bytes are
// escaped and about one line in 256 starts with a stuffed dot.
func benchPayload() []byte {
	data := make([]byte, 5000*128*112/100)
	rng := rand.New(rand.NewPCG(11, 2026))

	for i := range data {
		data[i] = byte(rng.Uint32())
	}

	return data
}

// streamConn is an in-memory net.Conn that serves a byte stream in reads of
// at most chunk bytes, over and over for loops rounds. Writes are dropped.
type streamConn struct {
	stream []byte
	chunk  int
	loops  int
	off    int
}

func (c *streamConn) Read(p []byte) (int, error) {
	if c.off == len(c.stream) {
		if c.loops <= 1 {
			return 0, io.EOF
		}

		c.loops--
		c.off = 0
	}

	n := min(len(p), c.chunk, len(c.stream)-c.off)
	copy(p, c.stream[c.off:c.off+n])
	c.off += n

	return n, nil
}

func (c *streamConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *streamConn) Close() error                     { return nil }
func (c *streamConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *streamConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *streamConn) SetDeadline(time.Time) error      { return nil }
func (c *streamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *streamConn) SetWriteDeadline(time.Time) error { return nil }
