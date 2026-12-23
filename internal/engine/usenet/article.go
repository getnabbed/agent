package usenet

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
)

// The article reader turns the bytes of a BODY response into a decoded,
// checked Part in one pass: NNTP dot-unstuffing, yEnc decoding, the size
// bounds and the checksum, with no copy of the raw article. Its results,
// errors included, are those of the code it replaced (textproto's
// DotReader into io.ReadAll, then DecodeYEnc), which the tests keep as the
// reference.
//
// Two layers do the work. A byte-wise state machine implements every rule
// and handles everything unusual. While it is inside the data lines and its
// state can be told from the last two bytes alone, it hands long stretches
// to a kernel (see kernel.go) that decodes the common sequences quickly and
// stops in front of anything else.

// Dot-unstuffing states, those of textproto's DotReader.
const (
	dotBegin uint8 = iota // at the start of a line
	dotDot                // read "." at the start of a line
	dotDotCR              // read ".\r" at the start of a line
	dotCR                 // read "\r", possibly the end of a line
	dotData               // in the middle of a line
)

// Reader modes.
const (
	modePre   uint8 = iota // before =ybegin
	modeData               // in the data lines
	modeLine               // collecting a line that starts with "=y"
	modeDrain              // nothing left to decode; reading up to the end of the article
	modeDone               // read the terminating line
)

const (
	// yencLineBuf is the line buffer of the reference decoder. A line that
	// fills it is refused before =ybegin and ends the decoding after it.
	yencLineBuf = 64 << 10
	// partBufBytes is the capacity a pooled part starts with. Posters use
	// parts of about 700 KB.
	partBufBytes = 768 << 10
	// maxPooledPart keeps an unusually large part's buffer out of the pool.
	maxPooledPart = 4 << 20
	// kernelRoom is spare output room a kernel may write into beyond the
	// bytes it reports.
	kernelRoom = 64
)

const ybeginPrefix = "=ybegin "

var errArticleTooLarge = errors.New("nntp: article too large")

// lineState is the part of the reader's state that changes inside data
// lines.
type lineState struct {
	// dot is the dot-unstuffing state.
	dot uint8
	// start: no byte of the current unstuffed line has been seen yet.
	start bool
	// esc: the last data byte was an unescaped '='.
	esc bool
	// eqStart: that '=' was the first byte of its line.
	eqStart bool
	// crRun counts unstuffed CRs not yet known to be data or line end.
	crRun int
}

// inferState is the state a kernel leaves behind, told from the last two
// bytes it consumed. The reader starts a kernel only when its own state
// equals the state these two bytes imply.
func inferState(t2, t1 byte) lineState {
	switch t1 {
	case '\n':
		return lineState{dot: dotBegin, start: true}
	case '\r':
		return lineState{dot: dotCR, start: t2 == '\n'}
	case '=':
		return lineState{dot: dotData, esc: true, eqStart: t2 == '\n'}
	}

	return lineState{dot: dotData}
}

// articleReader decodes one article at a time. A connection owns one and
// reuses it.
type articleReader struct {
	kern *kernel

	mode uint8
	st   lineState

	// lineLen counts the unstuffed bytes of the current line.
	lineLen int
	// line collects a header line.
	line []byte

	// unstuffed counts the bytes the dot-unstuffed body has so far, the
	// measure maxArticleBytes applies to.
	unstuffed int

	part    *Part
	hasPart bool
	ended   bool

	crc  uint32
	crcN int

	// yErr is the first yEnc error. The article is still read to its end.
	yErr error
	// err is an error that leaves the connection unusable.
	err error
}

func newArticleReader() *articleReader { return &articleReader{kern: activeKernel()} }

var partPool = sync.Pool{New: func() any { return &Part{Data: make([]byte, 0, partBufBytes), pooled: true} }}

// Release returns the part's memory for reuse by a later article. The part
// and its Data must not be used afterwards. Calling it is optional.
func (p *Part) Release() {
	if p == nil {
		return
	}

	// Whoever else holds the part lets go of it later; only the last one
	// touches it from here on.
	if atomic.AddInt32(&p.holds, -1) >= 0 {
		return
	}

	if !p.pooled {
		return
	}

	// A second Release must not put the part in the pool twice.
	p.pooled = false

	if cap(p.Data) <= maxPooledPart {
		partPool.Put(p)
	}
}

// retain makes the part outlive one more Release: its memory goes back to
// the pool when everyone who holds it has let go.
func (p *Part) retain() { atomic.AddInt32(&p.holds, 1) }

