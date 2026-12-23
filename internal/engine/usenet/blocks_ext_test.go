package usenet_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2/par2test"
	"github.com/getnabbed/agent/internal/postproc"
	"github.com/getnabbed/agent/internal/testsize"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// Repair restores whole slices. A release that lacks fewer bytes than its
// PAR2 files hold is still beyond repair once its lost articles reach
// into more slices than there are recovery slices: with slices of two
// articles, or slices that do not line up with the articles. Such a
// release stops as soon as that is certain, and one that can still be
// repaired, with not one recovery slice to spare, never does: it
// downloads, repairs and comes out whole.
func TestBeyondRepairByBlocks(t *testing.T) {
	t.Parallel()

	const (
		article = 10_000
		parts   = 200
		size    = parts*article + 4_321
	)

	data := random(23, size)

	// Lost one after the other, far enough apart that each reaches into
	// slices of its own.
	order := []int{5, 13, 21, 29, 37}

	reached := func(sliceSize int64, lost []int) int {
		bad := map[int64]bool{}

		for _, part := range lost {
			off := int64(part-1) * article

			for k := off / sliceSize; k*sliceSize < off+article; k++ {
				bad[k] = true
			}
		}

		return len(bad)
	}

	// Under the race detector with coverage (testsize) two of the six slice
	// sizes are run, one that lines up with the articles and one that does
	// not, each with three articles lost, where no recovery slice is to
	// spare. The other sizes and the losses of one and two articles go
	// through the same code with other numbers. The articles keep their
	// size, which the count of recovery blocks depends on, and are decoded
	// as BulkEngineWith says.
	sliceSizes := []int64{article, 2 * article, article / 2, 12_344, 7_000, 64_000}
	fewest := 1

	if testsize.Reduced() {
		sliceSizes, fewest = []int64{2 * article, 12_344}, 3
	}

	for _, sliceSize := range sliceSizes {
		// As many recovery slices as the first three lost articles need.
		blocks := reached(sliceSize, order[:3])

		set := par2test.New(int(sliceSize), []par2test.File{{Name: "movie.mkv", Data: data}})
		volume := par2test.VolumeName("set", 0, blocks)
		files := map[string][]byte{"movie.mkv": data, "set.par2": set.Index(), volume: set.Volume(0, blocks)}

		// held, when positive, is the first article the server never
		// answers: see withhold.
		run := func(t *testing.T, lost []int, held int) (srv *usenet.TestServer, job engine.Job, e *usenet.Engine, res *engine.Result, err error) {
			drop := map[string]bool{}
			for _, part := range lost {
				drop[fmt.Sprintf("movie.mkv-%d@test", part)] = true
			}

			srv = usenet.NewTestServer(t)
			job = srv.Post(t, files, article, drop)

			ctx := context.Background()

			if held > 0 {
				withhold(srv, "movie.mkv", held, parts)

				var cancel context.CancelFunc

				ctx, cancel = context.WithTimeout(ctx, withheldWait)
				defer cancel()
			}

			e = srv.BulkEngineWith(t, 4, fast.StopEarly)
			res, err = e.Download(ctx, job, nil)

			return srv, job, e, res, err
		}

		t.Run(fmt.Sprintf("slices of %d/repairable", sliceSize), func(t *testing.T) {
			for n := fewest; n <= 3; n++ {
				_, job, e, res, err := run(t, order[:n], 0)
				if err != nil {
					t.Fatalf("got %v with %d articles lost that reach into %d slices, want the download to finish: there are %d recovery slices",
						err, n, reached(sliceSize, order[:n]), blocks)
				}

				job.Notes = &engine.Notes{}

				done, err := (&postproc.Assembler{Fast: e.Fast(), Log: slog.New(slog.DiscardHandler), Fetcher: e}).Assemble(context.Background(), job, res)
				if err != nil {
					t.Fatalf("got %v from assembly with %d articles lost, want the file repaired", err, n)
				}

				out, err := os.ReadFile(filepath.Join(job.Dir, done.Files[0].Path))
				if err != nil {
					t.Fatal(err)
				}

				if !bytes.Equal(out, data) {
					t.Fatalf("got a file that differs from the one posted with %d articles lost", n)
				}
			}
		})

		t.Run(fmt.Sprintf("slices of %d/beyond repair", sliceSize), func(t *testing.T) {
			lost := order[:4]
			if got := reached(sliceSize, lost); got <= blocks {
				t.Fatalf("got %d slices reached, want more than the %d recovery slices", got, blocks)
			}

			// The bytes lost are fewer than the PAR2 files hold: counting
			// bytes cannot tell.
			if lack, have := len(lost)*article, len(files[volume]); lack >= have {
				t.Skipf("the %d bytes lost are not fewer than the %d of recovery data", lack, have)
			}

			// The fourth lost article is number 29, and the one after it says
			// where the gap ends. Nothing from 41 on is ever answered, so the
			// download can only stop on what it learned by then.
			srv, _, _, _, err := run(t, lost, 41)

			// The recovery slices are counted from the size of the PAR2
			// files, which hold a little more than the slices: the figure
			// is the real one or just above it, never below.
			var f *engine.Failure
			if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_INCOMPLETE || f.Retryable ||
				!strings.Contains(f.Detail, "recovery blocks the release's PAR2 files can hold") {
				t.Fatalf("got %v, want a permanent INCOMPLETE failure that counts blocks against the %d recovery blocks", err, blocks)
			}

			// It stops soon after the fourth lost article, not at the end: on
			// the first 40 articles, the few the download reads first of
			// every file, and one withheld article on each connection.
			if n := srv.Bodies(); n > parts/2 {
				t.Fatalf("got %d articles asked for, want the download stopped well before all %d", n, parts+1)
			}
		})

		// With the count of blocks off the release is handled as it was
		// before the count existed: the bytes lost are fewer than the PAR2
		// files hold, so nothing stops the download, every article is
		// asked for, and it is repair that finds the release short.
		t.Run(fmt.Sprintf("slices of %d/beyond repair, stop-early off", sliceSize), func(t *testing.T) {
			lost := order[:4]
			if lack, have := len(lost)*article, len(files[volume]); lack >= have {
				t.Skipf("the %d bytes lost are not fewer than the %d of recovery data", lack, have)
			}

			drop := map[string]bool{}
			for _, part := range lost {
				drop[fmt.Sprintf("movie.mkv-%d@test", part)] = true
			}

			for _, on := range []fast.Set{fast.None, fast.All &^ fast.StopEarly} {
				srv := usenet.NewTestServer(t)
				job := srv.Post(t, files, article, drop)

				res, err := srv.BulkEngineOnly(t, 4, on).Download(context.Background(), job, nil)
				if err != nil || res.MissingArticles != len(lost) {
					t.Fatalf("fast paths %v: got %v and %+v, want the download to finish with %d articles missing", on, err, res, len(lost))
				}

				if n := srv.Bodies(); n < int64(parts-len(lost)) {
					t.Fatalf("fast paths %v: got %d articles served, want all %d that exist", on, n, parts+1-len(lost))
				}
			}
		})
	}
}

