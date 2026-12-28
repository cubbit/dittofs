#!/usr/bin/env bash
# Tests for notify-outsiders.sh: the Slack notice for an issue or a pull request
# from outside the team. The decisions are pure functions of their inputs and
# judged in tables; the notify core and event mode run end to end against a
# local fake webhook, which only keeps what was posted. Every post goes to
# that fake, never to Slack.
#
# Usage: .github/scripts/notify-outsiders_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/notify-outsiders.sh"
# The pure decisions live in the script; sourcing it defines them and its
# main does not run. Restore this test's own errexit choice afterwards.
# shellcheck source=notify-outsiders.sh source-path=SCRIPTDIR
source "$SCRIPT"
set +e
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK="$(mktemp -d)"
FAKE=""
trap 'test -z "$FAKE" || kill "$FAKE"; rm -rf "$WORK"' EXIT

# The fake webhook: it appends each posted body to WORK/posts, one line each,
# and answers 200. While WORK/refuse exists it answers 500, a body of more
# than one line whose second line forges curl's metrics, as a Slack outage
# does; while WORK/reject4 exists it answers 400, as Slack does for a
# webhook it will not accept -- definitive refusal; while WORK/redirect
# exists it answers 302, as a near-miss webhook gets, without taking the
# body. The outcomes these answers produce are what the end-to-end cases
# below assert, read out of the reply the same curl the workflow runs.
cat >"$WORK/fake.py" <<'EOF'
import http.server
import os
import sys

posts = open(sys.argv[1], "a")


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        if os.path.exists(sys.argv[6]):
            self.send_response(302)
            self.send_header("Location", "https://api.slack.com/")
            self.end_headers()
            return
        if os.path.exists(sys.argv[3]):
            status = 400
        elif os.path.exists(sys.argv[2]):
            status = 500
        else:
            posts.write(body + "\n")
            posts.flush()
            status = 200
        self.send_response(status)
        self.end_headers()
        if status == 500:
            self.wfile.write(b'{"ok":false,"error":"refused"}\n0 400\n')
            return
        if status == 400:
            self.wfile.write(b'{"ok":false,"error":"invalid_payload"}')
            return
        try:
            self.wfile.write(b"ok")
        except BrokenPipeError:
            pass


    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
print(server.server_address[1], flush=True)
server.serve_forever()
EOF
touch "$WORK/posts"
mkfifo "$WORK/port"
python3 "$WORK/fake.py" "$WORK/posts" "$WORK/refuse" "$WORK/reject4" /dev/null /dev/null "$WORK/redirect" >"$WORK/port" &
FAKE=$!
read -r PORT <"$WORK/port"
test -n "$PORT" || { echo "FAIL: the fake webhook did not start"; exit 1; }
export SLACK_WEBHOOK_URL="http://127.0.0.1:$PORT/"
# The test's webhook is plain HTTP, so the script's own https-only rule,
# which keeps a mistyped secret off the wire in cleartext, is relaxed here:
export SLACK_CURL_PROTO='=http,https'

# item N TITLE LOGIN TYPE URL [pr]: one issue- or pull-request-shaped object,
# as the issue event's .issue or the search API's items carry it. A pull
# request is told by the sixth argument, pr.
item() {
	local kind='{}'
	test -z "${6:-}" || kind='{"pull_request":{}}'
	jq -nc --argjson n "$1" --arg t "$2" --arg l "$3" --arg ty "$4" --arg u "$5" \
		--argjson pr "$kind" \
		'{number: $n, title: $t, html_url: $u, user: {login: $l, type: $ty}} + $pr'
}

# notified LINES: runs the notify mode on LINES -- no marking, which only the
# sweep adds -- and sets N_OUT to its stdout and N_STATUS to its exit status;
# its stderr is left in WORK/err.
notified() {
	N_OUT=$(printf '%s\n' "$1" | "$SCRIPT" notify 2>"$WORK/err")
	N_STATUS=$?
}
# posts: the bodies posted since the last look, one line each, "" when none.
posts() {
	GOT_BODIES="$(tail -n +"$((SEEN + 1))" "$WORK/posts")"
	SEEN=$(wc -l <"$WORK/posts")
}
# posts_are NAME WANT: the bodies since the last look are exactly WANT.
posts_are() {
	posts
	if test "$GOT_BODIES" = "$2"; then ok "$1"; else fail "$1"; diff <(echo "$2") <(echo "$GOT_BODIES"); fi
}
SEEN=0

