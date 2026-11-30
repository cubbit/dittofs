#!/usr/bin/env bash
# Tests for release-latest.sh: each case feeds a tag list and checks the
# three answers for one tag.
#
# Usage: ./release-latest_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/release-latest.sh"
FAILURES=0

# check NAME TAG WANT TAGS...: WANT is the three answers, as "true false true".
check() {
	local name="$1" tag="$2" want="$3" got
	shift 3
	got=$(printf '%s\n' "$@" | sh "$SCRIPT" "$tag" 2>/dev/null | cut -d= -f2 | tr '\n' ' ')
	if [ "${got% }" = "$want" ]; then
		echo "ok: $name"
	else
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: got $got, want $want"
	fi
}

TAGS=(v0.36.0 v0.36.1 v0.37.0 v0.38.0-rc1)
check "the newest final tag" v0.37.0 "true true true" "${TAGS[@]}"
check "an rc is never latest" v0.38.0-rc1 "false false false" "${TAGS[@]}"
check "an older minor's newest patch" v0.36.1 "false false true" "${TAGS[@]}"
check "an older patch" v0.36.0 "false false false" "${TAGS[@]}"
check "a stray tag does not freeze latest" v0.37.0 "true true true" v0.37.0 v1.2.3.1 v1.2.3rc1 v0.37.0.1
check "v0.1x sorts as a version, not as text" v0.10.0 "true true true" v0.9.0 v0.10.0
check "the major's newest, below another major" v1.4.0 "false true true" v1.4.0 v2.0.0
check "v1.1 is not v1.10's minor" v1.1.0 "false false true" v1.1.0 v1.10.0
check "ls-remote lines" v0.37.0 "true true true" "abc	refs/tags/v0.36.0" "def	refs/tags/v0.37.0"

# A failed tag listing leaves stdin empty, or with rc tags only: no answer.
refuse() {
	local name="$1" out
	shift
	if out=$(printf '%s\n' "$@" | sh "$SCRIPT" v0.37.0 2>/dev/null); then
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: exit 0 with $out, want exit 1"
	elif [ -n "$out" ]; then
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: printed $out, want nothing"
	else
		echo "ok: $name"
	fi
}
refuse "empty input"
refuse "rc tags only" v0.38.0-rc1

[ "$FAILURES" -eq 0 ] || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