// withheldWait is how long a test gives a download to stop on what it
// learned before the articles withhold keeps back. The stop takes
// milliseconds. A download that does not stop there would wait a minute
// for each withheld article in turn: the deadline fails that test with
// "context deadline exceeded" in place of the failure it expects.
const withheldWait = 30 * time.Second

// withhold makes the server never answer articles first to last of the
// named file, counting from 1. A connection that asks for one waits there
// until the download is stopped, and the server takes no further request
// from it.
//
// A test of where a download stops uses it to say what the stop may depend
// on. Without it the count of articles asked for is a matter of luck: the
// rule can only fire once the replies that decide it have arrived, and
// while one connection's are on their way the others go on asking, on a
// busy machine for most of the release. With it the download learns
// nothing from article first on. So it stops on what came before, with
// few articles asked for, or it does not stop there at all: then it waits
// out the withheld articles and asks for every one.
//
// The last article of a file must stay: a download asks for the first and
// the last of every file before the rest.
func withhold(srv *usenet.TestServer, name string, first, last int) {
	var ids []string
	for part := first; part <= last; part++ {
		ids = append(ids, fmt.Sprintf("%s-%d@test", name, part))
	}

	srv.Stall(ids...)
}

// Where slices are no larger than an article and line up with them, the
// bytes say it first: the older rule still stops the release.
func TestBeyondRepairByBytesStillStops(t *testing.T) {
	const article = 10_000

	data := random(29, 40*article)
	set := par2test.New(article, []par2test.File{{Name: "movie.mkv", Data: data}})
	files := map[string][]byte{"movie.mkv": data, "set.par2": set.Index(), par2test.VolumeName("set", 0, 2): set.Volume(0, 2)}

	drop := map[string]bool{}
	for part := 2; part <= 39; part++ {
		drop[fmt.Sprintf("movie.mkv-%d@test", part)] = true
	}

	srv := usenet.NewTestServer(t)
	job := srv.Post(t, files, article, drop)

	_, err := srv.EngineWith(t, 1, fast.StopEarly).Download(context.Background(), job, nil)

	var f *engine.Failure
	if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_INCOMPLETE || f.Retryable {
		t.Fatalf("got %v, want a permanent INCOMPLETE failure", err)
	}

	if n := srv.Bodies(); n > 10 {
		t.Fatalf("got %d articles asked for, want the download stopped after the first missing ones", n)
	}
}

