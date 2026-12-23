package usenet

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"testing"

	"github.com/getnabbed/agent/internal/testsize"
)

// The tests here compare the article reader, with every kernel, against the
// reference in reference_test.go on generated streams: same part, same
// error, same position in the stream afterwards.

// outcome is what reading one article from a stream gave.
type outcome struct {
	err     string
	damaged bool
	crc     bool
	name    string
	begin   int64
	end     int64
	size    int64
	data    []byte
	// rest is how much of the stream was left unread, when the read did
	// not fail in a way that drops the connection.
	rest int
}

func (o outcome) equal(p outcome) bool {
	return o.err == p.err && o.damaged == p.damaged && o.crc == p.crc && o.name == p.name &&
		o.begin == p.begin && o.end == p.end && o.size == p.size && o.rest == p.rest && bytes.Equal(o.data, p.data)
}

func (o outcome) String() string {
	return fmt.Sprintf("err=%q damaged=%v name=%q range=%d-%d size=%d rest=%d data=%d bytes crc=%08x",
		o.err, o.damaged, o.name, o.begin, o.end, o.size, o.rest, len(o.data), crc32.ChecksumIEEE(o.data))
}

func makeOutcome(p *Part, err error, rest int) outcome {
	if err != nil {
		o := outcome{err: err.Error(), damaged: errors.Is(err, errDamaged), crc: errors.Is(err, ErrYEncCRC), rest: -1}
		if o.damaged {
			o.rest = rest
		}

		return o
	}

	return outcome{name: p.Name, begin: p.Begin, end: p.End, size: p.FileSize, data: bytes.Clone(p.Data), rest: rest}
}

// refOutcome reads one article from stream with the reference. The stream
// is delivered a byte at a time, so the reference's line limit acts on
// exactly the bytes up to the end of the article.
func refOutcome(stream []byte) outcome { return refOutcomeReads(stream, 1) }

// refOutcomeReads is refOutcome with reads of chunk bytes, for streams too
// large to deliver a byte at a time and without lines over the limit.
func refOutcomeReads(stream []byte, chunk int) outcome {
	sc := &streamConn{stream: stream, chunk: chunk}
	c := newRefConn(sc)

	body, err := refReadBody(c.tp)
	if err != nil {
		return makeOutcome(nil, err, 0)
	}

	rest := len(stream) - sc.off + c.tp.R.Buffered()

	part, err := DecodeYEnc(bytesReader(body))
	if err != nil {
		return makeOutcome(nil, fmt.Errorf("%w: %w", errDamaged, err), rest)
	}

	return makeOutcome(part, nil, rest)
}

// cutConn serves a stream in reads that end at the given offsets.
type cutConn struct {
	streamConn

	cuts []int
}

func (c *cutConn) Read(p []byte) (int, error) {
	for len(c.cuts) > 0 && c.cuts[0] <= c.off {
		c.cuts = c.cuts[1:]
	}

	c.chunk = len(c.stream)
	if len(c.cuts) > 0 {
		c.chunk = c.cuts[0] - c.off
	}

	return c.streamConn.Read(p)
}

// newOutcome reads one article from stream with the article reader and
// kernel k, the stream arriving in reads that end at cuts.
func newOutcome(stream []byte, k *kernel, cuts []int) outcome {
	sc := &cutConn{streamConn: streamConn{stream: stream}, cuts: cuts}
	br := bufio.NewReaderSize(&lineLimitConn{Conn: sc}, readBufBytes)
	a := &articleReader{kern: k}

	part, err := readArticle(br, a)
	o := makeOutcome(part, err, len(stream)-sc.off+br.Buffered())
	part.Release()

	return o
}

// testKernels are the kernels to check: none, the portable one and every
// vector kernel this CPU has.
func testKernels() []*kernel {
	return append([]*kernel{nil}, kernels...)
}

