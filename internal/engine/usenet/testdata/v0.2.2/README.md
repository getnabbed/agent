# Work directories left by v0.2.2

`partway/` and `downloaded/` are the work directory of one download as the
usenet engine of the v0.2.2 release left it: its NZB, its checkpoint
(`.nabbed-usenet.json`) and the files under `data/`. `upgrade_test.go`
copies each, hands it to today's engine with every fast path off and with
all of them on, and wants the download finished and extracted correctly.

- `partway/`: the download was cancelled, as the agent is when it is
  stopped, after 11 of its 29 articles: two volumes whole and the first
  article of the third.
- `downloaded/`: the download had ended and assembly had not begun.

The release is the stored RAR set `one-file-rar700-rar5` from
`internal/postproc/rarmap/testdata/sets` (four volumes, 3.3 kB) with a
PAR2 set of six recovery slices from `par2test`, posted in articles of 200
bytes: what `loadFixture("one-file-rar700-rar5").post(postOptions{recovery: 6})`
gives in this package's tests. The test posts the same release again and
fails, pointing here, if its NZB is no longer the one in these directories.

## How they were made

With the code of the tag, not today's:

1. `git worktree add --detach /tmp/v022 v0.2.2`
2. The release's seven files were written to a directory by a throwaway
   test in today's tree (the `post` call above, each `Posted` to a file).
3. In `/tmp/v022/internal/engine/usenet`, a throwaway test posted those
   files to that tag's `fakeNNTP` in articles of 200 bytes with message
   ids `<name>-<part>@test` (as `buildJob` there does, files in the order
   above), wrote the NZB to `payload.nzb` in an empty directory and ran
   `Engine.Download` on it with one connection: once cancelling the
   context when the server had served 11 articles, once to the end.
4. The two directories were copied here unchanged. The worktree and the
   throwaway tests were removed.

To make them again after the release above changes, repeat the steps.
Nothing here is read by the agent.
