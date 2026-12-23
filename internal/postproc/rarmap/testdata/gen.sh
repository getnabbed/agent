#!/bin/sh
# Rebuilds testdata/sets with the rar programs found on the PATH and in
# RARMAP_RAR_DIR. See README.md.
set -eu

cd "$(dirname "$0")/.."

command -v rar >/dev/null || { echo "gen.sh: rar is not installed" >&2; exit 1; }
: "${RARMAP_RAR_DIR:?set RARMAP_RAR_DIR to the directory holding rar393, rar420, rar500, rar550 and rar624}"

rm -rf testdata/sets
go test . -run 'TestRarMatrix' -count=1 -update-fixtures
go test . -run 'TestFixtures' -count=1

# PAR2 index files for the sets TestPAR2OverVirtualVolumes verifies. Only
# the index is kept: it holds the checksums, which is all verification
# reads.
command -v par2 >/dev/null || { echo "gen.sh: par2 is not installed" >&2; exit 1; }

for set in several-files-rar420-rar4 recovery-record-rar700-rar5; do
	(
		cd "testdata/sets/$set"
		par2 create -q -s256 -r20 -n1 set.par2 set.part*.rar >/dev/null
		rm -f set.vol*.par2
	)
done

go test . -run 'TestPAR2' -count=1