// What the count goes by, and where it concludes nothing: a file is known
// by its content when its name says nothing, and a release whose files
// cannot be matched one to one with one recovery set downloads to the end,
// for verification to judge.
func TestBeyondRepairByBlocksKnowsItsLimits(t *testing.T) {
	t.Parallel()

	const (
		article   = 20_000
		parts     = 120
		sliceSize = 2 * article
	)

	data := random(31, parts*article)
	set := par2test.New(sliceSize, []par2test.File{{Name: "movie.mkv", Data: data}})
	other := par2test.New(sliceSize, []par2test.File{{Name: "extra.bin", Data: random(37, 3*article)}})

	// Four lost articles in four slices, and two recovery slices: the third
	// lost article settles it.
	lost := func(name string) map[string]bool {
		drop := map[string]bool{}
		for _, part := range []int{5, 13, 21, 29} {
			drop[fmt.Sprintf("%s-%d@test", name, part)] = true
		}

		return drop
	}

	volume := par2test.VolumeName("set", 0, 2)

	for _, tc := range []struct {
		name  string
		files map[string][]byte
		drop  map[string]bool
		stops bool
		// data names the file that loses articles, where the release stops.
		data string
	}{
		{
			name:  "its own name",
			files: map[string][]byte{"movie.mkv": data, "set.par2": set.Index(), volume: set.Volume(0, 2)},
			drop:  lost("movie.mkv"), stops: true, data: "movie.mkv",
		},
		{
			name:  "another name",
			files: map[string][]byte{"a8f3k2b9.bin": data, "set.par2": set.Index(), volume: set.Volume(0, 2)},
			drop:  lost("a8f3k2b9.bin"), stops: true, data: "a8f3k2b9.bin",
		},
		{
			name: "posted twice",
			files: map[string][]byte{
				"movie.mkv": data, "a8f3k2b9.bin": data, "set.par2": set.Index(), volume: set.Volume(0, 2),
			},
			drop: lost("movie.mkv"),
		},
		{
			name: "two recovery sets",
			files: map[string][]byte{
				"movie.mkv": data, "set.par2": set.Index(), volume: set.Volume(0, 2), "other.par2": other.Index(),
			},
			drop: lost("movie.mkv"),
		},
		{
			name:  "an index that does not read",
			files: map[string][]byte{"movie.mkv": data, "set.par2": set.Index(), volume: set.Volume(0, 2), "other.par2": random(41, 900)},
			drop:  lost("movie.mkv"),
		},
		{
			name:  "names that may hide recovery data",
			files: map[string][]byte{"movie.mkv": data, "set.par2": set.Index(), volume: set.Volume(0, 2), "x91mq": random(43, 900)},
			drop:  lost("movie.mkv"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := usenet.NewTestServer(t)
			job := srv.Post(t, tc.files, article, tc.drop)

			// The third lost article is number 21, and number 22 says where
			// the gap ends. Where the release is to stop, nothing from 23 on
			// is ever answered: not the fourth lost article either, which
			// could otherwise be counted before the stop is called.
			ctx := context.Background()

			if tc.stops {
				withhold(srv, tc.data, 23, parts-1)

				var cancel context.CancelFunc

				ctx, cancel = context.WithTimeout(ctx, withheldWait)
				defer cancel()
			}

			res, err := srv.BulkEngineWith(t, 4, fast.StopEarly).Download(ctx, job, nil)

			if !tc.stops {
				if err != nil || res.MissingArticles != 4 {
					t.Fatalf("got %v, want the download to finish with its 4 missing articles counted", err)
				}

				return
			}

			var f *engine.Failure
			if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_INCOMPLETE ||
				!strings.Contains(f.Detail, "have damaged 3 PAR2 blocks, more than the 2 recovery blocks") {
				t.Fatalf("got %v, want the release stopped at the third damaged block, against 2 recovery blocks", err)
			}

			if n := srv.Bodies(); n > parts/2 {
				t.Fatalf("got %d articles asked for, want the download stopped well before all %d", n, parts)
			}
		})
	}
}
