#!/usr/bin/env bash
# bench/pi.sh: the Nabbed agent against SABnzbd and NZBGet on this machine.
#
#   git clone -b claude/usenet-speed https://github.com/getnabbed/agent
#   cd agent && ./bench/pi.sh
#
# Written for a Raspberry Pi 4 on 64-bit Raspberry Pi OS; works on any
# Debian or Ubuntu on arm64, armhf or amd64. It builds the rig, installs
# SABnzbd and NZBGet in a directory of its own, generates test releases,
# runs the three programs in turn against a news server on this machine
# (or on another one), and writes one results file to send back.
#
# Everything it downloads, builds or writes goes under one directory
# (~/.cache/nabbed-bench, or --dir). It asks before using apt. It never
# touches an existing SABnzbd or NZBGet: the programs it runs are its own
# copies, with their own configuration, data and ports. See bench/README.md.
set -euo pipefail

# Everything is inside one block, so the shell has read the whole script
# before it runs any of it: updating the checkout during a run is safe.
{

SABNZBD_VERSION=5.2.0
NZBGET_VERSION=26.3

DIR=${NABBED_BENCH_DIR:-$HOME/.cache/nabbed-bench}
SIZE=1GiB
ROUNDS=3
CONNS=20
PORT=11190
PROGRAMS=agent,sabnzbd,nzbget
KINDS=clean,repair,obfuscated,plain
SERVER=
SERVE=no
RATE=0
YES=no
CLEAN=no
KEEP=no
INSTALL=yes
RIVALS_ENV=
PAUSE=3

usage() {
	cat <<EOF
usage: bench/pi.sh [options]

  --yes                 do not ask before installing packages with apt
  --no-install          never run apt; stop if something is missing
  --dir DIR             where everything goes (default $DIR)
  --clean               remove that directory and stop
  --size SIZE           size of each release (default $SIZE)
  --quick               the same as --size 256MiB
  --rounds N            runs of each program on each release (default $ROUNDS)
  --conns N             connections to the news server (default $CONNS)
  --kinds LIST          releases to run (default $KINDS)
  --only LIST           programs to run (default $PROGRAMS)
  --port N              port of the news server on this machine (default $PORT)
  --rate BYTES          cap what that server sends, such as 117.5MB for gigabit
  --server HOST:PORT    use the news server another machine runs with --serve
  --serve               generate the releases and serve them to another
                        machine; runs no programs here
  --keep-releases       keep every release on disk (2.2 times --size each)
  --rivals-env FILE     use the SABnzbd and NZBGet that FILE describes instead
                        of installing them (see bench/rivals/driver.py)
  --sabnzbd-version V   SABnzbd release to install (default $SABNZBD_VERSION)
  --nzbget-version V    NZBGet release to install (default $NZBGET_VERSION)
  --pause SECONDS       rest between runs, after a sync (default $PAUSE)
EOF
}

while [ $# -gt 0 ]; do
	case $1 in
	--yes | -y) YES=yes ;;
	--no-install) INSTALL=no ;;
	--dir) DIR=$2 && shift ;;
	--clean) CLEAN=yes ;;
	--size) SIZE=$2 && shift ;;
	--quick) SIZE=256MiB ;;
	--rounds) ROUNDS=$2 && shift ;;
	--conns) CONNS=$2 && shift ;;
	--kinds) KINDS=$2 && shift ;;
	--only) PROGRAMS=$2 && shift ;;
	--port) PORT=$2 && shift ;;
	--rate) RATE=$2 && shift ;;
	--server) SERVER=$2 && shift ;;
	--serve) SERVE=yes ;;
	--keep-releases) KEEP=yes ;;
	--rivals-env) RIVALS_ENV=$2 && shift ;;
	--sabnzbd-version) SABNZBD_VERSION=$2 && shift ;;
	--nzbget-version) NZBGET_VERSION=$2 && shift ;;
	--pause) PAUSE=$2 && shift ;;
	--help | -h) usage && exit 0 ;;
	*) usage >&2 && exit 2 ;;
	esac
	shift
