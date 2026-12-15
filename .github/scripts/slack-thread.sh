#!/usr/bin/env bash
# slack-thread.sh FILE: posts dt score --format slack-thread's FILE as a Slack
# thread: its title in the channel, its text and tables as the one reply.
#
# An incoming webhook cannot reply in a thread, so this needs a bot token with
# chat:write in SLACK_BOT_TOKEN and the channel's ID in SLACK_CHANNEL_ID; with
# either missing it posts nothing and says so. It never fails the job: a
# refusal is a warning annotation. The token reaches curl through a config file
# descriptor, never argv or the log.
#
# Every decision is a function of its arguments or stdin alone, so the test
# judges each with nothing standing in for Slack: endpoint, valid_token,
# valid_channel, usable_link, reason, accepted, posted_ts, the payload
# builders and deliver. deliver takes the command that carries out a step as
# an argument, so the test runs it with each step's answer given as data. The
# edge, api, calls curl.
set -uo pipefail

# endpoint API: the curl --proto value for API, =https for Slack's own API or
# =http for a loopback test server. Any other host fails.
# decision: only Slack's API, or a loopback address for the test, may receive
# the bearer token; any other value would send it elsewhere.
endpoint() {
	case "$1" in
	https://slack.com/api|https://slack.com/api/) printf '=https' ;;
	http://127.0.0.1:*)
		if [[ $1 =~ ^http://127\.0\.0\.1:[0-9]+(/|$) ]]; then
			printf '=http'
		else
			return 1
		fi
		;;
	*) return 1 ;;
	esac
}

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
	r=$(jq -r '.error // empty' <<<"$1" 2>/dev/null)
	if [ -z "$r" ]; then
		printf 'no answer'
		return 0
	fi
	printf '%s' "$r" | tr -cd 'a-z0-9_' | head -c 64
}

# accepted ANSWER: whether Slack said ok.
accepted() { jq -e '.ok == true' <<<"$1" >/dev/null 2>&1; }

# posted_ts ANSWER: the title's timestamp when Slack accepted it.
posted_ts() { jq -r 'select(.ok == true) | .ts // empty' <<<"$1" 2>/dev/null; }