# An outside issue, through the event mode the issues workflow runs: one post
# with the exact body, and nothing of the posted number on stdout.
echo '{"issue":'"$(item 12 "A crash on start" stranger User https://example.com/12)"'}' >"$WORK/event.json"
N_OUT=$("$SCRIPT" event "$WORK/event.json" 2>/dev/null); N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:0 && test -z "$N_OUT"; then ok "an outside issue posts one message"; else fail "an outside issue posts one message: exit $N_STATUS, stdout $N_OUT"; fi
posts_are "the outside issue's body is exact" \
	'{"text":":wave: New issue #12 from outside the team, by stranger: A crash on start\nhttps://example.com/12","unfurl_links":false,"unfurl_media":false}'

# An outside pull request, told by its pull_request key: the body names it one.
notified "$(item 13 "Add a mount guide" stranger User https://example.com/13 pr)"
if test N_STATUS:$N_STATUS = N_STATUS:0 && test "$N_OUT" = "13"; then ok "an outside pull request posts its number"; else fail "an outside pull request posts its number: exit $N_STATUS, stdout $N_OUT"; fi
posts
if test "$(grep -c . <<<"$GOT_BODIES")" = 1 && jq -e .text <<<"$GOT_BODIES" | grep -q 'pull request #13'; then ok "the pull request's body names it a pull request"; else fail "the pull request's body names it a pull request: $GOT_BODIES"; fi

# An outsider's words are escaped: & < and > cannot carry <!channel> or a
# link, in the author and the title and the link alike, and the characters
# that reorder or split text cannot survive either.
bidi=$'\u202e'
split=$'\u2028'
notified "$(item 14 "<!channel> & <https://evil.example|innocent> good${bidi}evil${split}end" stranger User "https://example.com/14?n=<14>")"
posts
if jq -e '.text | test("&lt;!channel&gt; &amp; &lt;https://evil.example\\|innocent&gt;")' <<<"$GOT_BODIES" >/dev/null; then ok "the title is escaped for Slack"; else fail "the title is escaped for Slack: $(jq -r .text <<<"$GOT_BODIES" 2>/dev/null)"; fi
if jq -e '.text | test("good\u202eevil")|not' <<<"$GOT_BODIES" >/dev/null; then ok "the title's invisible ordering is stripped"; else fail "the title's invisible ordering is stripped: $(jq -r .text <<<"$GOT_BODIES" 2>/dev/null)"; fi
if jq -e '.text | contains("\u2028")|not' <<<"$GOT_BODIES" >/dev/null; then ok "the line's split character is stripped"; else fail "the line's split character is stripped: $(jq -r .text <<<"$GOT_BODIES" 2>/dev/null)"; fi
if jq -e '.text | test("n=&lt;14&gt;")' <<<"$GOT_BODIES" >/dev/null; then ok "the link is escaped too"; else fail "the link is escaped too: $(jq -r .text <<<"$GOT_BODIES" 2>/dev/null)"; fi

# A bot posts nothing, wherever its pull request came from.
notified "$(item 15 "chore: bump" dependabot\[bot\] Bot https://example.com/15 pr)"
posts_are "a bot posts nothing" ""
if test N_STATUS:$N_STATUS = N_STATUS:0 && test -z "$N_OUT"; then ok "a bot is skipped green"; else fail "a bot is skipped green: exit $N_STATUS, stdout $N_OUT"; fi

# A teammate posts nothing, read from the list the workflows share, whatever
# the case of the login: GitHub logins match without it.
first=$(grep -v '^#' "$(dirname "$SCRIPT")/../known-collaborators.txt" | grep . | head -n1)
notified "$(item 16 "a change" "$first" User https://example.com/16)"
posts_are "a known login posts nothing" ""
notified "$(item 17 "a change" "${first^^}" User https://example.com/17)"
posts_are "a known login in upper case posts nothing" ""

# A list saved with Windows ends matches too, or every teammate would post.
printf '%s\r\n' "$first" >"$WORK/crlf"
N_OUT=$(printf '%s\n' "$(item 18 "a change" "$first" User https://example.com/18)" \
	| KNOWN_COLLABORATORS="$WORK/crlf" "$SCRIPT" notify 2>"$WORK/err"); N_STATUS=$?
