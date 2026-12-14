#!/usr/bin/env bash
# slack-thread.sh FILE: posts dt score --format slack-thread's FILE as a Slack
# thread: its title in the channel, its text and tables as the one reply.
#
# An incoming webhook cannot reply in a thread, so this needs a bot token with
# chat:write in SLACK_BOT_TOKEN and the channel's ID in SLACK_CHANNEL_ID; with
# either missing it posts nothing and says so. It never fails the job: a
# refusal is a warning annotation. The token reaches curl through a config file
# descriptor, never argv or the log.
set -uo pipefail

API="${SLACK_API:-https://slack.com/api}"
PROTO='=https'
# decision: only Slack's API, or a loopback address for the test, may receive
# the bearer token; any other value would send it elsewhere.
case "$API" in
	https://slack.com/api|https://slack.com/api/) PROTO='=https' ;;
	http://127.0.0.1:*)
		if [[ $API =~ ^http://127\.0\.0\.1:[0-9]+(/|$) ]]; then
			PROTO='=http'
		else
			echo "::warning::SLACK_API must be https://slack.com/api or a loopback test"
			exit 0
		fi
		;;
	*)
		echo "::warning::SLACK_API must be https://slack.com/api or a loopback test"
		exit 0
		;;
esac
API="${API%/}"

# api METHOD < PAYLOAD: Slack's answer. No -v, so headers are never printed.
api() {
	curl -q --silent --show-error --fail-with-body --globoff --proto "$PROTO" \
		--connect-timeout 5 --max-time 10 --retry 0 \
		-K <(printf 'header = "Authorization: Bearer %s"\n' "$SLACK_BOT_TOKEN") \
		-H 'Content-Type: application/json; charset=utf-8' --data-binary @- \
		--url "$API/$1" 2>/dev/null
}

# reason ANSWER: Slack's error code only, never the raw answer.
reason() {
	local r
	r=$(jq -r '.error // "no answer"' <<<"$1" 2>/dev/null)
	if [ -z "$r" ]; then
		printf 'no answer'
		return 0
	fi
	printf '%s' "$r" | tr -cd 'a-z0-9_' | head -c 64
}

# accepted ANSWER: whether Slack said ok.
accepted() { jq -e '.ok == true' <<<"$1" >/dev/null 2>&1; }

# trim is a value without leading or trailing whitespace.
trim() {
	local v=$1
	v="${v#"${v%%[![:space:]]*}"}"
	v="${v%"${v##*[![:space:]]}"}"
	printf '%s' "$v"
}

main() {
	local file="${1:-}" title text link blocks answer ts payload plain
	if [ -z "$file" ]; then
		echo "::warning::usage: $0 FILE"
		return 0
	fi
	if [ -z "${SLACK_BOT_TOKEN:-}" ] || [ -z "${SLACK_CHANNEL_ID:-}" ]; then
		echo "::notice::SLACK_BOT_TOKEN or SLACK_CHANNEL_ID is not set; not posting the conformance score"
		return 0
	fi
	SLACK_BOT_TOKEN=$(trim "$SLACK_BOT_TOKEN")
	SLACK_CHANNEL_ID=$(trim "$SLACK_CHANNEL_ID")
	if ! [[ $SLACK_BOT_TOKEN =~ ^xox[a-z](\.xox[a-z])?-[A-Za-z0-9.-]+$ ]]; then
		echo "::warning::SLACK_BOT_TOKEN is not a bot token"
		return 0
	fi
	[[ $SLACK_CHANNEL_ID =~ ^[CG][A-Z0-9]{8,}$ ]] || {
		echo "::warning::SLACK_CHANNEL_ID is not a channel ID"
		return 0
	}
	if ! title=$(jq -er '.title | strings | select(length > 0)' "$file"); then
		echo "::warning::$file is not a slack-thread score"
		return 0
	fi
	if ! text=$(jq -er '.text | strings' "$file"); then
		echo "::warning::$file is not a slack-thread score"
		return 0
	fi
	link=$(jq -r '.link // ""' "$file")
	if [ -n "$link" ] && ! [[ $link =~ ^https?://[^[:space:]\<\>\|]+$ ]]; then
		echo "::warning::$file has an unusable link; posting without it"
		link=""
	fi
	blocks=$(jq -c '.blocks // empty' "$file")

	payload=$(jq -nc --arg c "$SLACK_CHANNEL_ID" --arg t "$title" \
		'{channel: $c, text: $t, unfurl_links: false, unfurl_media: false}') || return 0
	answer=$(printf '%s' "$payload" | api chat.postMessage)
	ts=$(jq -r 'select(.ok == true) | .ts // empty' <<<"$answer" 2>/dev/null)
	if ! [[ $ts =~ ^[0-9]+\.[0-9]+$ ]]; then
		echo "::warning::Slack did not accept the conformance score's title: $(reason "$answer")"
		return 0
	fi
	plain=$(jq -nc --arg c "$SLACK_CHANNEL_ID" --arg t "$text" --arg ts "$ts" \
		'{channel: $c, text: $t, thread_ts: $ts, unfurl_links: false, unfurl_media: false}') || return 0
	if [ -n "$blocks" ]; then
		payload=$(jq -nc --arg c "$SLACK_CHANNEL_ID" --arg t "$text" --arg ts "$ts" --argjson b "$blocks" \
			'{channel: $c, text: $t, blocks: $b, thread_ts: $ts, unfurl_links: false, unfurl_media: false}') || return 0
		# A post that timed out may still have been accepted: retrying as text
		# can duplicate one reply, which is better than losing the report.
		if answer=$(printf '%s' "$payload" | api chat.postMessage) && accepted "$answer"; then
			return 0
		fi
		echo "::warning::Slack did not accept the conformance score's tables: $(reason "$answer"); retrying as text"
	fi
	if answer=$(printf '%s' "$plain" | api chat.postMessage) && accepted "$answer"; then
		return 0
	fi
	echo "::warning::Slack did not accept the conformance score's thread reply: $(reason "$answer")"
	payload=$(jq -nc --arg c "$SLACK_CHANNEL_ID" --arg ts "$ts" --arg t "$title" --arg l "$link" \
		'{channel: $c, ts: $ts, text: ($t + " (the report did not post" + (if $l == "" then ")" else ": <\($l | gsub("&"; "&amp;"))|run summary>)" end))}') || return 0
	if answer=$(printf '%s' "$payload" | api chat.update) && accepted "$answer"; then
		return 0
	fi
	echo "::warning::Slack did not mark the conformance score's title as without a report: $(reason "$answer")"
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	main "$@"
fi
