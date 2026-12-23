# Contributing

Thanks for your interest in contributing to `agent`.

## Getting started

1. Fork and clone the repository.
2. Install Go 1.27.3 or newer and [golangci-lint](https://golangci-lint.run/).
3. Run `make all` to lint, test and build.

## Making changes

- Open an issue first for anything beyond a small fix so the approach can be
  discussed before you invest significant time.
- Keep pull requests focused. Separate unrelated changes into separate PRs.
- Add or update tests for any behaviour you change.
- Run `make fmt` and `make lint` before pushing. CI runs the same checks.
- Write commit subjects and the pull request title as described under
  "Commit messages" below (for example `feat(cli): add run command`).

## Commit messages

Commit subjects follow [Conventional Commits](https://www.conventionalcommits.org/).
The changelog and the next version number are worked out from them, so the
subject says what kind of change the commit is:

```
type(scope): description
```

| Type | Use it for | In the changelog | Version, before 1.0 |
|---|---|---|---|
| `feat` | Something the agent, its image or the chart can now do; a new setting | Added | minor |
| `fix` | Wrong behaviour put right | Fixed | patch |
| `perf` | The same result, faster or with less memory | Faster | patch |
| `revert` | Undoing an earlier commit | Reverted | patch |
| `build` | What the binary and the image are built from: the Go version, modules, the Dockerfiles, GoReleaser | Build and dependencies | patch |
| `docs`, `test`, `ci`, `refactor`, `chore` | Changes nobody running the agent can notice | Not listed | none |

`feat`, `fix` and `perf` are about what ships. A new CI job is `ci`, a
tool under `bench/` or a faster test is `test`, a change to the Makefile or
to these scripts is `chore`.

**Scope** is optional and names the package or area in lower case, as the
subjects in this repository always have: `usenet`, `par2`, `rardecode`,
`library`, `torrent`, `config`, `cli`, `helm`, `proto`, `bench`, `deps`.
Two areas are joined with a comma and no space: `feat(postproc,cli): ...`.
A `feat`, `fix` or `perf` with the scope `helm` is listed under "Helm
chart", because the chart is released on its own.

**Description**: imperative or a plain statement, lower case first word
unless it is a name, no full stop. Write it for the person running the
agent when the type is one the changelog lists: it becomes the entry.

**Breaking changes** put `!` before the colon and say what to do in a
`BREAKING CHANGE:` footer. That text opens the release's section.

```
feat(config)!: rename usenet.fast to usenet.paths

BREAKING CHANGE: usenet.fast is now usenet.paths. Rename the key in
agent.yaml. NABBED_USENET_FAST is still read.
```

Breaking means: a setting, flag or environment variable removed, renamed
or given another meaning or default; files a released agent left on disk
that the new one cannot carry on from; behaviour a host owner relies on
that goes away. Before 1.0 a breaking change moves the minor version,
after it the major. The wire contract is never broken (see below) and is
not versioned by these commits.

**Fast paths.** A change that only takes effect with a name in
`usenet.fast` on says so in a `Fast-path:` footer, and is listed under
"Fast paths (experimental)" instead of Added, Fixed or Faster. Leave the
footer out when the change also reaches an agent with no fast path on.

```
perf(rardecode): copy matches a word at a time

Fast-path: rar-fast
```

**Reverts** keep the subject `git revert` writes (`Revert "..."`), or read
`revert: <the subject reverted>`.

**Dependencies.** Dependabot writes `build(deps): bump ...` for Go modules
and base images and `ci(deps): bump ...` for Actions
(`.github/dependabot.yml`).

What is checked, by the `Commits` workflow on every pull request
(`.github/scripts/commit-lint.sh`, or `make commit-lint` locally):

- The pull request title.
- The subject of every commit the pull request adds. Pull requests are
  merged with merge commits, so each of those commits lands on `main` and
  each is a possible changelog entry. Merge commits themselves are not
  checked and never listed.
- `fixup!` and `squash!` commits fail: squash them first.
- Commits written before the convention (24 December 2026) pass as they
  are.

When a pull request has several commits, give `feat`, `fix` or `perf` only
to those a user should read about. A commit that corrects another commit
of the same pull request is not a `fix` for anyone: squash it, or make it
a `refactor` or `test`.

## Releasing (maintainers)

`CHANGELOG.md` has one section per release, and the GitHub release carries
that section. The section is written in a pull request before the tag
exists, so the notes are reviewed like any other change.

1. See what is waiting: `make changelog-preview` prints the entries for the
   commits since the last release and the version they ask for. It counts
   from the newest `vX.Y.Z` tag your clone has, so `git fetch --tags`
   first.
2. On a branch from `main`, run `make release-prep VERSION=X.Y.Z`. It
   writes the section with
   [git-cliff](https://git-cliff.org/) (`cliff.toml`), and for a final
   version also sets the chart's `appVersion`, bumps the chart version and
   moves the image tag in the README and Compose examples. Read the
   section and reword what a user would not follow. Commit as
   `chore(release): X.Y.Z`, open the pull request, merge it.
3. Tag the merge commit. Only the repository owner can push `v*` tags:

   ```sh
   git tag -a vX.Y.Z -m "Nabbed agent X.Y.Z" <merge commit>
   git push origin vX.Y.Z
   ```

   The `Release` workflow waits for approval in the `release`
   environment, reads the notes from `CHANGELOG.md`
   (`make release-notes VERSION=X.Y.Z` prints them) and stops before
   building anything if the section is missing or still says Unreleased.
4. When the release is published, tag the chart that pins it
   (`chart/vA.B.C`, see the chart's README).

A release candidate is the same with `VERSION=X.Y.Z-rc.1`: it writes or
refreshes the section for X.Y.Z, headed "Unreleased", and leaves the chart
and the examples alone. Its GitHub release carries the section as it
stands. The final `make release-prep VERSION=X.Y.Z` dates the section.

Running `make release-prep` again rewrites the section from the commits,
so edit it after the last run. A section that holds the line
`<!-- changelog: hand-written -->` is never rewritten; only its date is
set. The section for 0.3.0 is one of those.

## Changing the wire contract

The agent talks to the Nabbed cloud over the gRPC contract in `proto/`. If
your change touches it:

1. Install [buf](https://buf.build/docs/cli/installation/). CI uses 1.75.0.
2. Run `make proto` to regenerate `pkg/proto`, and commit the result with
   your change. Never edit `pkg/proto` by hand.
3. Run `make proto-lint proto-breaking`. The breaking check compares your
   change with `main` on GitHub, so it needs no Buf account or token.
4. Keep changes backwards compatible: add fields, messages and enum values,
   and never remove, rename, renumber or retype existing ones. The
   breaking check catches these.

CI runs the same checks on your pull request. You never need access to the
Buf Schema Registry: the contract is published from `main` after your
change merges.

### Publishing (maintainers)

- Merging a change to `proto/` publishes it. The Proto publish workflow
  pushes labels `main` and `git-<sha12>` to `buf.build/nabbed/agent`.
- If the cloud needs a contract before the agent PR merges, push the branch
  to this repository and run `make proto-push-label`. It pushes only the
  `git-<sha12>` label and never moves `main`.
- If BSR `main` falls behind `main`, run the Proto publish workflow on
  `main` from the Actions tab, or run
  `gh workflow run proto-publish.yml --repo getnabbed/agent --ref main`.
- `make proto-push` is the manual fallback. It refuses to run anywhere but a
  clean `main` that matches this repository's `main`.

## Code that depends on the processor

The agent runs on 64-bit and 32-bit processors, and some of its Usenet code
has a faster version for particular ones. Besides the tests on Linux, macOS
and Windows, CI (`.github/workflows/ci.yml`) therefore runs:

- `Test (ubuntu-24.04-arm)`: the whole suite on arm64, with the race
  detector.
- `Test (linux/386)` and `Test (linux/arm v7, qemu)`: 32-bit, where `int`
  is 32 bits. To do the same: `GOARCH=386 go test ./...`, and with
  `qemu-user-static` installed
  `GOARCH=arm GOARM=7 go test -exec qemu-arm-static ./internal/par2/...`.
- `Kernels`: the tests of a package once per kernel the runner's processor
  has, forced through the package's environment variable
  (`.github/scripts/test-kernels.sh`). A package takes part by having a
  test named `TestKernelNames` that prints
  `nabbed-kernels: VARIABLE name name ...`; the script explains the line.
- `Fuzz`, nightly: every fuzz target for two minutes
  (`.github/scripts/fuzz.sh`). A new `FuzzXxx` function needs nothing else.
  A failure leaves its inputs in the run's `fuzz-findings` artifact.

The Linux jobs install `par2` and `unrar`, so tests that compare the agent
with them run there and skip elsewhere.

## Reporting bugs

Open a GitHub issue with the output of `agent version`, the exact command you
ran, what you expected, and what happened instead.

## Security issues

Please do not open public issues for security vulnerabilities. See
[SECURITY.md](SECURITY.md).

## Code of conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md).
