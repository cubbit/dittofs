#!/usr/bin/env bash
# Tests for hotfix.sh: each case builds a throwaway repository with a bare
# origin, sources hotfix.sh and runs hotfix_check, or the script itself for its
# arguments, or back_merge for the --ours back-merge.
#
# Usage: ./hotfix_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/hotfix.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# A signing key of its own, since back_merge signs its merge.
KEY=""
if command -v ssh-keygen >/dev/null 2>&1; then
	ssh-keygen -q -t ed25519 -N '' -f "$WORK/key" && KEY="$WORK/key"
fi

# repo NAME: origin holds main at v0.37.0 and develop one commit past it, with
# v0.38.0-rc1 there, and hotfix/0.37.1 cut from v0.37.0 with a fix and its
# changelog section. The checkout is on hotfix/0.37.1, fetched.
repo() {
	local dir="$WORK/$1"
	git init -q --bare "$dir.git"
	mkdir -p "$dir" && cd "$dir" || exit 2
	git init -q -b main
	git config user.name t
	git config user.email t@example.com
	git config commit.gpgsign false
	git config tag.gpgsign false
	git config core.hooksPath /dev/null
	if [ -n "$KEY" ]; then
		git config gpg.format ssh
		git config user.signingkey "$KEY"
	fi
	git remote add origin "$dir.git"
	printf '## [0.37.0]\n\nv1.\n' >CHANGELOG.md
	echo v1 >code
	printf '  version = "0.37.0";\n' >flake.nix
	git add . && git commit -q -m "chore(release): v0.37.0" && git tag -a -m v0.37.0 v0.37.0
	git checkout -q -b develop
	printf '## [0.38.0-rc1]\n\nv2.\n\n## [0.37.0]\n\nv1.\n' >CHANGELOG.md
	echo v2 >code
	git commit -q -am "feat: v2" && git tag -a -m v0.38.0-rc1 v0.38.0-rc1
	git checkout -q -b hotfix/0.37.1 v0.37.0
	printf '## [0.37.1]\n\nthe fix.\n\n## [0.37.0]\n\nv1.\n' >CHANGELOG.md
	git commit -q -am "fix: the fix"
	git push -q origin main develop hotfix/0.37.1 --tags 2>/dev/null
	git fetch -q origin
}

# check NAME WANT_EXIT VERSION [MESSAGE]: runs hotfix_check VERSION in the
# current repository and checks its exit status, and that its output holds
# MESSAGE when given.
check() {
	local name="$1" want="$2" version="$3" msg="${4:-}" out
	out=$(bash -c 'source "$1" && hotfix_check "$2"' bash "$SCRIPT" "$version" 2>&1)
	judge "$name" "$?" "$want" "$out" "$msg"
}

# run NAME WANT_EXIT MESSAGE ARGS...: runs the script with ARGS.
run() {
	local name="$1" want="$2" msg="$3" out
	shift 3
	out=$(bash "$SCRIPT" "$@" 2>&1 </dev/null)
	judge "$name" "$?" "$want" "$out" "$msg"
}

# gate NAME WANT_MESSAGE JSON: runs pr_gate for head "h" on JSON and checks
# its output holds WANT_MESSAGE, or is empty when WANT_MESSAGE is "".
gate() {
	local name="$1" want="$2" out
	out=$(bash -c 'source "$1" && pr_gate h' bash "$SCRIPT" <<<"$3" 2>&1)
	if [ -z "$want" ] && [ -z "$out" ] || [ -n "$want" ] && [[ "$out" == *"$want"* ]]; then
		ok "$name"
	else
		fail "$name: output '$out', want '$want'"
	fi
}

judge() {
	local name="$1" got="$2" want="$3" out="$4" msg="$5"
	if [ "$got" -ne "$want" ]; then
		fail "$name: exit $got, want $want: $out"
	elif [ -n "$msg" ] && [[ "$out" != *"$msg"* ]]; then
		fail "$name: output $out, want it to contain $msg"
	else
		ok "$name"
	fi
}

