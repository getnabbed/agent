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
| `pi.sh` | The whole comparison on one machine, written for a Raspberry Pi: builds, installs SABnzbd and NZBGet beside the rig, generates, runs, writes one results file |
| `pimodel.sh` | A model of a Raspberry Pi 4 on a faster computer: the same comparison under limits |
| `rivals/` | Driver scripts that run SABnzbd and NZBGet headless on one NZB |
| `cmd/benchgen` | Generates one release: payload, RAR set, PAR2 set, articles, NZB, expected output |
| `cmd/benchnntp` | NNTP server for every release under a directory |
| `cmd/benchrun` | Runs one program on one release and reports time, CPU, memory and byte-identity |
| `cmd/benchagent` | The agent's pipeline, headless, on one NZB. `benchrun` starts it as a child process |
| `cmd/benchpi` | What `pi.sh` needs besides: the machine's description, the results file and its table |
| `cmd/benchlimit` | Runs a command with every thread held to a share of a processor, or frozen for part of the time (Linux) |
| `agentrun` | The harness behind `benchagent` |
| `gen`, `articles`, `nntpd`, `rawclient` | Generator, article store, server, and a client that only fetches and discards |
| `build-benchagent.sh` | Builds `benchagent` against another checkout's agent code |

## Requirements

- Go, as for the agent.
- Nothing else to generate, serve and run releases: `benchgen` writes the
  RAR and PAR2 sets itself.
- Optional, for releases made by the tools posters use
  (`benchgen -rar external`): `rar` and `par2` (par2cmdline).
  `apt-get install -y rar par2` on Debian or Ubuntu (`rar` is in the
  non-free or multiverse section). `rar` is trialware from RARLAB and has
  no build for ARM Linux. Nothing from it is linked into or shipped with
  the agent.
- For `-program sabnzbd` and `-program nzbget`: those programs.
  `pi.sh` installs them into its own directory.

## Quick start

```sh
# 1. Generate (about half a minute for 1 GiB; the PAR2 set is the slow part).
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
         [-rar builtin|external|PATH] [-par2 builtin|external|PATH] [-sparse-expected]
```

writes `DIR/NAME/`:

| File | Contents |
|---|---|
| `NAME.nzb` | Every file and segment; segment `bytes` is the encoded article body size |
| `articles.pack`, `articles.idx` | Every article in wire form, and message-id → offset |
| `expected/NAME.mkv` | The payload as it should come out |
| `expected.sha256` | Its SHA-256, in `sha256sum` format |
| `release.json` | How the release was made: sizes, posted names, withheld articles, and which tools made the sets |

How a release is made:

1. **Payload.** `NAME.mkv`, a ChaCha8 stream keyed by the seed. It does not
   compress, like video.
2. **RAR.** Store mode, multi-volume (`NAME.part01.rar`, ...), 100 MiB
   volumes by default (`-volume-size`), in the RAR5 format. This is what
   `rar a -m0 -v<size>b` makes, and `-rar external` runs exactly that.
   By default (`-rar builtin`) `benchgen` writes the volumes itself: the
   same headers a store-mode set needs (main, file with its CRC32 and
   split flags, end of archive), without the recovery-locator and
   quick-open records `rar` adds, which no reader needs. Tests check that
   `unrar`, the agent's extractor and its archive mapper accept them.

   With `-method 1` to `-method 5` the set is compressed instead, and the
   payload is mixed data that packs to a little over half: stretches of
   random bytes, low-entropy bytes, text, tables and repeats of earlier
   stretches. `-dict 32m` sets the dictionary, and `-rar4` with
   `-rar /path/to/rar624` writes the RAR 4 format, which RAR 7 cannot.
   The builtin writer only stores, so a compressed set needs
   `-rar external` or the path of a rar program. A compressed set cannot
   be written once into its files, so it takes the ordinary path:
   download, verify, extract.
3. **PAR2.** 8% recovery (`-recovery`), an index file plus volumes of 1,
   2, 4, ... blocks, as `par2 create -s<article size> -r8` lays them out
   (`-par2 external` runs exactly that). One block per article, so a
   missing article costs one block. Larger sets use a multiple of the
   article size to stay under the format's 32,768 blocks. By default
   `benchgen` computes the set itself, in plain Go: about 30 seconds for
   1 GiB on the machine the rig was built on, against 75 for par2cmdline.
   Tests check it byte for byte against the agent's independent test
   encoder, and that `par2 verify` and `par2 repair` accept it.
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

