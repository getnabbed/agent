package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/getnabbed/agent/internal/fast"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// cancelWhen is a context that reports cancellation once done says so, so a
// test can cancel at a point no hook reaches, such as after the rename.
type cancelWhen struct {
	context.Context
	done func() bool
}

func (c *cancelWhen) Err() error {
	if c.done() {
		return context.Canceled
	}

	return nil
}

// exists reports whether name is there, link or not.
func exists(name string) bool {
	_, err := os.Lstat(name)

	return err == nil
}

// wantNothingPlaced fails unless a cancelled placement left the library
// folder media empty, no partial copy beside the download src, and the
// download whole.
func wantNothingPlaced(t *testing.T, media, src string, data []byte) {
	t.Helper()

	ents, err := os.ReadDir(media)
	if err != nil {
		t.Fatal(err)
	}

	if len(ents) != 0 {
		t.Fatalf("got %d files in the library after a cancelled placement, first %q", len(ents), ents[0].Name())
	}

	if left := partials(t, filepath.Dir(src)); len(left) != 0 {
		t.Fatalf("got partial copies left beside the download: %v", left)
	}

	wantFile(t, src, data)
}

// A clone is one call. An import cancelled while it runs gets no file: the
// clone is removed and the download kept, though the call succeeded.
func TestCancelledDuringACloneLeavesNothing(t *testing.T) {
	p, media, src, data := cloneSetup(t, 100_000)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cloned := 0

	setHooks(t, func() {
		hooks.cloneNew = func(in *os.File, d *folder, name string) error {
			cloned++

			err := fakeClone(in, d, name)

			cancel()

			return err
		}
	})

	_, by, err := p.PlaceBy(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v by %q, want context.Canceled", err, by)
	}

	if cloned != 1 {
		t.Fatalf("got %d clones made, want 1", cloned)
	}

	wantNothingPlaced(t, media, src, data)
}

// A copy is complete some time before it has its name: it is synced first,
// and that can take long. An import cancelled meanwhile gets no file, with
// the copy ladder or without it, wherever the partial copy was made.
func TestCancelledDuringTheSyncLeavesNothing(t *testing.T) {
	cancelInSync := func(t *testing.T, p *Policy, media, src string, data []byte) string {
		t.Helper()

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		synced := 0

		setHooks(t, func() {
			hooks.syncFile = func(f *os.File) error {
				synced++

				err := f.Sync()

				cancel()

				return err
			}
		})

		_, by, err := p.PlaceBy(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: pb.ImportMode_IMPORT_MODE_COPY})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v by %q, want context.Canceled", err, by)
		}

		if synced != 1 {
			t.Fatalf("got %d syncs, want 1", synced)
		}

		wantNothingPlaced(t, media, src, data)

		return by
	}

	t.Run("import off", func(t *testing.T) {
		p, media, src, data := workSetup(t, 100_000)
		p.Fast = fast.None

		if by := cancelInSync(t, p, media, src, data); by != rungPlain {
			t.Fatalf("got the copy made by %q, want %q", by, rungPlain)
		}
	})

	eachWay(t, func(t *testing.T, w way) {
		p, media, src, data := w.setup(t, 100_000)

		w.wantBy(t, cancelInSync(t, p, media, src, data))
	})
}

// A link or a rename is not started for a cancelled import: the download
// keeps its name and its mode, and nothing is in the library.
func TestCancelledBeforeALinkOrRenameKeepsTheDownload(t *testing.T) {
	for _, tc := range []struct {
		mode    pb.ImportMode
		torrent bool
	}{
		{pb.ImportMode_IMPORT_MODE_MOVE, false},
		{pb.ImportMode_IMPORT_MODE_HARDLINK, false},
		{pb.ImportMode_IMPORT_MODE_AUTO, false},
		{pb.ImportMode_IMPORT_MODE_AUTO, true},
		{pb.ImportMode_IMPORT_MODE_COPY, false},
	} {
		for _, on := range []fast.Set{fast.None, fast.Import} {
			p, media, src := placeSetup(t)
			p.Fast = on

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			method, err := p.Place(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: tc.mode, Torrent: tc.torrent})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%v torrent=%v fast paths %v: got %q, %v; want context.Canceled", tc.mode, tc.torrent, on, method, err)
			}

			wantNothingPlaced(t, media, src, []byte("video"))

			if runtime.GOOS == "windows" {
				continue
			}

			// A move and a link give the download the library's mode.
			if fi, err := os.Stat(src); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("%v torrent=%v fast paths %v: got %v, %v for the download, want its mode still 0600", tc.mode, tc.torrent, on, fi, err)
			}
		}
	}
}

// Once the file has its name the import has happened. A cancellation that
// arrives then changes nothing: the placement reports success, and a move
// goes on to take the download away.
func TestCancelledOnceNamedStillFinishes(t *testing.T) {
	finish := func(t *testing.T, p *Policy, media, src string, data []byte, mode pb.ImportMode, method string, keepSrc bool) {
		t.Helper()

		dst := filepath.Join(media, "ep.mkv")
		ctx := &cancelWhen{Context: context.Background(), done: func() bool { return exists(dst) }}

		got, err := p.Place(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: mode})
		if err != nil || got != method {
			t.Fatalf("got %q, %v; want %q", got, err, method)
		}

		if ctx.Err() == nil {
			t.Fatal("the context never reported its cancellation")
		}

		wantFile(t, dst, data)

		if exists(src) != keepSrc {
			t.Fatalf("download kept = %v, want %v", exists(src), keepSrc)
		}

		if left := partials(t, media); len(left) != 0 {
			t.Fatalf("got partial copies left in the library: %v", left)
		}

		if left := partials(t, filepath.Dir(src)); len(left) != 0 {
			t.Fatalf("got partial copies left beside the download: %v", left)
		}
	}

	for _, tc := range []struct {
		mode    pb.ImportMode
		method  string
		keepSrc bool
	}{
		{pb.ImportMode_IMPORT_MODE_COPY, "copy", true},
		{pb.ImportMode_IMPORT_MODE_MOVE, "rename", false},
		{pb.ImportMode_IMPORT_MODE_HARDLINK, "link", true},
	} {
		t.Run(tc.mode.String()+" import off", func(t *testing.T) {
			p, media, src, data := workSetup(t, 5)
			p.Fast = fast.None

			finish(t, p, media, src, data, tc.mode, tc.method, tc.keepSrc)
		})

		t.Run(tc.mode.String(), func(t *testing.T) {
			eachWay(t, func(t *testing.T, w way) {
				p, media, src, data := w.setup(t, 5)

				finish(t, p, media, src, data, tc.mode, tc.method, tc.keepSrc)
			})
		})
	}
}