# trim is a value without leading or trailing whitespace.
trim() {
	local v=$1
	v="${v#"${v%%[![:space:]]*}"}"
	v="${v%"${v##*[![:space:]]}"}"
	printf '%s' "$v"
}

valid_token() { [[ $1 =~ ^xox[a-z](\.xox[a-z])?-[A-Za-z0-9.-]+$ ]]; }

valid_channel() { [[ $1 =~ ^[CG][A-Z0-9]{8,}$ ]]; }

usable_link() { [[ $1 =~ ^https?://[^[:space:]\<\>\|]+$ ]]; }

# title_payload CHANNEL TITLE: the parent message's body.
title_payload() {
	jq -nc --arg c "$1" --arg t "$2" \
		'{channel: $c, text: $t, unfurl_links: false, unfurl_media: false}'
}

# reply_payload CHANNEL TEXT TS [BLOCKS]: the thread reply's body, with BLOCKS
# when given.
reply_payload() {
	local c=$1 t=$2 ts=$3 blocks=${4:-}
	if [ -n "$blocks" ]; then
		jq -nc --arg c "$c" --arg t "$t" --arg ts "$ts" --argjson b "$blocks" \
			'{channel: $c, text: $t, blocks: $b, thread_ts: $ts, unfurl_links: false, unfurl_media: false}'
	else
		jq -nc --arg c "$c" --arg t "$t" --arg ts "$ts" \
			'{channel: $c, text: $t, thread_ts: $ts, unfurl_links: false, unfurl_media: false}'
	fi
}

# update_payload CHANNEL TS TITLE LINK: the edit marking the title as without a
# report, with the link to the run when there is one.
update_payload() {
	jq -nc --arg c "$1" --arg ts "$2" --arg t "$3" --arg l "$4" \
		'{channel: $c, ts: $ts, text: ($t + " (the report did not post" + (if $l == "" then ")" else ": <\($l | gsub("&"; "&amp;"))|run summary>)" end))}'
}

# deliver CHANNEL TITLE TEXT BLOCKS LINK DO...: post the title, then the reply
# with BLOCKS or its plain text, and edit the title when the reply fails. DO
# takes the method, the step name (title, tables, reply or update) and the
# payload on stdin, and prints Slack's answer.
deliver() {
	local c=$1 title=$2 text=$3 blocks=$4 link=$5
	shift 5
	local payload answer ts plain
	payload=$(title_payload "$c" "$title") || return 0
	answer=$(printf '%s' "$payload" | "$@" chat.postMessage title)
	ts=$(posted_ts "$answer")
	if ! [[ $ts =~ ^[0-9]+\.[0-9]+$ ]]; then
		echo "title: refused"
		echo "::warning::Slack did not accept the conformance score's title: $(reason "$answer")"
		return 0
	fi
	echo "title: held"
	plain=$(reply_payload "$c" "$text" "$ts") || return 0
	if [ -n "$blocks" ]; then
		payload=$(reply_payload "$c" "$text" "$ts" "$blocks") || return 0
		# A post that timed out may still have been accepted: retrying as text
		# can duplicate one reply, which is better than losing the report.
		if answer=$(printf '%s' "$payload" | "$@" chat.postMessage tables) && accepted "$answer"; then
			echo "tables: held"
			return 0
		fi
		echo "tables: refused"
		echo "::warning::Slack did not accept the conformance score's tables: $(reason "$answer"); retrying as text"
	fi
	if answer=$(printf '%s' "$plain" | "$@" chat.postMessage reply) && accepted "$answer"; then
		echo "reply: held"
		return 0
	fi
	echo "reply: refused"
	echo "::warning::Slack did not accept the conformance score's thread reply: $(reason "$answer")"
	payload=$(update_payload "$c" "$ts" "$title" "$link") || return 0
	if answer=$(printf '%s' "$payload" | "$@" chat.update update) && accepted "$answer"; then
		echo "update: held"
		return 0
	fi
	echo "update: refused"
	echo "::warning::Slack did not mark the conformance score's title as without a report: $(reason "$answer")"
}

main() {
	local file="${1:-}" title text link blocks token channel api_url
	api_url="${SLACK_API:-https://slack.com/api}"
	PROTO=$(endpoint "$api_url") || {
		echo "::warning::SLACK_API must be https://slack.com/api or a loopback test"
		return 0
	}
	API="${api_url%/}"
	if [ -z "$file" ]; then
		echo "::warning::usage: $0 FILE"
		return 0
	fi
	if [ -z "${SLACK_BOT_TOKEN:-}" ] || [ -z "${SLACK_CHANNEL_ID:-}" ]; then
		echo "::notice::SLACK_BOT_TOKEN or SLACK_CHANNEL_ID is not set; not posting the conformance score"
		return 0
	fi
	token=$(trim "$SLACK_BOT_TOKEN")
	channel=$(trim "$SLACK_CHANNEL_ID")
	if ! valid_token "$token"; then
		echo "::warning::SLACK_BOT_TOKEN is not a bot token"
		return 0
	fi
	if ! valid_channel "$channel"; then
		echo "::warning::SLACK_CHANNEL_ID is not a channel ID"
		return 0
	fi
	SLACK_BOT_TOKEN=$token
	if ! title=$(jq -er '.title | strings | select(length > 0)' "$file"); then
		echo "::warning::$file is not a slack-thread score"
		return 0
	fi
	if ! text=$(jq -er '.text | strings' "$file"); then
		echo "::warning::$file is not a slack-thread score"
		return 0
	fi
	link=$(jq -r '.link // ""' "$file")
	if [ -n "$link" ] && ! usable_link "$link"; then
		echo "::warning::$file has an unusable link; posting without it"
		link=""
	fi
	blocks=$(jq -c '.blocks // empty' "$file")
	deliver "$channel" "$title" "$text" "$blocks" "$link" api
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
	main "$@"
fi
