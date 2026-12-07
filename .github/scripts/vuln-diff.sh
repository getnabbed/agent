#!/usr/bin/env bash
# Fails a pull request only on the vulnerabilities it adds: those govulncheck
# finds reachable from the agent's code in the working tree (the pull request
# merged into its base) but not in the base checkout given as the argument.
#
# Vulnerabilities already reachable on the base branch are reported as
# warnings and don't fail. Otherwise one published against code on main
# blocks every pull request, including the Dependabot bumps that fix it. The
# full govulncheck on pushes to main and on the nightly run reports them.
#
# Both scans run with the same Go toolchain, the one go.mod in the working
# tree selects, so standard library findings compare like for like.
#
# Usage: vuln-diff.sh BASE_DIR. Needs go and jq.
set -euo pipefail

base="${1:?usage: vuln-diff.sh BASE_DIR}"
govulncheck=(go run golang.org/x/vuln/cmd/govulncheck@v1.9.0)
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# OSV IDs of findings with a call trace into the agent's code: the ones
# govulncheck's text output lists under "Symbol Results".
reachable() {
	"${govulncheck[@]}" -C "$1" -format json ./... >"$2.json"
	jq -r 'select(.finding.trace[0].function?) | .finding.osv' "$2.json" | sort -u >"$2"
}

reachable . "$tmp/head"
reachable "$base" "$tmp/base"

summary() {
	jq -r --arg id "$1" 'select(.osv.id == $id) | .osv.summary' "$tmp/head.json" | head -n 1
}

for id in $(comm -12 "$tmp/head" "$tmp/base"); do
	echo "::warning title=$id (already on the base branch)::$(summary "$id"). This change neither adds nor fixes it. https://pkg.go.dev/vuln/$id"
done

added="$(comm -23 "$tmp/head" "$tmp/base")"
if [[ -z "$added" ]]; then
	echo "This change adds no vulnerabilities in code paths the agent calls."
	exit 0
fi

for id in $added; do
	echo "::error title=$id (added by this change)::$(summary "$id"). https://pkg.go.dev/vuln/$id"
done

# The full report, with call stacks for every finding.
"${govulncheck[@]}" ./... || true

exit 1
