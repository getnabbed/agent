# 0005: Usenet pipeline

- **Status:** Accepted, 2026-10-24. Connection pool, PAR2 verification
  and repair, extraction and clean-up implemented.
- **Scope:** How the agent turns an NZB into verified, extracted files:
  NNTP, yEnc, PAR2 and archive extraction. Import into the library is
  separate.

## Build or buy

The agent ships as one static binary with no cgo (CLAUDE.md), which rules
out the fastest usenet libraries. Each stage was checked in October 2026.

| Stage | Decision | Why |
|---|---|---|
| NNTP | Own code | The protocol is small; the value is in pooling and provider failover, which we want to control. `javi11/nntppool` decodes through `rapidyenc`, which needs cgo by default, and its API moved through v3–v5 in 2026. Our client already refuses plaintext credentials and bounds line length. |
| yEnc | Own code | `rapidyenc` without cgo needs `GOEXPERIMENT=simd` and speeds up amd64 only. `go-newsgroups/yenc` is in-memory only and new. An article is unstuffed, decoded and checksummed in one pass from the connection's read buffer into a pooled part. Go assembly, which needs no cgo, decodes the data lines: NEON on arm64, AVX2 or SSE4 on amd64, and a word-at-a-time Go loop elsewhere (`NABBED_YENC=portable` forces it). All of them are the `yenc` fast path; with it off the reader decodes a byte at a time. The NEON kernel has no branch that depends on the data, for the small cores that pay most for a wrong guess; the one that has is kept as `NABBED_YENC=neon-branch`. The original byte-wise `DecodeYEnc` stays as the reference the tests compare every path with. |
| PAR2 | Own code | `go-newsgroups/par2` (v0.3, BSD-3) has not validated repair against par2cmdline output; `akalin/gopar` (BSD-3) has no releases. General Reed–Solomon libraries use a different field and matrix layout. We wrote it and test it against par2cmdline fixtures: our encoder reproduces its recovery slices byte for byte, and it verifies our repairs. |
| RAR | `nwaples/rardecode/v2` 2.4.6, copied into `internal/rardecode` | Mature, pure Go, BSD-2; multi-volume, solid and encrypted archives; reads through a caller-supplied `fs.FS`. 2.2.0 fixed GO-2025-4020 (unbounded dictionary size). The copy adds fast decoding loops for RAR 5 and RAR 3 data, three to four times upstream's speed, and falls back to upstream's code for everything else; `internal/rardecode/doc.go` lists what differs. It also runs filters where rar means them in two cases upstream gets wrong and fails on: a filter block across the end of the window in a solid archive, and a filter rar 3.00 to 4.11 name a window ahead. It reads a RAR 5 file with more than 8192 filters in one window, which upstream refuses. It checks the BLAKE2sp hash of RAR 5 files that carry one (`rar -htb`), which upstream passes over, and gives a name rar stored as private use characters, for want of a UTF-8 locale, its bytes back. The tests decode every fixture with upstream too and require the same bytes and the same errors, damaged input included, with the copy placing filters as upstream does where the two cases matter. Stored sets written once are still read with the upstream module (`internal/postproc/direct.go`). |
| 7z | `bodgit/sevenzip` | Mature, pure Go, BSD-3, multi-volume. |
| ZIP | standard library | |

## Stages

1. **Download (done).** Articles are fetched through a connection pool per
   provider and decoded into `data/` in the job's work directory.
   - **Stopping early.** PAR2 can never restore more data than its
     files hold. So once the articles missing from every provider add up
     to more bytes than all the NZB's `.par2` files together, the release
     cannot be completed, and the download fails `INCOMPLETE` (not
     retryable) at once rather than after asking for every article. A
     release taken down from the provider used to spend about 20 minutes
     at 0% before failing; it now fails within the first few articles.
     Every `.par2` file counts, the index too, because posters name
     volumes `name.vol-01.par2` as well as `name.vol00+01.par2`; counting
     too much only makes the stop later. It applies only when the NZB has
     PAR2 files and every file has an extension: an obfuscated name can
     hide recovery data, so then every article is still fetched. Fetches
     of recovery volumes for repair never stop early; the assembler
     decides whether repair can still work.

     Repair restores whole slices, not bytes, so a release can be beyond
     repair while it lacks far fewer bytes than its PAR2 files hold: with
     slices of two articles each lost article costs a slice twice its
     size, and with slices that do not line up with the articles it costs
     two. The download therefore also counts damaged slices against
     recovery slices (`blockTally`), and stops the same way once the first
     outnumber the second. Both figures err on the side of going on:

     - A slice counts only when a run of missing articles is known to
       reach into it: from the end of the written article before the run
       to the start of the written article after it, or to the file's
       ends. Where a missing article would have been is never guessed
       from its number.
     - A file counts only when it is a file of the recovery set the
       probe read: by its size and the MD5 of its first 16 KiB, or by its
       name when its first article is missing. A set file that two NZB
       files claim is left out, and so is a file whose written articles
       are not in the order of their numbers or do not fit its size.
     - The recovery slices are counted from the size of the PAR2 files:
       a recovery slice cannot take less room than its size and its
       68 byte header, so `bytes / (slice size + 68)` per file is never
       too few. The NZB gives the encoded size, which is larger still;
       if the articles written so far held more than the NZB said,
       nothing is concluded.
     - Nothing is counted when the release has more than one recovery
       set or an index that does not read whole, when the byte rule
       above does not apply, or on a resumed download.

     What both rules assume is that an article's bytes are found in no
     other article of the release. On a release with 8% recovery data in
     slices of 1,000,000 bytes and articles of 716,800, the byte rule
     stops once a little over 8% of the articles are gone and this one
     at about 3.5%.
