#!/usr/bin/env bash
# Tests for notify-outsiders.sh: the Slack notice for an issue or a pull request
# from outside the team. The notify core is judged on fixture objects, as
# pr-bug-issue.sh's judge is; the sweep runs behind a stand-in gh, against the
# same fake webhook. Every post goes to a local fake, never to Slack.
#
# Usage: .github/scripts/notify-outsiders_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/notify-outsiders.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }

WORK="$(mktemp -d)"
FAKE=""
trap 'test -z "$FAKE" || kill "$FAKE"; rm -rf "$WORK"' EXIT

# The fake webhook: it appends each posted body to WORK/posts, one line each,
# and answers 200. While WORK/refuse exists it answers 500, as a Slack
# outage does; while WORK/reject4 exists it answers 400, as Slack does for a
# webhook it will not accept -- definitive refusal; while WORK/redirect
# exists it answers 302, as a near-miss webhook gets, without taking the
# body; while WORK/slow exists it takes longer than a post is allowed, so
# the answer may be delivered but never received.
cat >"$WORK/fake.py" <<'EOF'
import http.server
import os
import sys
import time

posts = open(sys.argv[1], "a")


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        if os.path.exists(sys.argv[6]):
            self.send_response(302)
            self.send_header("Location", "https://api.slack.com/")
            self.end_headers()
            return
        if os.path.exists(sys.argv[4]):
            posts.write(body + "\n")
            posts.flush()
            time.sleep(float(sys.argv[5]))
            status = 200
        elif os.path.exists(sys.argv[3]):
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
            self.wfile.write(b'{"ok":false,"error":"refused"}')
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
python3 "$WORK/fake.py" "$WORK/posts" "$WORK/refuse" "$WORK/reject4" "$WORK/slow" 12 "$WORK/redirect" >"$WORK/port" &
FAKE=$!
read -r PORT <"$WORK/port"
test -n "$PORT" || { echo "FAIL: the fake webhook did not start"; exit 1; }
export SLACK_WEBHOOK_URL="http://127.0.0.1:$PORT/"
# The test's webhook is plain HTTP, so the script's own https-only rule,
# which keeps a mistyped secret off the wire in cleartext, is relaxed here:
export SLACK_CURL_PROTO='=http,https'

# The stand-in gh. It answers the search with FAKE_ITEMS and the incomplete
# marker with FAKE_INCOMPLETE's presence, tells FAKE_PRELABELLED's numbers
# that they already wear the notification label, and records every label it
# added or took back in FAKE_LABELS. It refuses by FAKE_REFUSE_* existing. It
# also asserts the query it was given and the label's name, so a sweep that
# stopped filtering its search would fail here, not in the channel.
mkdir "$WORK/bin"
cat >"$WORK/bin/gh" <<'EOF'
#!/usr/bin/env bash
set -u
args="$*"
case "$args" in
*"search/issues"*)
	for want in "repo:cubbit/dittofs" "is:pr" "is:open" "created:>=" "-label:outside-contribution"; do
		case "$args" in
		*"$want"*) ;;
		*) echo "the search query lost its $want filter" >&2; exit 1 ;;
		esac
	done
	if [ -e "${FAKE_REFUSE_SEARCH:-}" ]; then echo "the search failed" >&2; exit 1; fi
	case "$args" in
	*incomplete_results*) if [ -e "${FAKE_INCOMPLETE:-}" ]; then echo true; else echo false; fi ;;
	*) cat "${FAKE_ITEMS:?}" ;;
	esac
	;;
