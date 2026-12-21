#!/usr/bin/env bash
# Copyright 2026 OpenCloud GmbH <mail@opencloud.eu>
# SPDX-License-Identifier: Apache-2.0
#
# Moves a pull request against main of opencloud-eu/reva to
# opencloud-eu/opencloud, which has reva in its directory reva/ now.
#
#   move-pull-request.sh [-r <reva clone>] <number of the pull request>
#   move-pull-request.sh [-r <reva clone>] <branch>
#
# Run it in your clone of opencloud, on a new branch from main, with nothing
# uncommitted. It commits the commits of the pull request there, below reva/
# and with the import path that reva has in opencloud. They keep their authors,
# dates and messages. Then it lists what it could not carry over, for you to do
# by hand. If something goes wrong, it leaves your branch as it was.
#
# Merge commits are not carried over. If one has changes of its own, such as a
# resolved conflict, the script stops and says what to do.
#
# A number is read from GitHub, so push what you want to move. A branch is read
# from your clone of reva, for a change that has no pull request yet.
#
# -r names a clone of reva on your machine. With it, only what that clone
# lacks is downloaded. Without it, the clone this script is in is used, and
# without that, all of reva is downloaded.
#
# It needs git and bash, nothing else.

set -euo pipefail
export LC_ALL=C

reva_url=${REVA_URL:-https://github.com/opencloud-eu/reva.git}
old_module=github.com/opencloud-eu/reva/v3
new_module=github.com/opencloud-eu/opencloud/reva
# The last commit of main that had the code, released as v3.2.0. opencloud took
# over everything up to it. After it, main only got the notice about the move.
last=957c8533918048914254e91b97db66bd709172f9

usage() {
	sed -n '5,28s/^# \{0,1\}//p' "$0" >&2
	exit 1
}

reva_clone=
while getopts r:h opt; do
	case $opt in
		r) reva_clone=$OPTARG ;;
		*) usage ;;
	esac
done
shift $((OPTIND - 1))
if [ $# -ne 1 ] || [ -z "$1" ]; then
	usage
fi
what=$1

if [ -z "$reva_clone" ]; then
	here=$(cd "$(dirname "$0")" && pwd)
	if top=$(git -C "$here" rev-parse --show-toplevel 2> /dev/null) &&
		git -C "$top" cat-file -e "$last^{commit}" 2> /dev/null; then
		reva_clone=$top
	fi
fi

case $what in
	*[!0-9]*)
		number=
		if [ -z "$reva_clone" ]; then
			echo "a branch needs the clone of reva it is in: -r <reva clone>" >&2
			exit 1
		fi
		;;
	*) number=$what ;;
esac

if ! top=$(git rev-parse --show-toplevel 2> /dev/null); then
	echo "run this in your clone of opencloud" >&2
	exit 1
fi
cd "$top"
if [ ! -d reva ] || ! grep -q '^module github.com/opencloud-eu/opencloud$' go.mod 2> /dev/null; then
	echo "run this in a clone of opencloud that has reva/, on a branch from its current main" >&2
	exit 1
fi
if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
	echo "there are uncommitted changes here, commit them or put them aside first" >&2
	exit 1
fi
if [ "$(git symbolic-ref -q --short HEAD || true)" = main ]; then
	echo "you are on main, create a branch for the change first: git switch -c <name>" >&2
	exit 1
fi
start=$(git rev-parse HEAD)

tmp=$(mktemp -d)
undo=
# Also when it is interrupted or fails half way: back to where the branch was.
finish() {
	if [ -n "$undo" ]; then
		git reset -q --hard "$start"
		echo "nothing was moved, your branch is as it was" >&2
	fi
	rm -rf "$tmp"
}
trap finish EXIT
trap 'exit 1' INT TERM HUP

# git in the temporary clone of reva. The commits made there are thrown away,
# so they need neither the identity, the signature nor the hooks of the user.
rgit() {
	git -C "$tmp/reva" -c user.name=move-pull-request -c user.email=move-pull-request@localhost \
		-c commit.gpgsign=false -c core.hooksPath=/dev/null -c advice.detachedHead=false \
		-c core.quotePath=false "$@"
}