done

say() { printf '\n== %s\n' "$*"; }
note() { printf '   %s\n' "$*"; }
die() {
	printf '\nbench/pi.sh: %s\n' "$*" >&2
	exit 1
}

REPO=$(cd "$(dirname "$0")/.." && pwd)
MARK=.nabbed-bench

# --clean removes only a directory this script made.
if [ "$CLEAN" = yes ]; then
	[ -e "$DIR" ] || { echo "$DIR does not exist; nothing to remove" && exit 0; }
	[ -f "$DIR/$MARK" ] || die "$DIR was not made by this script (no $MARK file in it); not removing it"
	chmod -R u+w "$DIR" 2>/dev/null || true
	rm -rf "$DIR"
	echo "removed $DIR"
	exit 0
fi

case $(uname -m) in
aarch64 | arm64) GOARCH_TAR=arm64 NZBGET_ARCH=aarch64 ;;
armv7l | armv8l) GOARCH_TAR=armv6l NZBGET_ARCH=armhf ;;
x86_64 | amd64) GOARCH_TAR=amd64 NZBGET_ARCH=x86_64 ;;
*) die "unsupported machine $(uname -m): this script knows arm64, 32-bit arm and amd64" ;;
esac

# A 64-bit kernel under a 32-bit system, as the 32-bit Raspberry Pi OS
# runs on a Pi 4, needs the 32-bit programs.
if [ "$GOARCH_TAR" = arm64 ] && [ "$(getconf LONG_BIT 2>/dev/null || echo 64)" = 32 ]; then
	GOARCH_TAR=armv6l NZBGET_ARCH=armhf
fi

[ "$(uname -s)" = Linux ] || die "this script needs Linux"

# The 32-bit toolchain builds for ARMv6 unless told; every Pi from the 2
# on is ARMv7.
if [ "$GOARCH_TAR" = armv6l ] && grep -q 'vfpv3\|neon' /proc/cpuinfo; then export GOARM=7; fi

want() { case ",$2," in *",$1,"*) return 0 ;; *) return 1 ;; esac }

RIVALS=no
if [ "$SERVE" = no ] && { want sabnzbd "$PROGRAMS" || want nzbget "$PROGRAMS"; }; then RIVALS=yes; fi

# ---------------------------------------------------------------- the plan

GO_NEED=$(awk '$1 == "go" { print $2; exit }' "$REPO/go.mod")
GO=
if command -v go >/dev/null 2>&1; then
	have=$(go env GOVERSION 2>/dev/null | sed 's/^go//')
	if [ -n "$have" ] && [ "$(printf '%s\n%s\n' "$GO_NEED" "$have" | sort -V | head -n 1)" = "$GO_NEED" ]; then
		GO=$(command -v go)
	fi
fi

[ -x "$DIR/go/bin/go" ] && GO=$DIR/go/bin/go

APT=()
need_pkg() { command -v "$1" >/dev/null 2>&1 || APT+=("$2"); }
need_pkg curl curl
need_pkg tar tar
need_pkg python3 python3

if [ "$RIVALS" = yes ] && [ -z "$RIVALS_ENV" ] && want sabnzbd "$PROGRAMS"; then
	python3 -c 'import ensurepip, venv' >/dev/null 2>&1 || APT+=(python3-venv)
fi

SIZE_MB=$(python3 - "$SIZE" 2>/dev/null <<'EOF' || echo 1024
import re, sys
m = re.fullmatch(r"([0-9.]+)\s*(GiB|MiB|GB|MB)", sys.argv[1])
mult = {"GiB": 1024, "MiB": 1, "GB": 953.7, "MB": 0.9537}
print(int(float(m.group(1)) * mult[m.group(2)]))
EOF
)
# One release on disk at a time (1.2 times its size as articles), the
# largest scratch a program needs while it runs (the download and its
# unpacked copy), the toolchain, build caches and the two programs.
if [ "$KEEP" = yes ] || [ "$SERVE" = yes ]; then
	NEED_MB=$((SIZE_MB * 5 + SIZE_MB * 23 / 10 + 1800))
