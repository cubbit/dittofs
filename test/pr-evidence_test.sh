#!/usr/bin/env bash
# Tests for pr-evidence.sh: each case writes a pull request body, runs the
# check on it, and checks its exit status and the message that names the rule.
# Two cases read the pull request template itself, so the check and the
# template cannot drift apart: the template as it stands fails, and filled in
# it passes.
#
# Usage: ./pr-evidence_test.sh

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SCRIPT="$ROOT/test/pr-evidence.sh"
TEMPLATE="$ROOT/.github/pull_request_template.md"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# body TEXT: the pull request body, with printf's escapes.
body() { printf '%b' "$1" >"$WORK/body.md"; }

# testing FAILS RAN: a body whose Testing section holds the two fields.
testing() {
	body "# Description\n\nKeeps the entry.\n\n## Testing\n\n- **Fails without the fix:** $1\n- **Ran:** $2\n\n## Checklist\n\n- [x] Self-review\n"
}

# expect NAME WANT_EXIT WANT_TEXT: runs the check on the last body and checks
# the exit status, and that the output holds WANT_TEXT, or nothing when it is
# empty.
expect() {
	local name=$1 want=$2 text=$3 got out
	out=$(env -u GITHUB_ACTIONS bash "$SCRIPT" "$WORK/body.md" 2>&1); got=$?
	judge_run "$name" "$want" "$text" "$got" "$out"
}

# expect_within NAME SECONDS WANT_EXIT WANT_TEXT: expect, but the check must
# end within SECONDS, or it fails and is killed with all it started.
expect_within() {
	local name=$1 limit=$2 want=$3 text=$4 pid deadline
	set -m   # its own process group, so a kill reaches its awk too
	env -u GITHUB_ACTIONS bash "$SCRIPT" "$WORK/body.md" >"$WORK/out" 2>&1 &
	pid=$!
	set +m
	deadline=$((SECONDS + limit))
	while kill -0 "$pid" 2>/dev/null && [ "$SECONDS" -lt "$deadline" ]; do sleep 0.2; done
	if kill -0 "$pid" 2>/dev/null; then
		kill -- -"$pid" 2>/dev/null
		wait "$pid" 2>/dev/null
		fail "$name: still running after ${limit}s"
		return
	fi
	wait "$pid"
	judge_run "$name" "$want" "$text" "$?" "$(cat "$WORK/out")"
}