2. **Verify and rename (done).** The PAR2 index is downloaded with the
   data; recovery volumes are deferred. Each protected file is matched by
   size and the MD5 of its first 16 KiB, so obfuscated names are found and
   renamed to the recovery set's names (sanitised like NZB names, never
   over an existing file). A file is renamed only when its own name looks
   obfuscated (no extension, a long hex string, or a long run of letters
   and digits with no separators) and the PAR2 name does not: indexers often
   post readable NZB names for sets whose PAR2 was made from obfuscated
   files. After extraction, if the largest file's name still looks
   obfuscated, it and files sharing its stem take the release title
   (sanitised) with their own extensions. That match only finds a file:
   every file is then hashed per slice and in full, even with no articles
   missing, to find the slices repair must rebuild. A yEnc CRC is optional
   and only shows an article arrived as its poster encoded it, so a CRC or
   piece hash in transit is not taken as proof of the PAR2 set's data. A
   CRC that is present but unreadable counts as a mismatch, as in other
   decoders, and the article is tried on the next provider.
   - **Hashing.** Each file is read once. MD5 is serial within a stream,
     so the file's MD5 and its slices' MD5s are computed side by side on
     one core by a two-lane MD5 in assembly (amd64, arm64; elsewhere on
     two goroutines with the standard library's), and files are hashed in
     parallel. Slices hashed on their own go sixteen at a time where
     there are vector lanes for it: AVX-512, or NEON on arm64, as four
     vectors of four lanes in step.
   - **Hashing while writing.** `par2.Hasher` takes each piece the
     downloader writes, in any order, so that `Verify` need not read back
     what it saw; "The single pass" below says how the engine uses it and
     what it proves. It hashes either in file order (`NewHasher`), holding
     pieces that arrive early, or slice by slice on its own goroutines
     (`NewSliceHasher`), which is what the engine uses. PAR2's per-slice
     CRC32 could be combined from pieces in any order without holding
     them, but 32 bits against accidents is weaker than what verification
     gives today, so it is not used as proof.
   An obfuscated file whose first 16 KiB is damaged is found by its exact
   size and any slice that still matches. A file with the right content
   and the wrong length only needs truncating. All files verifying moves
   the download on, with the restored names; no usable PAR2 and missing
   articles fails `INCOMPLETE`, not retryable.
3. **Repair (done).** Only when verification finds damage.
   - **Fetching volumes.** Volumes already in the work directory are read
     first. While blocks are short, the assembler asks the engine for
     more of the deferred volumes: the set whose blocks (from the
     `.volNN+MM` names) cover the shortfall with the fewest blocks,
     smaller volumes first on ties. A volume that arrives with missing
     articles yields fewer blocks, so another round may follow. The usenet
     engine implements this as `FetchFiles`, through the shared pools, yEnc
     decoding and `os.Root`, with its own checkpoint so a fetch resumes.
   - **Decoding.** Reed–Solomon over GF(2¹⁶) as PAR 2.0 specifies
     (polynomial 0x1100B; input slice i has constant 2^nᵢ, nᵢ the i-th
     logarithm not divisible by 3, 5, 17 or 257; 16-bit little-endian
     words). The matrix of lost slices against recovery exponents is
     inverted by in-place Gauss–Jordan elimination, which also skips
     recovery slices that are not independent. Slices are streamed from
     disk in passes; buffers and matrix stay within 256 MiB, so a large
     repair takes more passes rather than more memory. A test-only
     encoder reproduces par2cmdline's recovery slices byte for byte, and
     par2cmdline verifies our repaired fixtures.
   - **Speed.** Multiplying a slice by a constant uses vector registers,
     chosen at run time: split 4-bit tables on NEON (arm64), AVX2 or
     SSSE3 (amd64); GFNI's bit-matrix multiply where the processor has
     it, on 512-bit registers or 256-bit ones; a portable table kernel
     elsewhere (32-bit ARM included). The scalar code remains as the
     reference every kernel is tested against.
     - On arm64 a table lookup is the expensive operation on the small
       cores (three operations on a Cortex-A72, which has two vector
       pipelines), so repair there multiplies without tables: the 8-bit
       carry-less multiply every ARMv8 processor has, three per word by
       Karatsuba, on six slices for each load and store of an
       accumulator. The products are summed unreduced and reduced once
       per tile and batch. Tiles are sized from the caches the processor
       reports (`internal/cpucache`; a Raspberry Pi 4 has 32 KiB and a
       1 MiB second level shared by four cores). None of this has been
       timed on ARM hardware: `bench/armcheck` does that on a board, and
       prints each kernel next to the one it replaced.
     - The accumulators, one per lost slice, are far larger than a cache,
       and every present slice is added to all of them. They are kept a
       tile at a time (2 KiB of each for the GFNI kernels, 8 to 32 KiB
       otherwise). Cores share the tiles out, so no two write the same
       memory, and a tile stays in its core's cache while a whole batch
       of present slices passes.
     - Present slices are read once, in order, a batch ahead of the
       arithmetic. A batch is as large as the memory bound allows, up to
       half the number of lost slices (16 at least, 256 at most). Larger
       ones gain a tenth of the arithmetic's time at most, for half as
       much memory again.
     - The GFNI kernels keep the low and the high bytes of the words
       apart in the accumulators (64 of each). A multiplication is then
       four bit-matrix products with no shuffling around them, and six
       slices are added to an accumulator for each load and store of it.
       Per core that is three times the rate of separating the bytes on
       every call.
     - Repaired files are then hashed in parallel: two side by side on a
       core, or sixteen with AVX-512 or NEON. Each is still read back in
       full.
   - **Writing.** Only rebuilt slices are written, in place, through
     `os.Root`. Missing files are created under their recovery-set names
     and never over a file that appeared since verification. Each file is
     then truncated to its declared size and must match its MD5. Since
     every byte written is correct, a repair interrupted by a crash is
     finished by the next run, which verifies again from the stored
     engine result. Repaired output then goes through extraction and
     clean-up like a release that verified.
   - **Failures.**
     - More damage than the release's blocks, recovery slices that cannot
       solve it, or a repair too large: `INCOMPLETE`, not retryable, so
       the cloud picks another release.
     - A repaired file that fails its MD5 (the recovery data is wrong):
       `REPAIR`, not retryable.
     - Write errors: `DISK`, retryable. A failed fetch keeps the engine's
       class (for example `CLIENT` while every provider is down).
     - Without a fetcher, repairable damage fails `REPAIR`, retryable.
   - **Limits.** Blocks are found only at their own offsets in their own
     file: data shifted within a file, or one file's data under another's
     name, is not searched for as par2cmdline does with `-N`.
4. **Extract (done).** RAR (single and multi-volume, `.partN.rar` and
   `.rNN` naming), 7z (including `.7z.001` splits), ZIP and raw splits, into
   `extracted/` in the work directory. Torrents go through the same step.
   - **Finding archives.** By name: the first volume of each set, confirmed
     by its signature. A file whose contents don't match its extension is
     left alone. Archives inside archives are not extracted.
   - **Finding volumes.** By number, not by a rebuilt name. Posters pad
     volume numbers inconsistently (`part01`…`part09`, then `part010`…),
     and rardecode looks for the next volume by incrementing the previous
     name at the same width, so it would ask for `part10.rar`. The agent
     answers rardecode's requests for a `.partN.rar` volume with the file
     of that number in the same folder and set (the same name around the
     number, ignoring case); `.7z.NNN` splits are listed the same way. Two
     files with one number, or a gap, fail the job instead of guessing.
     rardecode still checks each volume's header number against its place,
     so a file that is only named like the right volume is refused.
   - **Raw splits.** A file cut into pieces with no archive format of its
     own (`movie.mkv.001`, `release.rar.001`) is joined back before
     archives are looked for, so a joined archive is then extracted like
     any other. A set needs its first piece (`000` or `001`), every number
     up to the last, and pieces of equal size but the last, or the job
     fails. The piece's own extension must start with a letter, so a name
     ending in a year is never taken for a piece. The join is written to
     a temporary file and renamed into place, counts against the output
     limit, and its pieces are deleted with the archive volumes.
   - **Paths.** Every entry is written through `os.Root`. Each path
     component is sanitised like an NZB name, `..` entries are skipped, and
     names that collide (including by case only) get a numbered suffix.
     Links and other non-regular entries are never created.
   - **Limits against bombs.**
     - Output may not exceed twice the downloaded size plus 1 GiB.
     - At most 10,000 entries per job. Every entry an archive lists counts,
       links and other skipped entries included.
     - Decoders may use at most 256 MiB of dictionary or model memory,
       above every 7-Zip and WinRAR preset (PPMd ultra is 192 MiB). RAR
       passes this to rardecode. For 7z the agent replaces the library's
       LZMA, LZMA2 and PPMd decoders with ones that check first, because the
       library allocates whatever the archive declares, up to 4 GiB. Zstd,
       Brotli and LZ4, which only third-party 7-Zip builds write, are
       refused.
     - At most two archives are extracted at once across all downloads, so
       decoder memory stays under 512 MiB however many finish together.
       Others wait, and say so in the log.
   - **Ahead of the download's end.** A compressed RAR set is not written
     once: its volumes are files, and decoding them is the longest stage.
     It starts while the download runs. The engine tells assembly when a
     download begins (`usenet.Follower`), and assembly decodes each volume
     as soon as every article of it is written, into `extracted.early/`.
     This is a guess: a complete volume is not a verified one. It is
     settled where extraction always ran, after verification. If
     verification passed with no repair, and the archive is the first the
     ordinary way would extract, from the same volume files and within
     the same limits, the directory is renamed to `extracted/`: the bytes
     decoded are the bytes verified, because a file is not written to
     again once its last article is in. Anything else (a volume with an
     article missing, a repair, a failed or cancelled download, an error
     while decoding) deletes the guess, and extraction runs the ordinary
     way from the start. So damage costs the work done ahead, never a
     wrong file. Only a release with exactly one archive, a RAR set whose
     name is not obfuscated, is read ahead: obfuscated volumes are renamed
     after verification. One guess runs at a time and holds one of the
     two extraction slots, never waiting for it.
   - **Failures.** Password protection, missing volumes, bad checksums and
     exceeded limits fail `EXTRACT` and are not retryable, so the cloud
     picks another release. Write errors fail `DISK` and are retryable.
     Either way, what the failed run wrote is removed: everything under
     `extracted/` and the files joined from splits. The download itself
     stays for `RetryDownload`, which extracts again.
5. **Clean up (done).** After a successful extraction, the archive volumes
   and PAR2 files are deleted. The result handed to import lists the
   extracted files plus any downloaded files that were neither archives
   nor PAR2 (an `.nfo`, a sample). `extract.json` in the work directory
   records the outcome before anything is deleted, so a restart during
   clean-up finishes it instead of looking for archives that are gone.

Extraction needs free space for a second copy of the release until clean-up
runs. Deleting each RAR volume as soon as it has been read would avoid
that, but it would make a failed extraction impossible to retry.

### The single pass

The stages above describe what is proven and in which order. For the
common release they no longer run as separate passes over the data: a
download that starts from nothing does the work of stages 2 to 5 while it
writes, and assembly finds it done. All of it is behind the fast paths
`hash-while-writing`, `write-once` and `stop-early` (see
[Fast paths](#fast-paths)); with them off, which is the default, the
stages run one after another as described. The tests run every case both
ways and compare what comes out byte for byte
(`internal/engine/usenet/once_test.go`).

**The probe.** The download first fetches the first and the last article
of every file. What they hold decides how the file is handled, whatever it
is called:

- A PAR2 file is known by its packet magic (`par2.Sniff`). One that
  carries recovery slices is deferred like a volume named
  `.volNN+MM.par2`; its block count, which its name does not give, is
  estimated from its size (`Result.DeferredBlocks`). An index is fetched
  in full at once. Assembly tells PAR2 files by content too, so a release
  posted with every name obfuscated verifies, repairs and imports.
- A RAR volume's headers are parsed (`internal/postproc/rarmap`). They sit
  at both ends of a volume; when they reach further, the articles that
  hold them are fetched next, for up to eight rounds.

Probed articles are written to their files like any other, so the probe
holds nothing in memory beyond the few articles it is parsing.

**Hashing while writing.** The index gives the slice size, so every other
file is handed to a `par2.Hasher` as its articles are written, and hashed
slice by slice (`par2.NewSliceHasher`). A file's own MD5 can only be
computed in file order by one core; its slices' MD5s have no order among
them. So an article is cut where slices end, a slice is queued once its
bytes are all there, and goroutines of the hasher take queued slices a
batch at a time and hash a batch side by side (two lanes today;
`md5WriteEach` is the one call to point at a wider kernel). A goroutine
that reads a connection only hands its article over: it does not hash,
copy, or wait. The article's buffer stays out of the article pool until
the slices it reaches into are hashed (`Part.retain`).

Memory is bounded by the hasher's 32 MiB of articles held, the same
figure as before. An article beyond that is not held: its bytes are read
back from the file when its slice is hashed, a quarter megabyte per lane
at a time, so hashing that cannot keep up degrades to reading back and
never to holding more or to stalling the download. Batches wait to be
full, so that the kernel runs at its width, unless the download is over
or half the room is taken. The probed articles, written before there was
a hasher, are read back the same way. A slice a missing article reaches
into is given up at once, and whatever is still incomplete when the last
article is in is let go.

Verification then takes the slices the download hashed and reads only the
others: the slices around a missing article, and each file's last slice,
which is hashed with its zero padding and which the download cannot tell
is the last. What that proves about a slice is what reading proves, about
the bytes handed to the file system rather than the bytes read back from
it (see `par2.Hasher`).

*The file's own MD5 is not computed* when the slices prove the file
(`sliced.check` in `par2`). The argument: the recovery set gives an MD5
for every slice of the file; each of them matched; and the file is
exactly as long as the set says. A file is its slices end to end, so two
files of that length with the same slice MD5s differ only if two
different slices have the same MD5, and the file's own MD5 rests on
nothing stronger than that. Where the argument does not hold, the file
is hashed whole as before, MD5 of its own included:

- the file's length is not the set's. The last slice is hashed padded
  with zeros, so slices alone cannot tell a file from one that is longer
  or shorter by zeros at the end; only the length can;
- the file is no longer than one slice, where its single padded slice
  says less than the two hashes together;
- the set has no slice checksums for the file, or not one for each slice;
- the download handed over bytes past the file's end, or any byte twice.

One thing is accepted this way that hashing the whole file refuses: a
recovery set that contradicts itself, with a file MD5 that is not the MD5
of the bytes its own slice checksums describe. Verification without the
download's hashing (a resume, a repaired file, `hash-while-writing` off)
still computes both. The RAR checksum of each file written once is an
end-to-end check that does not depend on any of this.

*Slices are whatever the poster chose.* Nothing above depends on how a
slice relates to an article. Slices of one article are common, and so are
slices of two articles, of half an article, and of sizes that are no
multiple either way, where every lost article damages the two slices it
reaches into. An article is cut at slice boundaries wherever they fall,
and a slice is hashed once the articles that make it up are all there, in
whatever order they came. Tests run a file through the download with
slices of 1, 2, 1/2, 0.41, 0.7, 1.23 and 6.4 articles, with articles lost
in the middle and at the end, and require the same damaged slices as a
verification that reads everything, and exactly those slices and the
file's last one read back (`TestSinglePassSliceSizes`).

*One file posted as it is* — no RAR set, only PAR2 — takes this path and
no other: its articles are written to their places in the one file,
which is hashed by slice on every core while it downloads, verified
without being read, and renamed into the library. Nothing is copied and
nothing is read twice. On the rig (1 GiB, 20 connections) it took 2.1 s
when the file was hashed in file order by one core, and takes 0.6 to 0.75 s.

**Writing behind.** On Linux the download asks the kernel to start
writing a file out every 8 MiB written to it (`sync_file_range`, without
waiting). Nothing is promised by it: the fsync before each checkpoint is
what makes data durable, as before. But on a fast connection that fsync
used to find most of the release still in memory after the last article
had arrived, and wait for all of it; on the test rig that was 0.4 s of a
1.05 s download of 1 GiB. Now the disk works while the network does, and
the final fsync, which still runs exactly once for a download shorter
than the checkpoint interval, has little left to do.

**Writing a stored RAR set once.** A stored file inside a RAR set is the
volumes' payload laid end to end. When every volume's headers parse and
`rarmap` resolves them into one complete mapping, each decoded article of
a volume is split by that mapping: payload bytes go straight to their
place in the file they belong to (`direct/f0`, `f1`, … in the work
directory), the few bytes that are not payload to `direct/sidecar`. No
volume file is written and nothing is extracted. The hasher is fed the
same volume bytes, and the CRC32 of what goes into each file is tallied
against the checksums in the RAR headers (`rarmap.Tally`).

Assembly sees every volume, byte for byte, through
`rarmap.VirtualVolume`:

- PAR2 verifies the volumes, from the download's hashing or by reading
  them, and repairs them in place (`par2.RepairOptions.Open`): a rebuilt
  slice lands in the final file at its mapped place, and repair checks the
  MD5 of every volume it rebuilt.
- The RAR checksums of the files are checked too, from the tally. Where
  the tally has no checksum, those bytes are read from the file first
  (`rarmap.Tally.Fill`): the articles that never arrived, and everything
  a repair wrote. For the second, the tally keeps its pieces apart, a
  megabyte at most each (`Tally.Fine`), and assembly takes out the pieces
  that share a byte with a repaired slice before it checks
  (`Tally.Drop`, through `Mapping.Locate`), whether or not the download
  had tallied them: an article can arrive whole, pass its yEnc checksum
  and still be wrong, and then the tally holds the checksum of the wrong
  bytes. So after a repair each file's RAR checksum covers the bytes the
  repair did not touch as they were written, and the bytes it did touch
  as they are on disk now, read back; the cost is reading what was
  repaired, not the release. A staged volume is tallied as it is copied
  in, and the tally of the partial set moves to the whole one
  (`Tally.MoveTo`). After a resume there is no tally and the files are
  read whole. This is what extraction proves, and for a release without
  PAR2 files it is the only proof. PAR2's own check of every volume it
  rebuilt is separate from it and unchanged.
- The archive reader walks the headers, as extraction does, and each entry
  goes through the same entry count, output budget and name sanitising:
  names come from RAR headers and are not trusted. A file entry is not
  copied; the file the download wrote is hard-linked into `extracted/`
  under the entry's name. `extract.json` then lists the set's own files
  for clean-up, so until clean-up runs a crash loses nothing, and import
  is a rename.

**A volume whose headers cannot be read.** When an article that holds a
volume's headers is missing (its first, its last, or one in between that
the probe went back for), nothing is guessed about that volume, and the
rest of the set is still written once. `rarmap.Layout.ResolvePartial`
maps what the headers that were read determine: a file's parts are placed
from its first byte onwards as far as the volumes are known in unbroken
order, and from its last byte backwards likewise, since the parts of a
stored file total its size. Three kinds of volume come out of that:

- *placed*: written once, as above;
- *unreadable*: the download cannot even tell which file of the NZB it
  is. A file whose first article is missing may be it, and so may one
  that is a RAR volume with a header article missing;
- *read but not placed*: its headers are known, but where its payload
  goes hangs on an unreadable volume before and after it.

The last two are downloaded as volume files, exactly as on the ordinary
path, and the checkpoint lists them as *staged* next to the partial
mapping. The set is laid out this way only when at least one volume is
placed and the release has at least as many files that may be the
unreadable volumes as there are volumes unread; otherwise it takes the
ordinary path as before.

Assembly then runs PAR2 over all of it at once: the placed volumes
through `rarmap.VirtualVolume`, the staged ones as the files they are. A
repair restores the staged files like any damaged file. Before anything
is checked against the RAR checksums or put in place, the set is
*completed* (`postproc.directView.complete`):

1. Every volume's headers are read again, the placed ones through their
   virtual volumes and the staged ones from their files, all of them bytes
   PAR2 has just proven. A staged file that is no RAR volume (an `.nfo`
   that lost its first article) is left alone.
2. The whole set is resolved and held against the partial mapping
   (`rarmap.Mapping.Extends`): every placed volume must map byte for byte
   as before, into files of the same name and size. So what was written
   is where the whole mapping wants it, without having been trusted.
3. `DirectSet.Extend` makes the files the partial mapping did not know of
   and gives the new volumes room at the end of the sidecar; nothing that
   exists moves. Each staged volume is copied to its place
   (`rarmap.Mapping.CopyIn`), the set is synced, the checkpoint is made
   to describe the whole set (`DirectSet.Commit`), and only then are the
   staged files deleted.

From there on the set is a whole one. A crash before the commit leaves
the partial set and the staged files, and completion runs again from the
start; after it, the leftover staged files are deleted when the set is
next opened. If any step does not hold (a staged file claims a volume
number that is taken, the whole set does not resolve, or it does not
extend the partial one) the set is given up as described below, with the
partial mapping still the one in force. A release that PAR2 cannot
repair fails in the repair stage, before any of this, with the failure
and the notes of the ordinary path.

**When it is not used.** The set takes the ordinary path, unchanged, when
it is compressed, encrypted, solid, or anything else `rarmap` does not
call eligible; when it is 7z or ZIP; when a volume's headers fail their
checksum; when no volume's place can be told from the headers that could
be read; when two files claim one volume number; when it holds more than
64 files; when the work directory cannot hard-link; and when the
download is a resume of one that did not start this way. The decision is
made once, before any payload is written.

Assembly can also give the set up afterwards. If a file fails its RAR
checksum after PAR2 has passed, if the archive reader lists anything the
mapping does not account for (an entry, a size, a volume), or if a link
fails, nothing is guessed: every volume is written out as the file it
would have been, under the name it has by then, the set's own files are
deleted, and the files are unpacked the ordinary way. Verification,
renaming and repair are not done again: they were done on the volumes'
bytes, as the ordinary path does them on files, and their notes stand,
so the outcome, failures and notes included, is the ordinary one. That
costs a copy of the release and needs its space.

**Resume and durability.** The checkpoint records the mapping, which NZB
file is which volume, and a layout version. It is stored only after the
probed articles have been copied into the final files and synced; until
then the volumes' own files hold them, and a crash leaves an ordinary
download. From then on the rule above holds for the final files and the
sidecar as it does for volume files: they are fsynced before any
checkpoint that speaks of their data. A resumed download writes into the
same files. It has neither hashing nor tally, both lived in memory, so
PAR2 and the RAR checksums are proven by reading. A checkpoint with
another layout version, or one whose files are not all there in full, is
not continued: the set's volumes are downloaded again as files. The
checkpoint also names the file that stores each file of the set and
where each volume's part of the sidecar begins, so that completing a
partial set never has to move or rename anything, and for a partial set
the staged files; a resumed download goes on writing the placed volumes
once and the staged ones as files.

Not done: the final files live in the work directory, not yet on the
library's file system, so import is a rename only when both are on one.
A volume whose first article is present but whose end is missing is
staged, although a RAR 5 volume could be placed from its first article
alone when its file continues in the next volume.

An early availability check (`STAT` on a sample of articles before
downloading) waits for stage 2. It is only useful once the agent knows how
much damage PAR2 can repair, and that comes from parsing the index file.

## Fast paths

Everything this document describes as faster than the v0.2.2 release is
behind a switch, and every switch is **off unless the host owner turns it
on**. With none on, a download takes the code path v0.2.2 took, as closely
as the code allows. The switches exist so that the fast paths can be tried
one at a time on real downloads before any becomes the default.

One setting names the ones that are on: `usenet.fast` in the config file
(a list), `NABBED_USENET_FAST` (comma separated) or `--usenet-fast`. `all`
and `none` are accepted; an unknown name is a configuration error that
lists the valid ones. `agent config` prints the list. The names and the
set type are `internal/fast`; `internal/cli` resolves the setting once and
hands it to the usenet engine (`usenet.WithFast`), to PAR2
(`par2.Configure`), to the assembler (`postproc.Assembler.Fast`) and to
the library policy (`library.Policy.Fast`). Nothing below `internal/cli`
reads the environment for it.

| Name | On | Off, the default |
|---|---|---|
| `yenc` | The vector kernel for the processor decodes article data, or the portable Go kernel where there is none | No kernel: the reader decodes a byte at a time, as v0.2.2 decoded |
| `par2` | Vector kernels for the arithmetic, MD5 on two or sixteen lanes, every core | The scalar loop, `crypto/md5` on one stream, one goroutine |
| `pipelining` | Up to 8 requests in flight per connection, deepened while replies keep connections waiting | One request per connection at a time |
| `hash-while-writing` | The probe, and files hashed against the PAR2 set while written | No probe; verification reads every file |
| `write-once` | A stored RAR set is laid out directly (`direct/`). Needs `hash-while-writing`, which is turned on with it and logged | Volumes are written as files |
| `early-extract` | A compressed RAR set is extracted while it downloads | Extraction starts after verification |
| `rar-fast` | `internal/rardecode` decodes compressed archives | `github.com/nwaples/rardecode/v2` as released, which v0.2.2 used |
| `import` | The copy ladder (clone, `copy_file_range`, `sendfile`, read and write) | `io.Copy` through a plain reader, as v0.2.2 copied |
| `stop-early` | A download stops when its damaged PAR2 blocks outnumber the recovery blocks | Only the count of missing bytes stops it, as in v0.2.2 |

The probe runs when any of `hash-while-writing`, `write-once` or
`stop-early` is on, since each needs what it learns. `pipeline=N` on a
provider URL sets that provider's depth whatever `pipelining` says.

**Not behind a switch.** These changed since v0.2.2 and run whatever the
setting, because they are corrections, or the old code is gone and what
replaced it is proven against it:

- Articles are read and decoded in one pass with bounded lines. With
  `yenc` off that reader decodes a byte at a time, with no kernel
  (`NABBED_YENC=scalar` names the same). The read path of v0.2.2, two
  passes, remains only as the reference the tests compare with.
- Requests are scheduled per provider, and the article a failed
  connection owed is asked for again first. With `pipelining` off the
  depth is one.
- The checkpoint's syncs no longer hold the lock on the table of open
  files, and on Linux the kernel is asked to start writing downloaded
  data out early.
- PAR2 files are known by their content during assembly, whatever they
  are called.
- PAR2 verification and repair are the reworked code (one read per file,
  repair in cache-sized tiles and bounded batches), run with the scalar
  arithmetic on one goroutine when `par2` is off.
- A set written once is read through `internal/rardecode`'s volume reader
  whatever `rar-fast` says: the upstream module cannot read the direct
  layout. Nothing is decompressed there.

**Kernel names.** `NABBED_YENC` and `NABBED_PAR2` name a kernel, for
diagnosis only (`portable`, `scalar`, `avx2`, `sse4`, `neon`, `gfni512`,
...). They are read in `internal/cli` and win whether the fast path is on
or off. `TestKernelNames` in both packages prints the names valid on the
machine, and CI runs the suites once with each.

**Self-test.** Before the first download the agent runs every vector
kernel the setting selects against the plain code, on inputs fixed in the
source: the yEnc kernel on articles with every escape and line ending at
several offsets and feed sizes, the GF(2^16) kernel in each form repair
uses it (one buffer, the tiled combine, the deferred reduction where the
kernel has one), and MD5 on two and on sixteen lanes against
`crypto/md5`. A kernel that gives a wrong answer is logged as an error
with its name and the processor's features, and the next one down is
used, ending at the scalar code. If the MD5 kernel that hashes files
while they are written fails, `hash-while-writing` and `write-once` are
turned off. The whole check takes about a millisecond on a desktop
processor (PAR2 0.13 ms, yEnc 0.8 ms measured) and is budgeted at under
20 ms on a Raspberry Pi 4. Tests break a kernel through a hook and check
the error and the step down.

**What a download says.** Each download reports the fast paths it took
and those it gave up, with the reason, as a `fast.paths` note on its
timeline (design 0008) and as one info log line. A download that took
none says nothing. No protocol change was needed.

**Tests.** Every suite runs with none and with all: the suites take the
setting from `NABBED_USENET_FAST` through `internal/fast/fasttest`, unset
meaning none, and CI runs them a second time with `all`. For each switch a
test proves that off takes the old path (`fastpaths_test.go` in
`internal/engine/usenet`, `internal/postproc` and `internal/library`,
`configure_test.go` in `internal/par2`).

### Coming from and going back to an older version

**Upgrading needs nothing.** A download v0.2.2 left in its work directory,
cut off partway or downloaded and not yet assembled, is finished by this
agent with the fast paths off or on: it fetches only the articles the old
checkpoint lacks and goes on writing volume files, since a set is written
once only when its download starts from nothing.
`internal/engine/usenet/testdata/v0.2.2` holds such directories, made
with the code of that tag, and `upgrade_test.go` runs them.

**Turning fast paths off needs nothing either.** With `write-once` off,
this agent finishes what a run with it on left behind
(`downgrade_test.go`): a download cut off partway discards the direct
layout and downloads its volumes again; one that had ended has its volumes
written out of the layout as the files they would have been, and is then
verified, repaired and extracted the ordinary way. Output left by an
early extraction is removed. Every other fast path keeps nothing on disk
that the old paths cannot read.

**Installing an older version** is the one case that needs a step first,
and only if `write-once` was on. An agent from before these changes
believes the checkpoint of a download written once, finds no volume
files, and fails the download as incomplete after PAR2 verification
(tried with the v0.2.2 code on such directories: a clean failure, and
nothing is placed in the library). To avoid that:

1. Set `usenet.fast` to `none`, or take `write-once` out of it.
2. Restart the agent and let the downloads in progress finish. As each
   resumes or is assembled, its work directory goes back to the old form.
3. Install the older version.

Downloads that start after step 1 never use the direct layout.

## Connection pool

- **One pool per provider, shared by all downloads.** `connections=N` is
  the account limit, not a per-download count. Before this change, three
  downloads with eight connections each opened 24.
- **The limit is kept as the provider counts.** A provider that sees one
  connection more than the account allows refuses it, and the pool then
  takes the refusal for a lower limit and keeps to it. So a connection
  has its place under the limit from before it is dialled until the
  provider has stopped counting it, not only while the agent uses it:
  - *A dial is never given up half way.* It belongs to the pool, not to
    the download that asked. A download that no longer wants the
    connection (it asks for articles in batches, and a batch can end
    while a connection is still on its way) leaves, and the connection
    joins the idle ones when it arrives. Dropping it would leave the
    provider counting a connection whose place the pool had already given
    to the next dial. Only closing the pool ends a dial.
  - *A closed connection keeps its place until the provider has ended
    it.* Closing says `QUIT` and waits for the provider to close its end
    (RFC 3977 section 5.4), for two seconds at most; only then may another
    be dialled in its place. There is no waiting where no answer can be
    expected: with replies still due, where `QUIT` would be answered
    after all of them, and after a failed read, where the provider has
    closed the connection already or has stopped answering. Those are
    closed at once, and the place is free once the socket is closed.
- **At most 128 articles in flight** across every download, however many
  connections the sources allow between them (up to 32 sources of 100).
  An article in flight holds its raw body and decoded data, typically
  under 2 MiB together. A download uses at most 128 connections of one
  provider. A transfer slot is taken only with a connection in hand, so a
  busy or down provider never holds slots that another provider's
  downloads could use. Requests sent ahead (below) hold no slot: their
  replies wait in the socket.
- **Route.** Each article is tried on the job's own source, then the other
  primary providers, then backups, in configuration order. A provider is
  skipped for an article when it answers 430 (not found) or serves a copy
  that fails its CRC or contradicts the NZB. Connection errors are retried
  up to three times on the same provider first.
- **Scheduling.** Each provider in the route has a queue of the articles
  to ask it for, and up to its connection limit of goroutines that each
  hold one connection. New articles go to the first provider in NZB
  order; an article another provider could not supply, or that a failed
  connection left unanswered, goes before them. An article is in one
  place at a time (the work list, one queue, or one connection's requests
  in flight), which is what keeps any from being lost or written twice.
  Decoding and writing happen on the connection's goroutine; with
  requests sent ahead the provider keeps sending into the socket buffer
  meanwhile.
- **Pipelining.** A connection keeps several `BODY` requests in flight and
  reads the replies in the order it asked (RFC 3977 section 3.5). On a
  provider 20–60 ms away, waiting for each reply before asking for the
  next article leaves the connection idle for a round trip per article.
  - *Depth.* Two by default: the article being read and the next, as
    SABnzbd's "articles per request". While replies still keep
    connections waiting for longer than an eighth of the time an article
    takes to arrive, the pool adds one, up to 8. `pipeline=N` in the
    provider URL fixes it (1 to 16; 1 turns pipelining off).
  - *What is never sent ahead.* The greeting is read first, and
    `AUTHINFO USER`/`PASS` wait for each reply (RFC 4643 section 2.3.1).
    The client sends no `MODE READER` or `STARTTLS`. `QUIT` is not sent
    behind unanswered requests; the socket is closed.
  - *A failed connection.* Every request without a complete reply is
    asked again, and only those. The error counts against the oldest one
    only, the article whose reply was due: after three it moves to the
    next provider. That article is asked for first on the next
    connection, so a provider that ends connections after so many
    commands cannot use up an article's three tries. A 430, or a damaged article, moves that article on
    and leaves the requests around it alone. An idle connection that
    fails on first use was most likely closed by the provider and counts
    against nothing.
  - *Providers that cannot do it.* Until a provider has answered a
    request sent ahead, one connection sends one pair and nothing after
    it, with 15 s for the second reply; the others send one request at a
    time. The pair goes on a connection known to be alive: one that sat
    idle answers a request first, because a failure on its first use
    counts against nothing (above) and would leave the question open for
    the next connection. A provider that drops, refuses or hangs up on the pair gets one
    request at a time for five minutes, doubling up to a day each time it
    fails again. Three failures with requests in flight, more than two
    seconds apart and with no run of 100 good replies between them, do
    the same to a provider that worked before. A 222 reply names its
    article; one that names another than was asked for, with requests
    behind it, means a request was dropped, and the connection is closed.
    A provider that drops requests and names no article in its replies
    can only be caught by the first pair.
  - *Stopping.* A cancelled or failed run closes connections with
    requests in flight. The stop-early rule fires at the reply that
    crosses the line; up to depth−1 requests may already have been sent.
- **Sharing.** A download that holds connections while another waits for
  one gives each up after 16 articles, once its requests in flight are
  answered, and the pool keeps it for those already waiting.
- **Backups** (`backup=true`) are block accounts billed per byte. They are
  used only to fill gaps, never because a primary is down.
- **Failures.**
  - Bad credentials on a primary fail the download (not retryable). On a
    backup they disable that backup.
  - Five consecutive failed dials mark a provider down for a minute, with
    exponential back-off between attempts. The download fails, retryable,
    only when every primary is down.
  - A replaced or removed provider counts as down, so the download is
    retried with the new configuration instead of losing its articles.
- **Learned limit.** When a provider answers "too many connections" while
  the pool already has some open, the pool lowers its limit to what works
  and logs it once. Codes vary by provider (400, 481, 482, 502), so the
  message decides.
- **Idle connections** close after 60 seconds: providers count them against
  the account, which would block the user's other clients.
- **Checkpoint.** Every 5 seconds the files written since the last time are
  fsynced, then the checkpoint is written, fsynced and renamed into
  place, so it never claims data that is not on disk. The lock on the
  table of open files is not held during the syncs, so connections keep
  writing through a slow one. A file is closed once all its articles are
  fetched and it has been synced.

## Configuration

Until providers are configured in the web app and sealed to the agent
(`PutSource`), `NABBED_NNTP` takes space-separated provider URLs in
priority order:

```
nntps://user:pass@news.example.com:563?connections=20
nntps://user:pass@block.example.net:563?connections=8&backup=true
```

`pipeline=N` sets the requests one connection keeps in flight (1–16).

`PutSource` and `RemoveSource` (design 0006) call `Engine.SetProvider` and
`RemoveProvider`.
