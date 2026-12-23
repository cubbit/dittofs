#!/usr/bin/env bash
# Tests of the Slack library (slack.sh) and its two users: the scenario runs' messages go out as
# they always have, but for the failures dt grades known, and the nightly performance run posts by
# the daily-thread rule. Every post goes to a local fake of the API, never to Slack, and no test
# calls dt: a stand-in grades.
#
# Usage: test/scenarios/lib/slack_test.sh

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
TMP="$(mktemp -d)"
FAKE=""
trap 'test -z "$FAKE" || kill "$FAKE"; rm -rf "$TMP"' EXIT

FAILURES=0
ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

# The fake API: it appends each chat.postMessage body to TMP/posts, one line each, and answers with
# ts <n>.000000, n the posts it has taken. While TMP/refuse exists, it refuses the next post, as
# Slack does with ok false, and removes TMP/refuse.
cat >"$TMP/fake.py" <<'EOF'
import http.server
import os
import sys

posts = open(sys.argv[1], "a")
count = 0


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        global count
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        self.send_response(200)
        self.end_headers()
        if os.path.exists(sys.argv[2]):
            os.remove(sys.argv[2])
            self.wfile.write(b'{"ok":false,"error":"refused"}')
            return
        count += 1
        posts.write(body + "\n")
        posts.flush()
        self.wfile.write(b'{"ok":true,"ts":"%d.000000"}' % count)

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
print(server.server_address[1], flush=True)
server.serve_forever()
EOF
touch "$TMP/posts"
mkfifo "$TMP/port"
python3 "$TMP/fake.py" "$TMP/posts" "$TMP/refuse" >"$TMP/port" &
FAKE=$!
read -r PORT <"$TMP/port"
test -n "$PORT" || { echo "FAIL: the fake API did not start"; exit 1; }
export SLACK_API="http://127.0.0.1:$PORT" SLACK_DIR="$TMP/secrets"
mkdir "$SLACK_DIR"
echo test-token >"$SLACK_DIR/slack-token"
echo C0TEST >"$SLACK_DIR/slack-channel"

# take [brief]: sets GOT to the bodies posted since the last take, one line each; with brief, each
# as "<text> | <thread's ts, or top> | <broadcast or not>".
SEEN=0
take() {
    GOT="$(tail -n +$((SEEN + 1)) "$TMP/posts")"
    SEEN=$(($(wc -l <"$TMP/posts")))
    test -z "${1:-}" || GOT="$(python3 -c 'import json, sys
for d in map(json.loads, sys.stdin):
    print(d["text"], "|", d.get("thread_ts", "top"), "|", "broadcast" if d.get("reply_broadcast") else "not")' <<<"$GOT")"
}
# check NAME WANT: GOT is WANT.
check() {
    if test "$GOT" = "$2"; then ok "$1"; else fail "$1"; diff <(echo "$2") <(echo "$GOT"); fi
}
# The ts the fake gives the next post.
next_ts() { echo "$((SEEN + 1)).000000"; }

# A scenario run's messages, through report.sh, go out as before the poster moved to slack.sh:
# the color, the escaping and the thread.
(
    # shellcheck disable=SC2034 # report.sh reads them
    CACHE="$TMP/cache" SCENARIOS=(a.sh)
    # shellcheck source-path=SCRIPTDIR source=report.sh
    . "$HERE/lib/report.sh"
    slack ":x: *a.sh failed*
*Check:* \`line 3: test \"\$(cat f)\" = a & b <c>\`
$(printf '\t')tab\\back" 1700000000.000100 >/dev/null
    slack ":warning: *a.sh passed but was slow*
31 s (usually 3 s) line 12: x" >/dev/null
    slack ":white_check_mark: *a.sh passes again*
host · commit \`abc\`" 2.000000 >/dev/null
)
take
# shellcheck disable=SC2016 # the bodies are literal
check "a scenario run's messages are the bodies they always were" \
    '{"channel":"C0TEST","text":":x: *a.sh failed*","attachments":[{"color":"#E01E5A","text":"*Check:* `line 3: test \"$(cat f)\" = a &amp; b &lt;c&gt;`\ntab\\back","mrkdwn_in":["text"]}],"thread_ts":"1700000000.000100"}
{"channel":"C0TEST","text":":warning: *a.sh passed but was slow*","attachments":[{"color":"#ECB22E","text":"31 s (usually 3 s) line 12: x","mrkdwn_in":["text"]}]}
{"channel":"C0TEST","text":":white_check_mark: *a.sh passes again*","attachments":[{"color":"#2EB67D","text":"host · commit `abc`","mrkdwn_in":["text"]}],"thread_ts":"2.000000"}'