echo "getting reva from $reva_url"
reference=()
if [ -n "$reva_clone" ]; then
	reference=(--reference-if-able "$reva_clone")
fi
git clone -q --no-tags --single-branch --branch main \
	${reference[@]+"${reference[@]}"} "$reva_url" "$tmp/reva"
if ! rgit cat-file -e "$last^{commit}" 2> /dev/null; then
	echo "$reva_url doesn't have $last, the last commit of reva's code" >&2
	exit 1
fi

if [ -n "$number" ]; then
	name="pull request $number"
	if ! rgit fetch -q --no-tags origin "+refs/pull/$number/head:refs/heads/moved" 2> /dev/null; then
		echo "there is no pull request $number in $reva_url" >&2
		exit 1
	fi
else
	name="branch $what"
	if ! rgit fetch -q --no-tags "$reva_clone" "+$what:refs/heads/moved" 2> /dev/null; then
		echo "there is no branch $what in $reva_clone" >&2
		exit 1
	fi
fi

if [ "$(rgit rev-list --count main..moved)" -eq 0 ]; then
	echo "reva has everything of $name already, there is nothing to move"
	exit 0
fi

# The rebase below leaves the merge commits out. Most of them only bring main
# into the branch, and nothing is lost with them. One that was changed by hand,
# to resolve a conflict or to repair what the merge broke, has changes that are
# in no other commit, and they would be missing in opencloud without a word.
# So merge the parents of each one again and compare.

# merges_alone <merge commit> <parent> <parent>: merging the parents again
# gives what the merge commit has.
merges_alone() {
	local alone=1
	rgit checkout -q --detach "$2"
	if rgit merge -q --no-commit --no-ff "$3" > /dev/null 2>&1 &&
		[ "$(rgit write-tree)" = "$(rgit rev-parse "$1^{tree}")" ]; then
		alone=0
	fi
	rgit reset -q --hard
	rgit clean -q -fdx
	return $alone
}

# only_took_main <merge commit> <parent> <other parent>: the other parent is
# main after the code moved away, and all that the merge commit has and the
# parent doesn't is in main. Such a merge conflicts in every file that the
# branch changes, because main deleted it, and keeping the file is no change.
only_took_main() {
	local path
	if [ "$3" = "$last" ] || ! rgit merge-base --is-ancestor "$last" "$3" ||
		! rgit merge-base --is-ancestor "$3" main; then
		return 1
	fi
	while IFS= read -r -d '' path; do
		if ! rgit cat-file -e "$3:$path" 2> /dev/null; then
			return 1
		fi
	done < <(rgit diff --name-only -z --no-renames --diff-filter=d "$2" "$1")
}

# Whether the branch was updated from main after the code moved away. Then a
# plain "git rebase v3.2.0" in the clone of the contributor is no way out: it
# would take the commit that removed the code along.
updated=
base=$(rgit merge-base main moved || true)
if [ -n "$base" ] && [ "$base" != "$last" ] && rgit merge-base --is-ancestor "$last" "$base"; then
	updated=1
fi
# how_to_rebase prints the commands that put such a branch on the code again.
how_to_rebase() {
	echo "  git fetch $reva_url main"
	echo "  git rebase --onto ${last:0:10} FETCH_HEAD"
}

