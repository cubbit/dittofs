#!/usr/bin/env bash
# Tests for slack-thread.sh: the conformance score's Slack thread. The script
# runs end to end with the real curl against a listener on 127.0.0.1, which
# keeps what was posted and refuses on cue; nothing reaches Slack.
#
# Usage: .github/scripts/slack-thread_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/slack-thread.sh"
set +e
FAILURES=0
WORK=$(mktemp -d)
FAKE=""
trap 'test -z "$FAKE" || kill "$FAKE"; rm -rf "$WORK"' EXIT

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }
same() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: got [$2], want [$3]"; fi; }
contains() { case "$2" in *"$3"*) ok "$1" ;; *) fail "$1: [$2] lacks [$3]" ;; esac; }

# The fake Slack API: it records each call as one JSON line and answers like
# Slack. A mode file in WORK makes the matching call fail: fail_parent,
# fail_blocks, fail_reply, fail_update.
cat >"$WORK/fake.py" <<'EOF'
import http.server
import json
import os
import sys

log = open(sys.argv[1], "a")
parent, blocks, reply, update = (sys.argv[2], sys.argv[3], sys.argv[4], sys.argv[5])


class Handler(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        path = self.path.rsplit("/", 1)[-1]
        log.write(json.dumps({
            "path": path,
            "body": body,
            "auth": self.headers.get("Authorization") == "Bearer xoxb-test",
        }) + "\n")
        log.flush()
        fail = False
        if path == "chat.postMessage" and "thread_ts" not in body:
            fail = os.path.exists(parent)
        elif path == "chat.postMessage":
            fail = os.path.exists(reply) or (os.path.exists(blocks) and "blocks" in body)
        elif path == "chat.update":
            fail = os.path.exists(update)
        if fail:
            out = {"ok": False, "error": "refused"}
        elif path == "chat.postMessage" and "thread_ts" not in body:
            out = {"ok": True, "ts": "111.222"}
        else:
            out = {"ok": True}
        data = json.dumps(out).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
print(server.server_address[1], flush=True)
server.serve_forever()
EOF
touch "$WORK/posts"
mkfifo "$WORK/port"
python3 "$WORK/fake.py" "$WORK/posts" "$WORK/fail_parent" "$WORK/fail_blocks" \
	"$WORK/fail_reply" "$WORK/fail_update" >"$WORK/port" &
FAKE=$!
read -r PORT <"$WORK/port"
test -n "$PORT" || { echo "FAIL: the fake API did not start"; exit 1; }

# score TITLE TEXT [LINK]: a slack-thread score as the workflow writes it.
score() {
	jq -nc --arg t "$1" --arg x "$2" --arg l "${3:-}" \
		'{title: $t, text: $x, blocks: [{type: "table", rows: [[{type: "raw_text", text: "x"}]]}]} + (if $l == "" then {} else {link: $l} end)'
}

# setup: clean the log and modes, and the environment a post needs.
setup() {
	: >"$WORK/posts"
	: >"$WORK/out"
	rm -f "$WORK/fail_parent" "$WORK/fail_blocks" "$WORK/fail_reply" "$WORK/fail_update"
	export SLACK_API="http://127.0.0.1:$PORT"
	export SLACK_BOT_TOKEN=xoxb-test
	export SLACK_CHANNEL_ID=C0123456789
}

# call FILE: run the script against the fake, its output in WORK/out.
call() { "$SCRIPT" "$1" >"$WORK/out" 2>&1; echo $?; }

# posted N FIELD: FIELD of the Nth recorded call, 1-based.
posted() { jq -s -r ".[$(( $1 - 1 ))].$2" "$WORK/posts"; }
count() { wc -l <"$WORK/posts" | tr -d ' '; }

score "Conformance score: 90.0% overall (no change) · NFS 90.0% (no change)" \
	$'NFS conformance: 90.0%\nfull report: <https://x|Actions run summary>' "https://x" >"$WORK/score.json"

# parent then reply: the reply carries the first answer's ts.
setup
st=$(call "$WORK/score.json")
same "a good score posts twice" "$(count)" 2
same "the first post is the title" "$(posted 1 path)" chat.postMessage
same "the first post has no thread_ts" "$(posted 1 'body | has("thread_ts")')" false
same "the reply is a post" "$(posted 2 path)" chat.postMessage
same "the reply threads on the title" "$(posted 2 'body.thread_ts')" 111.222
contains "the reply carries the report" "$(posted 2 'body.text')" "NFS conformance: 90.0%"
same "the reply carries the table" "$(posted 2 'body.blocks | length')" 1
same "the token arrived as a bearer header" "$(posted 1 auth) $(posted 2 auth)" "true true"
same "a good post says nothing" "$(cat "$WORK/out")" ""
same "a good post exits 0" "$st" 0

# refused parent: no reply, a warning, exit 0.
setup; : >"$WORK/fail_parent"
st=$(call "$WORK/score.json")
same "a refused title is not retried as a reply" "$(count)" 1
contains "a refused title warns" "$(cat "$WORK/out")" "did not accept the conformance score's title"
same "a refused title exits 0" "$st" 0
same "the token reached the refused post" "$(posted 1 auth)" true

# refused tables: the plain text is tried before the parent is touched.
setup; : >"$WORK/fail_blocks"
st=$(call "$WORK/score.json")
same "refused tables retry as text" "$(count)" 3
same "the retry has no blocks" "$(posted 3 'body | has("blocks")')" false
contains "refused tables warn" "$(cat "$WORK/out")" "retrying as text"
same "a refused table reply exits 0" "$st" 0

# refused reply: the parent is updated so it is not misleading.
setup; : >"$WORK/fail_reply"
st=$(call "$WORK/score.json")
same "a refused reply updates the title" "$(count)" 4
same "the update is chat.update" "$(posted 4 path)" chat.update
contains "the update says the report did not post" "$(posted 4 'body.text')" "the report did not post"
contains "the update links the run" "$(posted 4 'body.text')" "<https://x|run summary>"
contains "a refused reply warns" "$(cat "$WORK/out")" "did not accept the conformance score's thread reply"
same "a refused reply exits 0" "$st" 0

# a second failure marks neither and warns.
setup; : >"$WORK/fail_reply"; : >"$WORK/fail_update"
st=$(call "$WORK/score.json")
contains "a failed update warns" "$(cat "$WORK/out")" "did not mark the conformance score's title"
same "a failed update exits 0" "$st" 0

# no token or channel: nothing is requested.
setup
unset SLACK_BOT_TOKEN
st=$(call "$WORK/score.json")
same "no token posts nothing" "$(count)" 0
contains "no token says so" "$(cat "$WORK/out")" "not posting the conformance score"
setup
SLACK_CHANNEL_ID=not-a-channel
export SLACK_CHANNEL_ID
st=$(call "$WORK/score.json")
same "a bad channel posts nothing" "$(count)" 0
contains "a bad channel warns" "$(cat "$WORK/out")" "is not a channel ID"

# the token never reaches the script's output.
setup
call "$WORK/score.json" >/dev/null
if grep -q 'xoxb-test' "$WORK/out"; then fail "the token is printed"; else ok "the token is not printed"; fi

# payload encoding: quotes, newlines and & survive as JSON text.
score "t" $'line "one"\nline <two> & three' >"$WORK/enc.json"
setup
call "$WORK/enc.json" >/dev/null
same "text arrives unchanged" "$(posted 2 'body.text')" "$(printf 'line "one"\nline <two> & three')"

# a score without blocks sends none, and an empty answer still names a reason.
jq -nc --arg t "t" --arg x "x" '{title: $t, text: $x}' >"$WORK/noblocks.json"
setup
call "$WORK/noblocks.json" >/dev/null
same "a score without blocks sends no blocks" "$(posted 2 'body | has("blocks")')" false

# an update escapes & in the link.
score "t" "x" "https://x?a=1&b=2" >"$WORK/amp.json"
setup; : >"$WORK/fail_reply"
call "$WORK/amp.json" >/dev/null
contains "the update escapes & in the link" "$(posted 4 'body.text')" 'a=1&amp;b=2'

# a bad file and a foreign API host post nothing.
setup
echo '{"text":"x"}' >"$WORK/bad.json"
call "$WORK/bad.json" >/dev/null
same "a file without a title posts nothing" "$(count)" 0
contains "a file without a title warns" "$(cat "$WORK/out")" "is not a slack-thread score"
setup
printf 'sentinel\n' >"${WORK:?}/posts"
SLACK_API=https://evil.example
export SLACK_API
call "$WORK/score.json" >/dev/null
same "a foreign API host posts nothing" "$(count)" 1
contains "a foreign API host warns" "$(cat "$WORK/out")" "SLACK_API must be"
setup
printf 'sentinel\n' >"${WORK:?}/posts"
SLACK_API='http://127.0.0.1:1@evil.example'
export SLACK_API
call "$WORK/score.json" >/dev/null
same "a loopback look-alike posts nothing" "$(count)" 1
contains "a loopback look-alike warns" "$(cat "$WORK/out")" "SLACK_API must be"

# a token of the wrong shape, a padded channel and an unusable link are handled.
setup
SLACK_BOT_TOKEN='not a token'
export SLACK_BOT_TOKEN
call "$WORK/score.json" >/dev/null
same "a malformed token posts nothing" "$(count)" 0
contains "a malformed token warns" "$(cat "$WORK/out")" "is not a bot token"
setup
SLACK_CHANNEL_ID=' C0123456789 '
export SLACK_CHANNEL_ID
call "$WORK/score.json" >/dev/null
same "a padded channel is trimmed" "$(count)" 2
setup
score "t" "x" "javascript:alert(1)" >"$WORK/badlink.json"
call "$WORK/badlink.json" >/dev/null
same "an unusable link still posts" "$(count)" 2
contains "an unusable link warns" "$(cat "$WORK/out")" "posting without it"

# a missing file and a rotating token are handled.
setup
st=$(call "")
same "no file posts nothing" "$(count)" 0
contains "no file warns" "$(cat "$WORK/out")" "usage:"
setup
SLACK_BOT_TOKEN='xoxe.xoxb-1-abc'
export SLACK_BOT_TOKEN
call "$WORK/score.json" >/dev/null
same "a rotating token posts" "$(count)" 2

if [ "$FAILURES" -ne 0 ]; then
	echo "$FAILURES failed"
	exit 1
fi
echo "all passed"