`-sparse-expected` leaves a hole of the right size in place of
`expected/NAME.mkv` once its checksum is recorded, which halves the disk a
release takes. `benchrun` needs only the size and `expected.sha256`.

The same name, seed and flags give the same NZB and articles (a test
checks this); with the external tools, given the same versions of rar and
par2. The built-in and the external tools do not give the same bytes as
each other: compare programs on one release, not across the two.

## benchnntp

```
benchnntp -dir DIR -addr 127.0.0.1:1190 -user bench -pass bench -max-conns 50 [-rtt 20ms] [-rate 117.5MB]
          [-tls-addr 127.0.0.1:1563] [-meta-addr 127.0.0.1:1191]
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
- `-rate` caps what the server sends, in bytes per second over all
  connections together (a token bucket with 20 ms of burst), to imitate a
  link. Gigabit Ethernet carries about 117.5 MB/s of TCP payload:
  125,000,000 bytes a second less the Ethernet, IP and TCP framing
  (1,448 payload bytes in every 1,538 on the wire).
- `-user ""` serves without authentication.
- `-meta-addr` adds an HTTP listener that serves each release's NZB, its
  `expected.sha256` and the sizes of its expected files, and nothing
  else. It is how `pi.sh --server` learns what a server on another
  machine has.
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

One line per run, and the agent's stages and fast paths under it:

```
agent clean-1g run 1: wall 13.15s  cpu 17.07s  peak rss 89 MiB  82 MB/s  output IDENTICAL
  stages: queue 0.00s fetch_nzb 0.00s download 9.23s verify 2.90s extract 0.75s cleanup 0.25s place 0.00s
  fast paths: all  yenc avx2  par2 gfni512  md5 lanes 16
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

**Fast paths.** The agent's fast paths (`usenet.fast`, see the main
README) are off by default in the agent and **on by default here**: a
benchmark measures the fast agent unless told otherwise. `-fast` takes
what `usenet.fast` takes:

```sh
benchrun -release DIR/NAME -fast none                 # the agent as it runs with no setting
benchrun -release DIR/NAME -fast yenc,pipelining      # two of them
benchrun -release DIR/NAME                            # all, the same as -fast all
```

Every result line records what was on (`fast`) and what the run decoded,
repaired and hashed with (`yenc_kernel`, `par2_kernel`, `md5_lanes`), so a
result always says what it measured. `pi.sh` and `pimodel.sh` pass
`-fast all`. `NABBED_YENC` and `NABBED_PAR2` in the environment still name
a kernel, as they do for the agent, whatever `-fast` says.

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

The other checkout is not changed. It must have the fast-path options
(`internal/fast`): this `bench/` hands them to the engine, and the script
refuses a checkout from before them.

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
  `peak_rss_mb`, `version`, `status` and `notes` (a list of strings,
  copied into the result); or
- the wall seconds as the last number printed.

`benchrun` takes that wall time and checks `OUTDIR` against
`expected.sha256` itself. CPU time and memory are the script's figures
when it gives them. Otherwise they cover only processes the script waited
for, so a program left running as a daemon shows none. With `-tls` the
script is run with `NNTP_TLS=1` in its environment.

Where "finished" is differs between programs and must be stated with any
comparison: the agent's clock stops when the file is in the library root,
the others' when the file is in their own completed folder.

#### The scripts in `rivals/`

`bench/rivals/run_sabnzbd.sh` and `run_nzbget.sh` are such scripts
(`benchrun -rivals-dir bench/rivals`). Both call `driver.py`, which needs
only Python 3. For each run it writes a new configuration under `OUTDIR`,
starts the program on a free loopback port with its state and data under
`OUTDIR`, hands it the NZB through its API, waits for its history to say
the job is done, and stops it. No installed SABnzbd or NZBGet, and no
configuration of one, is read or changed.

The clock runs from the moment the NZB is handed over until the program
reports the job finished. Start-up is outside it. CPU time and memory are
those of the program and every child it starts (unrar), sampled from
`/proc`.

Where the programs are comes from the environment, or from a file of
`VAR=value` lines named by `BENCH_RIVALS_ENV` (default `rivals/rivals.env`):

