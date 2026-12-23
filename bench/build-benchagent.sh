#!/bin/sh
# Builds benchagent against the agent code of another checkout of this
# module, without changing that checkout: this checkout's bench/ is laid
# over it with go build -overlay.
#
#   bench/build-benchagent.sh /path/to/other/checkout /path/to/out/benchagent
#
# Then: benchrun -agent-bin /path/to/out/benchagent ...
set -eu

if [ $# -ne 2 ]; then
	echo "usage: $0 CHECKOUT OUT" >&2
	exit 2
fi

here=$(cd "$(dirname "$0")" && pwd)
checkout=$(cd "$1" && pwd)
out=$2

# This bench/ hands the agent its fast paths as options (internal/fast). A
# checkout from before those has nothing to take them.
if [ ! -d "$checkout/internal/fast" ]; then
	echo "$checkout has no internal/fast: it is from before the fast-path options, and this bench/ cannot drive it." >&2
	echo "Build its own bench/cmd/benchagent instead, if it has one." >&2
	exit 1
fi

overlay=$(mktemp)
trap 'rm -f "$overlay"' EXIT

{
	printf '{"Replace":{'
	first=1
	find "$here" -name '*.go' | while read -r f; do
		rel=${f#"$here"/}
		[ "$first" = 1 ] || printf ','
		first=0
		printf '"%s/bench/%s":"%s"' "$checkout" "$rel" "$f"
	done
	printf '}}'
} >"$overlay"

cd "$checkout"
CGO_ENABLED=0 go build -overlay "$overlay" -o "$out" ./bench/cmd/benchagent
echo "built $out from $checkout ($(git -C "$checkout" rev-parse --short HEAD 2>/dev/null || echo unknown))"
