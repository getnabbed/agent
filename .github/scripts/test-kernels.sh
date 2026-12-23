#!/usr/bin/env bash
# Runs the tests of every package that has processor-specific kernels once
# per kernel this processor can run, with the kernel forced through the
# package's environment variable. The default run only ever exercises the
# fastest kernel of the machine it lands on.
#
# Nothing here names a kernel, a variable or a package: the code says.
# A package with kernels has a test named TestKernelNames that prints one
# line to standard output for each variable it reads:
#
#	nabbed-kernels: NABBED_PAR2 gfni avx2 ssse3 portable
#
# the marker, the variable, then every value that selects a different
# kernel on the processor the test runs on. For each such line this script
# runs the tests of that package and the packages below it once per value.
# A tree without the test has nothing to force, and the script says so and
# succeeds.
#
# It carries on past a failing kernel, so one run reports them all, and
# fails at the end if any failed. Arguments go to go test.
#
# Usage: test-kernels.sh [GO TEST FLAG...]. Needs go. Run it from the
# module root.
set -euo pipefail

hook='TestKernelNames'
marker='nabbed-kernels:'
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"

files="$(grep -rlE --include='*_test.go' "^func $hook\(" . || true)"
if [[ -z "$files" ]]; then
	echo "No package in this tree has a $hook test: no kernels to force."
	exit 0
fi

# shellcheck disable=SC2086 # one word per file: Go file names have no spaces
dirs="$(dirname $files | sort -u)"

{
	echo "### Forced kernels on $(go env GOOS)/$(go env GOARCH)"
	echo
	echo "| Variable | Kernel | Packages | Result | Seconds |"
	echo "|---|---|---|---|---|"
} >>"$summary"

failed=''

for dir in $dirs; do
	# Never from the cache: the answer depends on the processor, which is
	# not part of the cache key.
	if ! out="$(go test -count=1 -run "^$hook\$" -v "$dir" </dev/null)"; then
		echo "$out"
		echo "::error::$hook failed in $dir"
		exit 1
	fi

	lines="$(grep "^$marker " <<<"$out" || true)"
	if [[ -z "$lines" ]]; then
		echo "$out"
		echo "::error::$hook in $dir printed no line starting with \"$marker\""
		exit 1
	fi

	while read -r _ var names; do
		if [[ ! "$var" =~ ^NABBED_[A-Z0-9_]+$ || -z "$names" ]]; then
			echo "::error::$hook in $dir printed \"$marker $var $names\": want a NABBED_ variable and at least one kernel"
			exit 1
		fi

		echo "$dir: $var takes: $names"

		for name in $names; do
			if [[ ! "$name" =~ ^[a-z0-9][a-z0-9-]*$ ]]; then
				echo "::error::$hook in $dir printed kernel name \"$name\""
				exit 1
			fi

			echo "::group::$var=$name go test $dir/..."
			result=ok
			start=$SECONDS

			if ! env "$var=$name" go test -count=1 "$@" "$dir/..." </dev/null; then
				result=FAILED
				failed="$failed $var=$name"
			fi

			echo "::endgroup::"
			echo "$var=$name $dir/...: $result in $((SECONDS - start)) s"
			echo "| \`$var\` | \`$name\` | \`$dir/...\` | $result | $((SECONDS - start)) |" >>"$summary"
		done
	done <<<"$lines"
done

if [[ -n "$failed" ]]; then
	echo "::error::tests failed with:$failed"
	exit 1
fi
