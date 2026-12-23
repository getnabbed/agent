package usenet_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
)

// handedDown downloads with the single pass on, all of the release or up
// to the article stall, ends that process, and has an agent with every
// fast path off carry on from the work directory: it downloads what is
// left and, back in run, assembles. state, if set, sees the work
// directory in between.
func handedDown(stall string, state func(t *testing.T, job engine.Job)) func(*testing.T, *usenet.TestServer, engine.Job, *slog.Logger) (*usenet.Engine, *engine.Result, error) {
	return func(t *testing.T, srv *usenet.TestServer, job engine.Job, log *slog.Logger) (*usenet.Engine, *engine.Result, error) {
		t.Helper()

		var (
			res *engine.Result
			err error
		)

		if stall != "" {
			// interrupted resumes and finishes; only its first half is
			// wanted, so the resumed part is done here instead.
			srv.Stall(stall)

			first := srv.SteppingEngine(t, log)
			first.SetSinglePass(true)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			failed := make(chan error, 1)

			go func() {
				_, err := first.Download(ctx, job, nil)
				failed <- err
			}()

			cutOff(t, srv, cancel, failed)

			_ = first.Close()
		} else {
			first := srv.LoggedEngine(t, 2, log)
			first.SetSinglePass(true)

			if res, err = first.Download(context.Background(), job, nil); err != nil {
				return first, res, err
			}

			// The process is gone, and with it what the download knew of
			// its files beyond what is on disk.
			_ = first.Close()
		}

		if _, err := os.Lstat(filepath.Join(job.Dir, "direct")); err != nil {
			t.Fatalf("the download with writing once on left no set written once: %v", err)
		}

		if state != nil {
			state(t, job)
		}

		off := srv.LoggedEngine(t, 2, log)
		off.SetFast(fast.None)

		// A download that had finished is not run again: the agent goes
		// on from the stage it had reached, which is assembly.
		if stall != "" {
			res, err = off.Download(context.Background(), job, nil)
		}

		return off, res, err
	}
}

// Going back: what an agent with writing once on leaves in a work
// directory is finished correctly by one with every fast path off. A
// download that had ended is assembled from the set written once, whose
// volumes are first written out as the files they would have been; one
// that was cut off has its volumes downloaded again. Either way the
// outcome is the ordinary one, byte for byte, and nothing of the direct
// layout is left.
func TestFastPathsOffFinishWhatWriteOnceLeft(t *testing.T) {
	t.Parallel()

	for _, name := range damaged() {
		f := loadFixture(t, name)
		rel := f.post(postOptions{recovery: 12})

		payload := map[string]bool{
			rel.id(f.volumes[0].Name, 2):                true,
			rel.id(f.volumes[len(f.volumes)-2].Name, 3): true,
		}
		headers := map[string]bool{rel.id(f.volumes[len(f.volumes)-1].Name, 1): true}

		for _, c := range []struct {
			name  string
			drop  map[string]bool
			stall string
			state func(t *testing.T, job engine.Job)
			// redone says the volumes are downloaded again, and not
			// written out of the set.
			redone bool
		}{
			{name: "download finished"},
			{name: "download finished, articles missing", drop: payload},
			{name: "download finished, a volume staged", drop: headers},
			{name: "download cut off", stall: rel.id(f.volumes[len(f.volumes)-2].Name, 3), redone: true},
			{
				// What an extraction started while downloading leaves
				// when the agent stops in the middle of it.
				name: "download finished, early output left",
				state: func(t *testing.T, job engine.Job) {
					if err := os.MkdirAll(filepath.Join(job.Dir, "extracted.early", "sub"), 0o700); err != nil {
						t.Fatal(err)
					}

					if err := os.WriteFile(filepath.Join(job.Dir, "extracted.early", "sub", "half.mkv"), []byte("half a file"), 0o600); err != nil {
						t.Fatal(err)
					}
				},
			},
		} {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				plain := run(t, rel, c.drop, nil, runOptions{})
				down := run(t, rel, c.drop, nil, runOptions{download: handedDown(c.stall, c.state)})

				same(t, down, plain)

				if down.Err != "" {
					t.Fatalf("got %q, want the release finished", down.Err)
				}

				if !down.once || down.fellBack == c.redone {
					t.Fatalf("got the set written once %v and written out as volumes %v, want it written once and then %v", down.once, down.fellBack, !c.redone)
				}

				f.holds(t, down)

				for name := range down.Tree {
					if strings.HasPrefix(name, "direct/") || strings.HasPrefix(name, "extracted.early/") {
						t.Fatalf("got %s left in the work directory", name)
					}
				}
			})
		}
	}
}

// With writing once off no set is laid out, whatever else is on, and the
// volumes are downloaded as files; with it on, the same release is.
func TestWriteOnceOffWritesVolumeFiles(t *testing.T) {
	f := loadFixture(t, "several-files-rar700-rar5")
	rel := f.post(postOptions{recovery: 12})

	for _, on := range []fast.Set{fast.None, fast.All &^ fast.WriteOnce, fast.All} {
		srv := usenet.NewTestServer(t)
		job := srv.PostRelease(t, rel.files, partSize, nil, nil)

		if _, err := srv.EngineOnly(t, 4, on).Download(context.Background(), job, nil); err != nil {
			t.Fatal(err)
		}

		_, err := os.Lstat(filepath.Join(job.Dir, "direct"))
		if direct := err == nil; direct != on.Has(fast.WriteOnce) {
			t.Fatalf("fast paths %v: got a direct layout %v, want %v", on, direct, on.Has(fast.WriteOnce))
		}

		for _, v := range f.volumes {
			_, err := os.Lstat(filepath.Join(job.Dir, "data", v.Name))
			if file := err == nil; file == on.Has(fast.WriteOnce) {
				t.Fatalf("fast paths %v: got volume file %s present %v, want %v", on, v.Name, file, !on.Has(fast.WriteOnce))
			}
		}
	}
}
