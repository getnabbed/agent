#!/usr/bin/env bash
# Keeps CHANGELOG.md and reads it back.
#
#   changelog.sh next              the version the commits since the last
#                                  release ask for
#   changelog.sh preview [FROM]    the entries for the commits since the last
#                                  release, or since FROM
#   changelog.sh update VERSION    write the section for VERSION from the
#                                  commits since the last release
#   changelog.sh notes TAG         the section for TAG, as the text of its
#                                  GitHub release
#   changelog.sh verify            check that CHANGELOG.md can be read back
#
# A section starts at "## [X.Y.Z] - DATE" and runs to the next such line.
# DATE is "Unreleased" until the release is tagged. Release candidates have
# no section of their own: 0.4.0-rc.1 writes and reads the section of 0.4.0.
#
# update writes the entries with git-cliff (cliff.toml) from commit
# subjects. A section that holds the line "<!-- changelog: hand-written -->"
# is never rewritten; update only sets its date. Any other section is
# replaced each time, so change an entry by amending the section after the
# last update, or mark the section hand-written.
#
# next, preview and update need git-cliff. GIT_CLIFF names the command,
# which is "git-cliff" unless set; `make changelog` sets it to a pinned
# version. notes and verify need only bash and awk: the release workflow
# runs notes, and nothing is installed there for it.
set -euo pipefail

cd "$(dirname "$0")/../.."

file="${CHANGELOG:-CHANGELOG.md}"
repo_url=https://github.com/getnabbed/agent
marker='<!-- changelog: new sections go below this line -->'
keep='<!-- changelog: hand-written -->'

# awk: whether the line is the heading of the section named in "want",
# which is "## [X.Y.Z]". A link or the date follows the bracket.
# shellcheck disable=SC2016 # awk's own $0, not the shell's
is_heading='function is_heading() {
	return substr($0, 1, length(want)) == want && substr($0, length(want) + 1, 1) ~ /^[ (]?$/
}'

die() {
	echo "changelog: $*" >&2
	exit 1
}

# X.Y.Z, or X.Y.Z-rc.N and the like, with or without a leading v.
parse_version() {
	version="${1#v}"
	[[ "$version" =~ ^([0-9]+\.[0-9]+\.[0-9]+)(-[0-9A-Za-z.]+)?$ ]] ||
		die "\"$1\" is not a version like 1.2.3 or 1.2.3-rc.1"

	base="${BASH_REMATCH[1]}"
	pre="${BASH_REMATCH[2]#-}"
}

# The newest release tag that HEAD descends from, release candidates left
# out. Empty when there is none.
last_release() {
	git describe --tags --abbrev=0 --match 'v[0-9]*' --exclude '*-*' HEAD 2>/dev/null || true
}

cliff() {
	# shellcheck disable=SC2086 # GIT_CLIFF may be a command with arguments
	${GIT_CLIFF:-git-cliff} --config cliff.toml "$@"
}

# The heading line of the section for $1, or nothing.
heading_of() {
	awk -v want="## [$1]" "$is_heading"' is_heading() { print; exit }' "$file"
}

# The lines under the heading of the section for $1.
body_of() {
	awk -v want="## [$1]" "$is_heading"'
		is_heading() { inside = 1; next }
		inside && /^## \[/ { exit }
		inside { print }
	' "$file"
}

# Drops leading and trailing blank lines.
trim_blank() {
	awk '
		NF { for (; blank > 0; blank--) print ""; print; seen = 1; next }
		seen { blank++ }
	'
}

cmd_next() {
	local from
	from="$(last_release)"
	[[ -n "$from" ]] || die "no release tag to count from"

	cliff --bumped-version "$from..HEAD" | sed 's/^v//'
}

cmd_preview() {
	local from="${1:-$(last_release)}"
	[[ -n "$from" ]] || die "no release tag to start from; name a commit or tag"

	cliff --strip all "$from..HEAD"
}

