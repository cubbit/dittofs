#!/usr/bin/env bash
# Tests for p0-alerts.sh: the Slack notice for an issue set to P0. Every
# decision of the sweep is a function of its input, judged here in tables:
# nothing runs gh or curl, and nothing stands in for GitHub or Slack.
#
# Usage: .github/scripts/p0-alerts_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/p0-alerts.sh"
# shellcheck source=p0-alerts.sh source-path=SCRIPTDIR
source "$SCRIPT"
set +e
FAILURES=0

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }
same() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: got [$2], want [$3]"; fi; }
# status COMMAND...: COMMAND's exit status, its output dropped.
status() { "$@" >/dev/null 2>&1; echo $?; }

OPTIONS='[{"name": "P0/Critical"}, {"name": "P1/High"}, {"name": "P2/Medium"}, {"name": "P3/Low"}]'

# issue NUMBER PRIORITY BOARD [LABEL [ARCHIVED]]: one issue as a page holds
# it, on BOARD with PRIORITY ("" for none) and the board's real Priority
# options, or on no board when BOARD is "".
issue() {
	jq -nc --argjson n "$1" --arg p "$2" --arg board "$3" --arg label "${4:-bug}" \
		--argjson archived "${5:-false}" --argjson options "$OPTIONS" '{
		number: $n, title: "issue \($n)", url: "https://github.com/o/r/issues/\($n)",
		labels: {nodes: [{name: $label}]},
		projectItems: {nodes: (if $board == "" then [] else [{isArchived: $archived,
			project: {url: $board, field: {options: $options}},
			fieldValueByName: (if $p == "" then null else {name: $p} end)}] end)}}'
}

# page ISSUE...: a page as the API answers it.
page() {
	jq -sc '{data: {repository: {issues: {pageInfo: {hasNextPage: false, endCursor: null}, nodes: .}}}}' <<<"$(printf '%s\n' "$@")"
}

# picked ISSUE: pick's numbers for a page holding ISSUE alone.
picked() { page "$1" | pick | jq -r .number; }

# item NUMBER TITLE: one of pick's lines.
item() {
	jq -nc --argjson n "$1" --arg t "$2" '{number: $n, title: $t, url: "https://github.com/o/r/issues/\($n)"}'
}

OTHER=https://github.com/orgs/cubbit/projects/7
ELSEWHERE=https://github.com/users/someone/projects/20

# pick: an issue P0 on the board and not yet labelled, and nothing else.
same "pick takes an issue P0 on the board" "$(picked "$(issue 1 P0/Critical "$BOARD")")" 1
same "pick leaves an issue already labelled" "$(picked "$(issue 2 P0/Critical "$BOARD" p0-posted)")" ""
same "pick leaves a label in another case, as GitHub matches it" "$(picked "$(issue 3 P0/Critical "$BOARD" P0-Posted)")" ""
same "pick takes an issue with another label" "$(picked "$(issue 4 P0/Critical "$BOARD" flaky)")" 4
same "pick leaves a lower priority" "$(picked "$(issue 5 P1/High "$BOARD")")" ""
same "pick leaves an issue on the board with no priority" "$(picked "$(issue 6 "" "$BOARD")")" ""
same "pick leaves P0 on another board" "$(picked "$(issue 7 P0/Critical "$OTHER")")" ""
same "pick leaves P0 on another owner's board 20" "$(picked "$(issue 8 P0/Critical "$ELSEWHERE")")" ""
same "pick leaves an issue on no board" "$(picked "$(issue 9 "" "")")" ""
same "pick leaves an issue archived off the board" "$(picked "$(issue 10 P0/Critical "$BOARD" bug true)")" ""
same "pick takes the issues of every page" \
	"$({ page "$(issue 1 P0/Critical "$BOARD")" "$(issue 5 P1/High "$BOARD")"
		page "$(issue 4 P0/Critical "$BOARD")"; } | pick | jq -r .number | tr '\n' ' ')" "1 4 "
same "pick keeps what the message needs" "$(page "$(issue 1 P0/Critical "$BOARD")" | pick)" \
	'{"number":1,"title":"issue 1","url":"https://github.com/o/r/issues/1"}'

# check_board: an issue on the board has a Priority, of a field with a P0
# option, or the run fails rather than staying green and silent.
same "check_board holds when an issue on the board has a Priority" \
	"$(status check_board <<<"$(page "$(issue 5 P1/High "$BOARD")")")" 0
