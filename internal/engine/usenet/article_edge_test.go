package usenet

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// TestArticleEdgeCases compares every kernel with the reference on
// hand-written articles: control lines that are almost control lines, and
// the sequences a kernel must leave to the byte-wise reader.
func TestArticleEdgeCases(t *testing.T) {
	const (
		begin = "=ybegin line=128 size=3 name=a.bin\r\n"
		end   = "=yend size=3 crc32=352441c2\r\n" // of "abc"
		abc   = "\x8b\x8c\x8d\r\n"
		term  = ".\r\n"
	)

	pad := strings.Repeat("\x8b", 40)

	bodies := []string{
		begin + abc + end,
		"=ybeginX size=3 name=a\r\n" + abc + end,
		"=ybegin\tsize=3 name=a\r\n" + abc + end,
		"=ybegin size=3 name=a\r\n" + abc + end,
		"=ybegin  size=3\r\n" + abc + end,
		"=ybegin size=3\r" + abc + end,
		"=ybegin size=3\n" + abc + end,
		"=ybegin size=3 name=a \r\r\n" + abc + end,
		"=ybegin\r\n" + abc + end,
		"=ybegin \r\n" + abc + end,
		"=ybegi\r\n" + begin + abc + end,
		"x=ybegin size=3\r\n" + begin + abc + end,
		" =ybegin size=3\r\n" + abc + end,
		"..=ybegin size=3\r\n" + abc + end,
		".=ybegin size=3\r\n" + abc + end,
		begin + begin + abc + end,
		begin + "=ypart begin=1 end=3\r\n" + abc + end,
		begin + "=ypartX begin=1 end=3\r\n" + abc + end,
		begin + "=ypart begin=1 end=3\r\n=ypart begin=2 end=3\r\n" + abc + end,
		begin + abc + "=ypart begin=1 end=3\r\n" + end,
		begin + "\r\n=ypart begin=1 end=3\r\n" + abc + end,
		begin + ".=ypart begin=1 end=3\r\n" + abc + end,
		begin + "..=ypart begin=1 end=3\r\n" + abc + end,
		begin + abc + "=yendX size=3\r\n",
		begin + abc + "=yend\r\n",
		begin + abc + "=yend size=3 pcrc32=352441c2 crc32=00000000\r\n",
		begin + abc + "=yend size=3 crc32=352441C2\r\n",
		begin + abc + "=yend size=3 crc32=52441c2\r\n",
		begin + abc + "=yend size=3 crc32=0352441c2\r\n",
		begin + abc + "=yend size=3 crc32=xyz\r\n",
		begin + abc + "=yend size=3 crc32=00000000\r\n",
		begin + abc + "=yend size=4\r\n",
		begin + abc + ".=yend size=3\r\n",
		begin + abc + "..=yend size=3\r\n",
		begin + abc + end + end,
		begin + abc + end + abc + begin,
		begin + abc + "=y\r\n" + end,
		begin + "=y" + abc + end,
		begin + "=yend" + abc + end,
		// A line that starts as a control line and is data, ending in an
		// escape with nothing to escape.
		begin + "=y\x8b\x8c=\r\n" + end,
		begin + "=y=\r\n" + abc + end,
		begin + "\x8b=yend\r\n\x8c\x8d\r\n" + end,
		begin + "\x8b\x8c\x8d=\r\n" + end,
		begin + "\x8b\x8c\x8d=\n" + end,
		begin + "\x8b\x8c\x8d=\r\r\n" + end,
		begin + "\x8b\x8c=\r\x8d\r\n" + end,
		begin + "\x8b\x8c\r\x8d\r\n" + end,
		begin + "\x8b\x8c\r\r\x8d\r\r\r\n" + end,
		begin + "\x8b\x8c\n\x8d\n" + end,
		begin + "\x8b\r\n\x8c\r\n\x8d\r\n" + end,
		begin + "\x8b\r\n\r\n\r\n\x8c\x8d\r\n" + end,
		begin + "\x8b\x8c\x8d" + end,
		begin + "=\xcb=\xcc=\xcd\r\n" + end,
		begin + "==\x8c\x8d\r\n" + end,
		begin + "=\x8b\x8c\x8d\r\n" + end,
		begin + "\x8b\x8c\x8d\r\n.\r\n" + end,
		begin + "..\x8b\x8c\x8d\r\n" + end,
		begin + ".\x8b\x8c\x8d\r\n" + end,
		begin + "\x8b\x8c\r\n..\x8d\r\n" + end,
		begin + "\x8b\x8c\r\n.\r\x8d\r\n" + end,
		begin + "\x8b\x8c\r\n.\r\r\n\x8d\r\n" + end,
		begin + "\x8b\x8c\n..\x8d\r\n" + end,
		begin + "\x8b\x8c\n.\n" + end,
		begin + "\x8b\x8c\r.\r\n" + end,
		begin + "\x8b\x8c\x8d\r\n",
		begin + abc + "=yend size=3",
		begin,
		"",
		"\r\n",
		".",
		"..\r\n",
	}

	accepted := 0

	for i, body := range bodies {
		// Each body as it is, and with enough data in front of the data
		// lines' end for a kernel to be running when it gets there.
		for _, stream := range []string{body + term, strings.Replace(body, begin, begin+pad+"\r\n", 1) + term, body} {
			if refOutcome([]byte(stream)).err == "" {
				accepted++
			}

			checkStream(t, rand.New(rand.NewPCG(uint64(i), 5)), []byte(stream))
		}
	}

	if accepted < 10 {
		t.Fatalf("the reference accepts only %d of the streams: the test's articles are wrong", accepted)
	}
}