else
	NEED_MB=$((SIZE_MB * 12 / 10 + SIZE_MB * 23 / 10 + 1800))
fi
NEED_GB=$(awk -v mb="$NEED_MB" 'BEGIN { printf "%.1f", mb / 1024 }')

say "What this will do"
note "Directory for everything: $DIR (remove it with: bench/pi.sh --clean)"
note "Disk: up to about $NEED_GB GB there while it runs, under 1 GB afterwards"
if [ -z "$GO" ]; then
	note "Download: Go $GO_NEED for $GOARCH_TAR from go.dev (about 80 MB) into $DIR/go"
else
	note "Go: $GO"
fi
note "Build: the agent's bench programs from this checkout (about 15 minutes on a Pi 4 the first time)"
if [ "$RIVALS" = yes ] && [ -z "$RIVALS_ENV" ]; then
	if want sabnzbd "$PROGRAMS" && [ ! -f "$DIR/rivals/sab-venv-$SABNZBD_VERSION/.ok" ]; then
		note "Download: SABnzbd $SABNZBD_VERSION source and its Python packages (sabctools and others, from PyPI) into $DIR/rivals"
	fi
	if want nzbget "$PROGRAMS" && [ ! -f "$DIR/rivals/nzbget-$NZBGET_VERSION/.ok" ]; then
		note "Download: NZBGet $NZBGET_VERSION official installer (57 MB), unpacked into $DIR/rivals; its unrar is used for both programs"
	fi
fi
if [ "$SERVE" = yes ]; then
	note "Generate: releases of $SIZE ($KINDS), then serve them on port $PORT (NNTP) and $((PORT + 1)) (HTTP) until stopped"
elif [ -n "$SERVER" ]; then
	note "Run: $PROGRAMS, $ROUNDS rounds, $CONNS connections, on the releases the news server at $SERVER has"
else
	note "Generate and run: releases of $SIZE ($KINDS); $PROGRAMS take turns, $ROUNDS rounds, $CONNS connections"
	note "News server: on this machine, port $PORT on the loopback interface only. It shares the processor with the programs."
	note "Time: about an hour on a Pi 4 at 1GiB, about 25 minutes with --quick, mostly the first build"
fi
note "Nothing is installed outside $DIR, and no existing SABnzbd or NZBGet is touched."
if [ ${#APT[@]} -gt 0 ]; then
	note "Packages needed from apt, the one thing done with sudo: ${APT[*]}"
fi

if [ ${#APT[@]} -gt 0 ]; then
	[ "$INSTALL" = yes ] || die "missing packages (${APT[*]}) and --no-install was given"

	if [ "$YES" != yes ]; then
		printf '\nInstall %s with "sudo apt-get install"? [y/N] ' "${APT[*]}"
		read -r answer </dev/tty || answer=n
		case $answer in y | Y | yes) ;; *) die "stopped: nothing was installed" ;; esac
	fi

	SUDO=
	[ "$(id -u)" = 0 ] || SUDO=sudo
	$SUDO apt-get update -q
	$SUDO apt-get install -y -q "${APT[@]}"
elif [ "$YES" != yes ] && [ -t 0 ]; then
	printf '\nGo ahead? [Y/n] '
	read -r answer || answer=y
	case $answer in n | N | no) die "stopped" ;; *) ;; esac
fi

mkdir -p "$DIR"
[ -z "$(ls -A "$DIR" 2>/dev/null)" ] || [ -f "$DIR/$MARK" ] || die "$DIR exists, is not empty and was not made by this script; choose another with --dir"
: >"$DIR/$MARK"
DIR=$(cd "$DIR" && pwd)
mkdir -p "$DIR/bin" "$DIR/dl" "$DIR/releases" "$DIR/runs" "$DIR/rivals"