same "check_board holds on any page" \
	"$(status check_board <<<"$(page "$(issue 9 "" "")"; page "$(issue 5 P1/High "$BOARD")")")" 0
same "check_board fails with no open issue at all" "$(status check_board <<<"$(page)")" 1
same "check_board fails with no issue on the board, as when the token loses it" \
	"$(status check_board <<<"$(page "$(issue 7 P0/Critical "$OTHER")" "$(issue 9 "" "")")")" 1
same "check_board fails when no issue on the board has a Priority" \
	"$(status check_board <<<"$(page "$(issue 6 "" "$BOARD")")")" 1
same "check_board fails when the field is renamed" \
	"$(status check_board <<<"$(page "$(issue 1 P0/Critical "$BOARD" |
		jq -c '.projectItems.nodes[0] |= (.project.field = null | .fieldValueByName = null)')")")" 1
same "check_board fails when the P0 option is renamed" \
	"$(status check_board <<<"$(page "$(OPTIONS='[{"name": "Critical"}, {"name": "P1/High"}]' issue 1 Critical "$BOARD")")")" 1
same "check_board says why it fails" "$(check_board <<<"$(page)" 2>&1 >/dev/null)" \
	"no open issue on $BOARD has a Priority of a field with an option starting P0: the field or the option was renamed, or PROJECT_TOKEN no longer reads the board"

# message: the title can make no link or mention, and nothing that
# reorders or splits the line survives; any other character does.
same "message links the issue and names its title" "$(message "$(item 7 "a crash on start")")" \
	'P0: <https://github.com/o/r/issues/7|#7> a crash on start'
same "message escapes &, < and >" "$(message "$(item 7 '<!channel> & <https://x|y>')")" \
	'P0: <https://github.com/o/r/issues/7|#7> &lt;!channel&gt; &amp; &lt;https://x|y&gt;'
same "message strips bidi overrides and line separators" \
	"$(message '{"number": 7, "title": "good‮evil end⁦x⁩", "url": "https://github.com/o/r/issues/7"}')" \
	'P0: <https://github.com/o/r/issues/7|#7> goodevilendx'
same "message strips line breaks and tabs" \
	"$(message '{"number": 7, "title": "one\ntwo\r\tthree", "url": "https://github.com/o/r/issues/7"}')" \
	'P0: <https://github.com/o/r/issues/7|#7> onetwothree'
same "message keeps every other character" "$(message "$(jq -nc '{number: 7, title: "café ✓ 日本", url: "https://github.com/o/r/issues/7"}')")" \
	"$(jq -rn '"P0: <https://github.com/o/r/issues/7|#7> café ✓ 日本"')"

# batch: up to MAX_POSTS post one by one; one more makes the one message.
same "batch is nothing for 10" "$(batch 10)" ""
same "batch is one message for 11" "$(batch 11)" \
	'P0: 11 issues are newly P0, too many to post one by one: see <https://github.com/orgs/cubbit/projects/20|the board>'

# plan: one by one, each issue labelled, then posted; a batch posted, then
# each issue labelled.
same "plan for nothing is nothing" "$(plan "")" ""
same "plan labels each issue, then posts it" "$(plan "$(item 1 "first"; item 12 "second")")" \
	"$(printf '%s\n' 'label 1' 'post 1 P0: <https://github.com/o/r/issues/1|#1> first' \
		'label 12' 'post 12 P0: <https://github.com/o/r/issues/12|#12> second')"
ten=$(for n in $(seq 10); do item "$n" "t"; done)
same "plan posts 10 one by one, with no batch" "$(plan "$ten" | grep -c '^post [0-9]') $(plan "$ten" | grep -c '^post -')" "10 0"
same "plan keeps a step a line whatever the title" "$(plan "$(item 1 $'two\nlines')" | wc -l | tr -d ' ')" 2
eleven=$(for n in $(seq 11); do item "$n" "t"; done)
same "plan posts 11 as one message, then labels each" "$(plan "$eleven")" \
	"$(echo "post - $(batch 11)"; for n in $(seq 11); do echo "label $n"; done)"

# rest: what a step's outcome leaves of the steps after it.
one_by_one=$(printf '%s\n' 'label 1' 'post 1 P0: one' 'label 12' 'post 12 P0: twelve')
same "rest after a step that held is the steps after it" "$(rest "$one_by_one" held)" \
	"$(printf '%s\n' 'post 1 P0: one' 'label 12' 'post 12 P0: twelve')"
