package gen

import (
	"fmt"
	"hash/crc32"
)

// Character classes of an encoded byte, for the encoder's fast path.
const (
	classPlain = iota
	// classCritical bytes are always escaped: NUL, CR, LF and '='.
	classCritical
	// classSpace bytes (TAB, SPACE) are escaped first and last on a line,
	// as current posting tools do.
	classSpace
	// classDot is '.', which matters only first on a line.
	classDot
)

var yencClass = func() (t [256]uint8) {
	for _, c := range []byte{0, '\r', '\n', '='} {
		t[c] = classCritical
	}

	t['\t'], t[' '], t['.'] = classSpace, classSpace, classDot

	return t
}()

// yencOptions shape one encoded article.
type yencOptions struct {
	// LineLength is the yEnc line= value.
	LineLength int
	// EscapeLeadingDot escapes a '.' that starts a line as "=n", as Nyuu
	// does. Otherwise the dot is kept and doubled by NNTP dot-stuffing, as
	// with encoders that leave it to the transport.
	EscapeLeadingDot bool
}

// encoded is one article body in wire form.
type encoded struct {
	// Wire is the dot-stuffed body with CRLF line ends, without the
	// terminating dot line.
	Wire []byte
	// Bytes is the body's size before dot-stuffing, as an NZB counts it.
	Bytes int
	// Lines is the number of body lines.
	Lines int
}

// encodeYEnc encodes data, bytes begin..begin+len(data)-1 (1-based) of a
// file of fileSize bytes, as part number part of total. A file that fits
// in one article is written single-part, with crc32= and no =ypart line.
func encodeYEnc(name string, fileSize, begin int64, data []byte, part, total int, o yencOptions) encoded {
	lineLen := o.LineLength
	// Worst case: every byte escaped, a stuffed dot and CRLF per line, and
	// the three header lines.
	out := make([]byte, 0, 2*len(data)+3*(len(data)/lineLen+1)+len(name)+256)

	if total == 1 {
		out = fmt.Appendf(out, "=ybegin line=%d size=%d name=%s\r\n", lineLen, fileSize, name)
	} else {
		out = fmt.Appendf(out, "=ybegin part=%d total=%d line=%d size=%d name=%s\r\n", part, total, lineLen, fileSize, name)
		out = fmt.Appendf(out, "=ypart begin=%d end=%d\r\n", begin, begin+int64(len(data))-1)
	}

	// Header lines before the data: =ybegin, and =ypart when multi-part.
	lines := 2
	if total == 1 {
		lines = 1
	}

	stuffed := 0
	col := 0
	n := len(out)
	out = out[:cap(out)]
	last := len(data) - 1

	for i, c := range data {
		e := c + 42
		escape := false

		switch yencClass[e] {
		case classPlain:
		case classCritical:
			escape = true
		case classSpace:
			escape = col == 0 || col >= lineLen-1 || i == last
		case classDot:
			if col == 0 {
				if o.EscapeLeadingDot {
					escape = true
				} else {
					out[n] = '.'
					n++
					stuffed++
				}
			}
		}

		if escape {
			out[n], out[n+1] = '=', e+64
			n += 2
			col += 2
		} else {
			out[n] = e
			n++
			col++
		}

		if col >= lineLen {
			out[n], out[n+1] = '\r', '\n'
			n += 2
			col = 0
			lines++
		}
	}

	if col > 0 {
		out[n], out[n+1] = '\r', '\n'
		n += 2
		lines++
	}

	out = out[:n]

	if total == 1 {
		out = fmt.Appendf(out, "=yend size=%d crc32=%08x\r\n", len(data), crc32.ChecksumIEEE(data))
	} else {
		out = fmt.Appendf(out, "=yend size=%d part=%d pcrc32=%08x\r\n", len(data), part, crc32.ChecksumIEEE(data))
	}

	return encoded{Wire: out, Bytes: len(out) - stuffed, Lines: lines + 1}
}
