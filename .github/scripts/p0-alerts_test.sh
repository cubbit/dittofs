#!/usr/bin/env bash
# Tests for p0-alerts.sh: the Slack notice for an issue set to P0. pick and
# message are judged on their own; notify and sweep run end to end against a
# local fake webhook, which keeps what was posted, and a stand-in gh on PATH,
# which logs each call and answers the issues' pages. Every post goes to that
# fake, never to Slack, and every call to the stand-in, never to GitHub.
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

WORK="$(mktemp -d)"
FAKE=""
trap 'test -z "$FAKE" || kill "$FAKE"; rm -rf "$WORK"' EXIT

# The fake webhook: it appends each posted body to WORK/posts, one line each,
# and answers 200, or 500 while WORK/refuse exists. Each post also adds the
# line "hook" to the stand-in gh's log below, so the log shows what came
# first.
cat >"$WORK/fake.py" <<'EOF'
import http.server
import os
import sys


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers["Content-Length"])).decode()
        refused = os.path.exists(sys.argv[2])
        with open(sys.argv[3], "a") as log:
            log.write("hook\n")
        if not refused:
            with open(sys.argv[1], "a") as posts:
                posts.write(body + "\n")
        self.send_response(500 if refused else 200)
        self.end_headers()
        self.wfile.write(b"refused" if refused else b"ok")

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
print(server.server_port, flush=True)
server.serve_forever()
EOF
python3 "$WORK/fake.py" "$WORK/posts" "$WORK/refuse" "$WORK/gh.log" >"$WORK/port" &
FAKE=$!
disown "$FAKE"
for _ in $(seq 50); do [ -s "$WORK/port" ] && break; sleep 0.1; done
SLACK_WEBHOOK_URL="http://127.0.0.1:$(cat "$WORK/port")/hook"
export SLACK_WEBHOOK_URL SLACK_CURL_PROTO="=http" REPO=o/r

# The stand-in gh: it logs each call with the token it was given, prints the
# pages for a graphql call, and fails a label call whose arguments hold
# WORK/no-label's text while it exists.
mkdir "$WORK/bin"
cat >"$WORK/bin/gh" <<EOF
#!/usr/bin/env bash
echo "\$GH_TOKEN \$*" >>"$WORK/gh.log"
case "\$2" in
graphql) cat "$WORK/pages.json" ;;
*) [ ! -e "$WORK/no-label" ] || [[ "\$*" != *"\$(cat "$WORK/no-label")"* ]] ;;
esac
EOF
chmod +x "$WORK/bin/gh"
export PATH="$WORK/bin:$PATH" GH_TOKEN=workflow-token

# issue NUMBER PRIORITY PROJECT [LABEL]: one issue of a page, on board
# PROJECT with PRIORITY, or on none when PROJECT is 0.
issue() {
	jq -nc --argjson n "$1" --arg p "$2" --argjson project "$3" --arg label "${4:-bug}" '{
		number: $n, title: "issue \($n)", url: "https://github.com/o/r/issues/\($n)",
		labels: {nodes: [{name: $label}]},
		projectItems: {nodes: (if $project == 0 then [] else [{project: {number: $project}, fieldValueByName: {name: $p}}] end)}}'
}

# page ISSUE...: a page as the API answers it.
page() {
	jq -sc '{data: {repository: {issues: {pageInfo: {hasNextPage: false, endCursor: null}, nodes: .}}}}' <<<"$(printf '%s\n' "$@")"
}

reset() {
	rm -f "$WORK/posts" "$WORK/gh.log" "$WORK/refuse" "$WORK/no-label"
	touch "$WORK/posts" "$WORK/gh.log"
}

# pick: an issue P0 on the board and not yet labelled, from every page, and
# nothing else: not one labelled, not a lower priority, not P0 on another
# board, not one on no board.
{
	page "$(issue 1 P0/Critical 20)" "$(issue 2 P0/Critical 20 p0-posted)" "$(issue 3 P1/High 20)"
	page "$(issue 4 P0/Critical 7)" "$(issue 5 '' 0)" "$(issue 6 P0/Critical 20 flaky)"
} >"$WORK/pages.json"
same "pick takes each issue newly P0 on the board, from every page" \
	"$(pick <"$WORK/pages.json" | jq -r .number | tr '\n' ' ')" "1 6 "

# message: the title is escaped, so it can make no link or mention.
same "a title is escaped" \
	"$(message '{"number": 7, "title": "<!channel> & <https://x|y>", "url": "https://github.com/o/r/issues/7"}')" \
	'P0: <https://github.com/o/r/issues/7|#7> &lt;!channel&gt; &amp; &lt;https://x|y&gt;'

