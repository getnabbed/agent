#!/usr/bin/env bash
# Makes the changes a release needs in the tree, for one pull request to
# review. Run it on a branch cut from an up-to-date main:
#
#   release-prep.sh VERSION                 1.2.3, or 1.2.3-rc.1
#
# For every version it writes the CHANGELOG.md section (changelog.sh).
#
# For a final version, not a release candidate, it also moves what names
# the current release:
#   - helm/nabbed-agent/Chart.yaml: appVersion becomes VERSION, and the
#     chart's own version takes a patch bump, or CHART_VERSION if set. The
#     chart is released after the agent, with its own chart/v* tag.
#   - README.md and contrib/docker/compose.yaml: the image tag in the
#     examples becomes the new MAJOR.MINOR.
#
# It commits nothing and tags nothing. It ends by printing what is left to
# do by hand.
set -euo pipefail

cd "$(dirname "$0")/../.."

[[ $# -eq 1 ]] || { sed -n '2,18p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

version="${1#v}"
[[ "$version" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)(-[0-9A-Za-z.]+)?$ ]] ||
	{ echo "release-prep: \"$1\" is not a version like 1.2.3 or 1.2.3-rc.1" >&2; exit 1; }

minor="${BASH_REMATCH[1]}.${BASH_REMATCH[2]}"
pre="${BASH_REMATCH[4]}"

chart=helm/nabbed-agent/Chart.yaml
image=ghcr.io/getnabbed/agent

.github/scripts/changelog.sh update "$version"

chart_version=""
if [[ -z "$pre" ]]; then
	old_chart="$(sed -n 's/^version: *//p' "$chart")"
	[[ "$old_chart" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)$ ]] ||
		{ echo "release-prep: cannot read the chart version \"$old_chart\" in $chart" >&2; exit 1; }

	chart_version="${CHART_VERSION:-${BASH_REMATCH[1]}.${BASH_REMATCH[2]}.$((BASH_REMATCH[3] + 1))}"

	# Only when the chart does not pin this agent yet, so that a second run
	# changes nothing.
	if [[ "$(sed -n 's/^appVersion: *//p' "$chart")" != "\"$version\"" ]]; then
		sed -i.bak \
			-e "s/^version: .*/version: $chart_version/" \
			-e "s/^appVersion: .*/appVersion: \"$version\"/" "$chart"
		rm -f "$chart.bak"
	else
		chart_version="$old_chart"
	fi

	# The MAJOR.MINOR image tag the examples run. Tags such as :main and
	# :$VERSION are left alone.
	for f in README.md contrib/docker/compose.yaml; do
		sed -i.bak -E "s#($image):[0-9]+\.[0-9]+([^.0-9]|\$)#\1:$minor\2#g" "$f"
		rm -f "$f.bak"
	done
fi

.github/scripts/changelog.sh verify >/dev/null

cat <<EOF

Changed in the tree:
$(git status --short | sed 's/^/  /')

Left to do:
  1. Read the section for ${version%%-*} in CHANGELOG.md. Its entries are commit
     subjects; reword what a user would not follow.
  2. Commit as "chore(release): $version", open a pull request, merge it.
  3. Tag the merge commit on main (only the owner can push v* tags):
       git tag -a v$version -m "Nabbed agent $version" <merge commit>
       git push origin v$version
     Then approve the run of the Release workflow in the release
     environment. It reads the release notes from CHANGELOG.md.
EOF

if [[ -n "$chart_version" ]]; then
	cat <<EOF
  4. Once that release is published, release the chart that pins it:
       git tag -s chart/v$chart_version -m "Helm chart $chart_version" <merge commit>
       git push origin chart/v$chart_version
EOF
fi