| Variable | Meaning |
|---|---|
| `SAB_PYTHON` | Python with SABnzbd's requirements: a virtual environment's `bin/python` |
| `SAB_SRC` | Directory holding `SABnzbd.py` |
| `NZBGET_BIN` | The `nzbget` executable |
| `NZBGET_SHARE` | Directory holding NZBGet's `webui/` and configuration template: where the official installer unpacks to, or `share/nzbget` of a package |
| `UNRAR_DIR` | Directory holding the `unrar` both programs are given |

Both programs get the same `unrar`. Neither calls a `par2` program:
SABnzbd verifies and repairs through its `sabctools` module, and NZBGet
links its own par2cmdline-turbo.

**Settings.** Both programs are tuned the way a user who wants speed would
tune them, and every setting that differs from the program's default is
in the `settings` field of the script's JSON line. For both: the
connection count asked for, no TLS (as for the agent), no update check.

| Program | Setting | Value | Default | Why |
|---|---|---|---|---|
| SABnzbd | `cache_limit` | 1G | a quarter of RAM, at most 1G | Generous article cache |
| SABnzbd | `direct_unpack` | 1 | set by a disk test on the first job | Unpack while downloading |
| SABnzbd | `direct_unpack_tested` | 1 | 0 | Keeps that one-off disk test out of the timed job |
| SABnzbd | `pipelining_requests` | 2 | 2 | Articles per request (`SAB_PIPELINING`) |
| NZBGet | `ArticleCache` | 1024 MB | 0 | Generous article cache |
| NZBGet | `WriteBuffer` | 1024 KB | 0 | The value its configuration file recommends |
| NZBGet | `DirectUnpack` | yes | no | Unpack while downloading |
| NZBGet | `DirectRename` | yes | no | Recommended with DirectUnpack; renames obfuscated files during download |
| NZBGet | `ParBuffer` | 512 MB | 16 | Its configuration file suggests a few hundred MB for repair speed |
| NZBGet | `OutputMode`, `WriteLog` | log, append | | Headless, one log file to follow |

On a machine with less than about 3 GB of memory these caches are too
large: lower them with `SAB_EXTRA="cache_limit=256M"` and
`NZBGET_EXTRA="ArticleCache=256,ParBuffer=128"`, and say so with the
numbers.

`FAIR_DEFAULTS=1` runs both with their defaults instead, as a fresh
install by the official route ends up: SABnzbd runs its own disk test
before the clock to decide on direct unpack, and NZBGet gets what its
Linux installer sets by machine (`NZBGET_RAW_DEFAULTS=1` skips that too).
Other switches (`SAB_EXTRA`, `NZBGET_EXTRA`, `TIMEOUT`, `KEEP_STATE`) are
described at the top of `driver.py`.

SABnzbd's notes in the result name the instruction set its decoder
chose (`sabctools 10.5.0 SIMD AVX512VL+VBMI2`, or `NEON` on ARM). NZBGet
does not log its choice. Neither program syncs finished files to disk;
the agent does.

### `-program raw`

Fetches every article with `BODY` and discards it. `-pipeline N` sends N
commands before reading replies. Nothing is decoded or checked.

## pi.sh: the comparison on a Raspberry Pi

```sh
git clone -b claude/usenet-speed https://github.com/getnabbed/agent
cd agent && ./bench/pi.sh
```

Written for a Raspberry Pi 4 on 64-bit Raspberry Pi OS (bookworm or
trixie). It works the same on Debian and Ubuntu on arm64 and amd64, and
on 32-bit Raspberry Pi OS as far as SABnzbd's Python packages install
there.

It says what it will do and waits for a yes. Then it:

1. gets Go, if the machine has none new enough for `go.mod`: the official
   archive for the machine from go.dev, checked against the checksum
   go.dev publishes, unpacked into its own directory;
2. builds the bench programs from the checkout;
3. installs SABnzbd from its release source into a Python virtual
   environment (its pinned requirements from PyPI, `sabctools` among
   them, which has wheels for arm64), and NZBGet from the official
   installer of nzbgetcom/nzbget, unpacked into its own directory with
   `--destdir`. Both get the `unrar` that NZBGet ships. If a download
   fails it offers the distribution's package instead and marks that
   program, in the output and in the results, as an old version;
4. generates one release at a time (clean, repair, obfuscated and a
   plain-file post, 1 GiB each) with `benchgen`'s own RAR and PAR2
   writers, runs the three programs on it in turn for three rounds over
   20 connections, and deletes it;
5. writes `pi-results.jsonl` and prints a table.