FREE_MB=$(df -Pm "$DIR" | awk 'NR == 2 { print $4 }')
if [ "$FREE_MB" -lt "$NEED_MB" ] && [ ! -f "$DIR/bin/.commit" ]; then
	die "$DIR has $FREE_MB MB free and about $NEED_MB MB are needed; use --quick, --size, or --dir on a larger disk"
fi

# fetch URL FILE: download to FILE, through a .part file so that an
# interrupted download is not taken for a whole one.
fetch() {
	[ -s "$2" ] && return 0
	note "downloading $1"
	curl -fL --retry 3 --connect-timeout 30 -sS -o "$2.part" "$1" || {
		rm -f "$2.part"
		return 1
	}
	mv "$2.part" "$2"
}

SERVER_PID=
# shellcheck disable=SC2329  # called by the trap
cleanup() {
	[ -z "$SERVER_PID" ] || kill "$SERVER_PID" 2>/dev/null || true
}
trap cleanup EXIT
trap 'echo; echo "interrupted: run the same command again to go on where it stopped"; exit 130' INT TERM

# ------------------------------------------------------------ Go and build

if [ -z "$GO" ]; then
	say "Getting Go $GO_NEED"
	tarball=go$GO_NEED.linux-$GOARCH_TAR.tar.gz
	fetch "https://go.dev/dl/$tarball" "$DIR/dl/$tarball" || die "could not download Go from go.dev"

	# go.dev publishes the checksum of every file it serves.
	sum=$(curl -fsSL --retry 3 'https://go.dev/dl/?mode=json&include=all' | python3 -c '
import json, sys
for release in json.load(sys.stdin):
    for f in release["files"]:
        if f["filename"] == sys.argv[1]:
            print(f["sha256"])
' "$tarball" | head -n 1) || sum=
	[ -n "$sum" ] || die "go.dev lists no checksum for $tarball"
	echo "$sum  $DIR/dl/$tarball" | sha256sum -c --quiet - || {
		rm -f "$DIR/dl/$tarball"
		die "the Go download does not match its published checksum; it was deleted, run again"
	}

	rm -rf "$DIR/go.tmp" && mkdir "$DIR/go.tmp"
	tar -xzf "$DIR/dl/$tarball" -C "$DIR/go.tmp"
	rm -rf "$DIR/go" && mv "$DIR/go.tmp/go" "$DIR/go" && rmdir "$DIR/go.tmp"
	rm -f "$DIR/dl/$tarball"
	GO=$DIR/go/bin/go
fi

export GOTOOLCHAIN=local GOFLAGS=-trimpath CGO_ENABLED=0
export GOPATH=$DIR/gopath GOCACHE=$DIR/gocache GOMODCACHE=$DIR/gopath/pkg/mod

# What was built is known by its commit, and for a checkout with changes
# by their content too.
COMMIT=$(git -C "$REPO" rev-parse HEAD 2>/dev/null || echo unknown)
if [ -n "$(git -C "$REPO" status --porcelain 2>/dev/null)" ]; then
	COMMIT=$COMMIT-modified-$({
		git -C "$REPO" diff HEAD
		git -C "$REPO" ls-files -z --others --exclude-standard | (cd "$REPO" && xargs -0 -r sha256sum)
	} | sha256sum | cut -c1-12)
fi

if [ "$(cat "$DIR/bin/.commit" 2>/dev/null)" != "$COMMIT" ] || [ ! -x "$DIR/bin/benchrun" ]; then
	say "Building the bench programs ($("$GO" version | cut -d' ' -f3))"
	(cd "$REPO" && "$GO" build -o "$DIR/bin/" ./bench/cmd/...)
	echo "$COMMIT" >"$DIR/bin/.commit"

	# The caches are only needed to build again, and are larger than
	# everything else here.
	"$GO" clean -cache -modcache 2>/dev/null || true
	chmod -R u+w "$DIR/gopath" 2>/dev/null || true
	rm -rf "$DIR/gocache" "$DIR/gopath"
else
	say "Bench programs are built already"
fi

BIN=$DIR/bin

# ------------------------------------------------------------- the rivals

SAB_NOTE=none NZBGET_NOTE=none UNRAR_NOTE=none

install_sabnzbd() {
	local src=$DIR/rivals/sabnzbd-$SABNZBD_VERSION venv=$DIR/rivals/sab-venv-$SABNZBD_VERSION

	if [ ! -f "$venv/.ok" ]; then
		say "Installing SABnzbd $SABNZBD_VERSION into $DIR/rivals"
		local tgz=$DIR/dl/SABnzbd-$SABNZBD_VERSION-src.tar.gz
		fetch "https://github.com/sabnzbd/sabnzbd/releases/download/$SABNZBD_VERSION/SABnzbd-$SABNZBD_VERSION-src.tar.gz" "$tgz" || return 1
		rm -rf "$src.tmp" "$src" && mkdir "$src.tmp"
		tar -xzf "$tgz" -C "$src.tmp" --strip-components=1 || return 1
		mv "$src.tmp" "$src"

		rm -rf "$venv"
		python3 -m venv "$venv" || return 1
		"$venv/bin/python" -m pip install -q --disable-pip-version-check --upgrade pip || true
		# The requirements file pins every package and says to install
		# without resolving dependencies.
		"$venv/bin/python" -m pip install -q --disable-pip-version-check --no-deps -r "$src/requirements.txt" || {
			note "pip could not install SABnzbd's requirements (on a 32-bit system some need a compiler:"
			note "  sudo apt-get install build-essential python3-dev libffi-dev libssl-dev, then run again)"
			return 1
		}
		: >"$venv/.ok"
		rm -f "$tgz"
	fi

	SAB_PYTHON=$venv/bin/python SAB_SRC=$src

	# sabctools holds SABnzbd's yEnc decoder; it names the instruction
	# set it chose.
	local simd
	simd=$("$SAB_PYTHON" -c 'import sabctools; print(sabctools.__version__, "SIMD:", sabctools.simd, "OpenSSL linked:", sabctools.openssl_linked)' 2>/dev/null) || return 1
	SAB_NOTE="$SABNZBD_VERSION from its release source, Python $("$SAB_PYTHON" -c 'import platform; print(platform.python_version())'), sabctools $simd"

	case $(uname -m)-$simd in
	aarch64-*NEON* | armv*-*NEON* | x86_64-*) ;;
	*) note "WARNING: sabctools reports no NEON decoder ($simd): SABnzbd will decode slowly" ;;
	esac
}

