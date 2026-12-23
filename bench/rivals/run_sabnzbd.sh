#!/bin/sh
# usage: run_sabnzbd.sh NZB HOST PORT USER PASS CONNS OUTDIR
#
# Runs sabnzbd headless on one NZB against the news server given and prints
# one JSON line (wall_seconds, cpu_seconds, peak_rss_mb, version, status,
# notes). benchrun -program sabnzbd calls it. Where the program is installed
# and the switches are read from the environment: see driver.py. A file
# named by BENCH_RIVALS_ENV, or rivals.env beside this script, is read
# first if it exists, as lines of VAR=value.
set -eu

if [ "$#" -ne 7 ]; then
	echo "usage: $0 NZB HOST PORT USER PASS CONNS OUTDIR" >&2
	exit 2
fi

here=$(cd "$(dirname "$0")" && pwd)
env_file=${BENCH_RIVALS_ENV:-$here/rivals.env}

if [ -f "$env_file" ]; then
	set -a
	# shellcheck disable=SC1090
	. "$env_file"
	set +a
fi

exec python3 -I "$here/driver.py" sabnzbd "$@"
