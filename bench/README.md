# bench: the usenet speed rig

Test tooling for one question: how long does a program take to turn an NZB
into the finished file, on this machine, against a local news server?

The rig makes releases shaped like real posts, serves them over NNTP, runs
a program on them and checks the output byte for byte. It measures the
agent's own pipeline, and SABnzbd and NZBGet through driver scripts.

Nothing here is part of the agent. The agent binary imports none of it.

**Results depend on the machine.** CPU, disk, memory, what else is running
and the state of the page cache all move the numbers. Compare programs
only on one machine, with the same release, connection count and server
settings, and state the machine with every number. Generated releases are
for measuring and for finding bugs; they are not a guarantee about real
posts.

## What is in it

| Path | What it is |
|---|---|
| `cmd/benchgen` | Generates one release: payload, RAR set, PAR2 set, articles, NZB, expected output |
| `cmd/benchnntp` | NNTP server for every release under a directory |
| `cmd/benchrun` | Runs one program on one release and reports time, CPU, memory and byte-identity |
| `cmd/benchagent` | The agent's pipeline, headless, on one NZB. `benchrun` starts it as a child process |
| `agentrun` | The harness behind `benchagent` |
| `gen`, `articles`, `nntpd`, `rawclient` | Generator, article store, server, and a client that only fetches and discards |
| `build-benchagent.sh` | Builds `benchagent` against another checkout's agent code |

## Requirements

- Go, as for the agent.
- To generate releases only: `rar` and `par2` (par2cmdline).
  `apt-get install -y rar par2` on Debian or Ubuntu (`rar` is in the
  non-free or multiverse section).

`rar` is trialware from RARLAB. The rig runs it only to make test data,
because it is the tool posters use and its volumes are what clients meet
in the wild. Nothing from it is linked into or shipped with the agent, and
serving and running releases needs neither program.

## Quick start

```sh
# 1. Generate (about 1.5 minutes for 1 GiB; par2 is the slow part).
go run ./bench/cmd/benchgen -out /tmp/releases -name clean-1g -kind clean -size 1GiB -seed 1

# 2. Serve.
go run ./bench/cmd/benchnntp -dir /tmp/releases -addr 127.0.0.1:1190 -user bench -pass bench -max-conns 50

# 3. Run the agent's pipeline on it, three times.
go run ./bench/cmd/benchrun -release /tmp/releases/clean-1g -program agent -conns 20 -runs 3
```

`benchrun -serve` starts its own server for the release on a free port (a
child process), so step 2 can be skipped:
`benchrun -release ... -program agent -serve -rtt 20ms`.

## benchgen

```
benchgen -out DIR -name NAME -kind clean|repair|obfuscated -size 1GiB -seed N [-plain] [-slice-bytes N]
```

writes `DIR/NAME/`:

| File | Contents |
|---|---|
| `NAME.nzb` | Every file and segment; segment `bytes` is the encoded article body size |
| `articles.pack`, `articles.idx` | Every article in wire form, and message-id → offset |
| `expected/NAME.mkv` | The payload as it should come out |
| `expected.sha256` | Its SHA-256, in `sha256sum` format |
| `release.json` | How the release was made: sizes, posted names, withheld articles |

How a release is made:

1. **Payload.** `NAME.mkv`, a ChaCha8 stream keyed by the seed. It does not
   compress, like video.
2. **RAR.** `rar a -m0 -v<size>b`: store mode, multi-volume
   (`NAME.part01.rar`, ...), 100 MiB volumes by default (`-volume-size`).
   RAR 7 writes the RAR5 format.

   With `-method 1` to `-method 5` the set is compressed instead, and the
   payload is mixed data that packs to a little over half: stretches of
   random bytes, low-entropy bytes, text, tables and repeats of earlier
   stretches. `-dict 32m` sets the dictionary, and `-rar4` with
   `-rar /path/to/rar624` writes the RAR 4 format, which RAR 7 cannot.
   A compressed set cannot be written once into its files, so it takes
   the ordinary path: download, verify, extract.
3. **PAR2.** `par2 create -s<article size> -r8`: 8% recovery (`-recovery`),
   an index file plus volumes of 1, 2, 4, ... blocks. One block per
   article, so a missing article costs one block. Larger sets use a
   multiple of the article size to stay under the format's 32,768 blocks.