install_nzbget() {
	local dest=$DIR/rivals/nzbget-$NZBGET_VERSION

	if [ ! -f "$dest/.ok" ]; then
		say "Installing NZBGet $NZBGET_VERSION into $DIR/rivals"
		local run=$DIR/dl/nzbget-$NZBGET_VERSION-bin-linux.run
		fetch "https://github.com/nzbgetcom/nzbget/releases/download/v$NZBGET_VERSION/nzbget-$NZBGET_VERSION-bin-linux.run" "$run" || return 1
		rm -rf "$dest"
		# The official installer only unpacks into the directory given and
		# writes a configuration file there; the bench does not use that
		# file.
		sh "$run" --destdir "$dest" --arch "$NZBGET_ARCH" --silent || return 1
		"$dest/nzbget" -v >/dev/null || return 1
		: >"$dest/.ok"
		rm -f "$run"
	fi

	NZBGET_BIN=$dest/nzbget NZBGET_SHARE=$dest
	NZBGET_NOTE="$("$NZBGET_BIN" -v | sed 's/.*: //') official installer build ($NZBGET_ARCH)"
}

# Fallbacks: the distribution's packages, which are usually years old.
apt_fallback() {
	local pkg=$1
	[ "$INSTALL" = yes ] || return 1
	note "falling back to the distribution's $pkg package, which is usually an OLD version"

	if [ "$YES" != yes ]; then
		printf '   Install %s with "sudo apt-get install"? It is installed system-wide. [y/N] ' "$pkg"
		read -r answer </dev/tty || answer=n
		case $answer in y | Y | yes) ;; *) return 1 ;; esac
	fi

	local sudo=
	[ "$(id -u)" = 0 ] || sudo=sudo
	$sudo apt-get install -y -q "$pkg" || return 1
}

