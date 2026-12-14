#!/usr/bin/env bash
# Tests for slack-thread.sh: the conformance score's Slack thread. A fake curl
# records each API call and answers like Slack, so nothing reaches the network.
#
# Usage: .github/scripts/slack-thread_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/slack-thread.sh"
# shellcheck source=slack-thread.sh source-path=SCRIPTDIR
source "$SCRIPT"
set +e
FAILURES=0
LOG=$(mktemp)
ARGS=$(mktemp)
trap 'rm -f "$LOG" "$ARGS"' EXIT

ok()   { echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }
same() { if [ "$2" = "$3" ]; then ok "$1"; else fail "$1: got [$2], want [$3]"; fi; }
contains() { case "$2" in *"$3"*) ok "$1" ;; *) fail "$1: [$2] lacks [$3]" ;; esac; }

# curl is the only edge: it records METHOD<TAB>PAYLOAD and answers like Slack.
# It also records its arguments and the -K config, to prove where the token goes.
curl() {
	local method="" a prev="" payload
	printf 'ARGV %s\n' "$*" >>"$ARGS"
	for a in "$@"; do
		case "$a" in
			*/chat.postMessage) method=post ;;
			*/chat.update) method=update ;;
		esac
		if [ "$prev" = "-K" ]; then
			printf 'K %s\n' "$(cat "$a" 2>/dev/null)" >>"$ARGS"
		fi
		prev=$a
	done
	payload=$(cat)
	printf '%s\t%s\n' "$method" "$payload" >>"$LOG"
	case "$method" in
		post)
			if [ "${FAIL:-}" = parent ]; then
				echo '{"ok":false,"error":"refused"}'
				return 0
			fi
			if printf '%s' "$payload" | jq -e 'has("thread_ts")' >/dev/null; then
				case "${FAIL:-}" in
					reply) echo '{"ok":false,"error":"refused"}' ;;
					blocks)
						if printf '%s' "$payload" | jq -e 'has("blocks")' >/dev/null; then
							echo '{"ok":false,"error":"refused"}'
						else
							echo '{"ok":true}'
						fi
						;;
					*) echo '{"ok":true}' ;;
				esac
			else
				echo '{"ok":true,"ts":"111.222"}'
			fi
			;;
		update)
			if [ "${FAIL_UPDATE:-}" = 1 ]; then
				echo '{"ok":false,"error":"refused"}'
			else
				echo '{"ok":true}'
			fi
			;;
	esac
}

# score TITLE TEXT [LINK]: a slack-thread score as the workflow writes it.
score() {
	jq -nc --arg t "$1" --arg x "$2" --arg l "${3:-}" \
		'{title: $t, text: $x, blocks: [{type: "section", text: {type: "mrkdwn", text: "x"}}]} + (if $l == "" then {} else {link: $l} end)'
}

# setup: the environment a post needs.
setup() {
	export SLACK_BOT_TOKEN=xoxb-test
	export SLACK_CHANNEL_ID=C0123456789
	: >"$LOG"
	: >"$ARGS"
}

