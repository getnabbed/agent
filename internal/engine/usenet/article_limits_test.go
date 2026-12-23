package usenet

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/testsize"
)

// slowEnv turns on the tests that read articles at the size limits.
const slowEnv = "NABBED_YENC_SLOW"

// checkBig compares every kernel with the reference on one large stream,
// delivered in reads of a few sizes.
func checkBig(t *testing.T, name string, stream []byte, wantErr string) {
	t.Helper()

	want := refOutcomeReads(stream, 4096)
	if want.err != wantErr {
		t.Fatalf("%s: reference gave %q, the test expects %q", name, want.err, wantErr)
	}

	for _, k := range testKernels() {
		for _, chunk := range []int{len(stream), 16 << 10, 1461, 100_003} {
			var cuts []int
			for off := chunk; off < len(stream); off += chunk {
				cuts = append(cuts, off)
			}

			if got := newOutcome(stream, k, cuts); !got.equal(want) {
				t.Fatalf("%s, kernel %s, reads of %d:\n got  %v\n want %v", name, kernelName(k), chunk, got, want)
			}
		}
	}
}

// escapedArticle is a valid single-part article of n decoded bytes whose
// data lines are all escapes, so it is as long as an article of n bytes
// gets: lines of 128 characters and CRLF.
func escapedArticle(n int) []byte {
	var b bytes.Buffer

	data := bytes.Repeat([]byte{214}, n) // encodes to "=@"
	fmt.Fprintf(&b, "=ybegin line=128 size=%d name=big.bin\r\n", n)
	yencDataLines(&b, data, 128)
	fmt.Fprintf(&b, "=yend size=%d crc32=%08x\r\n", n, crc32.ChecksumIEEE(data))

	return b.Bytes()
}

// unstuffedLen is how many bytes the reference's DotReader yields for a
// body without its terminating line.
func unstuffedLen(t *testing.T, body []byte) int {
	t.Helper()

	c := newRefConn(&streamConn{stream: append(bytes.Clone(body), ".\r\n"...), chunk: 64 << 10})

	n, err := io.Copy(io.Discard, c.tp.DotReader())
	if err != nil {
		t.Fatal(err)
	}

	return int(n)
}

// TestArticleSizeLimit checks the bound on the dot-unstuffed article at
// its edge, with the bytes that reach it in each part of an article.
func TestArticleSizeLimit(t *testing.T) {
	if os.Getenv(slowEnv) == "" {
		t.Skipf("reads several 24 MiB articles; set %s=1", slowEnv)
	}

	tooLarge := errArticleTooLarge.Error()

	// The edge falls in junk after =yend.
	art := escapedArticle(1 << 20)
	pad := maxArticleBytes - unstuffedLen(t, art)

	for _, extra := range []int{-1, 0, 1, 2} {
		// Lines of 1000 bytes and CRLF, then one line that makes up the count.
		junk := bytes.Repeat(append(bytes.Repeat([]byte{'j'}, 1000), '\r', '\n'), (pad+extra)/1001-1)
		rest := pad + extra - len(junk)/1002*1001
		junk = append(junk, bytes.Repeat([]byte{'k'}, rest-1)...)
		junk = append(junk, '\r', '\n')

		stream := append(append(bytes.Clone(art), junk...), ".\r\n"...)
		if got := unstuffedLen(t, stream[:len(stream)-3]); got != maxArticleBytes+extra {
			t.Fatalf("test built %d unstuffed bytes, want %d", got, maxArticleBytes+extra)
		}

		wantErr := ""
		if extra > 0 {
			wantErr = tooLarge
		}

		checkBig(t, fmt.Sprintf("junk after =yend, limit%+d", extra), stream, wantErr)
	}

	// The edge falls in the data lines: the wire is longer than the limit
	// while the unstuffed article is not, so dropped CRs must be counted.
	// Find the largest such article and the one a byte larger.
	lo, hi := 11<<20, 12<<20
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if unstuffedLen(t, escapedArticle(mid)) <= maxArticleBytes {
			lo = mid
		} else {
			hi = mid
		}
	}

	for _, n := range []int{lo, hi} {
		art := escapedArticle(n)
		if len(art) <= maxArticleBytes {
			t.Fatalf("wire article is %d bytes, want more than the limit", len(art))
		}

		wantErr := ""
		if n == hi {
			wantErr = tooLarge
		}

		checkBig(t, fmt.Sprintf("data lines, %d unstuffed bytes", unstuffedLen(t, art)), append(art, ".\r\n"...), wantErr)
	}

	// An article that never ends.
	endless := bytes.Repeat([]byte("endless line of junk before any header\r\n"), maxArticleBytes/39+2)
	checkBig(t, "no header", endless, tooLarge)
}

