#!/bin/sh
# Rebuilds the sets under testdata/sets with real rar programs. See
# README.md for what it needs.
set -eu

cd "$(dirname "$0")/.."

exec go test . -run 'TestGenerated' -count=1 -short -update-fixtures "$@"