# A one-line text is its title alone, with no attachment to repeat it.
(
    # shellcheck source-path=SCRIPTDIR source=slack.sh
    . "$HERE/lib/slack.sh"
    slack ":x: Nightly performance: scoring failed" 3.000000 >/dev/null
)
take
check "a one-line message posts its text once" \
    '{"channel":"C0TEST","text":":x: Nightly performance: scoring failed","thread_ts":"3.000000"}'

# The day's thread: its parent is posted with the day's first result and reused all day; the next
# day gets a parent of its own.
# shellcheck source-path=SCRIPTDIR source=slack.sh
. "$HERE/lib/slack.sh"
FIRST="$(SLACK_TODAY=2026-11-20 slack_day "$TMP/day" Notes)"
AGAIN="$(SLACK_TODAY=2026-11-20 slack_day "$TMP/day" Notes)"
NEXT="$(SLACK_TODAY=2026-11-21 slack_day "$TMP/day" Notes)"
take
check "a day's parent is posted once, the next day's once" \
    '{"channel":"C0TEST","text":":calendar: *Notes, 2026-11-20*","attachments":[{"color":"#2EB67D","text":"Each result of the day is a reply in this thread.","mrkdwn_in":["text"]}]}
{"channel":"C0TEST","text":":calendar: *Notes, 2026-11-21*","attachments":[{"color":"#2EB67D","text":"Each result of the day is a reply in this thread.","mrkdwn_in":["text"]}]}'
if test -n "$FIRST" && test "$AGAIN" = "$FIRST" && test "$NEXT" != "$FIRST"; then
    ok "the same day gets the same thread, the next day another"
else
    fail "the same day gets the same thread, the next day another: $FIRST, $AGAIN, $NEXT"
fi

# The nightly performance run. night DATE ALERT: posts a night of DATE whose alert (score.py's)
# is ALERT and whose summary is "<DATE> summary" over "details".
night() {
    mkdir -p "$TMP/perf/$1"
    printf '%s summary\ndetails\n' "$1" >"$TMP/perf/$1/slack.txt"
    echo "$2" >"$TMP/perf/$1/alert"
    SLACK_TODAY="$1" REPO="$ROOT" "$ROOT/bench/ditto/night.sh" post "$TMP/perf/$1"
}

PARENT="$(next_ts)"
night 2026-11-20 new
take brief
check "a night with a new flag or failure replies in the day's thread, never in the channel" \
    ":calendar: *Nightly performance, 2026-11-20* | top | not
2026-11-20 summary | $PARENT | not"

night 2026-11-20 same
take brief
check "a second night the same day joins its thread; a repeat stays there" \
    "2026-11-20 summary | $PARENT | not"

PARENT="$(next_ts)"
night 2026-11-21 same
take brief
check "a repeat on the next day stays in that day's thread" \
    ":calendar: *Nightly performance, 2026-11-21* | top | not
2026-11-21 summary | $PARENT | not"

PARENT="$(next_ts)"
night 2026-11-22 clear
take brief
check "the first night with nothing flagged or failing after an alert says so in the thread" \
    ":calendar: *Nightly performance, 2026-11-22* | top | not
:white_check_mark: *Nightly performance: nothing flagged or failing any more* | $PARENT | not"

PARENT="$(next_ts)"
night 2026-11-23 clear
take brief
check "a quiet night with no alert open stays in the thread" \
    ":calendar: *Nightly performance, 2026-11-23* | top | not
2026-11-23 summary | $PARENT | not"

PARENT="$(next_ts)"
night 2026-11-24 same
take brief
check "flags or failures already seen, back after a clear night, are marked" \
    ":calendar: *Nightly performance, 2026-11-24* | top | not
:warning: 2026-11-24 summary | $PARENT | not"