// checkStream compares every kernel with the reference on one stream,
// delivered whole, a byte at a time, split at every offset when it is
// short, and in random pieces.
func checkStream(t testing.TB, rng *rand.Rand, stream []byte) (cases int) {
	t.Helper()

	want := refOutcome(stream)

	// Under the race detector with coverage (testsize) a short stream is
	// split at every fifth offset, starting at a different one for each
	// kernel and each length of stream: over the hundreds of streams a
	// test reads, every kernel still meets a read that ends at every
	// offset of a block, at a fifth of the cost. One goroutine does all of
	// this, so the race detector loses nothing.
	step := testsize.Pick(1, 5)

	for i, k := range testKernels() {
		try := func(cuts []int) {
			cases++

			if got := newOutcome(stream, k, cuts); !got.equal(want) {
				t.Fatalf("kernel %s, cuts %v:\n got  %v\n want %v\n stream %q", kernelName(k), cuts, got, want, stream)
			}
		}

		try(nil)

		if len(stream) <= 96 {
			for cut := 1 + (len(stream)+i)%step; cut < len(stream); cut += step {
				try([]int{cut})
			}
		}

		if rng == nil {
			continue
		}

		for range 3 {
			var cuts []int

			for off := 0; off < len(stream); {
				off += 1 + rng.IntN(1+rng.IntN(2*len(stream)))
				cuts = append(cuts, off)
			}

			try(cuts)
		}
	}

	return cases
}

// soupBytes is the alphabet of generated data: mostly bytes that are
// special to yEnc, NNTP or the control lines.
var soupBytes = []byte("==..\r\r\n\nyyend bgipart=01\x00\t ")

// soupTokens are sequences the readers treat specially when they meet them
// whole.
var soupTokens = []string{
	"=yend", "=yend ", "=ypart ", "=ybegin ", "=y", "\r\n=yend size=1\r\n", "\r=yend", "\n=yend", ".=yend", "\r\n.=y",
	"\r\n.\r\n", ".\r\n", ".\n", "\n.\n", "\r\n..", "\r\n.\r", "\r\n.\rx", "\n\n.", "\r\r", "\r\r\r\n", "==", "===", "=\r", "=\n",
	"=\r\r\n", "=\rx", "\r\n=", "\r\n=y", "\r\n=\r\n", "\r\n\r\n", "\n\r", "=.", "\r\n=.",
}

// genSoup appends about n bytes of data-line material: runs of ordinary
// bytes with special bytes, special sequences and line ends mixed in.
func genSoup(rng *rand.Rand, b []byte, n int, density int) []byte {
	lineLen := 1 + rng.IntN(1+rng.IntN(300))
	col := 0

	for range n {
		switch {
		case rng.IntN(400) < density:
			b = append(b, soupTokens[rng.IntN(len(soupTokens))]...)
		case rng.IntN(100) < density:
			b = append(b, soupBytes[rng.IntN(len(soupBytes))])
		default:
			c := byte(rng.Uint32())
			if c == '=' || c == '\r' || c == '\n' {
				c = 'a'
			}

			b = append(b, c)
		}

		col++
		if col >= lineLen {
			col = 0

			switch rng.IntN(40) {
			case 0:
				b = append(b, '\n')
			case 1:
				b = append(b, '\r')
			case 2:
				b = append(b, "\r\r\n"...)
			case 3:
				b = append(b, "=\r\n"...)
			case 4:
				b = append(b, "\r\n."...)
			case 5:
				b = append(b, "\r\n.."...)
			case 6:
				b = append(b, "\r\n="...)
			case 7:
				b = append(b, "\r\n=y"...)
			default:
				b = append(b, "\r\n"...)
			}
		}
	}

	return b
}

// genArticle builds a stream around generated data lines. Most of the time
// the control lines are made to fit what the reference decodes, so the
// article is accepted and the decoded bytes themselves are compared.
func genArticle(rng *rand.Rand) []byte {
	var body []byte

	switch rng.IntN(8) {
	case 0:
		// Well-formed data lines from a real encoder.
		data := make([]byte, rng.IntN(1+rng.IntN(4000)))
		for i := range data {
			data[i] = byte(rng.Uint32())
			if rng.IntN(8) == 0 {
				data[i] = soupBytes[rng.IntN(len(soupBytes))] - 42
			}
		}

		var b bytes.Buffer
		yencDataLines(&b, data, 1+rng.IntN(1+rng.IntN(300)))

		body = b.Bytes()
		if rng.IntN(4) > 0 {
			body = stuffDots(body)
		}
	default:
		body = genSoup(rng, nil, rng.IntN(1+rng.IntN(1500)), []int{0, 1, 2, 5, 15, 40}[rng.IntN(6)])
		if rng.IntN(3) > 0 && len(body) > 0 && body[len(body)-1] != '\n' {
			body = append(body, "\r\n"...)
		}
	}

	return wrapArticle(rng, body)
}

