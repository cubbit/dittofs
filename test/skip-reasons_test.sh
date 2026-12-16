#!/usr/bin/env bash
# Tests for skip-reasons.sh: skips that say why pass, and a skip with no reason fails unless a
# decision: comment on its line or right above it says why, naming the file and the line.
#
# Usage: test/skip-reasons_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/skip-reasons.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK=$(mktemp -d) || exit 1
trap 'rm -rf "$WORK"' EXIT

# A repository holding a_test.go, the clean base, and b_test.go with the given lines from line 3.
repo() {
	local dir
	dir=$(mktemp -d "$WORK/repo.XXXXXX")
	git -C "$dir" init -q
	cat >"$dir/a_test.go" <<'GO'
package a

func TestA(t *testing.T) {
	t.Skip("needs a kernel NFS server")
	t.Skipf("%s is not set", env)
	tb.Skip(why)
	b.Skip(
		"multi-line reason")
	s.T().Skip("suite reason")
	d.Skip(2)
	// a bare t.SkipNow() here would hide the test
	// decision: the fixture's own row stops here, so the harness sees a skip;
	// it runs once the harness reads skips some other way.
	t.SkipNow()
	t.Skip() // decision: the platform has no page cache to evict
}
GO
	{ printf 'package b\n\n'; printf '%s\n' "$@"; } >"$dir/b_test.go"
	mkdir -p "$dir/testdata"
	printf 'package c\n\nfunc TestC(t *testing.T) { t.SkipNow() }\n' >"$dir/testdata/c_test.go"
	git -C "$dir" add -A
	echo "$dir"
}

passes() {
	local out
	if out=$("$SCRIPT" "$(repo "${@:2}")" 2>&1); then
		ok "$1"
	else
		fail "$1: exit $?, output: $out"
	fi
}

# fails NAME AT LINE...: the check fails on b_test.go's lines and names b_test.go:AT.
fails() {
	local out status
	out=$("$SCRIPT" "$(repo "${@:3}")" 2>&1)
	status=$?
	if [ "$status" -ne 1 ]; then
		fail "$1: exit $status, want 1; output: $out"
	elif ! grep -q "^::error file=b_test.go,line=$2::" <<<"$out"; then
		fail "$1: no error naming b_test.go:$2 in: $out"
	elif ! grep -q 'Give it its reason' <<<"$out"; then
		fail "$1: the output says nothing of how to fix it: $out"
	else
		ok "$1"
	fi
}

passes "skips with a reason, or a decision: comment, pass" ''
fails "SkipNow with no decision" 3 '	t.SkipNow()'
fails "Skip with no argument" 3 '	t.Skip()'
fails "an empty reason" 3 '	tb.Skip("")'
fails "an empty raw reason" 3 '	t.Skipf(``)'
fails "a suite's bare skip" 3 '	s.T().SkipNow()'
fails "a decision: below the skip" 3 '	t.SkipNow()' '	// decision: below it'
fails "a decision: with code between it and the skip" 5 '	// decision: above other code' '	x := 1' '	t.SkipNow()'
fails "a decision: with a blank line between it and the skip" 5 '	// decision: above a blank line' '' '	t.SkipNow()'

echo
echo "$ASSERTIONS passed, $FAILURES failed"
[ "$FAILURES" -eq 0 ]