# A day's parent that fails to post: the night's reply goes at the top, the day is not kept, and the
# next post that day tries the parent again.
touch "$TMP/refuse"
night 2026-11-25 clear
take brief
check "a night whose parent fails to post replies at the top" \
    ":white_check_mark: *Nightly performance: nothing flagged or failing any more* | top | not"
PARENT="$(next_ts)"
night 2026-11-25 clear
take brief
check "and the next post that day posts the parent and replies in it" \
    ":calendar: *Nightly performance, 2026-11-25* | top | not
2026-11-25 summary | $PARENT | not"

if (unset SLACK_DIR && night 2026-11-26 new); then
    take
    check "without SLACK_DIR a night posts nothing" ""
else
    fail "without SLACK_DIR a night posts nothing: the post failed"
fi
if test -e "$TMP/perf/alert-open"; then
    fail "a night that posts nothing leaves the alert state: alert-open was created"
else
    ok "a night that posts nothing leaves the alert state"
fi

# The scenario runs' failures, graded by the real dt against the real known.yaml. A and B are the
# scenarios of its first two entries with an issue among those the manual tier runs, every
# scenario, the tier this test has report.sh grade against (SCENARIO_DT_TIER), so they need not be
# among the nightly tier's few: each fails at the line its entry names, which grades known, or at
# its first line, which grades new. SHIFTED holds a copy of A with a line added above its stop, so the
# same check comes a line later, where its entry no longer names it. dt-wrap is the real dt behind
# a fault on cue (FAULT): slow waits past the bound the test sets before calling it, and fail calls
# it, then exits 3, saying so on stderr. Each call it passes on adds a line to TMP/dt-calls, for the
# run that must call no dt.
DT="$ROOT/test/harness/bin/dt"
"$DT" --help >/dev/null 2>&1 || fail "the real dt builds"
# shellcheck disable=SC2034 # report.sh reads it
SCENARIO_DT_TIER=manual
"$DT" plan --tier "$SCENARIO_DT_TIER" --json | jq -r '.cells[] | select(.suite == "e2e" and .option == "system") | .tests[]' >"$TMP/tier" ||
    fail "dt plans the $SCENARIO_DT_TIER tier's scenarios"
read -r A A_ISSUE A_LINE B B_ISSUE B_LINE <<<"$(awk -F"'" '
    NR == FNR { tier[$0] = 1; next }
    /^- test: / { path = substr($0, 9); name = path; sub(/.*\//, "", name); issue = "" }
    /^  issue: / { issue = $2 }
    /^  message: .: line [0-9]+: / && issue != "" && (path in tier) { split($2, m, " "); printf "%s %s %d ", name, issue, m[3]; if (++n == 2) exit }' "$TMP/tier" "$HERE/known.yaml")"
test -n "$B_LINE" || fail "known.yaml has two entries with an issue and a stop line among the $SCENARIO_DT_TIER tier's"
SHIFTED="$TMP/shifted"
mkdir "$SHIFTED"
ln -s "$HERE/lib" "$SHIFTED/lib"
cp "$HERE/$B" "$SHIFTED/$B"
awk -v stop="$A_LINE" 'NR == stop { print "true" } { print }' "$HERE/$A" >"$SHIFTED/$A"
cat >"$TMP/dt-wrap" <<'EOF'
#!/usr/bin/env bash
echo call >>"$DT_CALLS"
case "${FAULT:-}" in
slow) sleep 10 </dev/null >/dev/null 2>&1 ;;
fail) "$REAL_DT" "$@"; echo "dt: failed on cue" >&2; exit 3 ;;
esac
exec "$REAL_DT" "$@"
EOF
chmod +x "$TMP/dt-wrap"
export REAL_DT="$DT" DT_CALLS="$TMP/dt-calls"
# shellcheck disable=SC2034 # report.sh reads it
SCENARIO_DT="$DT"
# fresh: a cache with no scenario's state, as on a host's first run.
fresh() { rm -rf "$TMP/cache"; mkdir -p "$TMP/cache/failed" "$TMP/cache/slow"; }
# scenarios NAME:RESULT...: one run of these scenarios through report.sh, as setup.sh makes it, from
# DIR (default: the scenarios' own), with its output in TMP/out and TMP/err. RESULT is pass; slow,
# a pass of 30 s where the record says 1 s; or the line a failure stopped at.
scenarios() {
    (
        # setup.sh runs report under errexit. The summary's dates need a date that takes -d, so
        # errexit holds only where date does.
        ! date -d @0 >/dev/null 2>&1 || set -euo pipefail
        # shellcheck disable=SC2030,SC2034 # report.sh reads them
        CACHE="$TMP/cache" HERE="${DIR:-$HERE}" SCENARIOS=("${@%%:*}")
        # shellcheck source-path=SCRIPTDIR source=report.sh
        . "$HERE/lib/report.sh"
        for ARG in "$@"; do
            S="${ARG%%:*}" R="${ARG#*:}" NOW="$(date +%s)"
            rm -rf "$CACHE/run"
            mkdir -p "$CACHE/run" "$CACHE/times"
            case "$R" in
            pass) echo "+ $NOW.0 1 echo start" >"$CACHE/run/run.log" ;;
            slow)
                printf 'when\tcommit\tresult\tseconds\twhat\n2026-12-01 06:00:00\tabc\tpass\t1.0\tscenario\n' >"$CACHE/times/${S%.sh}.tsv"
                echo "+ $((NOW - 30)).0 1 echo start" >"$CACHE/run/run.log"
                ;;
            *) printf '+ %s.0 1 echo start\n+ %s.5 %s %s\nNT_STATUS_NOT_SUPPORTED\n' "$NOW" "$NOW" "$R" "$(sed -n "${R}s/^[[:space:]]*//p" "$HERE/$S")" >"$CACHE/run/run.log" ;;
            esac
            case "$R" in pass | slow) report "$S" pass ;; *) report "$S" fail ;; esac
        done
    ) >"$TMP/out" 2>"$TMP/err"
}

