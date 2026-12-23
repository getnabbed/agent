#!/usr/bin/env bash
# Checks commit subjects, and a pull request title, against the commit
# convention in CONTRIBUTING.md: Conventional Commits, from which the
# changelog and the next version are worked out.
#
#   commit-lint.sh [--title TITLE] [RANGE]
#
# RANGE is a git revision range such as origin/main..HEAD. Merge commits in
# it are not checked: a merge names branches, and the changelog skips it.
#
# Commits written before the convention are reported and pass. That is
# decided by author date, which a rebase keeps, so a branch started before
# the convention can still be merged. COMMIT_LINT_SINCE overrides the date,
# in seconds since 1970.
set -euo pipefail

# The convention applies to commits written from this moment on:
# 2026-12-24 00:00 UTC. Seconds, so that no date parsing is needed.
since="${COMMIT_LINT_SINCE:-1798070400}"

types='feat|fix|perf|refactor|docs|test|build|ci|chore|revert'
scope='[a-z0-9][a-z0-9._/-]*'
subject_re="^($types)(\\(($scope)(,($scope))*\\))?!?: [^ ].*\$"
# What `git revert` writes. The changelog lists it under Reverted.
revert_re='^Revert ".+"$'

title=""
range=""
while [[ $# -gt 0 ]]; do
	case "$1" in
	--title)
		[[ $# -ge 2 ]] || { echo "commit-lint: --title needs a value" >&2; exit 2; }
		title="$2"
		shift 2
		;;
	-h | --help)
		sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		range="$1"
		shift
		;;
	esac
done

# Prints why a subject fails, or nothing.
problem() {
	local subject="$1"

	if [[ "$subject" =~ ^(fixup|squash|amend)! ]]; then
		echo "is a fixup; squash it into its commit before merging (git rebase --autosquash)"
		return
	fi

	if [[ ! "$subject" =~ $subject_re && ! "$subject" =~ $revert_re ]]; then
		echo "does not read \"type(scope): description\""
		return
	fi

	if [[ "$subject" == *. ]]; then
		echo "ends with a full stop"
	fi
}

failed=0
fail() {
	echo "::error title=$1::$2"
	failed=1
}

if [[ -n "$title" ]]; then
	why="$(problem "$title")"
	if [[ -n "$why" ]]; then
		fail "Pull request title" "\"$title\" $why"
	else
		echo "ok      title   $title"
	fi
fi

if [[ -n "$range" ]]; then
	while IFS=$'\t' read -r sha authored subject; do
		[[ -n "$sha" ]] || continue

		if [[ "$authored" -lt "$since" ]]; then
			echo "before  $sha $subject"
			continue
		fi

		why="$(problem "$subject")"
		if [[ -n "$why" ]]; then
			fail "Commit $sha" "\"$subject\" $why"
		else
			echo "ok      $sha $subject"
		fi
	done < <(git log --no-merges --reverse --format='%h%x09%at%x09%s' "$range")
fi

if [[ "$failed" -ne 0 ]]; then
	cat >&2 <<EOF

A subject reads "type(scope): description", for example
  fix(par2): keep the slice count from wrapping on 32-bit platforms
type is one of: ${types//|/, }.
scope is optional: the package or area in lower case (usenet, par2, helm).
Add "!" before the colon for a breaking change. See CONTRIBUTING.md.
EOF
	exit 1
fi