func (a *articleReader) reset() {
	p, _ := partPool.Get().(*Part)
	p.Begin, p.End, p.FileSize, p.Data, p.pooled, p.holds = 0, 0, 0, p.Data[:0], true, 0

	a.mode, a.st = modePre, lineState{dot: dotBegin}
	a.lineLen, a.line, a.unstuffed = 0, a.line[:0], 0
	a.part, a.hasPart, a.ended = p, false, false
	a.crc, a.crcN = 0, 0
	a.yErr, a.err = nil, nil
}

// readArticle reads one article body from br, which must be positioned
// after the 222 status line, and leaves br after the article's last line.
// A yEnc error is returned wrapped in errDamaged once the whole article
// was read, so the connection stays usable. Any other error leaves the
// connection in an unknown state.
func readArticle(br *bufio.Reader, a *articleReader) (*Part, error) {
	a.reset()

	for a.mode != modeDone {
		if _, err := br.Peek(1); err != nil {
			a.part.Release()

			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}

			return nil, err
		}

		buf, _ := br.Peek(br.Buffered())
		n := a.feed(buf)
		_, _ = br.Discard(n)

		if a.err != nil {
			a.part.Release()
			return nil, a.err
		}
	}

	if a.yErr != nil {
		a.part.Release()
		return nil, fmt.Errorf("%w: %w", errDamaged, a.yErr)
	}

	p := a.part
	a.part = nil

	return p, nil
}

// feed consumes bytes of the article and returns how many it took. It
// takes all of b unless the article ended or failed inside it.
func (a *articleReader) feed(b []byte) int {
	i := 0

	for i < len(b) && a.mode != modeDone && a.err == nil {
		if a.mode == modeData {
			i = a.feedData(b, i)
		} else {
			a.raw(b[i])
			i++
		}

		if a.unstuffed > maxArticleBytes {
			a.err = errArticleTooLarge
		}
	}

	// Checksum what this call decoded while it is still in the cache.
	a.sum()

	return i
}

// feedData decodes data-line bytes from b[i:] and returns the new offset.
func (a *articleReader) feedData(b []byte, i int) int {
	// A kernel does not count line lengths, so it gets no more bytes than
	// the current line can take without filling the reference's line buffer.
	k := a.kern
	end := min(len(b), i+yencLineBuf-1-a.lineLen)

	if k == nil || i < 2 || end-i < k.minLen || a.st != inferState(b[i-2], b[i-1]) {
		a.raw(b[i])

		return i + 1
	}

	d := a.room(end - i + kernelRoom)

	nSrc, nDst, nCR := k.decode(d[len(d):cap(d)], b[:end], i)
	if nSrc == 0 {
		// Something the kernel leaves alone is next: go byte by byte past it.
		for end := min(len(b), i+k.skip); i < end && a.mode == modeData; i++ {
			a.raw(b[i])
		}

		return i
	}

	// The current line now starts after the last LF consumed. A final CR
	// is not part of it yet.
	if lf := bytes.LastIndexByte(b[i:i+nSrc], '\n'); lf >= 0 {
		a.lineLen = nSrc - 1 - lf
	} else {
		a.lineLen += nSrc
	}

	i += nSrc
	if b[i-1] == '\r' {
		a.lineLen--
	}

	a.part.Data = d[:len(d)+nDst]
	a.unstuffed += nSrc - nCR
	a.st = inferState(b[i-2], b[i-1])
	a.checkSize()

	return i
}

// room returns the part's data with space for n more bytes.
func (a *articleReader) room(n int) []byte {
	d := a.part.Data
	if cap(d)-len(d) < n {
		grown := make([]byte, len(d), max(2*cap(d), len(d)+n))
		copy(grown, d)
		d = grown
		a.part.Data = d
	}

	return d
}

// raw takes one byte off the wire through dot-unstuffing, as DotReader
// does, and passes on what that yields.
func (a *articleReader) raw(c byte) {
	switch a.st.dot {
	case dotBegin:
		switch c {
		case '.':
			a.st.dot = dotDot
			return
		case '\r':
			a.st.dot = dotCR
			return
		}

		// DotReader stays mid-line after a bare LF at the start of a line.
		a.st.dot = dotData
	case dotDot:
		switch c {
		case '\r':
			a.st.dot = dotDotCR
			return
		case '\n':
			a.finish()
			return
		}

		a.st.dot = dotData
	case dotDotCR:
		if c == '\n' {
			a.finish()
			return
		}

		// Not the end: the dot is dropped, the CR is data, c is mid-line.
		a.unstuff('\r')

		if c == '\r' {
			a.st.dot = dotCR
			return
		}

		a.st.dot = dotData
	case dotCR:
		if c == '\n' {
			a.st.dot = dotBegin
			break
		}

		a.unstuff('\r')

		if c == '\r' {
			return
		}

		a.st.dot = dotData
	case dotData:
		switch c {
		case '\r':
			a.st.dot = dotCR
			return
		case '\n':
			a.st.dot = dotBegin
		}
	}

	a.unstuff(c)
}

