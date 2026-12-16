#!/usr/bin/env bash
# Tests for no-comment-references.sh: a tree whose comments name only the code passes, and
# each kind of reference in a comment fails it, naming the file and the line.
#
# Usage: test/no-comment-references_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/no-comment-references.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK=$(mktemp -d) || exit 1
trap 'rm -rf "$WORK"' EXIT

# A repository holding a.go, the clean base, and b.go with the given lines.
repo() {
	local dir
	dir=$(mktemp -d "$WORK/repo.XXXXXX")
	git -C "$dir" init -q
	cat >"$dir/a.go" <<'GO'
package a

// Get reads the block, as RFC 3 §2.4 rules, and S2 holds its slot (R26, D13).
// Phase 1 commits the copy; %#08x prints it; see https://example.com/x#12.
var url = "https://github.com/cubbit/dittofs/issues/1" // a fixture's link
var tag = "#1234"                                       // the shape the parser reads
GO
	printf '%s\n' "$@" >"$dir/b.go"
	mkdir -p "$dir/testdata"
	printf '// fixed in #77\n' >"$dir/testdata/c.go"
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

# fails NAME LINE...: the check fails on b.go's lines and names b.go:1.
fails() {
	local out status
	out=$("$SCRIPT" "$(repo "${@:2}")" 2>&1)
	status=$?
	if [ "$status" -ne 1 ]; then
		fail "$1: exit $status, want 1; output: $out"
	elif ! grep -q '^::error file=b.go,line=1::' <<<"$out"; then
		fail "$1: no error naming b.go:1 in: $out"
	elif ! grep -q 'write out what the reference stood for' <<<"$out"; then
		fail "$1: the output says nothing of how to fix it: $out"
	else
		ok "$1"
	fi
}

passes "comments that name only the code, RFC rows and URLs pass" 'package b'
fails "an issue number in a comment" '// a retry, as #6499 found' 'package b'
fails "a number after its opening parenthesis" 'x := 1 // the shape (#1432)' 'package b'
fails "an issue's URL" '// see https://github.com/cubbit/dittofs/issues/42' 'package b'
fails "a pull request's URL" '// from github.com/cubbit/dittofs/pull/7' 'package b'
fails "a plan's subtask" "// T5.11's close drains it" 'package b'
fails "an epic by number" '// the index epic 9 builds' 'package b'
fails "an epic capitalised" '// Epics 4 and 6 own it' 'package b'
fails "a path into the plans" '// as .planning/rfc-3.md says' 'package b'
fails "a comment after a URL in a string" 'var u = "https://x.io/a" // tracked in #12' 'package b'

echo
echo "$ASSERTIONS passed, $FAILURES failed"
[ "$FAILURES" -eq 0 ]
