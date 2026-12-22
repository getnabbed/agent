# RAR mapping fixtures

`sets/` holds small multi-volume RAR sets made by real rar programs, one
directory per set with the volumes and a `want.json`: the program and
switches that made it, whether the set is eligible for direct layout, why
not if it is not, and the sha256 of every file it holds. `TestFixtures`
runs them without any rar program installed.

The sets are written by `TestRarMatrix` (`rar_test.go`), which builds a
larger matrix with every rar program it finds and proves each set against
the original files, rardecode and unrar. Input files are made from their
names (`content` in `rar_test.go`), so none are committed. To rebuild the
fixtures run `./gen.sh`, which needs:

- `rar` 7.x on the PATH, for the RAR 5 format as RAR 7 writes it
  (`apt-get install rar unrar`);
- older rar programs, for the RAR 4 format and for the quirks of early
  RAR 5 writers, in the directory `RARMAP_RAR_DIR` names, each called
  `rar<version>`. The committed sets came from rarlab's Linux x64 builds
  3.93, 4.20, 5.00, 5.50 and 6.24
  (`https://www.rarlab.com/rar/rarlinux-x64-<version>.tar.gz`, with the
  version written as `3.9.3`, `4.2.0`, `5.0.0`, `5.5.0` and `624`).

rar is shareware and only makes the fixtures; nothing of it is in the
repository or the agent. RAR 7 cannot write the RAR 4 format, and rar 4.x
and older write nothing else.

Without `-update-fixtures` the same command only runs the matrix:

    RARMAP_RAR_DIR=/path/to/old/rars go test ./internal/postproc/rarmap/ -run TestRarMatrix