Everything is under one directory, `~/.cache/nabbed-bench` unless `--dir`
says otherwise: the Go toolchain, the binaries, both programs, the
releases and every run's scratch. `./bench/pi.sh --clean` removes it. The
only thing done outside it, and the only use of `sudo`, is `apt-get
install` for `curl`, `python3` or `python3-venv` when they are missing,
after asking (`--yes` skips the question, `--no-install` forbids it).
The programs run on free loopback ports with their own configuration, so
a SABnzbd or NZBGet already on the machine is neither used nor changed.

Disk: about 5.5 GB at most while it runs at 1 GiB, under 1 GB afterwards.
Time on a Pi 4: about an hour, a quarter of it the first build.

It can be interrupted and run again with the same arguments: what is
built, installed or already measured is skipped. Runs are recognised by
release, program and settings, so a different `--size` or `--conns`
starts its own set in the same directory.

| Flag | Meaning |
|---|---|
| `--size 1GiB`, `--quick` | Size of each release; `--quick` is 256 MiB |
| `--kinds clean,repair,obfuscated,plain` | Which releases |
| `--only agent,sabnzbd,nzbget` | Which programs |
| `--rounds 3`, `--conns 20` | Rounds and connections |
| `--server HOST:PORT`, `--serve` | The news server on another machine: see below |
| `--rate 117.5MB` | Cap the local server's send rate |
| `--keep-releases` | Do not delete releases after their runs |
| `--rivals-env FILE` | Use the SABnzbd and NZBGet that FILE describes instead of installing them |
| `--sabnzbd-version`, `--nzbget-version` | Releases to install (5.2.0 and 26.3) |
| `--dir DIR`, `--clean`, `--yes`, `--no-install`, `--port N`, `--pause S` | As named |

### The results file

`pi-results.jsonl` is the one file to send back. Its first line describes
the machine: model (`/proc/device-tree/model`), processor and its feature
flags, memory, kernel, OS, the device, bus and file system under the
bench directory, the CPU governor, and before every run the temperature,
clock frequency, load and `vcgencmd get_throttled`. Every other line is
one run, exactly as `benchrun -json` writes it.

A Pi that was under-voltage, throttled or hot at any point gets a
`WARNING` in the table and in the first line's `warnings`. Its numbers
are not the machine's: fix the power supply or the cooling and run again.

The file holds no host name, user name, address or serial number. Paths
are written relative to the bench directory, and the home directory, the
host name and any IPv4 address but loopback are removed from every line
before it is written, error messages included.

`benchpi table pi-results.jsonl` prints the table again from the file.

### One machine or two

By default the news server runs on the Pi itself, on the loopback
interface. That is the simplest thing to run, and it means the server
shares the four cores with the program under test and there is no
network: the numbers are the programs' own processing, not a download
over Ethernet.

For the Pi as it is used, with the server elsewhere:

```sh
# On a PC on the same wired network (Linux, or macOS with Go installed):
./bench/pi.sh --serve                       # generates, then serves until Ctrl-C

# On the Pi:
./bench/pi.sh --server ADDRESS-OF-THE-PC:11190
```

`--serve` generates the releases and runs `benchnntp` on port 11190 with
no password, and the release descriptions over HTTP on port 11191; both
ports must be reachable from the Pi. The Pi fetches the NZBs and
checksums from there and runs the three programs against it. The
connection is plain NNTP without a password for all three, because the
agent refuses to send a password over an unencrypted connection to
another machine, and TLS would mostly measure a Pi 4's lack of AES
instructions. The server has every article of the test releases and
nothing else; run it on a network you trust and stop it afterwards.

State with two-machine numbers what the link was. A Pi 4's Ethernet is a
true gigabit port: at most about 117 MB/s of articles, and a few percent
less of decoded file.

## pimodel.sh: a model of a Pi 4

`pimodel.sh` runs the same three programs on a faster computer under
limits that imitate a Raspberry Pi 4 downloading from a server on another
machine. **It is a model, not a measurement.** It exists to say roughly
what to expect and where the time would go before anyone runs `pi.sh` on
a Pi, and its numbers must never be quoted as a Pi's.

```sh
bench/pimodel.sh --releases DIR --rivals-env FILE --out pimodel.jsonl
```

