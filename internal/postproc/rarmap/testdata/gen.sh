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