if [ "$RIVALS" = yes ] && [ -n "$RIVALS_ENV" ]; then
	say "Using the SABnzbd and NZBGet described by $RIVALS_ENV"
	[ -f "$RIVALS_ENV" ] || die "$RIVALS_ENV does not exist"
	set -a
	# shellcheck disable=SC1090
	. "$RIVALS_ENV"
	set +a
	SAB_NOTE="as given by --rivals-env" NZBGET_NOTE="as given by --rivals-env"
	if [ -n "${UNRAR_DIR:-}" ]; then UNRAR_NOTE=$("$UNRAR_DIR/unrar" | sed -n 2p | cut -d' ' -f1-2); fi
elif [ "$RIVALS" = yes ]; then
	if want nzbget "$PROGRAMS"; then
		if ! install_nzbget; then
			if apt_fallback nzbget && command -v nzbget >/dev/null; then
				NZBGET_BIN=$(command -v nzbget) NZBGET_SHARE=/usr/share/nzbget
				NZBGET_NOTE="$(nzbget -v | sed 's/.*: //') from the distribution's package: AN OLD VERSION, not the current release"
				note "WARNING: NZBGet is $NZBGET_NOTE"
			else
				die "could not install NZBGet $NZBGET_VERSION (is github.com reachable?); run with --only agent,sabnzbd to go on without it"
			fi
		fi
	fi

	if want sabnzbd "$PROGRAMS"; then
		if ! install_sabnzbd; then
			if apt_fallback sabnzbdplus && [ -x /usr/bin/sabnzbdplus ]; then
				# The package's /usr/bin/sabnzbdplus is SABnzbd.py under
				# another name.
				mkdir -p "$DIR/rivals/sabnzbd-apt"
				ln -sf /usr/bin/sabnzbdplus "$DIR/rivals/sabnzbd-apt/SABnzbd.py"
				SAB_PYTHON=/usr/bin/python3 SAB_SRC=$DIR/rivals/sabnzbd-apt
				SAB_NOTE="$(dpkg-query -W -f '${Version}' sabnzbdplus) from the distribution's package: AN OLD VERSION, not the current release"
				note "WARNING: SABnzbd is $SAB_NOTE"
			else
				die "could not install SABnzbd $SABNZBD_VERSION (are github.com and pypi.org reachable?); run with --only agent,nzbget to go on without it"
			fi
		fi
	fi

	# One unrar for both programs: the newest NZBGet ships, else the
	# system's.
	mkdir -p "$DIR/rivals/unrar"
	for candidate in "${NZBGET_SHARE:-/nonexistent}/unrar7" "${NZBGET_SHARE:-/nonexistent}/unrar" "$(command -v unrar || true)"; do
		if [ -n "$candidate" ] && [ -x "$candidate" ] && "$candidate" >/dev/null 2>&1; then
			ln -sf "$candidate" "$DIR/rivals/unrar/unrar"
			UNRAR_DIR=$DIR/rivals/unrar
			UNRAR_NOTE=$("$candidate" | sed -n 2p | cut -d' ' -f1-2)
			break
		fi
	done

	[ -n "${UNRAR_DIR:-}" ] || die "no working unrar found; install one (sudo apt-get install unrar) and run again"
fi

export SAB_PYTHON=${SAB_PYTHON:-} SAB_SRC=${SAB_SRC:-} NZBGET_BIN=${NZBGET_BIN:-} NZBGET_SHARE=${NZBGET_SHARE:-} UNRAR_DIR=${UNRAR_DIR:-}
# The drivers read these from the environment, not from a file.
export BENCH_RIVALS_ENV=/dev/null