// TestPartSizeLimit checks the bound on the decoded part at its edge.
func TestPartSizeLimit(t *testing.T) {
	if os.Getenv(slowEnv) == "" {
		t.Skipf("reads several 16 MiB articles; set %s=1", slowEnv)
	}

	for _, extra := range []int{0, 1} {
		n := maxPartBytes + extra

		data := make([]byte, n)
		rng := rand.New(rand.NewPCG(7, 7))

		for i := range data {
			data[i] = byte(rng.Uint32())
		}

		wantErr := ""
		if extra > 0 {
			wantErr = "damaged article: yenc: part too large"
		}

		checkBig(t, fmt.Sprintf("part of limit%+d bytes", extra), wireArticle("big.bin", int64(n), 1, data, 1, 1, 128), wantErr)
	}
}

// TestLineLengthLimit checks lines at the edge of the line limit in every
// part of an article.
func TestLineLengthLimit(t *testing.T) {
	small := wireArticle("s.bin", 5, 1, []byte("hello"), 1, 1, 128)
	head, tail, _ := bytes.Cut(small, []byte("=yend"))
	tail = append([]byte("=yend"), tail...)
	ybeginLine, _, _ := bytes.Cut(head, []byte("=ypart"))

	long := func(n int, c byte) []byte { return bytes.Repeat([]byte{c}, n) }
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	tooLong := errLineTooLong.Error()
	headerTooLong := "damaged article: yenc: header line too long"
	truncated := "damaged article: yenc: truncated article, no =yend"
	crlf := []byte("\r\n")

	cases := []struct {
		name   string
		stream []byte
		err    string
	}{
		{"junk before header, limit-1", join(long(maxLineBytes-1, 'j'), crlf, small), ""},
		{"junk before header, at limit", join(long(maxLineBytes, 'j'), []byte("\n"), small), headerTooLong},
		{"junk before header ending in CR, at limit", join(long(maxLineBytes-1, 'j'), crlf, small), ""},
		{"stuffed junk before header, at limit", join([]byte("."), long(maxLineBytes-1, 'j'), []byte("\n"), small), ""},
		{"junk before header, over limit", join(long(maxLineBytes+1, 'j'), crlf, small), tooLong},
		{"=ybegin line at limit", join([]byte("=ybegin size=5 name="), long(maxLineBytes-20, 'n'), []byte("\n"), small[bytes.IndexByte(small, '\n')+1:]), headerTooLong},
		{"=ybegin line, limit-1", join([]byte("=ybegin size=5 name="), long(maxLineBytes-21, 'n'), []byte("\n"), small[bytes.IndexByte(small, '\n')+1:]), ""},
		{"junk after =yend, at limit", join(small[:len(small)-3], long(maxLineBytes, 'j'), []byte("\n.\r\n")), ""},
		{"junk after =yend, over limit", join(small[:len(small)-3], long(maxLineBytes+1, 'j'), []byte("\n.\r\n")), tooLong},
		{"=yend line at limit", join(head, []byte("=yend size=5 x="), long(maxLineBytes-15, 'x'), []byte("\n.\r\n")), ""},
		{"=yend line over limit", join(head, []byte("=yend size=5 x="), long(maxLineBytes-14, 'x'), []byte("\n.\r\n")), tooLong},
		{"=y data line at limit", join(head, []byte("=y"), long(maxLineBytes-2, 'x'), []byte("\n"), tail), truncated},
		{"=y data line, limit-1", join(head, []byte("=y"), long(maxLineBytes-3, 'x'), []byte("\n"), tail), "damaged article: yenc: part range 1-5 of 5 does not match 65539 decoded bytes"},
		{"=ypart line at limit", join(ybeginLine, []byte("=ypart begin=1 end=5 x="), long(maxLineBytes-23, 'x'), []byte("\nhello\n"), tail), truncated},
		{"long CR run at the limit", join(head, long(maxLineBytes-200, 'A'), long(199, '\r'), []byte("=\n"), tail), truncated},
		{"long CR run under the limit", join(head, long(maxLineBytes-200, 'A'), long(198, '\r'), []byte("=\r\n"), tail), "damaged article: yenc: part range 1-5 of 5 does not match 65539 decoded bytes"},
	}

	// Data lines of exactly the limit and one over, with CRLF and with LF.
	for _, n := range []int{maxLineBytes - 1, maxLineBytes, maxLineBytes + 1} {
		for _, eol := range []string{"\r\n", "\n"} {
			data := bytes.Repeat([]byte{'A' - 42}, n-1) // n-1 characters; CRLF adds the CR

			var b bytes.Buffer

			fmt.Fprintf(&b, "=ybegin line=%d size=%d name=l.bin%s", n, len(data), eol)
			b.Write(bytes.Repeat([]byte{'A'}, len(data)))
			fmt.Fprintf(&b, "%s=yend size=%d crc32=%08x%s.%s", eol, len(data), crc32.ChecksumIEEE(data), eol, eol)

			// A line that fills the reference's buffer ends the decoding;
			// a longer one does not pass the line limit.
			wantErr := ""

			switch unstuffed := n - 1; {
			case unstuffed+len(eol)-1 > maxLineBytes:
				wantErr = tooLong
			case unstuffed >= yencLineBuf:
				wantErr = truncated
			}

			cases = append(cases, struct {
				name   string
				stream []byte
				err    string
			}{fmt.Sprintf("data line of %d characters and %q", n-1, eol), b.Bytes(), wantErr})
		}
	}

	for _, c := range cases {
		want := refOutcome(c.stream)
		if want.err != c.err {
			t.Errorf("%s: reference gave %q, the test expects %q", c.name, want.err, c.err)
			continue
		}

		// A read that starts near the end of the long line lets a kernel
		// run right up to the limit, whatever its block size.
		allCuts := [][]int{nil, {1}, {maxLineBytes}, {maxLineBytes + 1}, {len(c.stream) - 1}, {100, 70000}}
		for at := maxLineBytes - 80; at < maxLineBytes+70 && strings.HasPrefix(c.name, "data line"); at++ {
			allCuts = append(allCuts, []int{at})
		}

		for _, k := range testKernels() {
			for _, cuts := range lineLimitCuts(k, c.name, allCuts) {
				if got := newOutcome(c.stream, k, cuts); !got.equal(want) {
					t.Fatalf("%s, kernel %s, cuts %v:\n got  %v\n want %v", c.name, kernelName(k), cuts, got, want)
				}
			}
		}
	}
}