cmd_update() {
	[[ $# -eq 1 ]] || die "usage: changelog.sh update VERSION"
	parse_version "$1"
	[[ -f "$file" ]] || die "$file not found"
	grep -qxF -- "$marker" "$file" || die "$file has no line \"$marker\""

	local from date heading old
	from="$(last_release)"
	[[ "$from" != "v$base" ]] || die "v$base is already tagged"

	if [[ -n "$pre" ]]; then
		heading="## [$base] - Unreleased"
	else
		date="${RELEASE_DATE:-$(date -u +%Y-%m-%d)}"
		heading="## [$base]${from:+($repo_url/compare/$from...v$base)} - $date"
	fi

	old="$(heading_of "$base")"
	new="$(mktemp)"
	entries="$(mktemp)"
	trap 'rm -f "$new" "$entries"' EXIT

	if [[ -n "$old" ]] && body_of "$base" | grep -qxF -- "$keep"; then
		# Hand-written: the heading changes, the text stays.
		awk -v old="$old" -v heading="$heading" '$0 == old { print heading; next } { print }' "$file" >"$new"
		cat "$new" >"$file"
		echo "changelog: $base is hand-written; set its heading to \"$heading\"" >&2
		return
	fi

	[[ -n "$from" ]] || die "no release tag to start from"

	cliff --strip all "$from..HEAD" | trim_blank >"$entries"
	[[ -s "$entries" ]] || echo "No changes that need a note." >"$entries"

	# Without the old section, then with the new one under the marker.
	awk -v want="## [$base]" -v marker="$marker" -v heading="$heading" -v entries="$entries" "$is_heading"'
		is_heading() { skipping = 1; next }
		skipping && /^## \[/ { skipping = 0 }
		skipping { next }
		{ print }
		$0 == marker {
			print ""
			print heading
			print ""
			while ((getline line < entries) > 0) print line
			print ""
		}
	' "$file" | cat -s >"$new"
	cat "$new" >"$file"

	echo "changelog: wrote \"$heading\" from $from..HEAD" >&2
}

cmd_notes() {
	[[ $# -eq 1 ]] || die "usage: changelog.sh notes TAG"
	parse_version "$1"

	local heading
	heading="$(heading_of "$base")"
	[[ -n "$heading" ]] ||
		die "$file has no section for $base; run \`make release-prep VERSION=$version\` and merge the result before tagging"

	if [[ -z "$pre" && "$heading" == *"- Unreleased" ]]; then
		die "the section for $base is still marked Unreleased; run \`make release-prep VERSION=$version\` and merge the result before tagging"
	fi

	if [[ -n "$pre" ]]; then
		echo "Pre-release \`$pre\` of $base. These are the notes for $base as it stands at this tag."
		echo
	fi

	body_of "$base" | grep -vxF -- "$keep" | trim_blank
	echo
	echo "To check what you downloaded, see [Verifying a release]($repo_url/blob/v$version/README.md#verifying-a-release)."
}

cmd_verify() {
	[[ -f "$file" ]] || die "$file not found"
	grep -qxF -- "$marker" "$file" || die "$file has no line \"$marker\""

	local bad versions dup first
	bad="$(grep -n '^## ' "$file" | grep -vE '^[0-9]+:## \[[0-9]+\.[0-9]+\.[0-9]+\](\([^)]+\))? - ([0-9]{4}-[0-9]{2}-[0-9]{2}|Unreleased)$' || true)"
	[[ -z "$bad" ]] || die "headings must read \"## [X.Y.Z] - YYYY-MM-DD\" or \"## [X.Y.Z] - Unreleased\":"$'\n'"$bad"

	versions="$(sed -n 's/^## \[\([0-9.]*\)\].*/\1/p' "$file")"
	[[ -n "$versions" ]] || die "$file has no sections"

	dup="$(sort <<<"$versions" | uniq -d)"
	[[ -z "$dup" ]] || die "more than one section for: $dup"

	[[ "$(grep -c -- '- Unreleased$' "$file")" -le 1 ]] || die "more than one section is marked Unreleased"

	first="$(head -n 1 <<<"$versions")"
	[[ -n "$(body_of "$first" | trim_blank)" ]] || die "the section for $first is empty"

	echo "changelog: $file reads back; newest section is $first"
}

case "${1:-}" in
next | preview | update | notes | verify)
	cmd="$1"
	shift
	"cmd_$cmd" "$@"
	;;
*)
	sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
	;;
esac
