package usenet

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"testing"
)

// benchStream is the bytes a server sends for one BODY command: the status
// line and the article.
func benchStream(tb testing.TB) (stream, payload []byte) {
	tb.Helper()

	payload = benchPayload()
	stream = append([]byte("222 0 <bench@test>\r\n"), wireArticle("bench.bin", 50<<20, 1, payload, 1, 70, 128)...)

	return stream, payload
}

// benchChunks are the read sizes the socket source hands out: a TLS record,
// and a plain socket with plenty buffered.
var benchChunks = []int{16 << 10, 256 << 10}

// BenchmarkArticleReference measures the read path as it was: status line,
// body and decode, from an in-memory connection.
func BenchmarkArticleReference(b *testing.B) {
	stream, payload := benchStream(b)

	for _, chunk := range benchChunks {
		b.Run(fmt.Sprintf("read=%dK", chunk>>10), func(b *testing.B) {
			c := newRefConn(&streamConn{stream: stream, chunk: chunk, loops: b.N})

			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()

			for range b.N {
				part, err := c.article()
				if err != nil {
					b.Fatal(err)
				}

				if len(part.Data) != len(payload) {
					b.Fatalf("decoded %d bytes, want %d", len(part.Data), len(payload))
				}
			}
		})
	}
}

// BenchmarkDecodeLineReference measures the original inner loop alone: the
// data lines of one article, already split.
func BenchmarkDecodeLineReference(b *testing.B) {
	payload := benchPayload()

	var enc bytes.Buffer
	yencDataLines(&enc, payload, 128)

	lines := bytes.Split(bytes.TrimSuffix(enc.Bytes(), []byte("\r\n")), []byte("\r\n"))
	dst := bytes.NewBuffer(make([]byte, 0, len(payload)))

	b.SetBytes(int64(len(payload)))
	b.ResetTimer()

	for range b.N {
		dst.Reset()

		for _, line := range lines {
			decodeLine(dst, line)
		}
	}

	if !bytes.Equal(dst.Bytes(), payload) {
		b.Fatal("decoded data differs")
	}
}

// BenchmarkCRC32 measures the standard library checksum on one part.
func BenchmarkCRC32(b *testing.B) {
	payload := benchPayload()

	b.SetBytes(int64(len(payload)))

	for range b.N {
		crc32.ChecksumIEEE(payload)
	}
}