// lineLimitCuts returns the reads of all that TestLineLengthLimit checks
// kernel k with on the named stream: all of them, unless the race detector
// and coverage are both on (testsize).
//
// Every one of these streams holds a line of 64 KiB, and there each read
// of one costs the byte-wise reader a fifth of a second. So there:
//
//   - The byte-wise reader reads each stream once, whole. It takes a byte
//     at a time whatever the reads are, and the line limit that counts
//     them is under every kernel alike.
//   - A kernel reads only the streams whose long line is a data line. The
//     others, with the long line before the header, in a control line (a
//     line that starts with "=y" is read as one to its end) or after the
//     end, never reach a kernel: they would be the byte-wise reader's run
//     over again.
//   - The portable kernel takes eight bytes at a time: of the 150 reads
//     that end around the limit it keeps the 16 nearest, two for every
//     place of the limit in a word. The vector kernels, whose blocks the
//     150 are for, keep them all.
func lineLimitCuts(k *kernel, name string, all [][]int) [][]int {
	if !testsize.Reduced() {
		return all
	}

	switch inData := strings.HasPrefix(name, "data line") || strings.HasPrefix(name, "long CR run"); {
	case k == nil:
		return all[:1]
	case !inData:
		return nil
	case k == portableKernel:
		return slices.DeleteFunc(slices.Clone(all), func(cuts []int) bool {
			return len(cuts) == 1 && cuts[0] > maxLineBytes-80 && cuts[0] < maxLineBytes+70 &&
				cuts[0] != maxLineBytes && cuts[0] != maxLineBytes+1 &&
				(cuts[0] < maxLineBytes-8 || cuts[0] >= maxLineBytes+8)
		})
	}

	return all
}

