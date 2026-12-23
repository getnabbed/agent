# CLAUDE.md

Open source Go agent for Nabbed. Module `github.com/getnabbed/agent`.
Design docs live in `docs/design/`. 0003 covers sessions, credentials and
token refresh; 0005 covers the usenet pipeline (NNTP, yEnc, PAR2, extraction); 0006 the sealed
usenet sources contract with the cloud; 0007 library import (allowed roots,
naming, placement).

## Commands

```sh
make all          # lint, test, build
make test         # go test -race -cover ./...
make lint         # golangci-lint (config in .golangci.yml)
make proto        # regenerate pkg/proto from proto/ with buf
make proto-lint   # buf lint + format check
make proto-breaking # buf breaking against main on GitHub (no BSR access needed)
make proto-breaking-bsr # buf breaking against BSR main (maintainers)
make proto-push-label # push only the git-<sha12> label to the BSR (maintainers)
make proto-push   # move BSR main from an up-to-date main; CI normally does this
make vuln         # govulncheck on code paths the agent calls
make docker       # build the container image from source
make snapshot     # unsigned GoReleaser build of every release archive
make helm         # lint the Helm chart, kubeconform it, check its agent.yaml
make commit-lint  # check this branch's commit subjects (BASE=origin/main)
make changelog-preview # entries and version the unreleased commits ask for
make release-prep VERSION=X.Y.Z # changelog section, chart pin, example tags
```

Base images are pinned by digest in literal `FROM` lines (Dependabot updates
them); GitHub Actions are pinned by commit SHA. Keep it that way.

Dependabot PRs auto-merge once the required checks pass
(`.github/workflows/dependabot-auto-merge.yml`), except major versions and
a new Go minor in the golang image. Dependabot never bumps the `go` line in
`go.mod`, so standard library vulnerabilities need a manual bump. Move it
together with the `golang` image in `Dockerfile`: the image build uses
`GOTOOLCHAIN=local`, so a `go` line newer than the image breaks it. On pull requests the `Vulnerabilities` check fails only on findings
the change adds (`.github/scripts/vuln-diff.sh`). Pushes to main and the
nightly run fail on any.

Generated code in `pkg/proto/` is committed and never edited by hand. Change
`proto/` and run `make proto`.

The wire contract is published to the Buf Schema Registry as
`buf.build/nabbed/agent` (private), and the cloud generates its code from
there, pinning a `git-<sha12>` label (the first 12 characters of the agent
commit). After changing `proto/`: run `make proto proto-lint proto-breaking`
and commit. None of that needs BSR access, and CI runs the same checks on
every PR. Never make a breaking change in `v2`.

Publishing is CI's job, in `.github/workflows/proto-publish.yml`:

- On merge: when `proto/`, `buf.yaml` or `buf.lock` changes on main, CI
  checks the contract and pushes labels `main` and `git-<sha12>`. Only main
  ever moves `main`. Its token lives in the `buf` environment, which only
  main can use.
- Before merge: if the cloud needs a contract change before the agent PR
  merges, push the branch and run `make proto-push-label`. It pushes only
  `git-<sha12>`. Tell the cloud that label, then move the cloud to the merge
  commit's label once the agent PR merges.
- Catch-up: if BSR `main` is behind main (a failed run, a push too large for
  path filters, or a merge before this workflow existed), run the workflow
  on main: `gh workflow run proto-publish.yml --repo getnabbed/agent --ref main`.

`make proto-push` is the manual fallback. It refuses to run anywhere but a
clean main that matches getnabbed/agent main.

## Commits, changelog and releases

CONTRIBUTING.md ("Commit messages", "Releasing") is the full description.
What to keep to:

- Every commit subject and every pull request title is a Conventional
  Commit: `type(scope): description`, with type one of `feat`, `fix`,
  `perf`, `revert`, `build`, `docs`, `test`, `ci`, `refactor`, `chore` and
  scope the package or area (`usenet`, `par2`, `helm`, ...). The `Commits`
  check fails otherwise. Pull requests merge with merge commits, so every
  commit lands on main and every `feat`, `fix`, `perf` and `build` commit
  becomes a changelog entry: write those descriptions for someone who
  runs the agent, and use `test`, `refactor` or `chore` for the rest.
