package usenet

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getnabbed/agent/internal/engine"
)

// The benchmark release: 300 articles of 700 kB, the size posters use.
const (
	benchArticles    = 300
	benchArticleSize = 700_000
)

// benchRelease builds the benchmark release once: the file, its articles
// by message id, and its NZB.
var benchRelease = sync.OnceValue(func() (r struct {
	data     []byte
	articles map[string][]byte
	nzb      string
}) {
	r.data = make([]byte, benchArticles*benchArticleSize)
	rnd := rand.NewChaCha8([32]byte{11})
	_, _ = rnd.Read(r.data)

	r.articles = map[string][]byte{}

	var nzb strings.Builder
	nzb.WriteString(`<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`)
	fmt.Fprintf(&nzb, `<file subject="&quot;bench.bin&quot; yEnc (1/%d)"><segments>`, benchArticles)

	for p := range benchArticles {
		lo := p * benchArticleSize
		id := fmt.Sprintf("bench-%d@test", p+1)
		art := EncodeYEnc("bench.bin", int64(len(r.data)), int64(lo+1), r.data[lo:lo+benchArticleSize], p+1, benchArticles)
		r.articles[id] = art

		fmt.Fprintf(&nzb, `<segment bytes="%d" number="%d">%s</segment>`, len(art), p+1, id)
	}

	nzb.WriteString(`</segments></file></nzb>`)
	r.nzb = nzb.String()

	return r
})

// BenchmarkDownload downloads the benchmark release from the in-process
// fake server over loopback, with a simulated round-trip time, sending one
// request at a time (depth=1), with the default left to the pool
// (depth=auto), and with fixed numbers of requests in flight. MB/s is of
// decoded data. Set TMPDIR to a memory file system to keep the disk out of
// the measurement.
func BenchmarkDownload(b *testing.B) {
	for _, rtt := range []time.Duration{0, 20 * time.Millisecond, 50 * time.Millisecond} {
		for _, conns := range []int{4, 20} {
			for _, depth := range []int{1, 0, 2, 4, 8} {
				name := fmt.Sprintf("rtt=%s/conns=%d/depth=%d", rtt, conns, depth)
				if depth == 0 {
					name = fmt.Sprintf("rtt=%s/conns=%d/depth=auto", rtt, conns)
				}

				b.Run(name, func(b *testing.B) {
					benchDownload(b, rtt, conns, depth)
				})
			}
		}
	}
}

func benchDownload(b *testing.B, rtt time.Duration, conns, depth int) {
	rel := benchRelease()

	s := newFakeNNTP(b, "", "")
	s.rtt = rtt

	for id, art := range rel.articles {
		s.add(id, art)
	}

	b.SetBytes(int64(len(rel.data)))
	b.ResetTimer()

	var cpu time.Duration

	for range b.N {
		b.StopTimer()

		dir := b.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "payload.nzb"), []byte(rel.nzb), 0o600); err != nil {
			b.Fatal(err)
		}

		e := New(slog.New(slog.DiscardHandler), SuiteOptions()...)
		p := s.provider("", "", conns)
		p.Pipeline = depth
		e.SetProvider("p0", p)

		b.StartTimer()

		cpu0 := cpuTime()
		res, err := e.Download(context.Background(), engine.Job{ID: "bench", Dir: dir, PayloadPath: filepath.Join(dir, "payload.nzb")}, nil)
		cpu += cpuTime() - cpu0

		b.StopTimer()

		if err != nil || res.MissingArticles != 0 {
			b.Fatalf("got err = %v, result %+v", err, res)
		}

		got, err := os.ReadFile(filepath.Join(dir, res.Files[0].Path))
		if err != nil || !bytes.Equal(got, rel.data) {
			b.Fatalf("got err = %v or different content", err)
		}

		_ = e.Close()
		_ = os.RemoveAll(dir)

		b.StartTimer()
	}

	// CPU time of client and fake server together: on a busy machine it
	// says more than the wall clock.
	b.ReportMetric(cpu.Seconds()/float64(b.N), "cpu-s/op")
}
