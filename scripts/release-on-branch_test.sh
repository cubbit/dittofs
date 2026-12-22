#!/usr/bin/env bash
# Tests for release-on-branch.sh: each case checks one tag on one commit of a
# scratch repository whose origin/main is an ancestor of origin/develop, and
# whose third commit is on neither.
#
# Usage: ./release-on-branch_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-on-branch.sh"
FAILURES=0

REPO=$(mktemp -d)
trap 'rm -rf "$REPO"' EXIT
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
git -C "$REPO" init -q
commit() { git -C "$REPO" -c user.name=t -c user.email=t@t commit -q --allow-empty -m "$1" && git -C "$REPO" rev-parse HEAD; }
ON_MAIN=$(commit main)
ON_DEVELOP=$(commit develop)
git -C "$REPO" checkout -q --detach "$ON_MAIN"
ON_NEITHER=$(commit neither)
git -C "$REPO" update-ref refs/remotes/origin/main "$ON_MAIN"
git -C "$REPO" update-ref refs/remotes/origin/develop "$ON_DEVELOP"

# check NAME WANT TAG COMMIT: WANT is "released" or "refused".
check() {
	local name="$1" want="$2" tag="$3" sha="$4" got out
	if out=$(cd "$REPO" && sh "$SCRIPT" "$tag" "$sha" 2>&1); then got=released; else got=refused; fi
	if [ "$got" = "$want" ]; then
		echo "ok: $name"
	else
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: got $got, want $want ($out)"
	fi
}

check "a final tag on main" released v0.37.0 "$ON_MAIN"
check "a final tag on develop alone" refused v0.38.0 "$ON_DEVELOP"
check "a final tag on neither branch" refused v0.38.0 "$ON_NEITHER"
check "an rc on develop" released v0.38.0-rc1 "$ON_DEVELOP"
check "an rc on a commit main and develop share" released v0.38.0-rc1 "$ON_MAIN"
check "an rc on neither branch" refused v0.38.0-rc1 "$ON_NEITHER"
check "a beta tag, even on main" refused v0.38.0-beta1 "$ON_MAIN"
check "a four-part tag, even on main" refused v0.37.0.1 "$ON_MAIN"
check "an rc without its number" refused v0.38.0-rc "$ON_DEVELOP"
git -C "$REPO" -c user.name=t -c user.email=t@t tag -a -m v0.37.0 v0.37.0 "$ON_MAIN"
git -C "$REPO" -c user.name=t -c user.email=t@t tag -a -m v0.38.0 v0.38.0 "$ON_DEVELOP"
check "an annotated tag's object on main" released v0.37.0 "$(git -C "$REPO" rev-parse v0.37.0)"
check "an annotated tag's object on develop alone" refused v0.38.0 "$(git -C "$REPO" rev-parse v0.38.0)"
check "a commit the repository lacks" refused v0.37.0 0123456789abcdef0123456789abcdef01234567

git -C "$REPO" update-ref -d refs/remotes/origin/main
check "main not fetched" refused v0.37.0 "$ON_MAIN"

[ "$FAILURES" -eq 0 ] || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