fresh
scenarios "$A:$A_LINE"
take
check "a single run's known failure posts nothing, having no thread" ""
scenarios "$A:pass"
take brief
check "its pass posts its recovery" \
    ":white_check_mark: *$A passes again* | top | not"

fresh
OWN="$(next_ts)"
scenarios "$A:1"
take brief
check "a single run's failure at another line than its entry's posts as before" \
    ":x: *$A failed* | top | not"
scenarios "$A:$A_LINE"
take brief
check "its known failure at a different check replies in its thread only, marked known" \
    ":warning: *$A now fails at a different check, known $A_ISSUE* | $OWN | not"
scenarios "$A:pass"
take brief
check "and its pass replies there" \
    ":white_check_mark: *$A passes again* | $OWN | not"

fresh
scenarios "$A:$A_LINE"
OWN="$(next_ts)"
DIR="$SHIFTED" scenarios "$A:$((A_LINE + 1))"
take brief
check "a single run's known failure that is new now, at the same check a line later, posts as new" \
    ":x: *$A failed, no longer known* | top | not"
DIR="$SHIFTED" scenarios "$A:$((A_LINE + 1))"
take
check "and posts nothing when it repeats" ""
scenarios "$A:$A_LINE"
take brief
check "a new failure that is known now, at the same check, replies in its thread, marked known" \
    ":warning: *$A failed, known $A_ISSUE* | $OWN | not"

fresh
scenarios "$A:$A_LINE"
SLACK_DIR=/nonexistent DIR="$SHIFTED" scenarios "$A:$((A_LINE + 1))"
DIR="$SHIFTED" scenarios "$A:$((A_LINE + 1))"
take brief
check "a run that grades nothing keeps the last grade, so the next one still posts the change" \
    ":x: *$A failed, no longer known* | top | not"

fresh
RUN="$(next_ts)"
scenarios "$A:$A_LINE" "$B:$B_LINE"
take brief
check "a run's known failures reply in its thread, marked known, and its summary stays there" \
    ":arrow_forward: *Scenario run: 2 scenarios* | top | not
:warning: *$A failed, known $A_ISSUE* | $RUN | not
:warning: *$B failed, known $B_ISSUE* | $RUN | not
:warning: *Scenario run: 2 of 2 failed, all known* | $RUN | not"
RUN="$(next_ts)"
DIR="$SHIFTED" scenarios "$A:$((A_LINE + 1))" "$B:$B_LINE"
take brief
check "a run's known failure that is new now replies in its thread, and so does the summary" \
    ":arrow_forward: *Scenario run: 2 scenarios* | top | not