# ------------------------------------------------------------- the releases

tag=$(printf '%s' "$SIZE" | tr '[:upper:]' '[:lower:]' | sed 's/ib$//; s/b$//')

# release_args KIND: the release's name and benchgen's flags for it. The
# seeds are those of the releases the rig's other results were made with.
release_args() {
	case $1 in
	clean) echo "clean-$tag -kind clean -seed 1101" ;;
	repair) echo "repair-$tag -kind repair -seed 1102" ;;
	obfuscated) echo "obfuscated-$tag -kind obfuscated -seed 1103" ;;
	plain) echo "plain-$tag -kind clean -plain -seed 1105" ;;
	*) die "unknown release kind $1: want clean, repair, obfuscated or plain" ;;
	esac
}

generate() {
	local kind=$1 name flags
	read -r name flags <<<"$(release_args "$kind")"

	[ -f "$DIR/releases/$name/release.json" ] && return 0
	say "Generating $name ($SIZE)"
	# shellcheck disable=SC2086
	"$BIN/benchgen" -out "$DIR/releases" -name "$name" $flags -size "$SIZE" -rar builtin -sparse-expected -force 2>&1 | sed 's/^/   /'
	[ -f "$DIR/releases/$name/release.json" ] || die "benchgen did not finish $name"
}

IFS=, read -r -a kind_list <<<"$KINDS"
IFS=, read -r -a program_list <<<"$PROGRAMS"

for kind in "${kind_list[@]}"; do release_args "$kind" >/dev/null; done

for program in "${program_list[@]}"; do
	case $program in agent | sabnzbd | nzbget | raw) ;; *) die "unknown program $program: want agent, sabnzbd or nzbget" ;; esac
done

if [ "$SERVE" = yes ]; then
	for kind in "${kind_list[@]}"; do generate "$kind"; done

	say "Serving. On the other machine run:"
	note "./bench/pi.sh --server THIS-MACHINE'S-ADDRESS:$PORT"
	note "Addresses of this machine: $(hostname -I 2>/dev/null || echo unknown)"
	note "Ports $PORT (NNTP, no password) and $((PORT + 1)) (HTTP, release descriptions) must be reachable. Stop with Ctrl-C."
	exec "$BIN/benchnntp" -dir "$DIR/releases" -addr "0.0.0.0:$PORT" -meta-addr "0.0.0.0:$((PORT + 1))" -user "" -max-conns 60 -rate "$RATE" -stats 30s
fi

HOST=127.0.0.1 USERNAME=bench PASSWORD=bench MODE="on this machine (loopback)"
names=()