| Limit | How | Default |
|---|---|---|
| Processor | `benchlimit` gives every thread of the program, and of what it starts, a quota of a third of a processor in every 20 ms, and all of them together four times that | `--speed 0.33 --cores 4 --mode threads` |
| Link | `benchnntp -rate`, the server outside the limits | `--rate 117.5MB`, gigabit |
| Memory | a memory control group around the program, page cache included | `--memory 4GiB` |
| Vector code | the agent is kept to its 128-bit kernels: `NABBED_YENC=sse4` and `GODEBUG=cpu.avx2=off,cpu.avx512f=off`, which also takes PAR2 arithmetic to its SSSE3 kernel and MD5 off its 16-lane kernel | on; `--native-agent` turns it off |
| Disk | not limited | |

**How the processor is slowed.** A CPU quota on the program as a whole
would not do. It bounds the processor time of all threads together, so a
program that mostly runs one thread, as SABnzbd does, would run at this
machine's full speed under a quota meant for four slower cores.
`benchlimit` has two ways to slow each thread instead, and neither is
right for all three programs:

- `--mode threads` (the default) puts every thread in a control group of
  its own with a quota of `--speed` of a processor, under a group that
  allows `--cores` times that in all. The program sees nothing but less
  processor time. It is the only mode all three programs run under. It is
  rough for SABnzbd in both directions: Python's threads take turns under
  one lock, so together they can use more than one thread's quota, which
  one slow core would not give them; and a thread that runs out of quota
  while it holds the lock stalls the rest.
- `--mode freeze` freezes the program and everything it starts for the
  same part of every period. All threads slow alike, however many, and
  clocks stay true: the better picture of a slower processor. But the
  kernel wakes frozen threads out of blocking calls, and a socket read
  with a timeout then fails with `EINTR`. NZBGet does not retry those and
  loses its connections, so it cannot be run this way; `pimodel.sh`
  leaves it out. The agent and SABnzbd are not affected.

Run both and compare: where they agree for a program, the model is not
sensitive to the mechanism. In both modes the program's group has the
largest scheduling weight, so other work on the machine takes as little
as possible from the share it is allowed; the news server is outside the
limits and has no such protection.

**Why 0.33.** It is a judgement between published single-core ratios of
a Pi 4 to the machine the model was first run on (a Xeon at 2.3 GHz with
AVX-512, 3,477 MIPS in `7z b -mmt1`, about 6 to 7 GB/s in a plain memory
copy):

- 7-Zip, one thread (integer work, caches): 1,600 to 1,900 MIPS on a Pi 4
  in sbc-bench's results, so 0.47 to 0.55;
- memory copy: 2.2 to 2.8 GB/s on a Pi 4 in the same results, so about
  0.35 to 0.45;
- Geekbench 6 single-core: 250 to 340 for a Pi 4 against 1,300 to 1,700
  for this class of Xeon at full speed, so about 0.2.

Usenet work is copying, checksums and vector arithmetic more than
branchy integer code, so the model sits below the 7-Zip ratio. On another
machine the factor has to be worked out again: run `7z b -mmt1` and scale.
`--speed 0.25` and `--speed 0.5` bracket it.

**What the model gets wrong, and which way.**

- SABnzbd and NZBGet choose their decoders by CPUID and cannot be held to
  128 bits, so they keep AVX2 or AVX-512 code that a Pi does not have,
  while the agent is held back. This favours them: the model is
  conservative for the agent.
- Less processor time is not a slow processor. Cache sizes, memory
  latency and the cost of system calls keep this machine's proportions; a
  Pi's small caches and slow memory hurt some work more than a uniform
  factor says.
- In `threads` mode a program that starts a thread per article, as NZBGet
  does, has each new thread share its creator's quota for up to 4 ms.
- 128-bit SSE on a wide x86 core is not NEON on a Cortex-A72, and the
  arm64 kernels are different code.
- The Pi's side of the network is not modelled: receiving a gigabit
  stream costs a Pi 4 a real share of a core in interrupt handling. Only
  the server's send rate is capped.
- The disk is not limited. Linux can throttle only direct or synchronous
  writes without privileges that containers lack, which would slow the
  one program that syncs its files, the agent, and not the others. An SD
  card at 30 MB/s would decide every result by itself; a USB 3 SSD would
  not.
- Processor seconds in the results are this machine's.

`benchlimit` works alone too:
`benchlimit -speed 0.33 -memory 4GiB -report out.json -- command args`. It
needs Linux and write access to control groups, which usually means root:
the version 1 cpu and freezer hierarchies for `threads`, the version 1
freezer or a version 2 hierarchy for `freeze`.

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
