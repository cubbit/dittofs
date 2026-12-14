#!/usr/bin/env bash
# Tests for p0-alerts.sh: the Slack notice for an issue set to P0 or opened
# as develop gone red. Every
# decision of the sweep is a function of its input, judged here in tables.
# announce and run, the sweep's loop, take the command that carries out a
# step, and run here with each step's outcome given as data. Nothing runs
# gh or curl.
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

# closed ISSUE: ISSUE closed, as read_marked's pages hold it.
closed() { jq -c '.state = "CLOSED"' <<<"$1"; }

# marked ISSUE: ISSUE with the mark added to its labels.
marked() { jq -c '.labels.nodes += [{name: "p0-posted"}]' <<<"$1"; }

# item NUMBER TITLE [KIND]: one of pick's lines, of KIND, P0 unless given.
item() {
	jq -nc --argjson n "$1" --arg t "$2" --arg kind "${3:-P0}" \
		'{number: $n, title: $t, url: "https://github.com/o/r/issues/\($n)", kind: $kind}'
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
	'{"number":1,"title":"issue 1","url":"https://github.com/o/r/issues/1","kind":"P0"}'
same "pick takes a develop-red issue on no board, as develop red" "$(page "$(issue 11 "" "" develop-red)" | pick | jq -r '"\(.number) \(.kind)"')" \
	"11 Develop red"
same "pick takes a develop-red issue in another case" "$(picked "$(issue 12 "" "" Develop-Red)")" 12
same "pick takes a develop-red issue of a lower priority" "$(picked "$(issue 13 P1/High "$BOARD" develop-red)")" 13
same "pick posts an issue P0 and red once, as P0" "$(page "$(issue 14 P0/Critical "$BOARD" develop-red)" | pick | jq -r '"\(.number) \(.kind)"')" \
	"14 P0"
same "pick leaves a develop-red issue already posted" "$(page "$(marked "$(issue 15 "" "" develop-red)")" | pick)" ""

# unmark: each closed issue MARKED_QUERY read, which reads only marked
# ones, has its mark taken off, up to MAX_CLEARS, and nothing else.
same "unmark takes the mark off a closed issue" "$(page "$(closed "$(marked "$(issue 15 "" "" develop-red)")")" | unmark)" "clear 15"
same "unmark takes the mark off a closed P0 issue too" "$(page "$(closed "$(issue 2 P0/Critical "$BOARD" p0-posted)")" | unmark)" "clear 2"
same "unmark leaves an issue not closed" "$(page "$(marked "$(issue 15 "" "" develop-red)")" | unmark)" ""
same "unmark takes the issues of every page" \
	"$({ page "$(closed "$(issue 2 "" "" p0-posted)")"; page "$(closed "$(issue 3 "" "" p0-posted)")"; } | unmark | tr '\n' ' ')" "clear 2 clear 3 "
same "unmark takes the first MAX_CLEARS, across pages" \
	"$({ page "$(closed "$(issue 2 "" "" p0-posted)")" "$(closed "$(issue 3 "" "" p0-posted)")"
		page "$(closed "$(issue 4 "" "" p0-posted)")"; } | MAX_CLEARS=2 unmark | tr '\n' ' ')" "clear 2 clear 3 "
same "unmark of no page is nothing" "$(unmark <<<"")" ""
same "unmark fails on pages that do not read, clearing nothing" \
	"$({ page "$(closed "$(issue 2 "" "" p0-posted)")"; echo '{'; } | unmark 2>/dev/null || echo failed)" failed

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
	"no open issue on $BOARD has a Priority of a field with an option starting P0: the field or the option was renamed, PROJECT_TOKEN no longer reads the board, or no open issue there has a Priority"

# message: the title can make no link or mention; what could reorder the
# line goes, and what could split it becomes a space; any other character
# survives.
same "message links the issue and names its title" "$(message "$(item 7 "a crash on start")")" \
	'P0: <https://github.com/o/r/issues/7|#7> a crash on start'
same "message escapes &, < and >" "$(message "$(item 7 '<!channel> & <https://x|y>')")" \
	'P0: <https://github.com/o/r/issues/7|#7> &lt;!channel&gt; &amp; &lt;https://x|y&gt;'
same "message strips bidi overrides and makes a line separator a space" \
	"$(message "$(jq -nc '{number: 7, title: "good\u202eevil\u2028end\u2066x\u2069", url: "https://github.com/o/r/issues/7", kind: "P0"}')")" \
	'P0: <https://github.com/o/r/issues/7|#7> goodevil endx'
same "message makes each run of line breaks and tabs one space" \
	"$(message '{"number": 7, "title": "one\ntwo\r\tthree", "url": "https://github.com/o/r/issues/7", "kind": "P0"}')" \
	'P0: <https://github.com/o/r/issues/7|#7> one two three'
same "message heads a develop-red issue so" "$(message "$(item 7 "a crash on start" "Develop red")")" \
	"Develop red: <https://github.com/o/r/issues/7|#7> a crash on start"
