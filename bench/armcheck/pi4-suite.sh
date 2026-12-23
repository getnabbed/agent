#!/bin/sh
# Runs the tests of the usenet pipeline's packages, built for arm64, on an
# emulated Raspberry Pi 4, and then armcheck. No hardware is needed, and
# nothing here measures speed: an emulator's time says nothing of a board's.
#
#   bench/armcheck/pi4-suite.sh            # the three packages
#   bench/armcheck/pi4-suite.sh ./internal/par2 -test.run MD5
#
# It needs qemu's user-mode emulator: qemu-user-static on Debian and Ubuntu.
# QEMU names another binary, QEMU_CPU another model.
#
# qemu's cortex-a72 is not the Pi's processor: it has AES, SHA and 64-bit
# polynomial multiplication, which a BCM2711 lacks. GODEBUG hides them from
# Go, so the standard library and the agent choose as they do on the board,
# and the tests check that they did (NABBED_EXPECT_CPU=pi4). The emulator
# would still run such an instruction where the board would stop; the test
# in internal/hotloop reads the assembly for those and runs on any machine.
set -eu

cd "$(dirname "$0")/../.."

qemu=${QEMU:-qemu-aarch64-static}
model=${QEMU_CPU:-cortex-a72}
mask=cpu.aes=off,cpu.pmull=off,cpu.sha1=off,cpu.sha2=off,cpu.sha512=off,cpu.sha3=off,cpu.atomics=off

if [ $# -gt 0 ] && [ "${1#-}" = "$1" ]; then
	packages=$1
	shift
else
	packages="./internal/par2 ./internal/engine/usenet ./internal/postproc"
fi

failed=
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

go test ./internal/hotloop

for pkg in $packages; do
	bin=$out/$(basename "$pkg").test
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -o "$bin" "$pkg"

	echo "== $pkg on $qemu -cpu $model"
	(cd "$pkg" && GODEBUG=$mask NABBED_EXPECT_CPU=pi4 "$qemu" -cpu "$model" "$bin" -test.timeout 2h "$@") || failed="$failed $pkg"
done

GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o "$out/armcheck" ./bench/armcheck

echo "== armcheck on $qemu -cpu $model (emulated: the speeds mean nothing)"
GODEBUG=$mask "$qemu" -cpu "$model" "$out/armcheck" -t 20ms | grep -v '^ARMCHECK'

# Tests that count connections or articles against a clock can fail on an
# emulator many times slower than any board: run a failure again, alone,
# before taking it for one.
if [ -n "$failed" ]; then
	echo "FAILED:$failed"
	exit 1
fi
