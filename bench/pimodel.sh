#!/usr/bin/env bash
# bench/pimodel.sh: a MODEL of a Raspberry Pi 4 on a faster computer.
#
# It runs the agent, SABnzbd and NZBGet on releases that exist already,
# each under the same limits meant to imitate a Pi 4 that downloads from
# a news server on another machine over gigabit Ethernet:
#
#   - every thread gets a fixed share of a processor (--speed), and all
#     of a program's threads together four times that, as a Pi has four
#     cores, by bench/cmd/benchlimit;
#   - the programs and all they start share 4 GiB of memory, page cache
#     included (--memory);
#   - the news server, which is not slowed, sends at most a gigabit
#     link's payload rate (--rate);
#   - the agent is kept to its 128-bit vector code, the stand-in for NEON
#     (NABBED_YENC=sse4 and GODEBUG=cpu.avx2=off,cpu.avx512f=off). SABnzbd
#     and NZBGet choose their decoders by CPUID and cannot be held back
#     this way, so they keep their widest: the model favours them.
#
# The disk is not slowed. What comes out is a model, not a measurement:
# the real numbers come from bench/pi.sh on a Pi. See bench/README.md.
#
# Needs Linux, control groups it may write to (root in most set-ups), the
# releases (benchgen), and SABnzbd and NZBGet as --rivals-env describes
# them (see bench/rivals/driver.py).
set -euo pipefail

SPEED=0.33
RATE=117.5MB
MEMORY=4GiB
PERIOD=20ms
MODE=threads
CORES=4
ROUNDS=3
CONNS=20
PORT=11290
PROGRAMS=agent,sabnzbd,nzbget
NAMES=clean-1g,repair-1g,obfuscated-1g
RELEASES=
RIVALS_ENV=
AGENT_BIN=
BIN=
OUT=pimodel.jsonl
WORK=
PREFIX=pimodel-
AGENT_ENV=("NABBED_YENC=sse4" "GODEBUG=cpu.avx2=off,cpu.avx512f=off")

usage() {
	cat <<EOF
usage: bench/pimodel.sh --releases DIR --rivals-env FILE [options]

  --releases DIR      directory holding the releases (benchgen's -out)
  --names LIST        releases to run (default $NAMES)
  --rivals-env FILE   where SABnzbd and NZBGet are (VAR=value lines)
  --only LIST         programs to run (default $PROGRAMS)
  --speed SHARE       share of a processor each thread gets (default $SPEED)
  --cores N           processors imitated: all threads together get N times
                      the share (default $CORES)
  --mode MODE         threads: a quota for each thread; freeze: everything
                      is frozen for part of each period (default $MODE)
  --rate BYTES        the server's send rate; 0 for no cap (default $RATE)
  --memory SIZE       memory bound; empty for none (default $MEMORY)
  --period DURATION   one quota period or freeze cycle (default $PERIOD)
  --rounds N          rounds; the programs take turns (default $ROUNDS)
  --conns N           connections (default $CONNS)
  --port N            port for the model's own news server (default $PORT)
  --agent-bin FILE    benchagent to measure (default: built from this checkout)
  --bin DIR           directory holding benchrun, benchnntp and benchlimit
                      (default: built from this checkout into the work directory)
  --work DIR          scratch directory (default: next to --out)
  --out FILE          results, appended as JSON lines (default $OUT)
  --prefix TEXT       put in front of release names in the results, and of
                      the program in their labels (default $PREFIX)
  --native-agent      let the agent use its widest vector code too
EOF
}

while [ $# -gt 0 ]; do
	case $1 in
	--releases) RELEASES=$2 && shift ;;
	--names) NAMES=$2 && shift ;;
	--rivals-env) RIVALS_ENV=$2 && shift ;;
	--only) PROGRAMS=$2 && shift ;;
	--speed) SPEED=$2 && shift ;;
	--rate) RATE=$2 && shift ;;
	--memory) MEMORY=$2 && shift ;;
	--period) PERIOD=$2 && shift ;;
	--mode) MODE=$2 && shift ;;
	--cores) CORES=$2 && shift ;;
	--rounds) ROUNDS=$2 && shift ;;
	--conns) CONNS=$2 && shift ;;
	--port) PORT=$2 && shift ;;
	--agent-bin) AGENT_BIN=$2 && shift ;;
	--bin) BIN=$2 && shift ;;
	--work) WORK=$2 && shift ;;
	--out) OUT=$2 && shift ;;
	--prefix) PREFIX=$2 && shift ;;
	--native-agent) AGENT_ENV=() ;;
	--help | -h) usage && exit 0 ;;
	*) usage >&2 && exit 2 ;;
	esac
	shift
done

die() {
	echo "bench/pimodel.sh: $*" >&2
	exit 1
}

[ -n "$RELEASES" ] && [ -d "$RELEASES" ] || die "--releases DIR is required"