- A breaking change has `!` before the colon and a `BREAKING CHANGE:`
  footer that says what to do.
- A change that only takes effect with a name in `usenet.fast` on has the
  footer `Fast-path: <name>`.
- `CHANGELOG.md` is written by `make release-prep VERSION=X.Y.Z` in a
  release pull request (`chore(release): X.Y.Z`), not edited in feature
  pull requests. The section for 0.3.0 is hand-written and marked so.
- Never create or push a `v*` or `chart/v*` tag, and never create a GitHub
  release. The owner pushes the tag and approves the `release`
  environment; the Release workflow takes the notes from `CHANGELOG.md`.
- In `.goreleaser.yaml`, never set `changelog.disable: true`: GoReleaser
  then drops the notes passed with `--release-notes` too.

## Go style guide

### Separate blocks of work with blank lines

A function body is a sequence of steps. Each step is a statement plus the
code that handles its result, usually the error check. Put one blank line
between steps, and one before the final `return`.

```go
func openLocked(e *env) (*credstore.Store, *lock.Lock, error) {
	store, err := credstore.Open(e.dataDir, e.log)
	if err != nil {
		return nil, nil, err
	}

	l, err := lock.Acquire(store.Dir())
	if errors.Is(err, lock.ErrLocked) {
		return nil, nil, fmt.Errorf("%w (%s); stop the running agent first", err, store.Dir())
	}
	if err != nil {
		return nil, nil, err
	}

	return store, l, nil
}
```

Rules:

- A call and its error handling are one block. No blank line between
  `x, err := f()` and `if err != nil`.
- Checks on the same result stay together, as with `errors.Is` followed by
  `err != nil` above.
- Put a blank line after a closing `}` when the next statement starts a
  new step.
- Put a blank line before the final `return` of a function with more than
  one step.
- Keep tightly coupled statements together: a lock, its critical section
  and its unlock. Short assignments that build one value, such as
  `tr := ...; tr.TLSClientConfig = cfg`, also stay together.
- One-line functions and single-step functions need no blank lines.
- The same applies inside loop bodies, `case` bodies and closures.

### Errors

- Wrap with context using `%w`: `fmt.Errorf("persist refresh intent: %w", err)`.
  Use `%w: %w` when both a sentinel and the cause matter.
- Compare with `errors.Is` and `errors.As`, never `==`.
- Sentinel errors are exported `var ErrX = errors.New("...")` with lowercase
  messages and no trailing punctuation.
- Ignore errors only explicitly: `_ = f.Close()`, or
  `defer func() { _ = l.Release() }()`.

### Logging

- Use `log/slog` with structured key/value attributes, never `fmt.Printf`
  for diagnostics. Messages are lowercase phrases.
- Never log secrets. Types holding secrets implement `slog.LogValuer` and
  redact, as `credstore.Credentials` does.
- Prefer a `*slog.Logger` passed in, falling back to `slog.Default()`.

### Packages and layout

- `cmd/agent` holds only `main`. Behaviour lives in `internal/...`.
  Generated protobuf lives in `pkg/proto/...`, imported as
  `pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"`.
- No cgo. The binary must cross-compile with `CGO_ENABLED=0` for Linux,
  macOS and Windows. Use `golang.org/x/sys` for platform APIs, and split
  platform code with `_unix.go` and `_windows.go` build-tagged files.
- Imports go in three groups: stdlib, third party, then
  `github.com/getnabbed/agent` (enforced by goimports `local-prefixes`).
- Every package has a package doc comment, and every exported identifier
  has a doc comment that starts with its name.

### Concurrency

- Exactly one goroutine calls `Send` on a gRPC stream.
- Every goroutine has a clear owner and a way to stop, through context
  cancellation. Cancel before you `wg.Wait()`.
- Do not use timers for wall-clock deadlines such as token expiry. Go's
  monotonic clock pauses during sleep on Linux and macOS. Check
  `time.Now()` at the point of use.

### Tests

- Use the standard `testing` package with no assertion libraries. Fail with
  `t.Fatalf("got X = %v, want %v", ...)`.
- Prefer in-memory fakes, such as `httptest` and `bufconn`, over mocks.
- Run the race detector: `make test` does this.