*"X GET repos/"*"/issues/"*[0-9]*"/labels"*) echo "unexpected label read: $args" >&2; exit 1 ;;
*"repos/"*"/issues/"*"/labels"*)
	if ! [[ $args =~ issues/([0-9]+)/labels ]]; then exit 1; fi
	n=${BASH_REMATCH[1]}
	case "$args" in
	*"X DELETE"*)
		case "$args" in
		*"labels/outside-contribution"*) ;;
		*) echo "the unmark did not name the notification label" >&2; exit 1 ;;
		esac
		if [ -e "${FAKE_REFUSE_DELETE:-}" ]; then echo "the unmark failed" >&2; exit 1; fi
		printf 'unlabelled %s\n' "$n" >>"${FAKE_LABELS:?}"
		;;
	*)
		case "$args" in
		*"labels[]=outside-contribution"*) ;;
		*) echo "the mark did not name the notification label" >&2; exit 1 ;;
		esac
		if [ -e "${FAKE_REFUSE_LABEL:-}" ]; then echo "the label call failed" >&2; exit 1; fi
		printf 'labelled %s\n' "$n" >>"${FAKE_LABELS:?}"
		;;
	esac
	;;
*"repos/"*"/issues/"*)
	if ! [[ $args =~ issues/([0-9]+)( |$) ]]; then exit 1; fi
	n=${BASH_REMATCH[1]}
	if [ -e "${FAKE_PRELABELLED:-}" ] && grep -qx "$n" "${FAKE_PRELABELLED:?}"; then
		echo outside-contribution
	fi
	;;
*) echo "unexpected gh call: $args" >&2; exit 1 ;;
esac
EOF
chmod +x "$WORK/bin/gh"
FAKE_ITEMS="$WORK/items"; export FAKE_ITEMS
FAKE_LABELS="$WORK/labels"; export FAKE_LABELS
FAKE_PRELABELLED="$WORK/prelabelled"; export FAKE_PRELABELLED
FAKE_REFUSE_SEARCH="$WORK/refuse-search"; export FAKE_REFUSE_SEARCH
FAKE_REFUSE_LABEL="$WORK/refuse-label"; export FAKE_REFUSE_LABEL
FAKE_REFUSE_DELETE="$WORK/refuse-delete"; export FAKE_REFUSE_DELETE
FAKE_INCOMPLETE="$WORK/incomplete"; export FAKE_INCOMPLETE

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