# Freezing interrupts NZBGet's socket reads, which it does not retry: its
# downloads fail. See bench/cmd/benchlimit.
if [ "$MODE" = freeze ] && [ "$PROGRAMS" = agent,sabnzbd,nzbget ]; then
	echo "freeze mode: leaving out NZBGet, which cannot run frozen (its socket reads fail)"
	PROGRAMS=agent,sabnzbd
fi
REPO=$(cd "$(dirname "$0")/.." && pwd)
OUT=$(cd "$(dirname "$OUT")" && pwd)/$(basename "$OUT")
WORK=${WORK:-$(dirname "$OUT")/pimodel-work}
mkdir -p "$WORK"
WORK=$(cd "$WORK" && pwd)

if [ -z "$BIN" ]; then
	BIN=$WORK/bin
	(cd "$REPO" && CGO_ENABLED=0 go build -o "$BIN/" ./bench/cmd/...)
fi

AGENT_BIN=${AGENT_BIN:-$BIN/benchagent}

for tool in benchrun benchnntp benchlimit; do
	[ -x "$BIN/$tool" ] || die "$BIN/$tool is missing"
done

if [ -n "$RIVALS_ENV" ]; then
	[ -f "$RIVALS_ENV" ] || die "$RIVALS_ENV does not exist"
	export BENCH_RIVALS_ENV=$RIVALS_ENV
fi

SERVER_PID=
cleanup() {
	[ -z "$SERVER_PID" ] || kill "$SERVER_PID" 2>/dev/null || true
	rm -rf "$WORK/runs"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# The server is outside the limits: it stands for another machine.
"$BIN/benchnntp" -dir "$RELEASES" -addr "127.0.0.1:$PORT" -user bench -pass bench -max-conns 60 -rate "$RATE" >"$WORK/benchnntp.log" 2>&1 &
SERVER_PID=$!
sleep 2
kill -0 "$SERVER_PID" 2>/dev/null || die "the news server did not start: $(tail -n 2 "$WORK/benchnntp.log")"

IFS=, read -r -a name_list <<<"$NAMES"
IFS=, read -r -a program_list <<<"$PROGRAMS"

limit=("$BIN/benchlimit" -mode "$MODE" -speed "$SPEED" -cores "$CORES" -period "$PERIOD" -report "$WORK/limit.json")
[ -z "$MEMORY" ] || limit+=(-memory "$MEMORY")

echo "Pi 4 MODEL (not a measurement): $MODE at speed $SPEED, $CORES cores, server rate $RATE, memory ${MEMORY:-unbounded}, agent ${AGENT_ENV[*]:-native}"

for round in $(seq 1 "$ROUNDS"); do
	for name in "${name_list[@]}"; do
		for program in "${program_list[@]}"; do
			extra=()
			kernels="the program's own choice by CPUID"

			if [ "$program" = agent ] && [ ${#AGENT_ENV[@]} -gt 0 ]; then
				extra=("${AGENT_ENV[@]}")
				kernels="${AGENT_ENV[*]}"
			fi

			sync
			rm -f "$WORK/one.jsonl" "$WORK/limit.json"
			"${limit[@]}" -- env ${extra[@]+"${extra[@]}"} "$BIN/benchrun" -release "$RELEASES/$name" -program "$program" \
				-conns "$CONNS" -fast all -port "$PORT" -agent-bin "$AGENT_BIN" -rivals-dir "$REPO/bench/rivals" \
				-work "$WORK/runs" -label "${PREFIX%-}-$program" -json "$WORK/one.jsonl" 2>"$WORK/last-run.log" | sed "s/^/round $round: /" || true

			[ -s "$WORK/one.jsonl" ] || {
				echo "round $round: $program on $name left no result; see $WORK/last-run.log" >&2
				continue
			}

			# The result takes the model's release name and a note of the
			# limits it ran under, with the share of time achieved.
			python3 -I - "$WORK/one.jsonl" "$WORK/limit.json" "$PREFIX" "$round" "$RATE" "$kernels" >>"$OUT" <<'EOF'
import json, sys
line, limit, prefix, rnd, rate, kernels = sys.argv[1:7]
r = json.loads(open(line).read().splitlines()[-1])
try:
    lim = json.load(open(limit))
except (OSError, ValueError):
    lim = {}
if lim.get("mode") == "freeze":
    how = "everything ran %.3f of the time (asked %.3f) and was frozen for the rest" % (lim.get("achieved", 0), lim.get("speed", 0))
else:
    how = "each of %d threads held to %.2f of a processor, all together to %d times that" % (
        lim.get("threads", 0), lim.get("speed", 0), lim.get("cores", 0))
memory = ("%.1f GiB" % (lim["memory_bytes"] / 2**30)) if lim.get("memory_bytes") else "none"
r["release"] = prefix + r["release"]
r["run"] = int(rnd)
r.setdefault("notes", []).append(
    "PI 4 MODEL, not a measurement: %s; memory bound %s; server rate %s; vector code: %s; cpu seconds are this machine's"
    % (how, memory, rate, kernels))
r["model"] = dict(lim, server_rate=rate, vector_code=kernels)
print(json.dumps(r, separators=(",", ":")))
EOF
		done
	done
done

echo "results appended to $OUT"