same "message keeps every other character" "$(message "$(jq -nc '{number: 7, title: "café ✓ 日本", url: "https://github.com/o/r/issues/7", kind: "P0"}')")" \
	"$(jq -rn '"P0: <https://github.com/o/r/issues/7|#7> café ✓ 日本"')"

# batch: up to MAX_POSTS post one by one; one more makes the one message.
same "batch is nothing for 10" "$(batch 10)" ""
same "batch is one message for 11" "$(batch 11)" \
	'P0 or develop red: 11 issues are not yet posted, too many to post one by one: see <https://github.com/orgs/cubbit/projects/20|the board> and <https://github.com/cubbit/dittofs/issues?q=is%3Aopen+label%3Adevelop-red|the develop-red issues>'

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
eleven_red=$(for n in $(seq 11); do item "$n" "t" "Develop red"; done)
same "plan posts 11 red ones as one message too" "$(plan "$eleven_red" | head -1)" "post - $(batch 11)"
same "plan counts P0 and red together" "$(plan "$(echo "$ten"; item 11 t "Develop red")" | head -1)" "post - $(batch 11)"

# rest: what a step's outcome leaves of the steps after it.
one_by_one=$(printf '%s\n' 'label 1' 'post 1 P0: one' 'label 12' 'post 12 P0: twelve')
same "rest after a step that held is the steps after it" "$(rest "$one_by_one" held)" \
	"$(printf '%s\n' 'post 1 P0: one' 'label 12' 'post 12 P0: twelve')"
same "rest after a failed label gives it back and drops its issue's post, and only it" "$(rest "$one_by_one" failed)" \
	"$(printf '%s\n' 'unlabel 1' 'label 12' 'post 12 P0: twelve')"
same "rest after a failed post gives its label back first" "$(rest "$(sed 1d <<<"$one_by_one")" failed)" \
	"$(printf '%s\n' 'unlabel 1' 'label 12' 'post 12 P0: twelve')"
same "rest after a failed give-back is the steps after it" "$(rest "$(printf '%s\n' 'unlabel 1' 'label 12')" failed)" 'label 12'
same "rest after the last step is nothing" "$(rest 'post 12 P0: twelve' held)" ""
batched=$(printf '%s\n' 'post - P0: 11 issues' 'label 1' 'label 2')
same "rest after the batch's post is its labels" "$(rest "$batched" held)" "$(printf '%s\n' 'label 1' 'label 2')"
same "rest after a refused batch labels nothing" "$(rest "$batched" failed)" ""
same "rest after a failed label of the batch keeps the others" "$(rest "$(sed 1d <<<"$batched")" failed)" 'label 2'
same "rest after a failed clear is the steps after it" "$(rest "$(printf '%s\n' 'clear 30' 'clear 31')" failed)" 'clear 31'

# fails FAILING ACTION NUMBER TEXT: a step's outcome given as data, for run:
# fails when the step is one of FAILING's lines, as plan writes steps, and
# holds otherwise.
fails() {
	! grep -qxF -- "$2 $3${4:+ $4}" <<<"$1"
}

# ran STEPS FAILING: run's lines for STEPS when the steps in FAILING fail,
# then its exit status.
ran() { run "$1" fails "$2"; echo "exit $?"; }

# run: the steps in order, each followed by what rest leaves after its
# outcome, and a red run when any step failed.
two=$(plan "$(item 1 "first"; item 12 "second")")
same "run labels each issue, then posts it" "$(ran "$two" "")" \
	"$(printf '%s\n' 'label 1: held' 'post 1: held' 'label 12: held' 'post 12: held' 'exit 0')"
same "a refused post gives its label back, the next issue still posts, and the run fails" \
	"$(ran "$two" "$(grep '^post 1 ' <<<"$two")")" \
	"$(printf '%s\n' 'label 1: held' 'post 1: failed' 'unlabel 1: held' 'label 12: held' 'post 12: held' 'exit 1')"
same "a failed label is given back, its issue posts nothing, the next one still does, and the run fails" \
	"$(ran "$two" "$(printf '%s\n' 'label 1' 'unlabel 1')")" \
	"$(printf '%s\n' 'label 1: failed' 'unlabel 1: failed' 'label 12: held' 'post 12: held' 'exit 1')"
same "11 at once post once, then label each" "$(ran "$(plan "$eleven")" "")" \
	"$(echo 'post -: held'; for n in $(seq 11); do echo "label $n: held"; done; echo 'exit 0')"
same "a refused batch labels nothing, and the run fails" "$(ran "$(plan "$eleven")" "post - $(batch 11)")" \
	"$(printf '%s\n' 'post -: failed' 'exit 1')"
same "a failed clear fails the run, and the next clear still runs" "$(ran "$(printf '%s\n' 'clear 30' 'clear 31')" 'clear 30')" \
	"$(printf '%s\n' 'clear 30: failed' 'clear 31: held' 'exit 1')"

# announce: unmark's steps, then pick's issues through plan, through run; a
# run that fails check_board still posts the red ones.
same "announce posts the red issues and fails when check_board does" \
	"$(announce "$(page "$(issue 7 P0/Critical "$OTHER")" "$(issue 11 "" "" develop-red)")" "" fails "" 2>/dev/null; echo "exit $?")" \
	"$(printf '%s\n' 'label 11: held' 'post 11: held' 'exit 1')"
