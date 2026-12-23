#!/bin/sh
# Rebuilds the sets under testdata/sets with real rar programs. See
# README.md for what it needs.
set -eu

cd "$(dirname "$0")/.."

go test . -run 'TestGenerated' -count=1 -short -update-fixtures "$@"

# A PAR2 set for the volumes the assembly tests download and repair
# (internal/postproc/early_test.go).
command -v par2 >/dev/null || { echo "gen.sh: par2 is not installed" >&2; exit 1; }

(
	cd testdata/sets/r5-volumes
	rm -f ./*.par2
	par2 create -q -s2048 -r30 -n1 set.par2 set.part*.rar >/dev/null
)

go test . -run 'TestFixtures' -count=1