# notify: each issue is labelled, then posted, and its number printed.
reset
printed=$(pick <"$WORK/pages.json" | notify)
same "notify prints what it posted" "$(tr '\n' ' ' <<<"$printed")" "1 6 "
same "each issue is posted" "$(jq -r .text "$WORK/posts")" \
	"$(printf 'P0: <https://github.com/o/r/issues/1|#1> issue 1\nP0: <https://github.com/o/r/issues/6|#6> issue 6')"
same "each issue is labelled before it is posted" "$(cat "$WORK/gh.log")" \
	"$(printf 'workflow-token api -X POST repos/o/r/issues/1/labels -f labels[]=p0-posted\nhook\nworkflow-token api -X POST repos/o/r/issues/6/labels -f labels[]=p0-posted\nhook')"

# A refused post gives the label back and fails, so the next sweep retries.
reset
touch "$WORK/refuse"
pick <"$WORK/pages.json" | notify >/dev/null 2>&1
same "a refused post fails" "$?" 1
same "a refused post gives its label back" "$(grep -c 'DELETE repos/o/r/issues/[16]/labels/p0-posted' "$WORK/gh.log")" 2

# A label that fails keeps its issue from being posted and fails the run.
reset
echo "issues/1/labels" >"$WORK/no-label"
pick <"$WORK/pages.json" | notify >/dev/null 2>&1
same "a failed label fails the run" "$?" 1
same "a failed label posts its issue not, the next one still" "$(jq -r .text "$WORK/posts")" \
	"P0: <https://github.com/o/r/issues/6|#6> issue 6"

# More than 10 at once, as on the first sweep: each labelled, one message.
reset
for n in $(seq 11); do issue "$n" P0/Critical 20; done | jq -sc '{data: {repository: {issues: {nodes: .}}}}' >"$WORK/many.json"
pick <"$WORK/many.json" | notify >/dev/null
same "11 at once post one message" "$(jq -r .text "$WORK/posts")" \
	'P0: 11 issues are newly P0, too many to post one by one: see <https://github.com/orgs/cubbit/projects/20|the board>'
same "11 at once are each labelled" "$(grep -c 'POST repos/o/r/issues/[0-9]*/labels' "$WORK/gh.log")" 11

# Of 11 at once, a label that fails posts none and gives back the labels
# already made.
reset
echo "issues/3/labels" >"$WORK/no-label"
pick <"$WORK/many.json" | notify >/dev/null 2>&1
same "a failed label of 11 fails the run" "$?" 1
same "a failed label of 11 posts nothing" "$(wc -l <"$WORK/posts" | tr -d ' ')" 0
same "a failed label of 11 gives the others back" "$(grep -o 'DELETE repos/o/r/issues/[0-9]*' "$WORK/gh.log" | tr '\n' ' ')" \
	"DELETE repos/o/r/issues/1 DELETE repos/o/r/issues/2 "

# A refused post of 11 gives every label back.
reset
touch "$WORK/refuse"
pick <"$WORK/many.json" | notify >/dev/null 2>&1
same "a refused post of 11 fails" "$?" 1
same "a refused post of 11 gives each label back" "$(grep -c 'DELETE repos/o/r/issues/[0-9]*/labels/p0-posted' "$WORK/gh.log")" 11

# sweep: off without the project token or without the webhook, reading and
# posting nothing; on, it reads the pages with the project token.
for missing in PROJECT_TOKEN SLACK_WEBHOOK_URL; do
	reset
	out=$(env PROJECT_TOKEN=project-token "$missing=" "$SCRIPT" sweep)
	same "sweep without $missing exits 0" "$?" 0
	same "sweep without $missing says it is off" "${out%%:*}" off
	same "sweep without $missing calls nothing" "$(wc -l <"$WORK/gh.log" | tr -d ' ')$(wc -l <"$WORK/posts" | tr -d ' ')" 00
done
reset
PROJECT_TOKEN=project-token "$SCRIPT" sweep >/dev/null
same "sweep posts each issue newly P0" "$(jq -r .text "$WORK/posts" | wc -l | tr -d ' ')" 2
same "sweep reads with the project token" "$(head -n1 "$WORK/gh.log" | cut -d' ' -f1-3)" "project-token api graphql"

if [ "$FAILURES" -ne 0 ]; then
	echo "$FAILURES failed"
	exit 1
fi
echo "all passed"