:x: *$A failed, no longer known* | $RUN | not
:x: *Scenario run: 2 of 2 failed, 1 known* | $RUN | not"
RUN="$(next_ts)"
scenarios "$A:1" "$B:$B_LINE"
take brief
check "a run's failure at another check than its entry's posts as before" \
    ":arrow_forward: *Scenario run: 2 scenarios* | top | not
:x: *$A now fails at a different check* | $RUN | not
:x: *Scenario run: 2 of 2 failed, 1 known* | $RUN | not"
GOT="$(tail -1 "$TMP/posts" | python3 -c 'import json, sys; print(json.load(sys.stdin)["attachments"][0]["text"].replace(", ", "\n"))' | grep -E '^\*(Passed|slow|failed|Failed|Known):|^now ')"
check "the summary counts the known failures apart, and among the failures" \
    "*Passed:* 0
*slow:* 0
*failed:* 2
*Failed:* ${A%.sh}
*Known:* ${B%.sh}
now 2)"
GOT="$(tail -1 "$TMP/cache/runs.tsv" | cut -f2,3)"
check "and the run's row in runs.tsv counts both" "2	2"
RUN="$(next_ts)"
scenarios "$A:pass" "$B:$B_LINE"
take brief
check "a run where a scenario passes again, every failure known, keeps its summary in the thread" \
    ":arrow_forward: *Scenario run: 2 scenarios* | top | not
:white_check_mark: *$A passes again* | $RUN | not
:warning: *Scenario run: 1 of 2 failed, all known* | $RUN | not"
RUN="$(next_ts)"
scenarios "$A:slow" "$B:$B_LINE"
take brief
check "and so does one where a scenario turns slow" \
    ":arrow_forward: *Scenario run: 2 scenarios* | top | not
:warning: *$A passed but was slow* | $RUN | not
:warning: *Scenario run: 1 of 2 failed, all known* | $RUN | not"

for WITH in "$TMP/nonexistent" "$TMP/dt-wrap"; do
    WHO="no dt"
    test "$WITH" = "$TMP/nonexistent" || WHO="a dt that fails"
    fresh
    FAULT=fail SCENARIO_DT="$WITH" scenarios "$A:$A_LINE"
    take brief
    check "with $WHO, a single run's known failure posts as a new one" \
        ":x: *$A failed* | top | not"
    fresh
    RUN="$(next_ts)"
    FAULT=fail SCENARIO_DT="$WITH" scenarios "$A:$A_LINE" "$B:$B_LINE"
    take brief
    check "with $WHO, a run posts as before" \
        ":arrow_forward: *Scenario run: 2 scenarios* | top | not
:x: *$A failed* | $RUN | not
:x: *$B failed* | $RUN | not
:x: *Scenario run: 2 of 2 failed* | $RUN | not"
done
fresh
FAULT=fail SCENARIO_DT="$TMP/dt-wrap" scenarios "$A:$A_LINE"
take
GOT="$(cut -d' ' -f1,2 "$TMP/out")"
check "a run whose dt fails still prints its one FAIL line" "FAIL $A"
GOT="$(grep -E '^(dt|not graded):' "$TMP/err")"
check "and dt's error, and that the failure was not graded, go to stderr" \
    "dt: failed on cue
not graded: $A posts as new, dt known grade exited 3"
fresh
FAULT=slow SCENARIO_DT_TIMEOUT=1 SCENARIO_DT="$TMP/dt-wrap" scenarios "$A:$A_LINE"
take brief
check "a dt slower than SCENARIO_DT_TIMEOUT is cut off, and the known failure posts as a new one" \
    ":x: *$A failed* | top | not"
GOT="$(grep '^not graded:' "$TMP/err")"
check "saying so on stderr" "not graded: $A posts as new, dt known grade took over 1 s"

rm -f "$TMP/dt-calls"
fresh
SCENARIO_DT="$TMP/dt-wrap" scenarios "$A:$A_LINE" "$B:1"
take
SLACK_DIR=/nonexistent SCENARIO_DT="$TMP/dt-wrap" scenarios "$A:$A_LINE" "$B:1"
take
check "a run that posts nothing, as through dt, posts nothing" ""
GOT="$(wc -l <"$TMP/dt-calls" | tr -d ' ')"
check "and calls dt for no failure, where a run that posts calls it for each" 2

test "$FAILURES" -eq 0 || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
