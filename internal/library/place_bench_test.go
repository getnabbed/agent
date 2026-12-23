//go:build linux

package library

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// BenchmarkPlaceCopy times a COPY placement of one large file from one
// folder to another, the path a move across file systems takes too. It
// uses only the exported API, so the same file measures any revision.
//
//	NABBED_PLACE_BENCH_SRC   folder holding the download (required)
//	NABBED_PLACE_BENCH_DST   folder to use as the library root (required)
//	NABBED_PLACE_BENCH_SIZE  file size in bytes (default 4 GiB)
//	NABBED_PLACE_BENCH_COLD  "1" evicts the source from the page cache
//	                         before each run (this file only; no privileges)
//
// Run it with -benchtime=1x -count=N. Each run reports wall-s and cpu-s,
// the process's user and system time. Work the kernel does later on its
// own threads, such as writeback, is not in cpu-s for any revision.
func BenchmarkPlaceCopy(b *testing.B) {
	srcDir, dstDir := os.Getenv("NABBED_PLACE_BENCH_SRC"), os.Getenv("NABBED_PLACE_BENCH_DST")
	if srcDir == "" || dstDir == "" {
		b.Skip("set NABBED_PLACE_BENCH_SRC and NABBED_PLACE_BENCH_DST")
	}

	size := int64(4 << 30)
	if s := os.Getenv("NABBED_PLACE_BENCH_SIZE"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			b.Fatal(err)
		}

		size = n
	}

	cold := os.Getenv("NABBED_PLACE_BENCH_COLD") == "1"
	src := benchSource(b, srcDir, size)

	media := filepath.Join(dstDir, "nabbed-place-bench")
	if err := os.MkdirAll(media, 0o755); err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { _ = os.RemoveAll(media) })

	pol, _, err := newLadderPolicy([]string{media})
	if err != nil {
		b.Fatal(err)
	}

	dst := filepath.Join(media, "bench.mkv")

	var wall, cpu time.Duration

	b.SetBytes(size)
	b.ResetTimer()

	for i := range b.N {
		b.StopTimer()

		_ = os.Remove(dst)

		if cold {
			evict(b, src)
		}

		cpu0, start := cpuTime(b), time.Now()

		b.StartTimer()

		_, err := pol.Place(context.Background(), Placement{Src: src, Root: media, Rel: "bench.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})

		b.StopTimer()

		wall += time.Since(start)
		cpu += cpuTime(b) - cpu0

		if err != nil {
			b.Fatal(err)
		}

		if i == 0 {
			sameBytes(b, src, dst)
		}
	}

	b.ReportMetric(wall.Seconds()/float64(b.N), "wall-s")
	b.ReportMetric(cpu.Seconds()/float64(b.N), "cpu-s")
}

// TestPlaceCancelLatency measures how long a COPY placement between the
// two benchmark folders keeps going after it is cancelled, partway through
// the file. It takes the same variables as BenchmarkPlaceCopy and fails if
// a cancelled copy takes more than a second to stop or leaves anything.
func TestPlaceCancelLatency(t *testing.T) {
	srcDir, dstDir := os.Getenv("NABBED_PLACE_BENCH_SRC"), os.Getenv("NABBED_PLACE_BENCH_DST")
	if srcDir == "" || dstDir == "" {
		t.Skip("set NABBED_PLACE_BENCH_SRC and NABBED_PLACE_BENCH_DST")
	}

	size := int64(4 << 30)
	if s := os.Getenv("NABBED_PLACE_BENCH_SIZE"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}

		size = n
	}

	src := benchSource(t, srcDir, size)

	media := filepath.Join(dstDir, "nabbed-place-cancel")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.RemoveAll(media) })

	pol, _, err := newLadderPolicy([]string{media})
	if err != nil {
		t.Fatal(err)
	}

	var worst time.Duration

	for _, after := range []time.Duration{50 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond, time.Second} {
		if os.Getenv("NABBED_PLACE_BENCH_COLD") == "1" {
			evict(t, src)
		}

		ctx, cancel := context.WithCancel(context.Background())

		var cancelled time.Time

		timer := time.AfterFunc(after, func() {
			cancelled = time.Now()

			cancel()
		})

		_, err := pol.Place(ctx, Placement{Src: src, Root: media, Rel: "cancel.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		returned := time.Now()

		if timer.Stop() {
			cancel()

			t.Logf("the copy finished before %v; nothing to cancel", after)

			_ = os.Remove(filepath.Join(media, "cancel.mkv"))

			continue
		}

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled after %v: got %v, want context.Canceled", after, err)
		}

		took := returned.Sub(cancelled)
		worst = max(worst, took)

		t.Logf("cancelled after %v: stopped %v later", after, took.Round(time.Millisecond))

		if ents, _ := os.ReadDir(media); len(ents) != 0 {
			t.Fatalf("cancelled after %v: got %d files left in the library", after, len(ents))
		}

		if left := partials(t, srcDir); len(left) != 0 {
			t.Fatalf("cancelled after %v: got partial copies left beside the download: %v", after, left)
		}
	}

	if worst > time.Second {
		t.Fatalf("got %v to stop a cancelled copy, want under a second", worst)
	}
}

// benchSource returns a file of size incompressible bytes in dir, made once
// and reused by later runs.
func benchSource(b testing.TB, dir string, size int64) string {
	b.Helper()

	src := filepath.Join(dir, "nabbed-place-bench-"+strconv.FormatInt(size, 10)+".bin")
	if fi, err := os.Stat(src); err == nil && fi.Size() == size {
		return src
	}

	f, err := os.Create(src)
	if err != nil {
		b.Fatal(err)
	}

	rng := rand.NewChaCha8([32]byte{11})
	if _, err := io.CopyN(f, rng, size); err != nil {
		b.Fatal(err)
	}

	if err := f.Sync(); err != nil {
		b.Fatal(err)
	}

	if err := f.Close(); err != nil {
		b.Fatal(err)
	}

	return src
}

// evict drops name's pages from the page cache, so the next read comes from
// the disk. It affects no other file.
func evict(b testing.TB, name string) {
	b.Helper()

	f, err := os.Open(name)
	if err != nil {
		b.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	if err := f.Sync(); err != nil {
		b.Fatal(err)
	}

	if err := unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
		b.Fatal(err)
	}
}

// cpuTime is the user and system time this process has used.
func cpuTime(b *testing.B) time.Duration {
	b.Helper()

	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err != nil {
		b.Fatal(err)
	}

	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// sameBytes fails unless the two files hold the same bytes.
func sameBytes(tb testing.TB, a, b string) {
	tb.Helper()

	fa, err := os.Open(a)
	if err != nil {
		tb.Fatal(err)
	}

	defer func() { _ = fa.Close() }()

	fb, err := os.Open(b)
	if err != nil {
		tb.Fatal(err)
	}

	defer func() { _ = fb.Close() }()

	ba, bb := make([]byte, 1<<20), make([]byte, 1<<20)

	for off := int64(0); ; {
		na, erra := io.ReadFull(fa, ba)
		nb, errb := io.ReadFull(fb, bb)

		if na != nb || !bytes.Equal(ba[:na], bb[:nb]) {
			tb.Fatalf("%s and %s differ within the %d bytes after offset %d", a, b, max(na, nb), off)
		}

		off += int64(na)

		if erra != nil || errb != nil {
			if !isEOF(erra) || !isEOF(errb) {
				tb.Fatalf("compare %s and %s: %v, %v", a, b, erra, errb)
			}

			return
		}
	}
}

func isEOF(err error) bool { return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) }