// unstuff takes one byte of the dot-unstuffed body.
func (a *articleReader) unstuff(c byte) {
	a.unstuffed++

	switch a.mode {
	case modePre:
		a.preByte(c)
	case modeData:
		a.dataByte(c)
	case modeLine:
		a.lineByte(c)
	}
}

// preByte looks for the =ybegin line.
func (a *articleReader) preByte(c byte) {
	if c == '\n' {
		whole := len(a.line) == a.lineLen && a.lineLen >= len(ybeginPrefix)
		line := a.line
		a.line, a.lineLen = a.line[:0], 0

		if whole {
			a.begin(bytes.TrimRight(line, "\r\n"))
		}

		return
	}

	a.lineLen++
	if a.lineLen == yencLineBuf {
		a.fail(errors.New("yenc: header line too long"))
		return
	}

	// Keep the line only while it can still be =ybegin.
	if len(a.line) == a.lineLen-1 && (a.lineLen > len(ybeginPrefix) || c == ybeginPrefix[a.lineLen-1]) {
		a.line = append(a.line, c)
	}
}

func (a *articleReader) begin(line []byte) {
	kv := line[len(ybeginPrefix):]

	name, _ := headerValue(kv, "name")
	if string(name) != a.part.Name {
		a.part.Name = string(name)
	}

	size, _ := headerValue(kv, "size")

	a.part.FileSize, _ = strconv.ParseInt(string(size), 10, 64)
	if a.part.FileSize <= 0 {
		a.fail(errors.New("yenc: =ybegin without size"))
		return
	}

	a.mode = modeData
	a.st.start, a.st.esc, a.st.eqStart, a.st.crRun = true, false, false, 0
}

// dataByte decodes one unstuffed byte of the data lines.
func (a *articleReader) dataByte(c byte) {
	if c == '\n' {
		// CRs before the line end and an escape with nothing after it are dropped.
		a.st.start, a.st.esc, a.st.eqStart, a.st.crRun = true, false, false, 0
		a.lineLen = 0
		a.checkSize()

		return
	}

	a.lineLen++
	a.dataLineByte(c)

	// The reference decodes a line that fills its buffer as far as the
	// buffer goes, without the CRs and the escape at its end, and stops.
	if a.lineLen == yencLineBuf && a.mode == modeData {
		a.checkSize()
		a.fail(errors.New("yenc: truncated article, no =yend"))
	}
}

// dataLineByte decodes one byte of a data line other than its LF.
func (a *articleReader) dataLineByte(c byte) {
	st := &a.st

	if c == '\r' {
		st.start, st.eqStart = false, false
		st.crRun++

		return
	}

	// The CRs held back were data after all. An escape applies to the first.
	for ; st.crRun > 0; st.crRun-- {
		v := byte('\r')
		v -= 42

		if st.esc {
			v -= 64
			st.esc = false
		}

		a.part.Data = append(a.part.Data, v)
	}

	if st.start {
		st.start = false

		if c == '=' {
			st.esc, st.eqStart = true, true
			return
		}
	}

	if st.eqStart {
		st.eqStart = false

		if c == 'y' {
			// A control line, or data that looks like one: decide at its end.
			st.esc = false
			a.mode = modeLine
			a.line = append(a.line[:0], '=', 'y')

			return
		}
	}

	switch {
	case st.esc:
		st.esc = false
		a.part.Data = append(a.part.Data, c-64-42)
	case c == '=':
		st.esc = true
	default:
		a.part.Data = append(a.part.Data, c-42)
	}
}

// lineByte collects a line that starts with "=y", to act on it at its end
// as the reference decoder does with a whole line.
func (a *articleReader) lineByte(c byte) {
	if c == '\n' {
		a.controlLine()
		return
	}

	a.line = append(a.line, c)

	// The reference acts on a line that fills its buffer as if it ended
	// there, and stops.
	if len(a.line) == yencLineBuf {
		a.controlLine()

		if !a.ended {
			a.fail(errors.New("yenc: truncated article, no =yend"))
		}
	}
}