// wrapArticle puts control lines and the end of the article around body.
func wrapArticle(rng *rand.Rand, body []byte) []byte {
	multi := rng.IntN(3) > 0
	eol := "\r\n"
	if rng.IntN(12) == 0 {
		eol = "\n"
	}

	// What the reference decodes from the body decides size and checksum.
	probe := func(begin, yend string) outcome {
		s := append([]byte("=ybegin size=4611686018427387904 name=probe"+eol+begin), body...)
		return refOutcome(append(s, yend+eol+"."+eol...))
	}

	begin := ""
	if multi {
		begin = "=ypart begin=1 end=4611686018427387904" + eol
	}

	n := -1
	if o := probe(begin, "=yend"); o.damaged {
		// "yenc: part range 1-N of N does not match D decoded bytes"
		var lo, hi, of int64
		if _, err := fmt.Sscanf(o.err, "damaged article: yenc: part range %d-%d of %d does not match %d decoded bytes", &lo, &hi, &of, &n); err != nil {
			n = -1
		}
	}

	var s []byte

	if rng.IntN(10) == 0 {
		s = genSoup(rng, s, rng.IntN(60), 30)
		s = append(s, eol...)
	}

	size, off := int64(max(n, 0)), int64(0)
	if multi {
		off = rng.Int64N(1 << 40)
		size += off + rng.Int64N(1<<20)
	}

	if rng.IntN(25) == 0 {
		size += int64(rng.IntN(3)) - 1
	}

	switch rng.IntN(30) {
	case 0:
		s = fmt.Appendf(s, "=ybegin line=128 name=no size.bin%s", eol)
	case 1:
		s = fmt.Appendf(s, "=ybegin  SIZE=%d  line=128  NAME=shouty  name= spaced name.bin %s", size, eol)
	case 2:
	default:
		s = fmt.Appendf(s, "=ybegin part=1 total=9 line=128 size=%d name=file %d.bin%s", size, rng.IntN(3), eol)
	}

	if multi && rng.IntN(30) > 0 {
		end := off + int64(max(n, 0))
		if rng.IntN(25) == 0 {
			end += int64(rng.IntN(3)) - 1
		}

		s = fmt.Appendf(s, "=ypart begin=%d end=%d%s", off+1, end, eol)
	}

	s = append(s, body...)

	// The checksum of what the reference decodes, when it accepts the part.
	sum := uint32(0)
	if n >= 0 {
		probeBegin, probeEnd := "", fmt.Sprintf("=yend size=%d", n)
		if multi {
			probeBegin = fmt.Sprintf("=ypart begin=1 end=%d%s", n, eol)
		}

		s2 := append([]byte(fmt.Sprintf("=ybegin size=%d name=probe%s%s", max(n, 1), eol, probeBegin)), body...)
		if o := refOutcome(append(s2, probeEnd+eol+"."+eol...)); o.err == "" {
			sum = crc32.ChecksumIEEE(o.data)
		}
	}

	key := "crc32"
	if multi {
		key = "pcrc32"
	}

	switch rng.IntN(40) {
	case 0:
		sum++
	case 1:
		key = "x" + key
	case 2:
		s = fmt.Appendf(s, "=yend size=%d %s=%08xg%s", max(n, 0), key, sum, eol)
	case 3:
		s = fmt.Appendf(s, "=yend size=%d%s", max(n, 0)+1, eol)
	case 4:
		s = fmt.Appendf(s, "=yend%s", eol)
	case 5:
		s = fmt.Appendf(s, "=yend size=%d %s=%08X%s", max(n, 0), key, sum, eol)
	}

	if rng.IntN(30) > 0 {
		s = fmt.Appendf(s, "=yend size=%d part=1 %s=%08x%s", max(n, 0), key, sum, eol)
	}

	switch rng.IntN(30) {
	case 0:
		s = genSoup(rng, s, rng.IntN(80), 30)
	case 1:
		s = append(s, "junk after the end\r\n"...)
	}

	switch rng.IntN(25) {
	case 0:
	case 1:
		s = append(s, ".\n"...)
	case 2:
		s = append(s, ".\r"...)
	default:
		s = append(s, ".\r\n"...)
	}

	if rng.IntN(4) == 0 {
		s = append(s, "222 0 <next@x>\r\n=ybegin"...)
	}

	return s
}

