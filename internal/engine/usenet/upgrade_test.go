package usenet_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/postproc"
)

// v022Dir holds work directories as the v0.2.2 release left them; its
// README says what they are and how they were made.
const v022Dir = "testdata/v0.2.2"

// Coming up: a download the v0.2.2 agent left in its work directory, cut
// off partway or ended and not yet assembled, is finished by today's
// agent, with every fast path off and with all of them on. It fetches
// only the articles the old checkpoint does not have, keeps the files
// the old agent wrote, and extracts what the release holds.
func TestFinishesWhatV022Left(t *testing.T) {
	f := loadFixture(t, "one-file-rar700-rar5")
	rel := f.post(postOptions{recovery: 6})

	// The articles of the files a download fetches: every one but the
	// two PAR2 recovery volumes, which wait until repair asks for them.
	wanted := 0
	for _, p := range rel.files[:len(rel.files)-2] {
		wanted += (len(p.Data) + partSize - 1) / partSize
	}

	for _, c := range []struct {
		state string
		// had is how many articles the old agent had fetched.
		had int
	}{
		{state: "partway", had: 11},
		{state: "downloaded", had: wanted},
	} {
		for _, on := range []fast.Set{fast.None, fast.All} {
			t.Run(c.state+"/fast="+on.String(), func(t *testing.T) {
				srv := usenet.NewTestServer(t)
				job := srv.PostRelease(t, rel.files, partSize, nil, nil)

				posted, err := os.ReadFile(job.PayloadPath)
				if err != nil {
					t.Fatal(err)
				}

				old, err := os.ReadFile(filepath.Join(v022Dir, c.state, "payload.nzb"))
				if err != nil {
					t.Fatal(err)
				}

				if !bytes.Equal(posted, old) {
					t.Fatalf("the release is no longer the one v0.2.2 downloaded; make %s again as its README says", v022Dir)
				}

				// What the old agent had written must still be there
				// afterwards: nothing it fetched is fetched again.
				dir := copyTree(t, filepath.Join(v022Dir, c.state))
				job.Dir, job.PayloadPath = dir, filepath.Join(dir, "payload.nzb")
				job.Notes = &engine.Notes{}

				seen := &logs{reread: -1}
				log := slog.New(seen)

				e := srv.EngineOnly(t, 2, on)

				res, err := e.Download(context.Background(), job, nil)
				if err != nil {
					t.Fatalf("got %v from the download, want it finished", err)
				}

				if got, want := int(srv.Bodies()), wanted-c.had; got != want {
					t.Fatalf("got %d articles fetched, want the %d the old checkpoint does not have", got, want)
				}

				if res.MissingArticles != 0 || len(res.Deferred) != 2 {
					t.Fatalf("got %d articles missing and %v deferred, want none and the two recovery volumes", res.MissingArticles, res.Deferred)
				}

				// The old agent wrote volume files, and a download that
				// began that way goes on that way: nothing is laid out
				// directly beside them.
				if _, err := os.Lstat(filepath.Join(dir, "direct")); err == nil || seen.has(msgOnce) {
					t.Fatal("got the set written once in a work directory that already had volume files")
				}

				for _, v := range f.volumes {
					got, err := os.ReadFile(filepath.Join(dir, "data", v.Name))
					if err != nil || !bytes.Equal(got, v.Data) {
						t.Fatalf("got volume %s differing from what was posted (%v)", v.Name, err)
					}
				}

				done, err := (&postproc.Assembler{Fast: e.Fast(), Log: log, Fetcher: e}).Assemble(context.Background(), job, res)
				if err != nil {
					t.Fatalf("got %v from assembly, want the release extracted", err)
				}

				f.holds(t, outcome{Files: done.Files, Tree: workTree(t, dir)})

				// No repair was needed, so no recovery volume was fetched.
				if got := int(srv.Bodies()); got != wanted-c.had {
					t.Fatalf("got %d articles fetched by the end, want %d", got, wanted-c.had)
				}
			})
		}
	}
}