posts_are "a teammate on a Windows-ended list posts nothing" ""
if test N_STATUS:$N_STATUS = N_STATUS:0; then ok "a Windows-ended list stays green"; else fail "a Windows-ended list stays green: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# A list with comments but no team to it fails red, not open on everyone.
printf '# only a comment\n' >"$WORK/empty"
printf '%s\n' "$(item 19 "x" stranger User https://example.com/19)" \
	| KNOWN_COLLABORATORS="$WORK/empty" "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "an empty list posts nothing" ""
if test N_STATUS:$N_STATUS = N_STATUS:1; then ok "an empty list fails red"; else fail "an empty list fails red: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# A batch: only the outsiders post, in order, each number once on stdout.
notified "$(item 20 "a" "$first" User https://example.com/20)
$(item 21 "b" stranger User https://example.com/21)
$(item 22 "c" cloffence Bot https://example.com/22)
$(item 23 "d" outsider User https://example.com/23)"
posts
if test "$(grep -c . <<<"$GOT_BODIES")" = 2; then ok "a batch posts only its outsiders"; else fail "a batch posts only its outsiders: $(grep -c . <<<"$GOT_BODIES") bodies"; fi
if test "$N_OUT" = $'21\n23'; then ok "the batch's numbers come out in order"; else fail "the batch's numbers come out in order: stdout $(printf '%s' "$N_OUT" | tr '\n' ' ')"; fi

# An item whose fields are there, but not shaped as objects, is skipped red
# without stopping the batch: the item before it still posts.
notified '{"number":25,"title":"t","user":"x","html_url":"https://example.com/25"}
'"$(item 26 "the next" outsider2 User https://example.com/26)"
posts
if jq -e '.text | test("#26")' <<<"$(tail -n1 <<<"$GOT_BODIES")" >/dev/null; then ok "a badly shaped item does not stop the batch"; else fail "a badly shaped item does not stop the batch: $GOT_BODIES"; fi
if test N_STATUS:$N_STATUS = N_STATUS:1; then ok "a badly shaped item fails red"; else fail "a badly shaped item fails red: exit $N_STATUS"; fi

# No webhook: nothing is posted, nothing labelled, the run stays green.
saved=$SLACK_WEBHOOK_URL
SLACK_WEBHOOK_URL=""
N_OUT=$(printf '%s\n' "$(item 24 "x" stranger User https://example.com/24)" | "$SCRIPT" notify 2>"$WORK/err"); N_STATUS=$?
SLACK_WEBHOOK_URL=$saved
posts_are "with no webhook nothing posts" ""
if test N_STATUS:$N_STATUS = N_STATUS:0 && test -z "$N_OUT" && grep -q 'no webhook' "$WORK/err"; then ok "with no webhook the run is green and says so"; else fail "with no webhook the run is green and says so: exit $N_STATUS, stdout $N_OUT, err $(cat "$WORK/err")"; fi

# A webhook in a 500 outage: both items say why and say they keep their
# marks -- the body's forged second line must not read as curl's answer,
# and each item's failure is one line, the body flattened -- and neither
# claims its number.
touch "$WORK/refuse"
printf '%s\n' "$(item 25 "y" stranger User https://example.com/25)" "$(item 26 "z" stranger User https://example.com/26)" \
	| "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "a refused post posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && test -z "$(cat "$WORK/out")" &&
	grep -q "#25 did not reach Slack (outcome keep):" "$WORK/err" &&
	grep -q "#26 did not reach Slack (outcome keep):" "$WORK/err" &&
	test "$(wc -l <"$WORK/err")" -eq 2; then
	ok "refused posts fail the run once each, claim no number and keep their marks"
else
	fail "refused posts fail the run once each, claim no number and keep their marks: exit $N_STATUS, stdout $(cat "$WORK/out"), err $(cat "$WORK/err")"
fi
rm -f "$WORK/refuse"

# The end-to-end outcomes, through the same curl the workflow runs: a 4xx
# of Slack's own -- its refusal in the log, hand and body over -- and a
# redirect a near-miss secret gets are both provably undelivered, and so
# is a post that reaches no server, the https-only rule on a plain-http
# secret included.
touch "$WORK/reject4"
printf '%s\n' "$(item 40 "y" stranger User https://example.com/40)" \
	| "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
rm -f "$WORK/reject4"
posts_are "a rejected post posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && test -z "$(cat "$WORK/out")" &&
	grep -q "#40 did not reach Slack (outcome unmark):" "$WORK/err" &&
	grep -q "invalid_payload" "$WORK/err"; then
	ok "a 400 answer proves no delivery, its refusal in the log"
else
	fail "a 400 answer proves no delivery, its refusal in the log: exit $N_STATUS, err $(cat "$WORK/err")"
fi
touch "$WORK/redirect"
printf '%s\n' "$(item 41 "z" outsider User https://example.com/41)" \
	| "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
rm -f "$WORK/redirect"
posts_are "a redirected post posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && test -z "$(cat "$WORK/out")" &&
	grep -q "#41 did not reach Slack (outcome unmark):" "$WORK/err"; then
	ok "a redirect proves no delivery and would be re-queued"
else
	fail "a redirect proves no delivery and would be re-queued: exit $N_STATUS, err $(cat "$WORK/err")"
fi
saved=$SLACK_WEBHOOK_URL
SLACK_WEBHOOK_URL="http://127.0.0.1:1/"
printf '%s\n' "$(item 42 "unreachable" stranger User https://example.com/42)" \
	| "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
SLACK_WEBHOOK_URL=$saved
posts_are "a post that reached no server posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && test -z "$(cat "$WORK/out")" &&
	grep -q "#42 did not reach Slack (outcome unmark):" "$WORK/err"; then
	ok "a refused connection proves no delivery and would be re-queued"
else
	fail "a refused connection proves no delivery and would be re-queued: exit $N_STATUS, err $(cat "$WORK/err")"
fi
printf '%s\n' "$(item 43 "cleartext" stranger User https://example.com/43)" \
	| env -u SLACK_CURL_PROTO "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "an https-only rule stops a plain-http secret posting" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && test -z "$(cat "$WORK/out")" &&
	grep -q "#43 did not reach Slack (outcome unmark):" "$WORK/err"; then
	ok "the https-only default refuses a plain-http webhook"
else
	fail "the https-only default refuses a plain-http webhook: exit $N_STATUS, err $(cat "$WORK/err")"
fi

# An object without the fields the message needs fails red rather than lying,
# and does not stop the batch: the item after it still posts.
printf '%s\n%s\n' '{"title":"no number"}' "$(item 27 "w" stranger User https://example.com/27)" \
	| "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts
if jq -e '.text | test("#27")' <<<"$GOT_BODIES" >/dev/null; then ok "a malformed item does not stop the batch"; else fail "a malformed item does not stop the batch: $GOT_BODIES"; fi
if test N_STATUS:$N_STATUS = N_STATUS:1; then ok "a malformed item fails red"; else fail "a malformed item fails red: exit $N_STATUS"; fi

# No list at all: failing open would post the team's own, so it fails red.
KNOWN_COLLABORATORS="$WORK/nonexistent" "$SCRIPT" notify <<<"$(item 28 "x" stranger User https://example.com/28)" >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "with no list nothing posts" ""
if test N_STATUS:$N_STATUS = N_STATUS:1; then ok "a missing list fails red"; else fail "a missing list fails red: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# The decisions as tables: decide reads one item and the team list, and
# after_post reads one curl answer. Neither reaches a stand-in for GitHub.
# decide IS NAME ITEM WANT: one row of the post/skip/malformed table.
decide_is() {
	local got
	got=$(decide "$3" "$KNOWN_LOGINS" 2>/dev/null)
	if test "$got" = "$4"; then ok "$1: $2"; else fail "$1: $2: decide = $got, want $4"; fi
}
decide_is "an outside issue posts" "outsider" "$(item 30 "a mount guide" stranger User https://example.com/30)" post
decide_is "an outside pull request posts" "outside PR" "$(item 31 "an NFS fix" outsider User https://example.com/31 pr)" post
decide_is "a teammate is skipped" "teammate" "$(item 32 "routine chore" "$first" User https://example.com/32)" skip
decide_is "a teammate in upper case is skipped" "teammate upper" "$(item 33 "routine chore" "${first^^}" User https://example.com/33)" skip
decide_is "a bot is skipped" "bot" "$(item 34 "bump" 'dependabot[bot]' Bot https://example.com/34 pr)" skip
decide_is "a non-object is malformed" "null item" 'null' malformed
decide_is "an item with no link is malformed" "no link" '{"number":35,"title":"x","user":{"login":"stranger","type":"User"}}' malformed
decide_is "a non-numeric number is malformed" "bad number" '{"number":"abc","title":"x","user":{"login":"stranger","type":"User"},"html_url":"https://example.com/36"}' malformed
decide_is "a login with a space is malformed" "bad login" '{"number":37,"title":"x","user":{"login":"not a login","type":"User"},"html_url":"https://example.com/37"}' malformed
decide_is "an item with no number is malformed" "no number" '{"title":"x","user":{"login":"stranger","type":"User"},"html_url":"https://example.com/38"}' malformed
decide_is "an item with no author is malformed" "no author" '{"number":39,"title":"x","html_url":"https://example.com/39"}' malformed
decide_is "a login that extends a teammate's posts" "stretched" "$(item 44 "x" "${first}x" User https://example.com/44)" post
decide_is "an app's login without a bot type posts" "bot-named user" "$(item 45 "x" 'foo[bot]' User https://example.com/45)" post
decide_is "a 40-character login is malformed" "long login" "$(item 46 "x" aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa User https://example.com/46)" malformed
decide_is "an author with no type posts" "no type" '{"number":47,"title":"x","user":{"login":"stranger"},"html_url":"https://example.com/47"}' post

# has_label IS NAME NAMES LABEL WANT: the already-marked decision, on the
# labels call's answer, with no gh in the middle.
has_label_is() {
	local got
	got=$(has_label "$3" "$4")
	if test "$got" = "$5"; then ok "$1: $2"; else fail "$1: $2: has_label = $got, want $5"; fi
}
has_label_is "the notification label matches" "match" $'other\noutside-contribution' outside-contribution yes
has_label_is "a longer name does not match" "prefix" $'outside-contribution-old' outside-contribution no
has_label_is "a missing label does not match" "missing" $'other' outside-contribution no

# after_post IS NAME STATUS SIZE HTTP WANT: one row of the delivered /
# unmark / keep table.
after_post_is() {
	local got
	got=$(after_post "$3" "$4" "$5")
	if test "$got" = "$6"; then ok "$1: $2"; else fail "$1: $2: after_post = $got, want $6"; fi
}
after_post_is "a 200 is delivered" "200" 0 123 200 delivered
after_post_is "a 204 with no error is delivered" "204" 0 0 204 delivered
after_post_is "a 301 unmarks" "301" 0 123 301 unmark
after_post_is "a 302 unmarks" "302" 0 123 302 unmark
after_post_is "a 303 keeps its mark" "303" 0 123 303 keep
after_post_is "a 307 unmarks" "307" 0 123 307 unmark
after_post_is "a 308 unmarks" "308" 0 123 308 unmark
after_post_is "nothing uploaded unmarks" "empty upload" 0 0 000 unmark
after_post_is "a failed connect unmarks" "refused" 22 0 000 unmark
after_post_is "a timeout that uploaded keeps its mark" "timeout" 28 123 000 keep
after_post_is "a missing metrics line keeps its mark" "no metrics" 0 "" "" keep
after_post_is "a 400 unmarks" "400" 0 123 400 unmark
after_post_is "a 429 unmarks" "429" 0 123 429 unmark
after_post_is "a 500 keeps its mark" "500" 0 123 500 keep
after_post_is "a 503 keeps its mark" "503" 0 123 503 keep
after_post_is "a partial write with a 2xx answer keeps its mark" "2xx error" 18 123 200 keep
after_post_is "a refused connection unmarks" "connect refused" 7 0 000 unmark
after_post_is "a protocol refusal unmarks" "wrong scheme" 1 0 000 unmark

# select_pulls IS NAME PAGES WANT: the sweep's whole selection on a pulls
# listing, one argument per page as gh's pagination prints them, with WANT
# the selected numbers on stdout (or "" for none). The listing is the shape
# the pulls API answers with, not a search result.
pull() {
	jq -nc --argjson n "$1" --arg c "$2" --argjson l "${3:-[]}" \
		'{number: $n, title: "t", html_url: "https://example.com/\($n)", created_at: $c,
		  user: {login: "stranger", type: "User"}, labels: $l}'
}
select_pulls_is() {
	local got
	got=$(printf '%s\n' "$3" | select_pulls 2026-12-01 outside-contribution | jq -r .number | paste -sd' ' -)
	if test "$got" = "$4"; then ok "$1: $2"; else fail "$1: $2: select_pulls = '$got', want '$4'"; fi
}
page1="[$(pull 70 2026-12-02T10:00:00Z),$(pull 71 2026-12-01T00:00:00Z)]"
page2="[$(pull 72 2026-11-30T23:59:59Z),$(pull 73 2026-12-02T11:00:00Z '[{"name":"outside-contribution"}]'),$(pull 75 2026-12-02T12:00:00Z)]"
select_pulls_is "a pull request inside the window is selected" "in window" "$page1" "70 71"
select_pulls_is "one opened exactly at the window's start is selected" "at start" "[$(pull 71 2026-12-01T00:00:00Z)]" "71"
select_pulls_is "one opened before the window is dropped" "before window" "[$(pull 72 2026-11-30T23:59:59Z)]" ""
select_pulls_is "one already wearing the label is dropped" "labelled" "[$(pull 73 2026-12-02T11:00:00Z '[{"name":"outside-contribution"}]')]" ""
select_pulls_is "an unrelated label does not drop it" "other label" "[$(pull 74 2026-12-02T11:00:00Z '[{"name":"bug"}]')]" "74"
select_pulls_is "every page is read, so a later page drops nobody" "two pages" "$page1
$page2" "70 71 75"
selected=$(printf '%s\n' "$page1" | select_pulls 2026-12-01 outside-contribution)
want='{"number":70,"title":"t","html_url":"https://example.com/70","user":{"login":"stranger","type":"User"},"pull_request":{}}'
if test "$(head -n1 <<<"$selected")" = "$want"; then ok "a selected pull request carries the shape notify reads"; else fail "a selected pull request carries the shape notify reads: $selected"; fi

# The event mode on the quiet kinds: a teammate's issue and a bot's issue
# post nothing, green.
echo '{"issue":'"$(item 61 "a teammate's" "$first" User https://example.com/61)"'}' >"$WORK/event.json"
"$SCRIPT" event "$WORK/event.json" >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "a teammate's issue posts nothing" ""
if test N_STATUS:$N_STATUS = N_STATUS:0; then ok "a teammate's issue is green"; else fail "a teammate's issue is green: exit $N_STATUS, err $(cat "$WORK/err")"; fi
echo '{"issue":'"$(item 62 "a bot's" cloffence Bot https://example.com/62)"'}' >"$WORK/event.json"
"$SCRIPT" event "$WORK/event.json" >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "a bot's issue posts nothing" ""
if test N_STATUS:$N_STATUS = N_STATUS:0; then ok "a bot's issue is green"; else fail "a bot's issue is green: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# An event carrying no issue at all is red: an issue-shaped event without
# its issue is malformed, not an empty sweep.
echo '{"zen":"nothing to see"}' >"$WORK/event.json"
"$SCRIPT" event "$WORK/event.json" >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "an event with no issue posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "an event with no issue is red"; else fail "an event with no issue is red: exit $N_STATUS"; fi