4. **Articles.** Each file is cut into parts of 716,800 bytes
   (`-article-bytes`), which is 5,600 lines of 128 characters (`-line`),
   and yEnc-encoded: `=ybegin part= total= line= size= name=`,
   `=ypart begin= end=`, data, `=yend size= part= pcrc32=`. A file that
   fits in one article is single-part (`=yend size= crc32=`). NUL, CR, LF
   and `=` are escaped everywhere, TAB and SPACE at the start and end of a
   line. A dot at the start of a line is left to NNTP dot-stuffing, so
   clients see doubled dots on the wire; `-escape-leading-dot` writes `=n`
   instead, as Nyuu does. Headers: `Path`, `From`, `Newsgroups`,
   `Subject` (`NAME [03/19] - "file" yEnc (7/147)`), `Date`, `Message-ID`,
   `Bytes`, `Lines`.

Kinds:

- `clean`: nothing missing.
- `repair`: about 2% (`-drop`) of the RAR volumes' articles are named in
  the NZB but not stored, so the server answers 430. They are taken from
  the volumes in turn, and never more than half the recovery blocks, so
  repair has to run and can succeed.
- `obfuscated`: every RAR volume is posted under 32 random hex digits with
  no extension, and subjects carry no release name. The PAR2 set was made
  from the real names, so it is the only place they survive. The PAR2
  files keep `.par2` and `.volNNN+NN.par2` after a shared hex stem.
  With `-obfuscate-par2` they too become bare hex names, as fully
  obfuscated posts are; a client then has to find the PAR2 files by their
  contents.

Two flags change the shape of any kind:

- `-plain` posts the payload as the one file it is, with a PAR2 set and no
  RAR set around it, as many posts are made today. The file the client
  downloads is the finished file.
- `-slice-bytes N` sets the PAR2 block size. By default it is the article
  size, so a missing article costs one block. Posts are also made with
  blocks of two articles, of half an article, and of sizes that are no
  multiple of the article size either way: every missing article then
  damages each block it reaches into, usually two. A `repair` release
  withholds fewer articles accordingly, so that repair can still succeed.

The same name, seed and flags give the same NZB and articles (a test
checks this), with the same versions of rar and par2.

## benchnntp

```
benchnntp -dir DIR -addr 127.0.0.1:1190 -user bench -pass bench -max-conns 50 [-rtt 20ms] [-tls-addr 127.0.0.1:1563]
```

- Serves every release under `DIR`, and picks up new or regenerated ones
  within two seconds.
- Commands: `CAPABILITIES`, `MODE READER`, `AUTHINFO USER`/`PASS`,
  `GROUP`, `STAT`, `HEAD`, `BODY` and `ARTICLE` by `<message-id>`, `DATE`,
  `HELP`, `QUIT`. 430 for an article it does not have, 480 before
  authentication, 481 for a wrong password, 412 for article numbers.
- Pipelined commands are answered in order.
- More than `-max-conns` connections are refused with
  `502 Too many connections`.
- `-rtt` delays each reply until that long after its command arrived, to
  imitate a distant server. The delay is per command, not per byte, and
  each command of a pipelined batch waits from its own arrival, so a batch
  is answered one delay after it was sent. The greeting is delayed too.
  The TCP and TLS handshakes are not.
- `-tls-addr` adds a TLS listener with a new self-signed certificate for
  `localhost`, `127.0.0.1` and `::1`; `-tls-cert-out` writes it as PEM.
- `-stats 30s` logs counters while they change.

The server is not the bottleneck. Articles are stored dot-stuffed and
mapped into memory, so a reply is one `writev` of a status line and a slice
of the page cache. `benchrun -program raw` shows the ceiling on a machine:
a client that fetches every article over N connections and discards it.
On the 4-vCPU container the rig was built on, under load from other work,
that was about 4,000 to 5,600 MB/s on the wire over 20 plain connections
and about 1,900 MB/s over TLS, against about 60 to 80 MB/s for the agent
it was built to measure.

## benchrun

```
benchrun -release DIR/NAME -program agent|sabnzbd|nzbget|raw -conns 20 [-runs 3] [-serve [-rtt 20ms]] [-json results.jsonl]
```

One line per run, and the agent's stages under it:

```
agent clean-1g run 1: wall 13.15s  cpu 17.07s  peak rss 89 MiB  82 MB/s  output IDENTICAL
  stages: queue 0.00s fetch_nzb 0.00s download 9.23s verify 2.90s extract 0.75s cleanup 0.25s place 0.00s
```

- **wall**: from the NZB being handed over to the finished file being in
  place. Program start-up is not counted; `process_seconds` in the JSON
  has the whole life of the child.
