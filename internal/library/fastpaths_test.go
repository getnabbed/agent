package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/fast"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// spyLadder replaces every rung of the copy ladder, and the clone, with
// one that records it was asked and declines, for the rest of the test.
func spyLadder(t *testing.T) *[]string {
	t.Helper()

	var asked []string

	oldRungs, oldClone := kernelRungs, hooks.cloneNew

	t.Cleanup(func() { kernelRungs, hooks.cloneNew = oldRungs, oldClone })

	kernelRungs = nil
	for _, r := range oldRungs {
		kernelRungs = append(kernelRungs, rung{name: r.name, run: func(context.Context, *copyState) error {
			asked = append(asked, r.name)

			return errors.ErrUnsupported
		}})
	}

	hooks.cloneNew = func(*os.File, *folder, string) error {
		asked = append(asked, "clone-new")

		return errors.ErrUnsupported
	}

	return &asked
}

// With the import fast path off a copy into the library is the read and
// write loop the agent always had: no rung of the ladder is so much as
// asked, the copy is still synced before it takes its name, and the bytes
// are the download's. With it on, the ladder is asked.
func TestImportOffCopiesPlainly(t *testing.T) {
	for _, on := range []fast.Set{fast.None, fast.All &^ fast.Import, fast.Import} {
		asked := spyLadder(t)

		synced := 0
		oldSync := hooks.syncFile
		hooks.syncFile = func(f *os.File) error {
			synced++

			return oldSync(f)
		}

		p, media, video := placeSetup(t)
		p.Fast = on

		src, data := randomFile(t, filepath.Dir(video), 3<<20)
		d := openTestFolder(t, media)

		by, err := p.copyIntoBy(context.Background(), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})

		hooks.syncFile = oldSync

		if err != nil {
			t.Fatalf("fast paths %v: %v", on, err)
		}

		wantFile(t, filepath.Join(media, "ep.mkv"), data)

		if synced != 1 {
			t.Fatalf("fast paths %v: got the copy synced %d times, want once", on, synced)
		}

		if on.Has(fast.Import) {
			// Windows has no kernel rung and makes no clone (see
			// clone.go), so there is nothing to ask there.
			if (len(*asked) == 0 && runtime.GOOS != "windows") || by != rungReadWrite {
				t.Fatalf("fast paths %v: got the ladder asked %v and the copy made by %q, want it asked and, every rung declining, %q", on, *asked, by, rungReadWrite)
			}

			continue
		}

		if len(*asked) != 0 || by != rungPlain {
			t.Fatalf("fast paths %v: got the ladder asked %v and the copy made by %q, want it left alone and %q", on, *asked, by, rungPlain)
		}
	}
}

// The plain copy stops when the import is cancelled and leaves nothing.
func TestPlainCopyCancelledLeavesNothing(t *testing.T) {
	p, media, _ := placeSetup(t)
	p.Fast = fast.None

	src, data := randomFile(t, filepath.Dir(media), 1<<20)
	d := openTestFolder(t, media)

	by, err := p.copyIntoBy(cancelAfterChecks(4), d, "ep.mkv", Placement{Src: src, Root: media, Rel: "ep.mkv"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v by %q, want context.Canceled", err, by)
	}

	if ents, _ := os.ReadDir(media); len(ents) != 0 {
		t.Fatalf("got %d files after a cancelled copy", len(ents))
	}

	wantNoPartials(t, media, src)

	wantFile(t, src, data)
}

// An import says on the download's timeline that the copy ladder made
// its copies, and by which rungs; with the fast path off it says nothing
// of fast paths.
func TestImportNotesTheCopyLadder(t *testing.T) {
	for _, on := range []fast.Set{fast.None, fast.Import} {
		s := newImport(t, map[string]string{"extracted/the.bear.s03e01.mkv": strings.Repeat("the episode ", 1000)})
		s.m.Policy().Fast = on
		s.policy(t, &pb.SetImportPolicy{Mode: pb.ImportMode_IMPORT_MODE_COPY})
		s.job.Notes = &engine.Notes{}

		if _, err := s.run(episode(pb.Protocol_PROTOCOL_USENET)); err != nil {
			t.Fatal(err)
		}

		var placed, paths *pb.Note

		for _, n := range s.job.Notes.Drain() {
			switch n.GetCode() {
			case "import.placed":
				placed = n
			case engine.CodeFastPaths:
				paths = n
			}
		}

		if placed == nil || placed.GetAttrs()["method"] != "copy" {
			t.Fatalf("fast paths %v: got note %v, want the files placed by copy", on, placed)
		}

		if !on.Has(fast.Import) {
			if paths != nil {
				t.Fatalf("got note %v with the import fast path off", paths)
			}

			continue
		}

		if paths == nil || paths.GetAttrs()["used"] != "import" || paths.GetAttrs()["detail.import"] == "" || paths.GetAttrs()["detail.import"] == rungPlain {
			t.Fatalf("got note %v, want the import fast path used, with the rungs that copied", paths)
		}
	}
}
