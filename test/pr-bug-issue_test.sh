#!/usr/bin/env bash
# Tests for pr-bug-issue.sh: each case writes a pull request as the fetch mode
# would, runs the judge on it, and checks its exit status and the message that
# names the rule.
#
# Usage: ./pr-bug-issue_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/pr-bug-issue.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# pr TITLE BODY LABELS LINKED: a pull request as JSON, LABELS and LINKED as
# JSON arrays.
pr() {
	jq -n --arg t "$1" --arg b "$2" --argjson l "$3" --argjson k "$4" \
		'{title: $t, body: $b, labels: $l, linked: $k}' >"$WORK/pr.json"
}

# issue N TITLE LABELS [HOW]: one linked issue.
issue() {
	jq -nc --argjson n "$1" --arg t "$2" --argjson l "$3" --arg h "${4:-closes}" \
		'{number: $n, title: $t, labels: $l, how: $h}'
}

# expect NAME WANT_EXIT WANT_TEXT: runs the judge on the last pr and checks the
# exit status, and that the output holds WANT_TEXT, or nothing when it is empty.
expect() {
	local name=$1 want=$2 text=$3 got out
	out=$(env -u GITHUB_ACTIONS bash "$SCRIPT" judge "$WORK/pr.json" 2>&1); got=$?
	if [ "$got" -ne "$want" ]; then
		fail "$name: exit $got, want $want; output: $out"
	elif [ -z "$text" ] && [ -n "$out" ]; then
		fail "$name: output $out, want none"
	elif [ -n "$text" ] && [[ "$out" != *"$text"* ]]; then
		fail "$name: output does not hold \"$text\": $out"
	else
		ok "$name"
	fi
}

bug=$(issue 10 "nfs: READDIR skips an entry" '["bug","nfs"]')
flaky=$(issue 11 "flaky: TestX: times out" '["bug","flaky"]')

pr "fix(nfs): keep the entry after a cookie reset" "" '[]' '[]'
expect "fix with no issue fails" 1 "names the issue it fixes"

pr "fix!: drop the old key" "" '[]' '[]'
expect "fix! with no issue fails" 1 "names the issue it fixes"

pr "fix(nfs): keep the entry" "" '["no-bug-issue"]' '[]'
expect "fix with no-bug-issue passes" 0 ""

pr "fix(nfs): keep the entry" "Closes #10" '[]' "[$bug]"
expect "fix closing a bug issue passes" 0 ""

pr "fix(nfs): keep the entry" "Part of #10" '[]' "[$(issue 10 "nfs: x" '["bug"]' part-of)]"
expect "fix naming a bug issue in part passes" 0 ""

pr "fix(nfs): keep the entry" "Closes #12" '[]' "[$(issue 12 "nfs: x" '["nfs"]')]"
expect "fix closing an unlabelled issue warns" 0 "no issue this fix names is labelled bug: #12"

pr "fix(journal): x" "Closes #13" '[]' "[$(issue 13 "flaky: TestY" '["bug","flaky","regression"]')]"
expect "flaky and regression together warn" 0 "#13 is labelled both flaky and regression"

pr "test(smb): count by the least batch" "Closes #14" '[]' "[$(issue 14 "flaky: TestZ: counts a stray byte" '[]')]"
expect "a flaky-titled issue without the label warns" 0 "#14 is titled as a flaky test but lacks the flaky label"

pr "test(journal): read the count before the fire" "Fixes a flaky timer test." '[]' '[]'
expect "a test PR speaking of a flake with no flaky issue warns" 0 "names no issue labelled flaky"

pr "test(journal): read the count before the fire" "Fixes a flaky timer test." '[]' "[$flaky]"
expect "a test PR closing its flaky issue passes" 0 ""

pr "test(journal): cover the empty journal" "" '[]' '[]'
expect "a test PR with no flake passes" 0 ""

pr "feat(nfs): add SEEK" "" '[]' '[]'
expect "a feat PR with no issue passes" 0 ""

pr "docs(fix): describe the fix rules" "" '[]' '[]'
expect "a fix scope is not a fix type" 0 ""

echo
echo "$ASSERTIONS passed, $FAILURES failed"
[ "$FAILURES" -eq 0 ]