# notified LINES: runs the notify mode on LINES -- the marking the sweep adds
# is its own cases below -- and sets N_OUT to its stdout and N_STATUS to its
# exit status; its stderr is left in WORK/err.
notified() {
	N_OUT=$(printf '%s\n' "$1" | "$SCRIPT" notify 2>"$WORK/err")
	N_STATUS=$?
}
# sweep_items LINES: runs the sweep on LINES behind the stand-in gh, with
# the marks and the items file cleared first, and sets N_STATUS to its exit
# status.
sweep_items() {
	: >"$WORK/labels"
	printf '%s\n' "$1" >"$WORK/items"
	PATH="$WORK/bin:$PATH" REPO=cubbit/dittofs "$SCRIPT" sweep >"$WORK/out" 2>"$WORK/err"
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
# labels_are NAME WANT: the marks the stand-in gh took, exactly WANT.
labels_are() {
	if test "$(cat "$WORK/labels")" = "$2"; then ok "$1"; else fail "$1"; diff <(echo "$2") <(cat "$WORK/labels"); fi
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

# An outsider's title is escaped: & < and > cannot carry <!channel> or a link,
# and the invisible characters that reorder text cannot survive either.
bidi=$'\u202e'
notified "$(item 14 "<!channel> & <https://evil.example|innocent> good${bidi}evil" stranger User https://example.com/14)"
posts
if jq -e '.text | test("&lt;!channel&gt; &amp; &lt;https://evil.example\\|innocent&gt;")' <<<"$GOT_BODIES" >/dev/null; then ok "the title is escaped for Slack"; else fail "the title is escaped for Slack: $(jq -r .text <<<"$GOT_BODIES" 2>/dev/null)"; fi
if jq -e '.text | test("good\u202eevil")|not' <<<"$GOT_BODIES" >/dev/null; then ok "the title's invisible ordering is stripped"; else fail "the title's invisible ordering is stripped: $(jq -r .text <<<"$GOT_BODIES" 2>/dev/null)"; fi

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

# A webhook that refuses: both items say why, neither claims its number, and
# the run goes red.
touch "$WORK/refuse"
printf '%s\n' "$(item 25 "y" stranger User https://example.com/25)" "$(item 26 "z" stranger User https://example.com/26)" \
	| "$SCRIPT" notify >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
posts_are "a refused post posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0 && test -z "$(cat "$WORK/out")" &&
	grep -q "posting #25 did not reach Slack" "$WORK/err" && grep -q "posting #26 did not reach Slack" "$WORK/err"; then
	ok "refused posts fail the run, claim no number and stop nothing"
else
	fail "refused posts fail the run, claim no number and stop nothing: exit $N_STATUS, stdout $(cat "$WORK/out"), err $(grep -c 'reach Slack' "$WORK/err") failed lines"
fi
rm -f "$WORK/refuse"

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

# The sweep, behind the stand-in gh. Its batch shows the order that makes the
# sweep posting twice impossible: every open outsider is marked before it
# posts, a teammate or a bot is passed over untouched, and neither their
# marks nor their posts appear.
sweep_items "$(item 30 "a mount guide" stranger User https://example.com/30 pr)
$(item 31 "routine chore" "$first" User https://example.com/31 pr)
$(item 32 "bump" dependabot\[bot\] Bot https://example.com/32 pr)
$(item 33 "an NFS fix" outsider User https://example.com/33 pr)"
posts
if test "$(grep -c . <<<"$GOT_BODIES")" = 2 &&
	jq -e '.text | test("pull request #30")' <<<"$(head -n1 <<<"$GOT_BODIES")" >/dev/null; then
	ok "a sweep posts only its outsiders"
else
	fail "a sweep posts only its outsiders: $(grep -c . <<<"$GOT_BODIES") posts"
fi
labels_are "a sweep marks only its outsiders" 'labelled 30
labelled 33'
if test "$(cat "$WORK/out")" = $'30\n33'; then ok "a clean sweep prints its delivered numbers"; else fail "a clean sweep prints its delivered numbers: stdout $(cat "$WORK/out")"; fi
if test N_STATUS:$N_STATUS = N_STATUS:0; then ok "a clean sweep is green"; else fail "a clean sweep is green: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# An item the search hands back already wearing its mark, from an index too
# stale to have caught it, posts nothing and marks nothing again.
printf '34\n' >"$WORK/prelabelled"
sweep_items "$(item 34 "a mount guide" stranger User https://example.com/34 pr)
$(item 35 "an NFS fix" outsider User https://example.com/35 pr)"
posts
if test "$(grep -c . <<<"$GOT_BODIES")" = 1 &&
	jq -e '.text | test("#35")' <<<"$(head -n1 <<<"$GOT_BODIES")" >/dev/null; then
	ok "an already-marked item posts nothing again"
else
	fail "an already-marked item posts nothing again: $GOT_BODIES"
fi
labels_are "an already-marked item is not marked again" 'labelled 35'
if test N_STATUS:$N_STATUS = N_STATUS:0; then ok "a stale index stays green"; else fail "a stale index stays green: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# An item that is not a number, from a search that lost its shape: not
# marked, not posted, and the run says so.
sweep_items '{"number":"abc","title":"x","user":{"login":"stranger","type":"User"},"html_url":"https://example.com/36","pull_request":{}}'
posts_are "a numberless item posts nothing" ""
labels_are "a numberless item marks nothing" ''
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "a numberless item is red"; else fail "a numberless item is red: exit $N_STATUS"; fi

# A mark that keeps failing sends nothing: however many sweeps run, an
# unmarkable item holds its post back rather than posting every one.
touch "$WORK/refuse-label"
sweep_items "$(item 40 "a mount guide" stranger User https://example.com/40 pr)"
rm -f "$WORK/refuse-label"
posts_are "a sweep whose marks fail posts nothing" ""
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "a sweep whose marks fail is red"; else fail "a sweep whose marks fail is red: exit $N_STATUS"; fi

# A post Slack rejects with an answer of its own: both marks go straight
# back, so the next sweep posts the same items instead of losing them. A
# connection nothing answered -- a refused one -- carries nothing, and
# unmarks the same way.
touch "$WORK/reject4"
sweep_items "$(item 41 "y" stranger User https://example.com/41 pr)
$(item 42 "z" outsider User https://example.com/42 pr)"
rm -f "$WORK/reject4"
posts_are "a sweep whose posts are rejected delivers nothing" ""
labels_are "a rejected post takes its mark back" 'labelled 41
unlabelled 41
labelled 42
unlabelled 42'
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "a rejected sweep is red"; else fail "a rejected sweep is red: exit $N_STATUS"; fi
no_webhook=$SLACK_WEBHOOK_URL
SLACK_WEBHOOK_URL="http://127.0.0.1:1/"
sweep_items "$(item 50 "unreachable" stranger User https://example.com/50 pr)"
SLACK_WEBHOOK_URL=$no_webhook
posts_are "a post that reached no server delivers nothing" ""
labels_are "a post that reached no server takes its mark back" 'labelled 50
unlabelled 50'
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "an unreachable sweep is red"; else fail "an unreachable sweep is red: exit $N_STATUS"; fi

# A post a Slack outage answers 500: not proof it was refused, so the marks
# stay and the run reddens instead of posting the items again next sweep.
touch "$WORK/refuse"
sweep_items "$(item 51 "y" stranger User https://example.com/51 pr)
$(item 52 "z" outsider User https://example.com/52 pr)"
rm -f "$WORK/refuse"
posts_are "a sweep in a Slack outage delivers nothing" ""
labels_are "an outage's failed posts keep their marks" 'labelled 51
labelled 52'
if test N_STATUS:$N_STATUS != N_STATUS:0 && grep -q "keeping #51" "$WORK/err"; then ok "an outage reddens without a second post"; else fail "an outage reddens without a second post: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# An unmark that fails while the post was certainly refused: the mark stays,
# and red runs are its only trace -- no sweep sees it again.
touch "$WORK/reject4" "$WORK/refuse-delete"
sweep_items "$(item 43 "y" stranger User https://example.com/43 pr)"
rm -f "$WORK/reject4" "$WORK/refuse-delete"
posts_are "an unmarkable refusal posts nothing" ""
labels_are "a failed unmark leaves its rejected post marked" 'labelled 43'
if test N_STATUS:$N_STATUS != N_STATUS:0 && grep -q "unmarking #43 failed" "$WORK/err"; then ok "a failed unmark is red and says so"; else fail "a failed unmark is red and says so: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# A post that a slow answer leaves unresolved: possibly delivered, so the mark
# stays and the run reddens instead of posting it again next sweep.
touch "$WORK/slow"
sweep_items "$(item 44 "slow" stranger User https://example.com/44 pr)"
rm -f "$WORK/slow"
labels_are "an unresolved post keeps its mark" 'labelled 44'
if test N_STATUS:$N_STATUS != N_STATUS:0 && grep -q "keeping #44" "$WORK/err"; then ok "an unresolved post reddens without a second"; else fail "an unresolved post reddens without a second: exit $N_STATUS, err $(cat "$WORK/err")"; fi
# The slow answer may have delivered after all -- that is the ambiguity this
# case is about -- so its body counts as seen from here on.
posts

# The kept mark is what the next sweep sees: the kept item posts nothing
# again, and the new one beside it posts once.
printf '44\n' >"$WORK/prelabelled"
sweep_items "$(item 44 "slow" stranger User https://example.com/44 pr)
$(item 47 "the next" outsider User https://example.com/47 pr)"
posts
if test "$(grep -c . <<<"$GOT_BODIES")" = 1 &&
	jq -e '.text | test("#47")' <<<"$(head -n1 <<<"$GOT_BODIES")" >/dev/null; then
	ok "a kept-marked item posts nothing again next sweep"
else
	fail "a kept-marked item posts nothing again next sweep: $GOT_BODIES"
fi
if test N_STATUS:$N_STATUS = N_STATUS:0; then ok "the sweep after a kept mark is green"; else fail "the sweep after a kept mark is green: exit $N_STATUS, err $(cat "$WORK/err")"; fi

# A search that fails, and one that answers incomplete, both redden the sweep
# before anything is marked or posted.
touch "$WORK/refuse-search"
sweep_items "$(item 45 "x" stranger User https://example.com/45 pr)"
rm -f "$WORK/refuse-search"
posts_are "a failed search posts nothing" ""
labels_are "a failed search marks nothing" ''
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "a failed search is red"; else fail "a failed search is red: exit $N_STATUS"; fi
touch "$WORK/incomplete"
sweep_items "$(item 46 "x" stranger User https://example.com/46 pr)"
rm -f "$WORK/incomplete"
posts_are "an incomplete search posts nothing" ""
labels_are "an incomplete search marks nothing" ''
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "an incomplete search is red"; else fail "an incomplete search is red: exit $N_STATUS"; fi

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

# A redirect, which a near-miss webhook gets: the body is not taken, so the
# mark goes back and the notice is retried rather than green and gone.
touch "$WORK/redirect"
sweep_items "$(item 64 "a redirect" stranger User https://example.com/64 pr)"
rm -f "$WORK/redirect"
posts_are "a redirected post delivers nothing" ""
labels_are "a redirected post takes its mark back" 'labelled 64
unlabelled 64'
if test N_STATUS:$N_STATUS != N_STATUS:0; then ok "a redirected sweep is red"; else fail "a redirected sweep is red: exit $N_STATUS"; fi

# A failure with no metrics line, from a secret curl cannot even parse,
# neither kills the batch nor claims a delivery: both items say why, the
# marks stay, the run is red.
saved=$SLACK_WEBHOOK_URL
SLACK_WEBHOOK_URL='http://[::1'
sweep_items "$(item 65 "one" stranger User https://example.com/65 pr)
$(item 66 "two" outsider User https://example.com/66 pr)"
SLACK_WEBHOOK_URL=$saved
posts_are "a mangled secret posts nothing" ""
labels_are "a mangled secret keeps its marks" 'labelled 65
labelled 66'
if test N_STATUS:$N_STATUS != N_STATUS:0 &&
	grep -q "#65" "$WORK/err" && grep -q "#66" "$WORK/err"; then
	ok "a mangled secret reddens both items and stops nothing"
else
	fail "a mangled secret reddens both items and stops nothing: exit $N_STATUS, err $(grep -c 'reach Slack' "$WORK/err") lines"
fi

# An unexpected mode, and a mode with the wrong arguments: usage, red.
"$SCRIPT" unexpected >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:1 && grep -qi usage "$WORK/err"; then ok "an unknown mode fails red with usage"; else fail "an unknown mode fails red with usage: exit $N_STATUS"; fi
"$SCRIPT" event >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:1 && grep -qi usage "$WORK/err"; then ok "an event without its file fails red with usage"; else fail "an event without its file fails red with usage: exit $N_STATUS"; fi
"$SCRIPT" sweep extra >"$WORK/out" 2>"$WORK/err"; N_STATUS=$?
if test N_STATUS:$N_STATUS = N_STATUS:1 && grep -qi usage "$WORK/err"; then ok "extra arguments fail red with usage"; else fail "extra arguments fail red with usage: exit $N_STATUS"; fi

echo "1..$((ASSERTIONS + FAILURES))"
exit "$FAILURES"