: > "$tmp/merges"
for merge in $(rgit rev-list --merges main..moved); do
	read -r -a parents <<< "$(rgit rev-list --parents -n 1 "$merge")"
	if [ ${#parents[@]} -eq 3 ] && {
		merges_alone "${parents[@]}" ||
			only_took_main "$merge" "${parents[1]}" "${parents[2]}" ||
			only_took_main "$merge" "${parents[2]}" "${parents[1]}"
	}; then
		continue
	fi
	rgit log -1 --format='  %h %s' "$merge" >> "$tmp/merges"
done
if [ -s "$tmp/merges" ]; then
	{
		echo "Some changes of $name are only in a merge commit, such as a"
		echo "resolved conflict or a fix that was made while merging:"
		cat "$tmp/merges"
		echo "Only the other commits are carried over, so these changes would be missing"
		echo "in opencloud. git show <commit> shows them."
		if [ -n "$updated" ]; then
			echo "The branch was also updated from main, which has no code any more. Take the"
			echo "merge commits out in your clone of reva:"
			how_to_rebase
			echo "Make the changes again in a commit,"
		else
			echo "Make one commit of the branch in your clone of reva, which keeps everything"
			echo "that is in it:"
			echo "  git fetch $reva_url tag v3.2.0"
			echo '  git reset --soft "$(git merge-base v3.2.0 HEAD)" && git commit'
		fi
		if [ -n "$number" ]; then
			echo "push it with --force, then run this again."
		else
			echo "then run this again."
		fi
	} >&2
	exit 1
fi

# Onto the last commit of main that had the code, which is what reva/ in
# opencloud started from. main itself has no code any more. That also makes one
# line of commits out of a branch that has merges, and drops the notice if the
# branch was updated from main after the move.
rgit checkout -q moved
if ! rgit rebase -q --force-rebase --onto "$last" main > "$tmp/rebase.log" 2>&1; then
	{
		echo "The commits of $name don't fit on v3.2.0, the last version of reva's"
		echo "main that had the code. Conflicts in:"
		rgit diff --name-only --diff-filter=U | sed 's/^/  /'
		if [ -n "$updated" ]; then
			echo "The branch was updated from main, which has no code any more. Rebase it"
			echo "this way in your clone of reva and resolve them there,"
			how_to_rebase
		else
			echo "Rebase the branch on the tag v3.2.0 in your clone of reva (not on main, which"
			echo "has no code any more) and resolve them there,"
		fi
		if [ -n "$number" ]; then
			echo "push it, then run this again."
		else
			echo "then run this again."
		fi
	} >&2
	exit 1
fi

# What becomes of a file of reva in opencloud.
class_of() {
	case $1 in
		go.mod | go.sum) echo gomod ;;
		mocks/* | */mocks/*) echo mocks ;;
		.woodpecker/* | .woodpecker.env) echo ci ;;
		tests/acceptance/* | tests/oc-integration-tests/*) echo apitests ;;
		changelog/*) echo changelog ;;
		.github/* | .backportrc.json | .codacy.yml | .dockerignore | .gitmodules | \
			.hound.yml | .mailmap | ADOPTERS.md | CONTRIBUTING.md | RELEASE_DATE | VERSION | \
			license.hcl | release-config.ts) echo gone ;;
		# opencloud has its own version of these, a change may fit or not
		Makefile | .mockery.yaml | .golangci.yaml | .gitignore | README.md) echo try ;;
		*) echo carry ;;
	esac
}

# patch_of <commit> <path> prints what the commit changes in the file. A Go
# file and the mockery configuration get the import path that reva has in
# opencloud. Other files, such as the documentation, kept the old one there.
patch_of() {
	case $2 in
		*.go | *.mockery.yaml)
			GIT_LITERAL_PATHSPECS=1 rgit diff --binary --full-index --no-renames \
				"$1^" "$1" -- "$2" | sed "s#$old_module#$new_module#g"
			;;
		*)
			GIT_LITERAL_PATHSPECS=1 rgit diff --binary --full-index --no-renames \
				"$1^" "$1" -- "$2"
			;;
	esac
}

# A "#123" would point to an issue of opencloud once the commit is there.
issue='(^|[^[:alnum:]_&])#([0-9]{1,5})([^[:alnum:]_]|$)'

undo=1
moved=0
: > "$tmp/skipped"
: > "$tmp/renumbered"
for commit in $(rgit rev-list --reverse --no-merges "$last"..moved); do
	carry=()
	try=()
	# NUL-separated: with newlines between them, git quotes a name that has a
	# tab, a newline, a quote or a backslash, and that is not the name any more
	while IFS= read -r -d '' path; do
		class=$(class_of "$path")
		case $class in
			carry) carry+=("$path") ;;
			try) try+=("$path") ;;
			*) printf '%s\n' "$path" >> "$tmp/left.$class" ;;
		esac
	done < <(rgit diff --name-only -z --no-renames "$commit^" "$commit")

	if [ ${#carry[@]} -gt 0 ]; then
		: > "$tmp/patch"
		for path in "${carry[@]}"; do
			patch_of "$commit" "$path" > "$tmp/one"
			if [ ! -s "$tmp/one" ]; then
				echo "can't read what $(rgit log -1 --format=%h "$commit") changes in $path" >&2
				exit 1
			fi
			cat "$tmp/one" >> "$tmp/patch"
		done
		if ! git apply --index --whitespace=nowarn --directory=reva "$tmp/patch" 2> "$tmp/apply.log"; then
			{
				echo "This commit of $name doesn't fit on reva/ here:"
				echo "  $(rgit log -1 --format='%h %s' "$commit")"
				sed 's/^/  /' "$tmp/apply.log"
				echo "Is your branch based on the current main of opencloud?"
			} >&2
			exit 1
		fi
	fi
	if [ ${#try[@]} -gt 0 ]; then
		for path in "${try[@]}"; do
			patch_of "$commit" "$path" > "$tmp/patch"
			if git apply --check --index --directory=reva "$tmp/patch" 2> /dev/null; then
				git apply --index --whitespace=nowarn --directory=reva "$tmp/patch"
			else
				printf '%s\n' "$path" >> "$tmp/left.byhand"
			fi
		done
	fi

	if git diff --cached --quiet; then
		rgit log -1 --format='%h %s' "$commit" >> "$tmp/skipped"
		continue
	fi
	rgit log -1 --format=%B "$commit" > "$tmp/message.old"
	sed -E -e "s~$issue~\1opencloud-eu/reva#\2\3~g" -e "s~$issue~\1opencloud-eu/reva#\2\3~g" \
		"$tmp/message.old" > "$tmp/message"
	if ! cmp -s "$tmp/message.old" "$tmp/message"; then
		echo "$commit" >> "$tmp/renumbered"
	fi
	# without the hooks: the commit is somebody's finished work, and it may not
	# build before the steps that are left to do by hand
	git commit -q --no-verify --cleanup=whitespace -F "$tmp/message" \
		--author="$(rgit log -1 --format='%an <%ae>' "$commit")" \
		--date="$(rgit log -1 --format=%aI "$commit")"
	moved=$((moved + 1))
done
undo=

if [ "$moved" -eq 0 ]; then
	echo "$name only changes files that opencloud doesn't have, no commit was made"
else
	echo
	if [ "$moved" -eq 1 ]; then
		echo "moved 1 commit of $name:"
	else
		echo "moved $moved commits of $name:"
	fi
	git log --reverse --format='  %h %s' "$start..HEAD"
fi
if [ -s "$tmp/skipped" ]; then
	echo
	echo "not moved, because they only change files that are listed below:"
	sed 's/^/  /' "$tmp/skipped"
fi
if [ -s "$tmp/renumbered" ]; then
	echo
	echo "A #123 in the commit messages is opencloud-eu/reva#123 now, so that it"
	echo "doesn't point to an issue of opencloud."
fi

# left <class> <what to do> lists the files of a class that were left out.
left() {
	if [ -f "$tmp/left.$1" ]; then
		echo
		echo "$2"
		sort -u "$tmp/left.$1" | sed 's/^/  /'
		todo=1
	fi
}
todo=
left gomod "Left out: reva has no go.mod of its own any more. Make the change in the
go.mod of opencloud with go get, then run go mod tidy and go mod vendor."
if [ -f "$tmp/left.gomod" ]; then
	rgit diff "$last" moved -- go.mod | grep '^[+-][^+-]' | sed 's/^/    /' || true
fi
left mocks "Left out: the mocks are generated with another version of mockery here.
Run make -C reva go-generate."
left byhand "Left out, because the change doesn't fit on the version of the file in
opencloud. Make it by hand in reva/."
left ci "Left out: the pipelines of reva are in .woodpecker.star of opencloud."
left apitests "Left out: opencloud runs its own API tests, from tests/acceptance in its
root. Check whether they or their lists of expected failures need the change."
left changelog "Left out: opencloud has no changelog files, its changelog is made from the
pull requests."
left gone "Left out: opencloud doesn't have these files."

echo
if [ -n "$todo" ]; then
	echo "When that is done, build, test and lint:"
else
	echo "Now build, test and lint:"
fi
echo "  go build ./reva/... && make -C reva test lint"
echo "Then open the pull request in opencloud-eu/opencloud, link the one in reva"
echo "there, and close the one in reva."
