#!/usr/bin/env bash
# Prints the packages of the Usenet download path, one import path per line:
# the ones whose speed depends on the processor, and so the ones CI tests
# again on other processors, with a kernel forced and with the fast paths
# on. Prints nothing when the tree has none of them.
#
# The list is every package go list reports for the current GOOS and GOARCH
# under the directories below, so a package added under one of them is
# picked up, and one that does not exist yet is not an error.
#
# Usage: speed-packages.sh. Needs go. Run it from the module root.
set -euo pipefail

dirs='par2|engine/usenet|postproc|library|rardecode'

all="$(go list ./...)"

grep -E "/internal/($dirs)(/|\$)" <<<"$all" || true