# An rc tag on develop, not on main, leaves main's final tag the one to patch.
repo good
check "the next patch of main's final tag, an rc on develop" 0 0.37.1
check "an rc version" 1 0.37.1-rc1 "a hotfix has no rc"

repo rcmain
git push -q origin develop:main && git fetch -q origin
git reset -q --hard origin/main
printf '## [0.37.1]\n\n## [0.38.0-rc1]\n' >CHANGELOG.md
git commit -q -am "fix: on the rc" && git push -q -f origin hotfix/0.37.1 && git fetch -q origin
check "main moved to an rc" 1 0.37.1 "origin/main is not at v0.37.0"

repo outoforder
git tag -a -m v0.38.0 v0.38.0 develop && git push -q origin v0.38.0
check "a higher final tag main does not hold" 1 0.37.1 "origin/main is not at v0.38.0"

repo skipped
git checkout -q -b hotfix/0.37.2 && git push -q origin hotfix/0.37.2 && git fetch -q origin
check "a patch that skips one" 1 0.37.2 "want 0.37.1"

repo minor
git checkout -q -b hotfix/0.38.0 && git push -q origin hotfix/0.38.0 && git fetch -q origin
check "a minor bump" 1 0.38.0 "want 0.37.1"

repo wrongbranch
git checkout -q -b fix/other
check "another branch" 1 0.37.1 "not on hotfix/0.37.1"

repo dirty
echo x >>CHANGELOG.md
check "uncommitted changes" 1 0.37.1 "uncommitted changes"

repo unsynced
git commit -q --allow-empty -m "fix: more"
check "ahead of origin" 1 0.37.1 "not in sync"

repo unpushed
git push -q origin --delete hotfix/0.37.1 && git fetch -q --prune origin
check "not on origin" 1 0.37.1 "push it first"

repo nomain
git checkout -q main && git commit -q --allow-empty -m "fix: on main" && git push -q origin main && git checkout -q hotfix/0.37.1
git fetch -q origin
check "main moved past the branch" 1 0.37.1 "does not contain origin/main"

repo taggedorigin
git tag v0.37.1 && git push -q origin v0.37.1
check "the tag is on origin" 1 0.37.1 "already exists on origin"

# A rerun after the back-merge push failed: main and the tag are out, so only
# the back-merge is left.
repo released
git tag -a -m v0.37.1 v0.37.1 && git push -q origin HEAD:main v0.37.1 && git fetch -q origin
check "main and the tag pushed, develop not" 1 0.37.1 "the only step left is the back-merge"

# The same rerun from the detached HEAD a failed back-merge push leaves.
repo releaseddetached
git tag -a -m v0.37.1 v0.37.1 && git push -q origin HEAD:main v0.37.1 && git fetch -q origin
git switch -q --detach origin/develop
check "a rerun on back_merge's detached HEAD" 1 0.37.1 "the only step left is the back-merge"

repo mergedback
git tag -a -m v0.37.1 v0.37.1 && git push -q origin HEAD:main v0.37.1
git checkout -q develop && git merge -q -s ours -m "Merge v0.37.1" v0.37.1 && git push -q origin develop
git checkout -q hotfix/0.37.1 && git fetch -q origin
check "main, the tag and the back-merge pushed" 1 0.37.1 "nothing is left to do"

# A rerun after the tag push failed names the tag, not the next version.
repo taggedlocal
git tag v0.37.1
check "the tag is local only" 1 0.37.1 "exists here but not on origin"

# A branch cut from develop also contains main, and would release develop's
# unreleased code.
repo fromdevelop
git checkout -q -B hotfix/0.37.1 origin/develop
printf '## [0.37.1]\n\nthe fix.\n\n## [0.38.0-rc1]\n' >CHANGELOG.md
git commit -q -am "fix: on develop" && git push -q -f origin hotfix/0.37.1 && git fetch -q origin
check "a branch cut from develop" 1 0.37.1 "holds develop's commits past main"

