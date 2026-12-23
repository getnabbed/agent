package par2

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// A context that ends between two calls leaves indexes that were never
// reached. forEach has to say so: its callers take a nil error to mean
// every index was done.
//
// Every call from the third on ends the context before it returns, so no
// worker takes another index after one of those calls: the count stops at
// two plus one call a worker, however the workers are scheduled.
func TestForEachReportsAContextEndedBetweenCalls(t *testing.T) {
	for _, workers := range []int{1, 4} {
		ctx, cancel := context.WithCancel(context.Background())

		var calls atomic.Int64

		err := forEach(ctx, 100, workers, func(context.Context, int) error {
			if calls.Add(1) >= 3 {
				cancel()
			}

			return nil
		})

		cancel()

		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%d workers: got %v after %d of 100 calls, want context.Canceled", workers, err, calls.Load())
		}

		if got := calls.Load(); got > int64(workers)+2 {
			t.Fatalf("%d workers: got %d calls, want at most %d", workers, got, workers+2)
		}
	}
}

// A context that ends once every index has been handed out stopped
// nothing, so the work stands.
func TestForEachDoneBeforeTheContextEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const n = 10

	err := forEach(ctx, n, 1, func(_ context.Context, i int) error {
		if i == n-1 {
			cancel()
		}

		return nil
	})
	if err != nil {
		t.Fatalf("got %v, want nil: every index was done", err)
	}
}

// countedFile is a memFile that counts its Close calls and tells the test
// about each.
type countedFile struct {
	*memFile

	closes  atomic.Int64
	onClose func()
}

func (c *countedFile) Close() error {
	c.closes.Add(1)

	if c.onClose != nil {
		c.onClose()
	}

	return nil
}

// repaired returns n files with the same content, as verification would
// hand them to finishAll, and an opener over memory for them.
func repaired(n int, onClose func()) ([]FileResult, opener, func() map[string]int64) {
	var (
		mu    sync.Mutex
		data  = []byte("the bytes of a repaired file")
		fix   = make([]FileResult, n)
		files = map[string]*countedFile{}
	)

	for i := range fix {
		name := fmt.Sprintf("file%d", i)
		fix[i] = FileResult{Found: name, File: &File{Name: name, Size: int64(len(data)), MD5: md5.Sum(data)}} //nolint:gosec // see import
	}

	open := func(name string, _ int, _ os.FileMode) (RepairFile, error) {
		mu.Lock()
		defer mu.Unlock()

		if _, ok := files[name]; ok {
			return nil, fmt.Errorf("%s opened twice", name)
		}

		files[name] = &countedFile{memFile: &memFile{data: bytes.Clone(data)}, onClose: onClose}

		return files[name], nil
	}

	closes := func() map[string]int64 {
		mu.Lock()
		defer mu.Unlock()

		out := map[string]int64{}
		for name, f := range files {
			out[name] = f.closes.Load()
		}

		return out
	}

	return fix, open, closes
}

// hashOneAtATime makes finishAll give every file its own call, so that a
// test can stop it between two files.
func hashOneAtATime(t *testing.T) {
	t.Helper()

	paired, wide := md5Paired, md5Wide
	md5Paired, md5Wide = false, false

	t.Cleanup(func() { md5Paired, md5Wide = paired, wide })
}

// A repair cancelled after its first file was finished has not truncated,
// synced or checked the others, and must not report success.
func TestFinishAllStoppedBetweenFiles(t *testing.T) {
	hashOneAtATime(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fix, open, closes := repaired(3, cancel)

	if err := finishAll(ctx, open, fix, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled: only %d of 3 files were finished", err, len(closes()))
	}

	if got := closes(); len(got) != 1 {
		t.Fatalf("got %d files opened, want 1 before the cancellation", len(got))
	}
}

// A file handed out by RepairOptions.Open is the caller's own type, and
// closing one twice may release what it no longer holds.
func TestFinishClosesEachFileOnce(t *testing.T) {
	for _, tc := range []struct {
		name         string
		paired, wide bool
	}{{"one", false, false}, {"paired", true, false}, {"wide", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			hashOneAtATime(t)

			md5Paired, md5Wide = tc.paired, tc.wide

			fix, open, closes := repaired(5, nil)

			if err := finishAll(context.Background(), open, fix, 2); err != nil {
				t.Fatal(err)
			}

			got := closes()
			if len(got) != len(fix) {
				t.Fatalf("got %d files opened, want %d", len(got), len(fix))
			}

			for name, n := range got {
				if n != 1 {
					t.Errorf("%s closed %d times, want once", name, n)
				}
			}
		})
	}
}

// A file that fails its MD5 is still closed, and once.
func TestFinishClosesAFileThatDoesNotMatch(t *testing.T) {
	hashOneAtATime(t)

	fix, open, closes := repaired(2, nil)
	fix[1].File.MD5[0] ^= 1

	if err := finishAll(context.Background(), open, fix, 1); !errors.Is(err, ErrMismatch) {
		t.Fatalf("got %v, want ErrMismatch", err)
	}

	for name, n := range closes() {
		if n != 1 {
			t.Errorf("%s closed %d times, want once", name, n)
		}
	}
}

// A file the set has no slice checksums for is hashed whole and holds
// more memory than a paired one. The number checked at once has to count
// that, or the blocks held pass hashMemory.
func TestChecksAtOnceCountsFilesWithoutSliceChecksums(t *testing.T) {
	for _, paired := range []bool{false, true} {
		old := md5Paired
		md5Paired = paired

		t.Cleanup(func() { md5Paired = old })

		for _, sliceSize := range []int64{4 << 10, 256 << 10, 1 << 20, 3 << 20, 40 << 20} {
			set := &Set{SliceSize: sliceSize, Files: []*File{{Slices: make([]Slice, 1)}, {}}}

			for _, workers := range []int{1, 4, 32, 64} {
				sliced := planHash(sliceSize, true).memory(sliceSize)
				whole := planHash(sliceSize, false).memory(sliceSize)

				// Only the file with slice checksums was found.
				n := int64(checksAtOnce(set, []string{"a", ""}, workers))
				if n > 1 && n*sliced > hashMemory {
					t.Errorf("paired=%v slice=%d workers=%d: %d sliced files hold %d bytes, over %d", paired, sliceSize, workers, n, n*sliced, hashMemory)
				}

				// Both were found: either may be any of the files at work.
				n = int64(checksAtOnce(set, []string{"a", "b"}, workers))
				if n > 1 && n*max(sliced, whole) > hashMemory {
					t.Errorf("paired=%v slice=%d workers=%d: %d files hold %d bytes, over %d", paired, sliceSize, workers, n, n*max(sliced, whole), hashMemory)
				}

				if n < 1 {
					t.Errorf("paired=%v slice=%d workers=%d: got %d at once, want at least one", paired, sliceSize, workers, n)
				}
			}
		}
	}
}