# An event whose post Slack refuses is red: the issue event has no mark to
# lose, and the notice is lost with the red run naming it -- the trace the
# decision comment promises.
touch "$WORK/refuse"
echo '{"issue":'"$(item 63 "unlucky" stranger User https://example.com/63)"'}' >"$WORK/event.json"
"$SCRIPT" event "$WORK/event.json" >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
rm -f "$WORK/refuse"
posts_are "an event whose post is refused posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && grep -q "posting #63 did not reach Slack" "$WORK/err"; then ok "a refused event post is red and named"; else fail "a refused event post is red and named: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# An unexpected mode, and a mode with the wrong arguments: usage, red.
"$SCRIPT" unexpected >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:1 && grep -qi usage "$WORK/err"; then ok "an unknown mode fails red with usage"; else fail "an unknown mode fails red with usage: exit $N_STATUS"; fi
"$SCRIPT" event >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:1 && grep -qi usage "$WORK/err"; then ok "an event without its file fails red with usage"; else fail "an event without its file fails red with usage: exit $N_STATUS"; fi
"$SCRIPT" sweep extra >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:1 && grep -qi usage "$WORK/err"; then ok "extra arguments fail red with usage"; else fail "extra arguments fail red with usage: exit $N_STATUS"; fi

echo "1..$((ASSERTIONS + FAILURES))"
exit "$FAILURES"