if [ -n "$SERVER" ]; then
	HOST=${SERVER%:*} PORT=${SERVER##*:} USERNAME='' PASSWORD=''
	MODE="on another machine"
	say "Fetching release descriptions from $HOST"
	rm -rf "$DIR/releases.remote"
	mapfile -t names < <("$BIN/benchpi" fetch -from "http://$HOST:$((PORT + 1))" -out "$DIR/releases.remote")
	[ ${#names[@]} -gt 0 ] || die "the server at $SERVER has no releases; start it there with: bench/pi.sh --serve"
	RELEASES=$DIR/releases.remote
	SIZE="as served" RATE="the server's"
	note "releases: ${names[*]}"
else
	RELEASES=$DIR/releases
	"$BIN/benchnntp" -dir "$RELEASES" -addr "127.0.0.1:$PORT" -user bench -pass bench -max-conns 60 -rate "$RATE" >"$DIR/benchnntp.log" 2>&1 &
	SERVER_PID=$!
	sleep 1
	kill -0 "$SERVER_PID" 2>/dev/null || die "the news server did not start (is port $PORT in use? try --port): $(tail -n 2 "$DIR/benchnntp.log")"
fi

# ------------------------------------------------------------------ the runs

RUNS=$DIR/runs.jsonl
SAMPLES=$DIR/samples.jsonl
FACTS=$DIR/facts.json
# A run is told from the others by this label, so results of other sizes
# or settings in the same directory do not count as done.
WHERE=loopback
[ -z "$SERVER" ] || WHERE=remote
LABEL="pi size=$SIZE conns=$CONNS server=$WHERE rate=$RATE"

"$BIN/benchpi" facts -dir "$DIR" \
	-set "size=$SIZE" -set "rounds=$ROUNDS" -set "connections=$CONNS" -set "news_server=$MODE" -set "server_rate_cap=$RATE" \
	-set "agent_commit=$COMMIT" -set "sabnzbd=$SAB_NOTE" -set "nzbget=$NZBGET_NOTE" -set "unrar_for_both=$UNRAR_NOTE" \
	-set "rival_settings=tuned profile of bench/rivals/driver.py" >"$FACTS"

# done_runs RELEASE PROGRAM: how many runs are recorded already.
done_runs() {
	[ -f "$RUNS" ] || { echo 0 && return; }
	grep -cF "\"program\":\"$2\",\"release\":\"$1\",\"label\":\"$LABEL\"" "$RUNS" || true
}

run_release() {
	local name=$1 round program have
	for round in $(seq 1 "$ROUNDS"); do
		for program in "${program_list[@]}"; do
			have=$(done_runs "$name" "$program")
			[ "$have" -ge "$round" ] && continue

			sync
			sleep "$PAUSE"
			"$BIN/benchpi" sample -before "$name $program round $round" >>"$SAMPLES"
			"$BIN/benchrun" -release "$RELEASES/$name" -program "$program" -conns "$CONNS" -fast all \
				-host "$HOST" -port "$PORT" -user "$USERNAME" -pass "$PASSWORD" \
				-rivals-dir "$REPO/bench/rivals" -work "$DIR/runs" -label "$LABEL" -json "$RUNS" 2>"$DIR/last-run.log" |
				sed -n "s/ run 1:/ round $round:/; / round $round:/p; / stages:/p; / error:/p; / expected /p" | sed 's/^/   /' || true
		done
	done
}

release_done() {
	local name=$1 program
	for program in "${program_list[@]}"; do
		[ "$(done_runs "$name" "$program")" -ge "$ROUNDS" ] || return 1
	done
}

if [ -n "$SERVER" ]; then
	for name in "${names[@]}"; do
		say "Running on $name"
		run_release "$name"
	done
else
	for kind in "${kind_list[@]}"; do
		read -r name _ <<<"$(release_args "$kind")"

		if release_done "$name"; then
			note "$name: already run"
		else
			generate "$kind"
			# The server looks for new releases every two seconds.
			sleep 3
			say "Running on $name"
			run_release "$name"
		fi

		[ "$KEEP" = yes ] || rm -rf "${RELEASES:?}/$name"
	done
fi

rm -rf "$DIR/runs"
"$BIN/benchpi" sample -before end >>"$SAMPLES"

# ------------------------------------------------------------- the results

say "Results"
[ -s "$RUNS" ] || die "no run was recorded; see $DIR/last-run.log"

RESULTS=$DIR/pi-results.jsonl
"$BIN/benchpi" assemble -facts "$FACTS" -samples "$SAMPLES" -runs "$RUNS" -out "$RESULTS" \
	-scrub "$DIR=<bench>" -scrub "$REPO=<repo>" ${SERVER:+-scrub "${SERVER%:*}=<server>"}

cat <<EOF

Wall time is from the NZB being handed over to the finished file being in
place; "best" and "median" are over the runs whose output was right.

Please send back this one file:

    $RESULTS

It holds the table's numbers and a description of this machine (model,
processor, memory, kernel, kind of storage, temperature and throttling).
It holds no host name, user name, address or serial number.
EOF

exit 0
}
