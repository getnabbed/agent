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
	p, media, _ := ladderSetup(t)
	src, data := randomFile(t, filepath.Dir(media), 100_000)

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
// the copy ladder or without it.
func TestCancelledDuringTheSyncLeavesNothing(t *testing.T) {
	for _, on := range []fast.Set{fast.None, fast.Import} {
		p, media, _ := placeSetup(t)
		p.Fast = on

		src, data := randomFile(t, filepath.Dir(media), 100_000)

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
			t.Fatalf("fast paths %v: got %v by %q, want context.Canceled", on, err, by)
		}

		if synced != 1 {
			t.Fatalf("fast paths %v: got %d syncs, want 1", on, synced)
		}

		wantNothingPlaced(t, media, src, data)
	}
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
	for _, tc := range []struct {
		mode    pb.ImportMode
		method  string
		keepSrc bool
	}{
		{pb.ImportMode_IMPORT_MODE_COPY, "copy", true},
		{pb.ImportMode_IMPORT_MODE_MOVE, "rename", false},
		{pb.ImportMode_IMPORT_MODE_HARDLINK, "link", true},
	} {
		for _, on := range []fast.Set{fast.None, fast.Import} {
			p, media, src := placeSetup(t)
			p.Fast = on

			dst := filepath.Join(media, "ep.mkv")
			ctx := &cancelWhen{Context: context.Background(), done: func() bool { return exists(dst) }}

			method, err := p.Place(ctx, Placement{Src: src, Root: media, Rel: "ep.mkv", Mode: tc.mode})
			if err != nil || method != tc.method {
				t.Fatalf("%v fast paths %v: got %q, %v; want %q", tc.mode, on, method, err, tc.method)
			}

			if ctx.Err() == nil {
				t.Fatalf("%v fast paths %v: the context never reported its cancellation", tc.mode, on)
			}

			wantFile(t, dst, []byte("video"))

			if exists(src) != tc.keepSrc {
				t.Fatalf("%v fast paths %v: download kept = %v, want %v", tc.mode, on, exists(src), tc.keepSrc)
			}

			if left := partials(t, media); len(left) != 0 {
				t.Fatalf("%v fast paths %v: got partial copies left: %v", tc.mode, on, left)
			}
		}
	}
}