- **cpu**: user plus system time of the child process and the children it
  waited for.
- **peak rss**: the program's largest resident set. For the agent it is
  the kernel's high-water mark read by `benchagent` itself. For the driver
  scripts it is what `wait` reports, which on Linux is never less than
  `benchrun`'s own memory when the child started (about 15 MiB).
- **output**: `IDENTICAL` when every file in `expected.sha256` is found in
  the output directory with the same size and SHA-256. Names are not
  compared, since programs name their output differently.
- The exit status is 1 when a run fails or its output differs.

Useful flags: `-tls` (connect with TLS; the self-signed certificate is
accepted), `-dest DIR` (where finished files go; put it on another file
system to measure a cross-disk import), `-keep` (keep the scratch
directory), `-label TEXT` (copied into the JSON), `-agent-log info`.

### `-program agent`

`benchagent` wires the agent's production types the way `internal/cli`
does: the state store, the usenet engine, the download manager and its
state machine, the PAR2 and extraction assembler, and the library
importer. Three things stand in for the control plane:

- the NZB comes from a file through the manager's `PayloadFetcher`
  (size and SHA-256 are still checked);
- the provider comes from a `NABBED_NNTP`-style URL, parsed by the agent's
  own `ParseProviderList`;
- `StartDownload`, the library root and the import policy are applied
  directly instead of arriving as commands.

The outbox is read as the link to the cloud would read it, and the run
ends at the `DONE` update.

**Credentials over plaintext.** The agent refuses to send credentials over
`nntp://` except to a loopback host, and the rig uses exactly that
exception: `nntp://bench:bench@127.0.0.1:PORT`. This is the fair
comparison, since SABnzbd and NZBGet are also run without TLS. With
`-tls`, the provider is `nntps://` and the server's self-signed
certificate is accepted through `Provider.TLSConfig`, the field the
agent's own tests use; no production switch turns verification off.

**Stages** come from the pipeline itself: the download's state changes in
the outbox (`fetch_nzb`, `download`, the assembling state, `place`) and,
inside assembling, the assembler's own log lines (`verify` ends at "par2
verification passed" or "failed", `repair_fetch` runs until "repairing
with par2", `repair` until "par2 repair finished", `extract` until the
last "extracted archive", `cleanup` until importing starts). They add up
to the wall time.

**Profiles.** `-cpuprofile FILE` writes a CPU profile of the run
(`go tool pprof -top benchagent FILE`).

**Measuring another checkout.** `benchagent` contains the agent code of
the checkout it was built in. To measure a branch that does not have
`bench/`:

```sh
bench/build-benchagent.sh /path/to/other/checkout /tmp/benchagent-other
go run ./bench/cmd/benchrun -release DIR/NAME -agent-bin /tmp/benchagent-other -label other
```

The other checkout is not changed.

### `-program sabnzbd` and `-program nzbget`

`benchrun` does not install or configure these. It calls a driver script
from `-rivals-dir` (or `BENCH_RIVALS_DIR`):

```
run_sabnzbd.sh NZB HOST PORT USER PASS CONNECTIONS OUTDIR
run_nzbget.sh  NZB HOST PORT USER PASS CONNECTIONS OUTDIR
```

The script hands the NZB to the program, waits until the finished files
are in `OUTDIR`, and reports on its standard output in one of two ways:

- a last line of JSON with `wall_seconds`, and optionally `cpu_seconds`,
  `peak_rss_mb`, `version` and `status`; or
- the wall seconds as the last number printed.

`benchrun` takes that wall time and checks `OUTDIR` against
`expected.sha256` itself. CPU time and memory are the script's figures
when it gives them. Otherwise they cover only processes the script waited
for, so a program left running as a daemon shows none. With `-tls` the
script is run with `NNTP_TLS=1` in its environment.

Where "finished" is differs between programs and must be stated with any
comparison: the agent's clock stops when the file is in the library root,
the others' when the file is in their own completed folder.

### `-program raw`

Fetches every article with `BODY` and discards it. `-pipeline N` sends N
commands before reading replies. Nothing is decoded or checked.

## Limits

- Loopback has no loss, no congestion and no bandwidth limit. `-rtt`
  models latency only.
- The agent's library root defaults to the same file system as its
  download directory, so import is a rename. Use `-dest` for the copy
  path.
- Each run starts from an empty scratch directory, but the kernel's page
  cache is left alone: the server's pack file stays cached, and so may
  blocks of earlier runs.
- One provider, one download at a time.
- The article shape is one common shape, not a survey of posters.
