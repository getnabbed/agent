package usenet

import (
	"bufio"
	"bytes"
	"log/slog"

	"github.com/getnabbed/agent/internal/hotloop"
)

// loopReader serves the same bytes over and over, in reads of at most
// chunk bytes: a socket that never runs dry.
type loopReader struct {
	stream []byte
	chunk  int
	off    int
}

func (r *loopReader) Read(p []byte) (int, error) {
	if r.off == len(r.stream) {
		r.off = 0
	}

	n := copy(p[:min(len(p), r.chunk)], r.stream[r.off:])
	r.off += n

	return n, nil
}

// Probes returns the implementations of this package's hot loops that the
// processor can run, for bench/armcheck to time: decoding the data lines
// of an article, and the whole path from the bytes a server sends to a
// decoded, checksummed part. The article is 716,800 random bytes in lines
// of 128 characters, as most of Usenet posts them.
func Probes() []hotloop.Probe {
	payload := make([]byte, 716800)

	seed := uint32(7)
	for i := range payload {
		seed = seed*1664525 + 1013904223
		payload[i] = byte(seed >> 24)
	}

	// The article as it is on the wire: dots stuffed, the end marked.
	var wire []byte

	for line := range bytes.SplitAfterSeq(EncodeYEnc("probe.bin", 50<<20, 1, payload, 1, 70), []byte("\n")) {
		if len(line) > 0 && line[0] == '.' {
			wire = append(wire, '.')
		}

		wire = append(wire, line...)
	}

	first := bytes.Index(wire, []byte("=ypart"))
	first += bytes.IndexByte(wire[first:], '\n') + 1
	lines := wire[first:bytes.LastIndex(wire, []byte("=yend"))]
	stream := append(append([]byte("222 0 <probe@armcheck>\r\n"), wire...), ".\r\n"...)

	var decode, read []hotloop.Probe

	// The one marked is what the yenc fast path decodes with.
	fastest, _ := chooseKernel(true, "", slog.Default())

	for _, k := range append([]*kernel{nil}, kernels...) {
		name := kernelName(k)
		selected := k == fastest

		a := &articleReader{kern: k}
		a.reset()

		decode = append(decode, hotloop.Probe{
			Loop: "yenc decode", Kernel: name, Selected: selected, Bytes: int64(len(payload)),
			Run: func() {
				a.mode, a.st = modeData, lineState{dot: dotBegin, start: true}
				a.part.Data, a.unstuffed, a.lineLen = a.part.Data[:0], 0, 0
				a.crcN = len(lines) // no checksum

				if n := a.feed(lines); n != len(lines) || len(a.part.Data) != len(payload) {
					panic("usenet: probe decoded " + name + " wrongly")
				}
			},
		})

		// Reads of 16 KiB, as TLS records arrive.
		br := bufio.NewReaderSize(&loopReader{stream: stream, chunk: 16 << 10}, readBufBytes)
		r := &articleReader{kern: k}

		read = append(read, hotloop.Probe{
			Loop: "article read, socket to checked part", Kernel: name, Selected: selected, Bytes: int64(len(payload)),
			Run: func() {
				if _, err := br.ReadSlice('\n'); err != nil {
					panic(err)
				}

				part, err := readArticle(br, r)
				if err != nil || len(part.Data) != len(payload) {
					panic("usenet: probe read " + name + " wrongly")
				}

				part.Release()
			},
		})
	}

	return append(decode, read...)
}