// TestLineLimitConnMatchesReference compares the line limit with the
// original, read by read, on lines around the limit.
func TestLineLimitConnMatchesReference(t *testing.T) {
	for i := range diffCases(t, 300) {
		rng := rand.New(rand.NewPCG(diffSeed()+3, uint64(i)))

		var stream []byte

		for range 1 + rng.IntN(6) {
			n := rng.IntN(300)
			if rng.IntN(2) == 0 {
				n = maxLineBytes - 3 + rng.IntN(7)
			}

			stream = append(stream, bytes.Repeat([]byte{'x'}, n)...)
			if rng.IntN(8) > 0 {
				stream = append(stream, '\n')
			}
		}

		var cuts []int

		for off := 0; off < len(stream); {
			off += 1 + rng.IntN(1+rng.IntN(2*maxLineBytes))
			cuts = append(cuts, off)
		}

		ref := &refLineLimitConn{Conn: &cutConn{streamConn: streamConn{stream: stream}, cuts: append([]int(nil), cuts...)}}
		got := &lineLimitConn{Conn: &cutConn{streamConn: streamConn{stream: stream}, cuts: cuts}}
		bufRef, bufGot := make([]byte, 3*maxLineBytes), make([]byte, 3*maxLineBytes)

		for step := 0; ; step++ {
			size := 1 + rng.IntN(len(bufRef))
			nRef, errRef := ref.Read(bufRef[:size])
			nGot, errGot := got.Read(bufGot[:size])

			if nRef != nGot || fmt.Sprint(errRef) != fmt.Sprint(errGot) || !bytes.Equal(bufRef[:nRef], bufGot[:nGot]) {
				t.Fatalf("case %d read %d: got (%d, %v), want (%d, %v)", i, step, nGot, errGot, nRef, errRef)
			}

			if errors.Is(errRef, io.EOF) {
				break
			}
		}
	}
}

// TestHeaderValueMatchesHeaderKV compares the map-free header lookup with
// headerKV on generated control lines.
func TestHeaderValueMatchesHeaderKV(t *testing.T) {
	tokens := []string{
		" ", " ", "\t", "=", "name=", "NAME=", "Name=", "size=", "SIZE=", "s\u0130ze=", "\u017fize=", "begin=", "end=", "pcrc32=", "crc32=",
		"PCRC32=", "1", "23", "abc", "deadbeef", "\xff", "\u00a0", "\u2003", "\r", "x", "=", "name", "size", "a=b", "\x85", "\u0085",
	}
	keys := []string{"name", "size", "begin", "end", "pcrc32", "crc32"}

	for i := range diffCases(t, 20000) {
		rng := rand.New(rand.NewPCG(diffSeed()+4, uint64(i)))

		var sb strings.Builder
		for range rng.IntN(12) {
			sb.WriteString(tokens[rng.IntN(len(tokens))])
		}

		s := sb.String()
		kv := headerKV(s)

		for _, key := range keys {
			want, wantOK := kv[key]
			got, ok := headerValue([]byte(s), key)

			if ok != wantOK || string(got) != want {
				t.Fatalf("headerValue(%q, %q) = %q, %v; headerKV gives %q, %v", s, key, got, ok, want, wantOK)
			}
		}
	}
}

// TestReadArticleDoesNotAllocate checks the steady state: a pooled part and
// a reused reader.
func TestReadArticleDoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the part pool drops parts under the race detector")
	}

	stream, payload := benchStream(t)
	stream = stream[bytes.IndexByte(stream, '\n')+1:]

	const runs = 50

	c := newConn(&streamConn{stream: stream, chunk: 16 << 10, loops: runs + 10}, 0)

	allocs := testing.AllocsPerRun(runs, func() {
		part, err := readArticle(c.tp.R, c.articles)
		if err != nil || len(part.Data) != len(payload) {
			t.Fatalf("read failed: %v", err)
		}

		part.Release()
	})
	if allocs >= 1 {
		t.Fatalf("got %.1f allocations per article, want 0", allocs)
	}
}