// diffCases is how many generated streams each differential test runs:
// few by default, millions when NABBED_YENC_CASES asks.
func diffCases(t testing.TB, def int) int {
	t.Helper()

	if v := os.Getenv("NABBED_YENC_CASES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("NABBED_YENC_CASES: %v", err)
		}

		return n
	}

	if testing.Short() {
		return def / 10
	}

	// Each stream is checked on one goroutine against a reference: the
	// race detector has nothing to find in the hundredth stream that it
	// did not find in the first. With coverage on as well (testsize) the
	// byte-wise reader, which every comparison runs, takes microseconds a
	// byte, so a tenth of the streams are read there, as with -short:
	// still every kind the generators make, with every kernel, whole and
	// in pieces.
	return testsize.Pick(def, def/10)
}

func diffSeed() uint64 {
	if v, err := strconv.ParseUint(os.Getenv("NABBED_YENC_SEED"), 10, 64); err == nil {
		return v
	}

	return 1
}

// TestArticleDifferential runs generated articles through the reference
// and through every kernel.
func TestArticleDifferential(t *testing.T) {
	streams, seed := diffCases(t, 400), diffSeed()

	inParallel(t, func(t *testing.T, worker, workers int) {
		ok, cases := 0, 0

		for i := worker; i < streams; i += workers {
			rng := rand.New(rand.NewPCG(seed, uint64(i)))
			stream := genArticle(rng)

			if refOutcome(stream).err == "" {
				ok++
			}

			cases += checkStream(t, rng, stream)
		}

		t.Logf("%d of %d streams (%d accepted by the reference), %d reads compared, kernels %v", (streams-worker+workers-1)/workers, streams, ok, cases, kernelNames())
	})
}

// inParallel runs f once per CPU as parallel subtests.
func inParallel(t *testing.T, f func(t *testing.T, worker, workers int)) {
	t.Helper()

	workers := runtime.GOMAXPROCS(0)
	for w := range workers {
		t.Run(strconv.Itoa(w), func(t *testing.T) {
			t.Parallel()
			f(t, w, workers)
		})
	}
}

func kernelNames() []string {
	var names []string
	for _, k := range testKernels() {
		names = append(names, kernelName(k))
	}

	return names
}

// TestArticleDifferentialMutations damages well-formed articles a few
// bytes at a time.
func TestArticleDifferentialMutations(t *testing.T) {
	streams, seed := diffCases(t, 400), diffSeed()

	inParallel(t, func(t *testing.T, worker, workers int) {
		mutationStreams(t, seed, worker, workers, streams)
	})
}

func mutationStreams(t *testing.T, seed uint64, worker, workers, streams int) {
	cases := 0

	for i := worker; i < streams; i += workers {
		rng := rand.New(rand.NewPCG(seed+1, uint64(i)))

		data := make([]byte, rng.IntN(1+rng.IntN(3000)))
		for j := range data {
			data[j] = byte(rng.Uint32())
		}

		stream := wireArticle("m.bin", int64(len(data))+50, 51, data, 2, 3, 1+rng.IntN(200))

		for range 1 + rng.IntN(3) {
			if len(stream) == 0 {
				break
			}

			at := rng.IntN(len(stream))

			switch rng.IntN(5) {
			case 4:
				tok := soupTokens[rng.IntN(len(soupTokens))]
				stream = append(stream[:at], append([]byte(tok), stream[at:]...)...)
			case 0:
				stream[at] = soupBytes[rng.IntN(len(soupBytes))]
			case 1:
				stream = append(stream[:at], stream[at+1:]...)
			case 2:
				stream = append(stream[:at], append([]byte{soupBytes[rng.IntN(len(soupBytes))]}, stream[at:]...)...)
			case 3:
				stream = stream[:at]
			}
		}

		cases += checkStream(t, rng, stream)
	}

	t.Logf("%d of %d streams, %d reads compared", (streams-worker+workers-1)/workers, streams, cases)
}
