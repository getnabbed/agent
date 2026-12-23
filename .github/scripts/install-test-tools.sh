#!/usr/bin/env bash
# Installs the programs the tests check the agent's own PAR2 and RAR code
# against, on an Ubuntu runner: par2 (par2cmdline, in universe) and unrar
# (unrar-nonfree, in multiverse). Without them those tests skip.
#
# rar is not installed: it is trialware and Ubuntu does not ship it for
# every architecture. The tests that need it to make archives keep
# skipping.
#
# Any arguments are more packages to install in the same run.
#
# Usage: install-test-tools.sh [PACKAGE...]. Needs sudo and apt.
set -euo pipefail

apt() {
	sudo env DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 "$@"
}

apt update -q

# GitHub's x64 image has multiverse on. Turn it on where it is off, so the
# install fails for a real reason and not for a missing component.
if ! apt-cache policy unrar | grep -q 'Candidate: [0-9]'; then
	sudo add-apt-repository -y multiverse
	apt update -q
fi

# Ubuntu 25.04 folded qemu-user-static into qemu-user, whose programs are
# now the static ones; the old name is left as a virtual package that apt
# will not install.
extra=()

for pkg in "$@"; do
	if [[ "$pkg" == qemu-user-static ]] && ! apt-cache policy "$pkg" | grep -q 'Candidate: [0-9]'; then
		pkg=qemu-user
	fi

	extra+=("$pkg")
done

apt install -y -q --no-install-recommends par2 unrar "${extra[@]}"

par2 -V | head -n 1
unrar | sed -n 2p
