# Decoder fixtures

`sets/` holds small RAR sets made by real rar programs, one directory per
set with the archive (or its volumes) and a `want.json`: the program and
switches that made it and the sha256 of every file it holds. They cover
what the decoders do: the RAR 5 and RAR 4 formats at every method, solid
archives, volumes, encryption of data and of headers, BLAKE2 checksums,
the RAR 5 filters (x86, ARM, delta), the RAR 4 filters that run in its
virtual machine (x86, Itanium, delta, RGB, audio) and its PPM text model.

`TestFixtures` (`fast_sets_test.go`) decodes each of them, and the sets
of `internal/postproc/rarmap/testdata/sets`, with upstream
`github.com/nwaples/rardecode/v2`, with this package, and with this
package's fast loops turned off. All must agree with each other, with
`want.json`, and with `unrar x` where unrar is installed. It needs no
rar program. `TestDamaged`, `TestVersion7`, `TestBrokenVolumes`,
`TestSkippedEntries` and `FuzzDecode` start from the same sets.

`r5-nested` holds files in directories and no entry for any directory,
so that the file system `OpenFS` returns has to make the directories up.
`fs_test.go` holds that file system to what `io/fs` asks, with this set
and with others here and in the mapping package.

Three sets are ones that upstream fails on and unrar reads, because of
two faults in where upstream runs a filter (`doc.go` describes them):
`r5-filter-across-window` (rar 7.00, solid) and `r4-filter-across-window`
(rar 6.24, RAR 4 format, solid, volumes) for the first,
`r4-filter-window-ahead` (rar 3.93) for the second. Their `want.json`
has `upstream`, the error upstream ends with. For these the test
requires that error of upstream, and of this package when it places
filters as upstream does (`upstreamFilterPositions`), and requires this
package as shipped to read the set. `filter_queue_test.go` has the same
two faults without an archive.

`r5-many-filters` (rar 7.00, `-md64m`) is a fourth: 36 MiB that change
kind every 2 KiB, so that one window has more filters than upstream will
queue, and upstream ends with `rardecode: too many filters`. The file is
one tile of 64 KiB over and over, which is why 125 KB hold it.

The sets are written by `TestGenerated`, which also builds larger sets
that are not committed. Input files are made from seeds (`payload` in
`fast_helpers_test.go`), so none are committed. To rebuild the fixtures
run `./gen.sh`, which needs:

- `rar` 7.00 on the PATH (`apt-get install rar unrar`);
- rarlab's Linux x64 builds 3.93, 4.20, 5.50 and 6.24 in the directory
  `RARMAP_RAR_DIR` names, called `rar393`, `rar420`, `rar550` and `rar624`
  (`https://www.rarlab.com/rar/rarlinux-x64-<version>.tar.gz`, with the
  version written as `3.9.3`, `4.2.0`, `5.5.0` and `624`). RAR 7 cannot
  write the RAR 4 format, only rar older than 5 has the Itanium filter,
  and rar 5.50 is the last of these to use the ARM filter.

rar is shareware and only makes the fixtures; nothing of it is in the
repository or the agent.

`./gen.sh` writes every set again, and none comes out as it was: an
archive holds the time its files were made. To add or replace some,
name them: `./gen.sh -run 'TestGenerated/(r5-filter-across-window)$'`.

Without `-update-fixtures` the same command only builds and checks the
sets, large ones included, and skips what it has no rar program for:

    RARMAP_RAR_DIR=/path/to/old/rars go test ./internal/rardecode/ -run TestGenerated

The four `r5-blake2*` sets have a BLAKE2sp hash for each file and no
CRC32. `TestBlake2Checked` changes a byte of file data in copies of them
and requires the error unrar gives; upstream does not check the hash.

`names/posix-r5.rar` (rar 7.00) and `names/posix-r4.rar` (rar 6.24,
`-ma4`) hold three small files whose names are UTF-8 on disk, archived
with `LC_ALL=POSIX`. rar then stores each byte over 0x7f as a private use
character. `TestNamesFromPOSIXLocale` requires the names unrar writes;
upstream returns them as stored, and cut short in the RAR 4 archive.
`gen.sh` writes both when it is run without arguments.

`TestCorpus` (`corpus_test.go`) decodes sets made outside the tests, any
number of them, and is how the faults above were found: a directory of
sets in this layout that unrar tests without complaint, named by
`RARDECODE_CORPUS`.

No rar program at hand writes the RAR 7 packing (it needs a dictionary of
more than 4 GiB), so there is no genuine set of it. `TestVersion7`
relabels RAR 5 sets instead, which proves the decoders agree on that code
path, not that either is right.