# An earlier hotfix, v0.37.1, never merged back: main is off develop.
repo nobackmerge
git checkout -q main && git commit -q --allow-empty -m "fix: 0.37.1" && git tag -a -m v0.37.1 v0.37.1
git checkout -q -b hotfix/0.37.2
printf '## [0.37.2]\n\nanother fix.\n' >CHANGELOG.md
git commit -q -am "fix: another" && git push -q origin main hotfix/0.37.2 v0.37.1 && git fetch -q origin
check "the last hotfix never merged back" 1 0.37.2 "a hotfix was not merged back"

# With no vX.Y.Z tag on origin the check says so, rather than exit silently on
# grep's status under pipefail.
repo nofinal
git push -q origin --delete v0.37.0 && git tag -d v0.37.0 >/dev/null
check "no final tag on origin" 1 0.37.1 "origin has no final release tag"

repo nochangelog
printf '## [0.37.0]\n\nv1.\n' >CHANGELOG.md
git commit -q -am "docs: drop the section" && git push -q origin hotfix/0.37.1 && git fetch -q origin
check "no changelog section" 1 0.37.1 "no '## [0.37.1]' section"

repo args
git checkout -q -b fix/none
run "an unknown option" 1 "unknown option --force" --force 0.37.1
run "two versions" 1 "one version only" 0.37.1 0.37.2
run "no version" 1 "usage:" --ours
run "--ours after the version" 1 "not on hotfix/0.37.1" 0.37.1 --ours
run "--ours before the version" 1 "not on hotfix/0.37.1" --ours 0.37.1

# --ours keeps develop's tree but gives its CHANGELOG.md the hotfix's section.
if [ -z "$KEY" ]; then
	echo "skip: the --ours back-merge, since ssh-keygen isn't on the PATH to sign it"
else
	repo backmerge
	git tag -a -m v0.37.1 v0.37.1 && git push -q origin HEAD:main v0.37.1
	out=$(bash -c 'source "$1" && back_merge v0.37.1 1 0.37.0' bash "$SCRIPT" 2>&1)
	got=$?
	git fetch -q origin
	want=$'## [0.38.0-rc1]\n\nv2.\n\n## [0.37.1]\n\nthe fix.\n\n## [0.37.0]\n\nv1.'
	if [ "$got" -ne 0 ]; then
		fail "--ours back-merge: exit $got: $out"
	elif [ "$(git show origin/develop:CHANGELOG.md)" != "$want" ]; then
		fail "--ours back-merge: develop's CHANGELOG.md is $(git show origin/develop:CHANGELOG.md), want $want"
	elif [ "$(git show origin/develop:code)" != v2 ]; then
		fail "--ours back-merge: develop's code is $(git show origin/develop:code), want v2"
	elif ! git merge-base --is-ancestor v0.37.1 origin/develop; then
		fail "--ours back-merge: v0.37.1 is not an ancestor of develop"
	elif ! git cat-file commit origin/develop | grep -q '^gpgsig'; then
		fail "--ours back-merge: the merge is not signed"
	else
		ok "--ours back-merge"
	fi
fi

# A plain back-merge keeps develop's flake.nix version when develop has not
# bumped it since the tag. develop's CHANGELOG.md goes back to the tag's, so
# the merge has no conflict.
if [ -n "$KEY" ]; then
	repo backmergeplain
	git checkout -q develop && git checkout -q v0.37.0 -- CHANGELOG.md
	git commit -q -m "docs: no rc section" && git push -q origin develop
	git checkout -q hotfix/0.37.1
	printf '  version = "0.37.1";\n  vendorHash = "sha256-new";\n' >flake.nix
	git commit -q -am "chore(release): v0.37.1"
	git tag -a -m v0.37.1 v0.37.1 && git push -q origin HEAD:main HEAD:hotfix/0.37.1 v0.37.1
	out=$(bash -c 'source "$1" && back_merge v0.37.1 "" 0.37.0' bash "$SCRIPT" 2>&1)
	got=$?
	git fetch -q origin
	if [ "$got" -ne 0 ]; then
		fail "plain back-merge: exit $got: $out"
	elif [ "$(git show origin/develop:flake.nix)" != "$(printf '  version = "0.37.0";\n  vendorHash = "sha256-new";')" ]; then
		fail "plain back-merge: develop's flake.nix is $(git show origin/develop:flake.nix), want version 0.37.0 and the hotfix's vendorHash"
	elif ! git merge-base --is-ancestor v0.37.1 origin/develop; then
		fail "plain back-merge: v0.37.1 is not an ancestor of develop"
	elif [ "$(git show origin/develop:code)" != v2 ]; then
		fail "plain back-merge: develop's code is $(git show origin/develop:code), want v2"
	elif ! git cat-file commit origin/develop | grep -q '^gpgsig'; then
		fail "plain back-merge: the amended merge is not signed"
	else
		ok "plain back-merge keeps develop's flake.nix"
	fi