same "rest after a failed label drops its issue's post, and only it" "$(rest "$one_by_one" failed)" \
	"$(printf '%s\n' 'label 12' 'post 12 P0: twelve')"
same "rest after a failed post gives its label back first" "$(rest "$(sed 1d <<<"$one_by_one")" failed)" \
	"$(printf '%s\n' 'unlabel 1' 'label 12' 'post 12 P0: twelve')"
same "rest after a failed give-back is the steps after it" "$(rest "$(printf '%s\n' 'unlabel 1' 'label 12')" failed)" 'label 12'
same "rest after the last step is nothing" "$(rest 'post 12 P0: twelve' held)" ""
batched=$(printf '%s\n' 'post - P0: 11 issues' 'label 1' 'label 2')
same "rest after the batch's post is its labels" "$(rest "$batched" held)" "$(printf '%s\n' 'label 1' 'label 2')"
same "rest after a refused batch labels nothing" "$(rest "$batched" failed)" ""
same "rest after a failed label of the batch keeps the others" "$(rest "$(sed 1d <<<"$batched")" failed)" 'label 2'

# walk STEPS OUTCOME...: the steps a run takes when each ends with the next
# OUTCOME, through rest alone, as "label 1" and the like.
walk() {
	local steps=$1 action number
	shift
	while [ -n "$steps" ] && [ $# -gt 0 ]; do
		read -r action number _ <<<"$steps"
		printf '%s %s:%s ' "$action" "$number" "$1"
		steps=$(rest "$steps" "$1")
		shift
	done
	[ -z "$steps" ] || printf 'left: %s' "$(tr '\n' ',' <<<"$steps")"
}
two=$(plan "$(item 1 "first"; item 12 "second")")
same "a refused post gives its label back and the next issue still posts" \
	"$(walk "$two" held failed held held held)" "label 1:held post 1:failed unlabel 1:held label 12:held post 12:held "
same "a failed label posts nothing of its issue and the next one still" \
	"$(walk "$two" failed held held)" "label 1:failed label 12:held post 12:held "
same "11 at once post once, then label each" \
	"$(walk "$(plan "$eleven")" held held held held held held held held held held held held)" \
	"post -:held $(for n in $(seq 11); do printf 'label %s:held ' "$n"; done)"

# payload: the text as Slack's JSON, with the link's previews off.
same "payload carries the text, previews off" "$(payload 'P0: "a" \b')" \
	'{"text":"P0: \"a\" \\b","unfurl_links":false,"unfurl_media":false}'

# delivered: a 2xx with curl's exit 0, and nothing else.
delivered_is() { same "delivered: curl exit $1, HTTP [$2]" "$(status delivered "$1" "$2")" "$3"; }
delivered_is 0 200 0
delivered_is 0 204 0
delivered_is 0 301 1
delivered_is 0 302 1
delivered_is 0 307 1
delivered_is 0 308 1
delivered_is 22 400 1
delivered_is 22 404 1
delivered_is 22 500 1
delivered_is 7 000 1
delivered_is 28 000 1
delivered_is 1 000 1
delivered_is 18 200 1
delivered_is 0 "" 1

# The modes. Off without either secret: green, reading and posting nothing,
# so with nothing on PATH it still ends well.
NONE=$(mktemp -d)
trap 'rm -rf "$NONE"' EXIT
for missing in PROJECT_TOKEN SLACK_WEBHOOK_URL; do
	out=$(env PATH="$NONE" PROJECT_TOKEN=token SLACK_WEBHOOK_URL=https://hooks.invalid/x "$missing=" "$BASH" "$SCRIPT" sweep 2>&1)
	same "sweep without $missing is off and green" "$?:${out%%:*}" 0:off
done
out=$(env PATH="$NONE" "$BASH" "$SCRIPT" notify 2>&1)
same "an unknown mode is a usage error" "$?:$out" "1:usage: $SCRIPT sweep"
out=$(env PATH="$NONE" "$BASH" "$SCRIPT" 2>&1)
same "no mode is a usage error" "$?:$out" "1:usage: $SCRIPT sweep"

if [ "$FAILURES" -ne 0 ]; then
	echo "$FAILURES failed"
	exit 1
fi
echo "all passed"
