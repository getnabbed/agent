#!/bin/sh
# Rebuilds the sets under testdata/sets with real rar programs. See
# README.md for what it needs.
set -eu

cd "$(dirname "$0")/.."

go test . -run 'TestGenerated' -count=1 -short -update-fixtures "$@"

# A PAR2 set for the volumes the assembly tests download and repair
# (internal/postproc/early_test.go), when every set was written again:
# arguments are for go test, and name some sets with -run.
if [ "$#" -eq 0 ]; then
	command -v par2 >/dev/null || { echo "gen.sh: par2 is not installed" >&2; exit 1; }

	(
		cd testdata/sets/r5-volumes
		rm -f ./*.par2
		par2 create -q -s2048 -r30 -n1 set.par2 set.part*.rar >/dev/null
	)
fi

# Two archives of files with names that are not ASCII, written by rar
# under the POSIX locale, which stores such a name's bytes as private use
# characters (names.go, TestNamesFromPOSIXLocale): one in each format.
if [ "$#" -eq 0 ]; then
	src=$(mktemp -d)
	out=$(pwd)/testdata/names

	mkdir -p "$src/sub" "$out"
	printf 'one\n' >"$src/$(printf 'a\303\251.mkv')"
	printf 'two\n' >"$src/sub/$(printf 'x\342\234\223y\303\274z.bin')"
	printf 'three\n' >"$src/sub/plain.txt"
	rm -f "$out/posix-r5.rar" "$out/posix-r4.rar"

	(
		cd "$src"
		LC_ALL=POSIX rar a -idq -r -m0 -ma5 "$out/posix-r5.rar" .
		LC_ALL=POSIX "$RARMAP_RAR_DIR/rar624" a -idq -r -m0 -ma4 "$out/posix-r4.rar" .
	)

	rm -r "$src"
fi

go test . -run 'TestFixtures|TestNamesFromPOSIXLocale' -count=1