else
	echo "skip: the plain back-merge, since ssh-keygen isn't on the PATH to sign it"
fi

cd "$WORK" || exit 2

# The pull request gate. A is the author, B a reviewer.
OKCHECK='{"__typename":"CheckRun","name":"gate","status":"COMPLETED","conclusion":"SUCCESS"}'
APPROVED='{"state":"APPROVED","author":{"login":"B"},"authorAssociation":"COLLABORATOR","commit":{"oid":"h"}}'
pr() { echo "[{\"number\":7,\"author\":{\"login\":\"A\"},\"headRefOid\":\"$1\",\"latestReviews\":[$2],\"statusCheckRollup\":[$3]}]"; }
gate "approved and green" "" "$(pr h "$APPROVED" "$OKCHECK")"
gate "no pull request" "no single open pull request" "[]"
gate "the pull request at another head" "not at this head" "$(pr old "$APPROVED" "$OKCHECK")"
gate "no approval" "not approved at this head by a maintainer other than its author" "$(pr h "" "$OKCHECK")"
gate "only the author approved" "not approved at this head by a maintainer other than its author" "$(pr h '{"state":"APPROVED","author":{"login":"A"},"authorAssociation":"OWNER","commit":{"oid":"h"}}' "$OKCHECK")"
gate "only an outside account approved" "not approved at this head by a maintainer other than its author" "$(pr h '{"state":"APPROVED","author":{"login":"X"},"authorAssociation":"CONTRIBUTOR","commit":{"oid":"h"}}' "$OKCHECK")"
gate "a member approved" "" "$(pr h '{"state":"APPROVED","author":{"login":"M"},"authorAssociation":"MEMBER","commit":{"oid":"h"}}' "$OKCHECK")"
gate "approved at an earlier head" "not approved at this head" "$(pr h '{"state":"APPROVED","author":{"login":"B"},"authorAssociation":"COLLABORATOR","commit":{"oid":"old"}}' "$OKCHECK")"
gate "a change request" "has a change request" "$(pr h "$APPROVED,{\"state\":\"CHANGES_REQUESTED\",\"author\":{\"login\":\"C\"}}" "$OKCHECK")"
gate "no check" "no check run yet" "$(pr h "$APPROVED" "")"
gate "a check running" "checks still running: tests" "$(pr h "$APPROVED" "$OKCHECK,{\"__typename\":\"CheckRun\",\"name\":\"tests\",\"status\":\"IN_PROGRESS\",\"conclusion\":\"\"}")"
gate "a failed check" "did not pass: tests" "$(pr h "$APPROVED" "$OKCHECK,{\"__typename\":\"CheckRun\",\"name\":\"tests\",\"status\":\"COMPLETED\",\"conclusion\":\"FAILURE\"}")"
gate "a failed status" "did not pass: ci/x" "$(pr h "$APPROVED" "$OKCHECK,{\"__typename\":\"StatusContext\",\"context\":\"ci/x\",\"state\":\"FAILURE\"}")"

echo
echo "$ASSERTIONS passed, $FAILURES failed"
[ "$FAILURES" -eq 0 ]