# call FILE: run main with the environment set up.
call() { setup; main "$1"; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"; rm -f "$LOG" "$ARGS"' EXIT
score "Conformance score: 90.0% overall (no change) · NFS 90.0% (no change)" $'NFS conformance: 90.0%\nfull report: <https://x|Actions run summary>' "https://x" >"$TMP/score.json"

# parent then reply: the reply carries the first answer's ts.
out=$(call "$TMP/score.json")
same "a good score posts twice" "$(wc -l <"$LOG" | tr -d ' ')" 2
same "the first post is the title" "$(head -1 "$LOG" | cut -f1)" post
same "the first post has no thread_ts" "$(head -1 "$LOG" | cut -f2 | jq -r 'has("thread_ts")')" false
same "the reply is a post" "$(tail -1 "$LOG" | cut -f1)" post
same "the reply threads on the title" "$(tail -1 "$LOG" | cut -f2 | jq -r '.thread_ts')" 111.222
contains "the reply carries the report" "$(tail -1 "$LOG" | cut -f2 | jq -r '.text')" "NFS conformance: 90.0%"
same "the reply carries the tables" "$(tail -1 "$LOG" | cut -f2 | jq -r '.blocks | length')" 1
same "a good post says nothing" "$out" ""

# refused parent: no reply, a warning, exit 0.
FAIL=parent call "$TMP/score.json" >"$TMP/out" 2>&1; st=$?
same "a refused title is not retried as a reply" "$(wc -l <"$LOG" | tr -d ' ')" 1
contains "a refused title warns" "$(cat "$TMP/out")" "did not accept the conformance score's title"
same "a refused title exits 0" "$st" 0

# refused tables: the plain text is tried before the parent is touched.
FAIL=blocks call "$TMP/score.json" >"$TMP/out" 2>&1; st=$?
same "refused tables retry as text" "$(wc -l <"$LOG" | tr -d ' ')" 3
same "the retry is a plain reply" "$(tail -1 "$LOG" | cut -f2 | jq -r 'has("blocks")')" false
contains "refused tables warn" "$(cat "$TMP/out")" "retrying as text"

# refused reply: the parent is updated so it is not misleading.
FAIL=reply call "$TMP/score.json" >"$TMP/out" 2>&1; st=$?
same "a refused reply updates the title" "$(wc -l <"$LOG" | tr -d ' ')" 4
same "the update is chat.update" "$(tail -1 "$LOG" | cut -f1)" update
contains "the update says the report did not post" "$(tail -1 "$LOG" | cut -f2 | jq -r '.text')" "the report did not post"
contains "the update links the run" "$(tail -1 "$LOG" | cut -f2 | jq -r '.text')" "<https://x|run summary>"
contains "a refused reply warns" "$(cat "$TMP/out")" "did not accept the conformance score's thread reply"
same "a refused reply exits 0" "$st" 0

# no token or channel: nothing is requested.
setup
unset SLACK_BOT_TOKEN
out=$(main "$TMP/score.json")
same "no token posts nothing" "$(wc -l <"$LOG" | tr -d ' ')" 0
contains "no token says so" "$out" "not posting the conformance score"
setup
FAIL=parent SLACK_CHANNEL_ID=not-a-channel main "$TMP/score.json" >"$TMP/out" 2>&1
same "a bad channel posts nothing" "$(wc -l <"$LOG" | tr -d ' ')" 0
contains "a bad channel warns" "$(cat "$TMP/out")" "is not a channel ID"

# the token never reaches stdout, stderr or curl's arguments; it is in -K.
setup
call "$TMP/score.json" >"$TMP/out" 2>&1
if grep '^ARGV' "$ARGS" | grep -q 'xoxb-test'; then fail "the token is in curl's arguments"; else ok "the token is not in curl's arguments"; fi
if grep -q 'xoxb-test' "$TMP/out" "$LOG"; then fail "the token is printed"; else ok "the token is not printed"; fi
if grep '^K ' "$ARGS" | grep -q 'xoxb-test'; then ok "the token is in the -K config"; else fail "the token is not in the -K config"; fi

# payload encoding: quotes and newlines survive, & is escaped by the tool.
score "t" $'line "one"\nline <two> & three' >"$TMP/enc.json"
setup
call "$TMP/enc.json"
same "text arrives unchanged" "$(tail -1 "$LOG" | cut -f2 | jq -r '.text')" "$(printf 'line "one"\nline <two> & three')"

# a bad file and a non-https API post nothing.
setup
echo '{"text":"x"}' >"$TMP/bad.json"
out=$(main "$TMP/bad.json")
same "a file without a title posts nothing" "$(wc -l <"$LOG" | tr -d ' ')" 0
contains "a file without a title warns" "$out" "is not a slack-thread score"
setup
printf 'sentinel\n' >"$LOG"
out=$(SLACK_API=http://example.com "$SCRIPT" "$TMP/score.json" 2>&1)
same "a non-https API posts nothing" "$(wc -l <"$LOG" | tr -d ' ')" 1
contains "a non-https API warns" "$out" "SLACK_API must be https"

# a score without blocks sends none, and an empty answer still names a reason.
jq -nc --arg t "t" --arg x "x" '{title: $t, text: $x}' >"$TMP/noblocks.json"
setup
call "$TMP/noblocks.json"
same "a score without blocks sends no blocks" "$(tail -1 "$LOG" | cut -f2 | jq -r 'has("blocks")')" false
same "an empty answer says no answer" "$(reason "")" "no answer"

# an update escapes & in the link, and a loopback look-alike is refused.
score "t" "x" "https://x?a=1&b=2" >"$TMP/amp.json"
FAIL=reply call "$TMP/amp.json" >"$TMP/out" 2>&1
contains "the update escapes & in the link" "$(tail -1 "$LOG" | cut -f2 | jq -r '.text')" 'a=1&amp;b=2'
setup
printf 'sentinel\n' >"$LOG"
out=$(SLACK_API='http://127.0.0.1:1@evil.example' "$SCRIPT" "$TMP/score.json" 2>&1)
same "a loopback look-alike posts nothing" "$(wc -l <"$LOG" | tr -d ' ')" 1
contains "a loopback look-alike warns" "$out" "SLACK_API must be https"

# a second failure marks neither and warns.
FAIL=reply FAIL_UPDATE=1 call "$TMP/score.json" >"$TMP/out" 2>&1; st=$?
contains "a failed update warns" "$(cat "$TMP/out")" "did not mark the conformance score's title"
same "a failed update exits 0" "$st" 0

# a third-party https host is refused rather than sent the token.
setup
printf 'sentinel\n' >"$LOG"
out=$(SLACK_API=https://evil.example "$SCRIPT" "$TMP/score.json" 2>&1)
same "a foreign API host posts nothing" "$(wc -l <"$LOG" | tr -d ' ')" 1
contains "a foreign API host warns" "$out" "SLACK_API must be"

if [ "$FAILURES" -ne 0 ]; then
	echo "$FAILURES failed"
	exit 1
fi
echo "all passed"