// controlLine acts on the collected line.
func (a *articleReader) controlLine() {
	line := bytes.TrimRight(a.line, "\r\n")
	a.mode, a.lineLen = modeData, 0
	a.st.start, a.st.esc, a.st.eqStart, a.st.crRun = true, false, false, 0

	switch {
	case !a.hasPart && len(a.part.Data) == 0 && bytes.HasPrefix(line, []byte("=ypart ")):
		kv := line[len("=ypart "):]

		begin, _ := headerValue(kv, "begin")
		a.part.Begin, _ = strconv.ParseInt(string(begin), 10, 64)

		end, _ := headerValue(kv, "end")
		a.part.End, _ = strconv.ParseInt(string(end), 10, 64)

		a.hasPart = true
	case bytes.HasPrefix(line, []byte("=yend")):
		a.end(line[len("=yend"):])
	default:
		a.part.Data = appendDecodedLine(a.part.Data, line)
		a.checkSize()
	}
}

// appendDecodedLine is decodeLine for a byte slice.
func appendDecodedLine(dst, line []byte) []byte {
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '=' {
			i++
			if i >= len(line) {
				break
			}

			c = line[i] - 64
		}

		dst = append(dst, c-42)
	}

	return dst
}

// end checks the finished part against its =yend line.
func (a *articleReader) end(kv []byte) {
	a.ended = true
	a.mode = modeDrain

	p := a.part
	if !a.hasPart {
		p.Begin, p.End = 1, p.FileSize
	}

	n := int64(len(p.Data))
	if p.Begin < 1 || p.End < p.Begin || p.End > p.FileSize || p.End-p.Begin+1 != n {
		a.fail(fmt.Errorf("yenc: part range %d-%d of %d does not match %d decoded bytes", p.Begin, p.End, p.FileSize, n))
		return
	}

	sizeField, _ := headerValue(kv, "size")
	if size, err := strconv.ParseInt(string(sizeField), 10, 64); err == nil && size != n {
		a.fail(fmt.Errorf("yenc: =yend size %d, decoded %d", size, n))
		return
	}

	crcKey := "pcrc32"
	if !a.hasPart {
		crcKey = "crc32"
	}

	// The checksum is optional, but one that is present must parse: a
	// garbled one would otherwise pass the part unchecked. It counts as a
	// mismatch, so the article is tried on the next provider.
	if want, ok := headerValue(kv, crcKey); ok {
		w, err := strconv.ParseUint(string(bytes.TrimSpace(want)), 16, 32)
		if err != nil {
			a.fail(fmt.Errorf("%w: unreadable %s %q", ErrYEncCRC, crcKey, truncateRunes(string(want), 16)))
			return
		}

		if uint32(w) != a.sum() {
			a.fail(ErrYEncCRC)
		}
	}
}

// sum brings the checksum up to date with the decoded data.
func (a *articleReader) sum() uint32 {
	if d := a.part.Data; a.crcN < len(d) {
		a.crc = crc32.Update(a.crc, crc32.IEEETable, d[a.crcN:])
		a.crcN = len(d)
	}

	return a.crc
}

// checkSize enforces maxPartBytes. The reference checks at the end of each
// data line; a part over the limit inside a line is over it at its end too.
func (a *articleReader) checkSize() {
	if len(a.part.Data) > maxPartBytes {
		a.fail(errors.New("yenc: part too large"))
	}
}

// fail records the first yEnc error and stops decoding.
func (a *articleReader) fail(err error) {
	if a.yErr == nil {
		a.yErr = err
	}

	a.mode = modeDrain
}

// finish handles the terminating line.
func (a *articleReader) finish() {
	if a.yErr == nil && !a.ended {
		if a.mode == modePre {
			a.yErr = errors.New("yenc: no =ybegin header")
		} else {
			a.yErr = errors.New("yenc: truncated article, no =yend")
		}
	}

	a.mode = modeDone
}

// headerValue returns the value headerKV(s)[key] and whether it is
// present, without building the map.
func headerValue(s []byte, key string) (val []byte, ok bool) {
	if i := bytes.Index(s, []byte("name=")); i >= 0 {
		if key == "name" {
			val, ok = bytes.TrimSpace(s[i+len("name="):]), true
		}

		s = s[:i]
	}

	for field := range bytes.FieldsSeq(s) {
		k, v, found := bytes.Cut(field, []byte{'='})
		if found && keyIs(k, key) {
			val, ok = v, true
		}
	}

	return val, ok
}

// keyIs reports whether strings.ToLower(k) == key, for a lower-case ASCII
// key.
func keyIs(k []byte, key string) bool {
	for _, c := range k {
		if c >= 0x80 {
			// Some letters outside ASCII have ASCII lower-case forms.
			return string(bytes.ToLower(k)) == key
		}
	}

	if len(k) != len(key) {
		return false
	}

	for i, c := range k {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}

		if c != key[i] {
			return false
		}
	}

	return true
}