same "announce with nothing to do fails when check_board does" \
	"$(announce "$(page "$(issue 7 P0/Critical "$OTHER")")" "" fails "" 2>/dev/null; echo "exit $?")" 'exit 1'
same "announce labels and posts the issues pick takes" \
	"$(announce "$(page "$(issue 1 P0/Critical "$BOARD")" "$(issue 5 P1/High "$BOARD")" \
		"$(issue 2 P0/Critical "$BOARD" p0-posted)")" "" fails ""; echo "exit $?")" \
	"$(printf '%s\n' 'label 1: held' 'post 1: held' 'exit 0')"
same "announce posts a develop-red issue with the P0 ones" \
	"$(announce "$(page "$(issue 1 P0/Critical "$BOARD")" "$(issue 11 "" "" develop-red)")" "" fails ""; echo "exit $?")" \
	"$(printf '%s\n' 'label 1: held' 'post 1: held' 'label 11: held' 'post 11: held' 'exit 0')"
same "announce takes the mark off the closed issues, then posts" \
	"$(announce "$(page "$(issue 1 P0/Critical "$BOARD")")" "$(page "$(closed "$(issue 30 "" "" p0-posted)")")" fails ""; echo "exit $?")" \
	"$(printf '%s\n' 'clear 30: held' 'label 1: held' 'post 1: held' 'exit 0')"
eleven_open=$(for n in $(seq 11); do issue "$n" "" "" develop-red; done)
same "a refused batch still takes the marks off, and the run fails" \
	"$(announce "$(page "$eleven_open")" "$(page "$(closed "$(issue 30 "" "" p0-posted)")")" fails "post - $(batch 11)" 2>/dev/null; echo "exit $?")" \
	"$(printf '%s\n' 'clear 30: held' 'post -: failed' 'exit 1')"
# The develop-status issue: posted, closed when develop is green, reopened
# when it goes red again. Closed, it has its mark taken off, so reopened it
# posts again.
status_issue=$(issue 40 P2/Medium "$BOARD" develop-red)
same "a red issue closed with its mark loses it, so reopened it posts again" \
	"$(announce "$(page "$(issue 1 P1/High "$BOARD")")" "$(page "$(closed "$(marked "$status_issue")")")" fails ""
		announce "$(page "$(issue 1 P1/High "$BOARD")" "$status_issue")" "" fails ""; echo "exit $?")" \
	"$(printf '%s\n' 'clear 40: held' 'label 40: held' 'post 40: held' 'exit 0')"
same "marked pages that do not read clear nothing, hold back no post, and fail the run" \
	"$(announce "$(page "$(issue 1 P0/Critical "$BOARD")")" '{' fails "" 2>/dev/null; echo "exit $?")" \
	"$(printf '%s\n' 'label 1: held' 'post 1: held' 'exit 1')"
same "an issue reopened still marked, as one closed and reopened between two reads, posts nothing" \
	"$(announce "$(page "$(issue 1 P1/High "$BOARD")" "$(marked "$status_issue")")" "" fails ""; echo "exit $?")" 'exit 0'

# RED is the label dt puts on the issue it opens for a failure on develop,
# so renaming it there without here fails this.
same "RED is dt's develop-red label" \
	"$(sed -nE 's/^[[:space:]]+label[[:space:]]+= "([^"]+)"$/\1/p' "$(dirname "$SCRIPT")/../../test/harness/issues/issues.go")" "$RED"

# payload: the text as Slack's JSON, with the link's previews off.
same "payload carries the text, previews off" "$(payload 'P0: "a" \b')" \
	'{"text":"P0: \"a\" \\b","unfurl_links":false,"unfurl_media":false}'

# delivered: a 2xx with curl's exit 0, and nothing else, the code read off
# the last line of curl's output, under Slack's answer.
delivered_is() { same "delivered: curl exit $1, HTTP [$3]" "$(status delivered "$1" "$2"$'\n'"$3")" "$4"; }
delivered_is 0 ok 200 0
delivered_is 0 "" 204 0
delivered_is 0 "" 301 1
delivered_is 0 "" 302 1
delivered_is 0 "" 307 1
delivered_is 0 "" 308 1
delivered_is 22 invalid_payload 400 1
delivered_is 22 no_service 404 1
delivered_is 22 "" 500 1
delivered_is 7 "" 000 1
delivered_is 28 "" 000 1
delivered_is 1 "" 000 1
delivered_is 18 ok 200 1
delivered_is 0 ok "" 1
same "delivered takes a 2xx under an answer of many lines" "$(status delivered 0 $'one\ntwo\n200')" 0
same "delivered reads the code off the last line alone" "$(status delivered 0 $'200\nnot\n500')" 1
same "delivered says why on one line" "$(delivered 22 $'no\nservice\n404' 2>&1)" \
	'Slack did not take the post: curl exit 22, HTTP 404, answer: no | service'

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