# judge_run NAME WANT_EXIT WANT_TEXT GOT_EXIT OUTPUT
judge_run() {
	local name=$1 want=$2 text=$3 got=$4 out=$5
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

FAILS='`TestKeepsEntry`, run on the base: `readdir_test.go:41: got 2 entries, want 3`'
RAN='`go test -race ./pkg/nfs/...` locally; CI on this PR'

testing "$FAILS" "$RAN"
expect "a filled body passes" 0 ""

testing 'not applicable: a docs-only change' 'CI on this PR'
expect "not applicable with a reason passes" 0 ""

testing 'N/A, the refactor changes no behavior' "$RAN"
expect "n/a with a reason passes" 0 ""

body "# Description\n\nKeeps the entry.\n\n## Checklist\n\n- [x] Self-review\n"
expect "no Testing section fails" 1 'no Testing section'

body "# Description\n\n## Testing Instructions\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
expect "Testing Instructions is not the Testing section" 1 'no Testing section'

body "# Description\n\n## Testing\n\n- **Fails without the fix:** $FAILS\n\n## Additional Notes\n\n- **Ran:** $RAN\n"
expect "a field outside the Testing section does not count" 1 'has no "Ran:" field'

testing "$FAILS" ""
expect "an empty field fails" 1 '"Ran:" is empty'

testing "<!-- the line it fails on -->" "$RAN"
expect "a field holding only a comment is empty" 1 '"Fails without the fix:" is empty'

testing "$FAILS" "-"
expect "a field holding only punctuation is empty" 1 '"Ran:" is empty'

body "## Testing\n\n- **Fails without the fix:**\n- \`go test ./pkg/nfs/...\` locally\n- **Ran:** $RAN\n"
expect "a list item that is not indented ends the field" 1 '"Fails without the fix:" is empty'

testing 'not applicable' "$RAN"
expect "not applicable with no reason fails" 1 "says not applicable with no reason"

testing "$FAILS" 'Not applicable:  '
expect "not applicable with an empty reason fails" 1 "says not applicable with no reason"

testing 'n/a' "$RAN"
expect "n/a with no reason fails" 1 "says not applicable with no reason"

testing 'not applicable: <why>' "$RAN"
expect "not applicable with the template's <why> fails" 1 "placeholder <why>"

testing "$FAILS" '`go test ./pkg/nfs/...` on <local, CI, or ditto-run job N>'
expect "a placeholder left beside the evidence fails" 1 "placeholder <local, CI, or ditto-run job N>"

cp "$TEMPLATE" "$WORK/body.md"
expect "the template as it stands fails" 1 "\"Fails without the fix:\" still holds the template's placeholder"

# The template with both fields filled: every placeholder line replaced.
awk -v f="$FAILS" -v r="$RAN" '
	/^- \*\*Fails without the fix:\*\* </ { print "- **Fails without the fix:** " f; next }
	/^- \*\*Ran:\*\* </ { print "- **Ran:** " r; next }
	{ print }
' "$TEMPLATE" >"$WORK/body.md"
expect "the template filled in passes" 0 ""

body "## Testing\n\n**Fails without the fix**: $FAILS\n\nRan: $RAN\n"
expect "labels without a list or with the colon outside the bold pass" 0 ""

body "## Testing\n\n- **Fails without the fix:**\n  \`\`\`text\n  # on the base\n  readdir_test.go:41: got 2 entries, want 3\n  \`\`\`\n- **Ran:**\n  - \`go test ./pkg/nfs/...\` locally\n  - ditto-run job 412 on ditto\n"
expect "evidence on the lines below the label, in a code block or a list, passes" 0 ""

body "## Testing\r\n\r\n- **Fails without the fix:** not applicable: docs only\r\n- **Ran:** CI on this PR\r\n"
expect "a body with CRLF line ends, as the web editor saves it, passes" 0 ""

body ""
expect "an empty body fails" 1 'no Testing section'

# The section's heading: any level, without its marks or a trailing colon.
for h in '# Testing' '### Testing' '## Testing:' '## **Testing**'; do
	body "# Description\n\n$h\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
	expect "a heading written $h opens the section" 0 ""
done

body "## Testing\n\n### Details\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
expect "a lower heading inside the section does not close it" 0 ""

body "### Testing\n\n- **Fails without the fix:** $FAILS\n\n### Notes\n\n- **Ran:** $RAN\n"
expect "a heading of the same level closes the section" 1 'has no "Ran:" field'

body "# Testing\n\n- **Fails without the fix:** $FAILS\n\n## Notes\n\n- **Ran:** $RAN\n"
expect "a level-2 heading closes a level-1 Testing section" 1 'has no "Ran:" field'

# Labels in a numbered list, behind a checkbox, or with a note.
body "## Testing\n\n1. **Fails without the fix:** $FAILS\n2. **Ran:** $RAN\n"
expect "labels in a numbered list pass" 0 ""

body "## Testing\n\n- [x] **Fails without the fix:** $FAILS\n- [X] **Ran:** $RAN\n"
expect "labels behind a checkbox pass" 0 ""

body "## Testing\n\n- **Fails without the fix (TestKeepsEntry):** $FAILS\n- **Ran** (locally): $RAN\n"
expect "labels with a note in brackets pass" 0 ""

# A paragraph after a blank line is not the field's.
body "## Testing\n\n- **Fails without the fix:**\n\nThis also renames the cookie helper.\n\n- **Ran:** $RAN\n"
expect "a paragraph after a blank line does not fill an empty field" 1 '"Fails without the fix:" is empty'

body "## Testing\n\n- **Fails without the fix:**\n\n  $FAILS\n- **Ran:** $RAN\n"
expect "an indented line after a blank line goes on with the field" 0 ""

body "## Testing\n\n- **Fails without the fix:**\n<!-- quote the failing line -->\n$FAILS\n- **Ran:** $RAN\n"
expect "a line that is only a comment is not a blank line" 0 ""

body "## Testing\n\n- **Fails without the fix:**\n<!-- quote the line\n\nthe test fails on -->\n$FAILS\n- **Ran:** $RAN\n"
expect "a blank line inside a comment is not a blank line" 0 ""

body "## Testing\n\n- **Fails without the fix:** $FAILS\n- **Ran:**\n\n\`\`\`sh\ngo test ./pkg/nfs/...\n\`\`\`\n"
expect "a fence after a blank line goes on with the field" 0 ""

# A placeholder counts only outside code.
testing "$FAILS" '`dfs <command>` locally, and on CI'
expect "a <command> quoted as code is evidence" 0 ""

body "## Testing\n\n- **Fails without the fix:**\n  \`\`\`text\n  usage: dfs <command>\n  \`\`\`\n- **Ran:** $RAN\n"
expect "a <command> in a code block is evidence" 0 ""

testing "$FAILS" '<command> on CI'
expect "a <command> left outside code fails" 1 "placeholder <command>"

testing "$FAILS" '``dfs <command>`` locally'
expect "a <command> in a double-backtick span is evidence" 0 ""

testing "$FAILS" '``a`b <command>`` locally'
expect "a span closes only on a run as long as the one that opened it" 0 ""

testing "$FAILS" '`<command> on CI'
expect "a backtick with no match hides no placeholder" 1 "placeholder <command>"

testing "$FAILS" 'CI, <comm`and>'
expect "a backtick with no match keeps the texts beside it apart" 0 ""

body "## Testing\n\n- **Fails without the fix:** $FAILS\n- **Ran:** CI, and the usage:\n\n      usage: dfs <command>\n"
expect "a <command> in an indented code block still counts" 1 "placeholder <command>"

body "## Testing\n\n- **Fails without the fix:** $FAILS\n- **Ran:** \`dfs\n  <command>\` locally\n"
expect "a code span across two lines hides no placeholder" 1 "placeholder <command>"

# The output separator: a body that holds it cannot split a field.
body "## Testing\n\n- **Fails without the fix:** not applicable:\037a docs-only change\n- **Ran:** $RAN\n"
expect "a unit separator in a field does not split it" 0 ""

# A fence closes only on its own character, at least as long as it opened.
body "## Testing\n\n\`\`\`\`markdown\n\`\`\`\n# not a heading\n\`\`\`\n\`\`\`\`\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
expect "a shorter fence inside a longer one does not close it" 0 ""

body "## Testing\n\n\`\`\`text\n    \`\`\`\n# not a heading\n\`\`\`\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
expect "a fence line indented four columns past the opener does not close it" 0 ""

body "## Testing\n\n\`\`\`text\n\t\`\`\`\n# not a heading\n\`\`\`\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
expect "a tab indents a fence line four columns" 0 ""

body "## Testing\n\n- **Fails without the fix:**\n  - on the base:\n    \`\`\`text\n    readdir_test.go:41: got 2 entries, want 3\n    \`\`\`\n- **Ran:** $RAN\n"
expect "a fence in a nested list closes at its own indentation" 0 ""

body "## Testing\n\n\`\`\`x\`\`\` is a note\n\n- **Fails without the fix:** $FAILS\n- **Ran:** $RAN\n"
expect "a backtick line with a backtick after its run opens no fence" 0 ""

# A long line of backtick runs that never close, then pairs of single ones:
# one pass over the line takes about a second, a walk that rescans the rest of
# the line at each run takes minutes. The placeholder at its end shows the
# whole line was read.
awk 'BEGIN {
	printf "## Testing\n\n- **Fails without the fix:** x\n- **Ran:** "
	for (k = 3; k <= 7; k++) { for (i = 0; i < k; i++) printf "`"; printf " " }
	for (i = 0; i < 600000; i++) printf "` "
	print "CI, <command>"
}' >"$WORK/body.md"
expect_within "a 1.2 MB line of backtick runs is read in one pass" 20 1 "placeholder <command>"

# Every failure is reported, not only the first.
testing "" ""
expect "both fields empty report both" 1 '"Fails without the fix:" is empty'
expect "both fields empty report Ran too" 1 '"Ran:" is empty'

echo
echo "$ASSERTIONS passed, $FAILURES failed"
[ "$FAILURES" -eq 0 ]
