# Changelog

What changed in each release of the Nabbed agent, written for the people
who run it. The newest release is first. Each GitHub release carries the
same text as its section here.

Versions follow [Semantic Versioning](https://semver.org/). Until 1.0.0 a
minor release (0.3.0 to 0.4.0) may change or remove something; when it
does, the section starts with what to do about it. A patch release only
fixes.

The Helm chart has its own versions (`chart/vX.Y.Z` tags and releases);
its [README](helm/nabbed-agent/README.md) says how they relate to the
agent's. The wire contract in `proto/` is versioned on its own as well.

From 0.3.0 on, the entries of a section are written from commit subjects
by `make changelog`; `CONTRIBUTING.md` describes the convention. Sections
up to and including 0.3.0 were written by hand.

<!-- changelog: new sections go below this line -->

## [0.3.0] - Unreleased

<!-- changelog: hand-written -->

The usenet download path was reworked for speed. The faster ways of
downloading, verifying, extracting and importing are in this release, but
they are **experimental and off by default**: you turn them on by name
with the new `usenet.fast` setting. Part of the rework has no switch and
applies to everyone; it is listed under "Changed for everyone".

### What to check when upgrading

- Upgrading needs no steps. Downloads in progress carry on, with the fast
  paths off or on.
- With no fast path on, the agent is still not 0.2.2 throughout. See
  "Changed for everyone" below.
- Going back to an older version needs a step first, and only if
  `write-once` was on: set `usenet.fast` to `none` (or take `write-once`
  out of it), restart, let the downloads in progress finish, then install
  the older version. If you skip that, the older version fails those
  downloads as incomplete. It does not place a wrong file.
- With `rar-fast` on, a RAR 5 file that carries a BLAKE2sp hash
  (`rar -htb`) is now checked against it, and is refused if it does not
  match. Before, nothing was checked for such a file.
- Release archives now hold a `NOTICE` file beside `LICENSE`, with the
  licence of the RAR decoder the agent's own decoder derives from.

### Added

- **`usenet.fast`**, also `NABBED_USENET_FAST` and `--usenet-fast`: a list
  of fast path names, or `all`, or `none`. The default is none. An unknown
  name stops the agent with the list of valid ones. `agent config` prints
  what is on, and the agent logs it when it starts.
- Each download reports the fast paths it took, and any it gave up with
  the reason, as a `fast.paths` note on its timeline in the web app.
- `pipeline=N` in a local provider URL sets how many requests are sent
  ahead on that provider's connections, whatever `usenet.fast` says.
  `pipeline=1` turns it off for that provider.
- `NABBED_YENC` and `NABBED_PAR2` name the kernel to use (`portable`,
  `scalar`, `avx2`, ...), for diagnosis.

### Fast paths (experimental, off unless named in `usenet.fast`)

| Name | What it turns on | Without it |
|---|---|---|
| `yenc` | Articles are decoded by a vector kernel (AVX2, SSE4, NEON), or a word at a time where the processor has none | A byte at a time |
| `par2` | PAR2 verify and repair use vector kernels, several MD5 lanes and every core | The scalar loop, one MD5 stream, one core |
| `pipelining` | Up to 8 article requests in flight per connection | One request per connection at a time |
| `hash-while-writing` | Files are hashed against the PAR2 set while they are written, so verification does not read them again | Verification reads every file |
| `write-once` | A stored RAR set is written straight into the files it holds. Turns `hash-while-writing` on | Volumes are written, then extracted |
| `early-extract` | A compressed RAR set is extracted while it downloads | Extraction starts after verification |
| `rar-fast` | Compressed RAR files are decoded by the agent's own, faster decoder | The upstream decoder |
| `import` | A copy into the library uses clone, `copy_file_range` or `sendfile` where the file systems allow | A plain read and write loop |
| `stop-early` | A release is stopped once its damaged PAR2 blocks outnumber its recovery blocks | Only the count of missing bytes stops it |

Each vector kernel is checked against the plain code when the agent
starts. One that gives a wrong answer is logged as an error and not used.

### Changed for everyone

These have no switch, because they are corrections or because the code
they replace is gone.

- Articles are read and decoded in one pass. The limits are the ones
  0.2.2 had: a line over 65,536 bytes ends the connection, and an article
  over 24 MiB or a part over 16 MiB is refused.
- Article requests are scheduled per provider, and what a failed
  connection still owed is asked for again first.
- A connection keeps its place under the provider's limit until the
  provider has closed its end. Before, the agent could briefly go over an
  account's connection limit, be refused, and then use a lower limit for
  good.
- PAR2 verification reads each file once. Before, it read a file once for
  the file's hash and again for the hashes of its slices. Repair works in
  batches and stays within the same memory bound (256 MiB by default).
- PAR2 files are recognised by their content, so recovery files with
  obfuscated names are found and used.
- On Linux the kernel is asked to start writing downloaded data to disk
  early, instead of when the file is synced.

### Fixed

- **torrent:** a download is finished only once storage has every piece.
  Before, a download could be reported finished and handed to the importer
  while its last chunks were unwritten and its last pieces unverified.
- **par2:** on 32-bit builds (the `linux/arm/v7` image and archive), a
  PAR2 index that claims an absurd number of slices is refused, as it
  already was on 64-bit builds.
- **rar-fast:** three kinds of valid archive that the decoder refused
  (`invalid filter`, `too many filters`) or misread (a wrong checksum) now
  extract. File names that rar could not convert to Unicode are returned
  as their bytes when those are UTF-8, as `unrar` does.

### Build and dependencies

- Built with Go 1.27.5 (0.2.2: 1.27.3). This fixes standard library
  vulnerabilities in code the agent calls: GO-2026-6859 in `net/http`, and
  six later advisories reached through `net/http` and `mime/multipart`.
- `go.opentelemetry.io/otel/trace` 1.48.0 (fixes GO-2026-6974),
  `github.com/pion/dtls/v3` 3.1.16, and the routine dependency updates.

### Testing

- CI now also runs the tests on arm64, on 32-bit (386, and ARMv7 under
  emulation), once for every vector kernel the runner's processor has, and
  with the fast paths on. Every fuzz target runs nightly.
- `bench/` holds a rig that times the agent, SABnzbd and NZBGet on a
  generated release against a local news server. It is not part of the
  agent binary.

## [0.2.2](https://github.com/getnabbed/agent/compare/v0.2.1...v0.2.2) - 2026-11-10

- Dependency updates, with fixes for the vulnerabilities that were
  reachable from the agent's code.

## [0.2.1](https://github.com/getnabbed/agent/compare/v0.2.0...v0.2.1) - 2026-11-03

- Download progress is reported about three times a second (every
  333 ms), all downloads in one message, with the speed measured over a
  moving window.

## [0.2.0](https://github.com/getnabbed/agent/compare/v0.1.0...v0.2.0) - 2026-10-31

- The agent reports notices to the web app: low free space, a usenet
  provider that allows fewer connections than configured, and library
  problems. A notice is sent when its state changes.
- Each download update says what each stage did and carries the transfer
  totals.
- A usenet download stops once PAR2 can no longer repair it.
- Archive volumes are found by number, and raw split files are joined.
- Pairing starts over when the device code is rejected.
- Library import, archive handling and the LAN guard are hardened.
- Logs name a usenet provider by its fields, never by the whole provider
  value.
- Images and charts are published under `getnabbed`. Every merge to `main`
  publishes a dev image.

## [0.1.0](https://github.com/getnabbed/agent/releases/tag/v0.1.0) - 2026-10-29

- First release.
