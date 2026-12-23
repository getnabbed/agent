#!/usr/bin/env bash
# Runs the tests of the Usenet download path a second time with the
# setting that turns its fast paths on, which is off unless asked for. The
# ordinary run before this one is the run with the setting left alone.
#
# The setting is an environment variable whose name the caller gives in
# FAST_ENV, so the name lives in one place, the workflow. FAST_VALUE is the
# value to give it, "all" unless set. A tree in which no Go file names the
# variable does not have the setting, and one without the packages has
# nothing to test: the script says so and succeeds.
#
# Works in the bash 3.2 of macOS and in Git Bash on Windows. Arguments go
# to go test.
#
# Usage: FAST_ENV=NAME test-fast-paths.sh [GO TEST FLAG...]. Needs go. Run
# it from the module root.
set -euo pipefail

var="${FAST_ENV:?set FAST_ENV to the name of the setting}"
value="${FAST_VALUE:-all}"

if ! grep -rqF --include='*.go' "\"$var\"" .; then
	echo "No Go file in this tree names \"$var\": no fast paths to turn on."
	exit 0
fi

pkgs="$(bash "$(dirname "$0")/speed-packages.sh")"
if [[ -z "$pkgs" ]]; then
	echo "This tree has none of the packages of the Usenet download path."
	exit 0
fi

echo "$var=$value on:"
echo "$pkgs"

# Never from the cache: what a fast path does depends on the processor,
# which is not part of the cache key.
# shellcheck disable=SC2086 # one word per package
env "$var=$value" go test -count=1 "$@" $pkgs
