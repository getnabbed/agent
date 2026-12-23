#!/usr/bin/env bash
# Fuzzes every fuzz target in the module for a fixed time each, one after
# another. Targets are found by asking each package's tests for the names
# that start with Fuzz, so a new target needs nothing here.
#
# It carries on past a failing target, so one run reports them all, and
# fails at the end if any failed. For each failure it copies what is needed
# to look into it to the directory named by FUZZ_OUT ("fuzz-findings"
# unless set): the log, and the inputs go test wrote under the package's
# testdata/fuzz, at the same path they have in the tree. Unpacked over a
# checkout of the same commit, they fail again with plain go test:
#
#	go test -run 'FuzzName/HASH' ./path/to/package
#
# FUZZTIME is how long each target runs, "2m" unless set.
#
# Usage: fuzz.sh. Needs go and git. Run it from the module root.
set -euo pipefail

fuzztime="${FUZZTIME:-2m}"
out="${FUZZ_OUT:-fuzz-findings}"
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"
root="$(pwd)"

mkdir -p "$out/logs"

{
	echo "### Fuzzing on $(go env GOOS)/$(go env GOARCH), $fuzztime a target"
	echo
	echo "| Package | Target | Result |"
	echo "|---|---|---|"
} >>"$summary"

count=0
failed=''

for pkg in $(go list ./...); do
	listed="$(go test -list '^Fuzz' "$pkg")"
	targets="$(grep '^Fuzz' <<<"$listed" || true)"

	for target in $targets; do
		count=$((count + 1))
		short="${pkg#"$(go list -m)"/}"
		log="$out/logs/${short//\//_}.$target.log"
		result=ok

		echo "::group::$short $target"

		if ! go test -run '^$' -fuzz "^$target\$" -fuzztime "$fuzztime" "$pkg" 2>&1 | tee "$log"; then
			result=FAILED
			failed="$failed $short.$target"
			dir="$(go list -f '{{.Dir}}' "$pkg")"

			# Inputs this run wrote: files git does not know.
			git ls-files --others -- "$dir/testdata/fuzz/$target" | while read -r file; do
				mkdir -p "$out/$(dirname "$file")"
				cp "$root/$file" "$out/$file"
			done
		else
			rm -f "$log"
		fi

		echo "::endgroup::"
		echo "$short $target: $result"
		echo "| \`$short\` | \`$target\` | $result |" >>"$summary"
	done
done

echo "Fuzzed $count targets for $fuzztime each."

if [[ -n "$failed" ]]; then
	echo "::error::fuzzing failed:$failed"
	exit 1
fi
