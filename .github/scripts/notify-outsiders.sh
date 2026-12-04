#!/usr/bin/env bash
# The Slack notice for an issue or a pull request from outside the team: one
# message per item to the channel the webhook was made for, so an outside
# report or contribution is seen. Whoever is on the list file beside this
# script -- and no bot -- counts as inside; everything else posts. The three
# modes, so the GitHub side stays an edge:
#
#   event FILE    the issues workflow's step: one event JSON, its .issue read
#                 as one object
#   notify        the search results on stdin, one object per line; each
#                 posted item's number printed to stdout, one per line
#   sweep         the scheduled step: search the open pull requests of the
#                 last days without the notification label, pipe them to
#                 notify, and let notify mark each of them before it posts,
#                 so one posts however often the sweep runs
#
# The sweep's mark comes first: an item is marked, then posted -- one
# attempt of one message, never retried in the same run. Of the outcomes,
# three prove the message was not delivered: nothing was uploaded at all,
# the answer was a redirect the post did not follow (a near-miss secret;
# 303, the only redirect an answer that did keep the message could send,
# counts with the unsure ones instead), or Slack answered hooks with a 4xx
# of its own. Only those three give the mark back, so the sweep posts no
# item twice; every other failure keeps the mark and ends the run red, its
# log naming the item, where taking the mark off by hand recovers it. A
# mark that keeps failing holds its item back and is tried again every run
# until the two-day lookback ages it out. The ways a notice is lost: a post
# that failed without proof either way, a refused post whose unmark also
# failed, a mark whose add was reported failed but landed, and a run killed
# between an item's mark and its post -- the first three name the item in
# their red; a killed run names nothing. A Slack outage loses every notice
# opened through it, kept marks holding them all. An issue, which has no
# mark and no sweep, is lost on its one failed attempt the same way, its
# red naming it. With no webhook the run stays green and says so, printing
# no number, so no mark is made and the sweep tries again next run.
set -euo pipefail

KNOWN=${KNOWN_COLLABORATORS:-"$(dirname "${BASH_SOURCE[0]}")/../known-collaborators.txt"}
LABEL=outside-contribution
# Enough back that a skipped or late sweep still finds its pull requests.
LOOKBACK_DAYS=2
CURL_CONNECT_SECONDS=5
CURL_MAX_SECONDS=10

usage() {
	echo "usage: $0 event FILE | notify | sweep" >&2
	exit 1
}

# The team's logins, or none: failing open here would post the team's own, so
# a missing or empty list is an error instead. Line ends are stripped so a
# list saved with Windows ends matches too, and a line that is not a login
# stops the run: a name with a space in it would match nobody and so post the
# team's own, which is the same failure direction as no list at all.
KNOWN_LOGINS=$({ grep -v '^#' "$KNOWN" 2>/dev/null || true; } | tr -d '\r' | grep . || true)
[ -n "$KNOWN_LOGINS" ] || { echo "the known-collaborators list at $KNOWN is missing or empty" >&2; exit 1; }
if printf '%s\n' "$KNOWN_LOGINS" | grep -qvE '^[A-Za-z0-9-]+$'; then
	echo "a line of the known-collaborators list is not a login: $(printf '%s\n' "$KNOWN_LOGINS" | grep -vE '^[A-Za-z0-9-]+$' | head -n1)" >&2
	exit 1
fi

# has_label NAMES LABEL: yes when LABEL is one of NAMES, the label names a
# pull request's labels call returned. The whole name matches, and only it.
has_label() {
	if printf '%s\n' "$1" | grep -qxF -- "$2"; then
		echo yes
	else
		echo no
	fi
}

# decide ITEM KNOWN_LOGINS: prints post, skip or malformed for one item and
# says why on stderr. Reads only its arguments, so the test's table covers
# the whole judgement without a stand-in for GitHub.
decide() {
	local item=$1 known=$2 number login user_type
	if ! jq -e 'type == "object"' <<<"$item" >/dev/null; then
		echo "item is malformed, not a JSON object: $item" >&2
		echo malformed
		return 0
	fi
	number=$(jq -r '.number? // empty' <<<"$item")
	login=$(jq -r '.user.login? // empty' <<<"$item")
	user_type=$(jq -r '.user.type? // empty' <<<"$item")
	if [ -z "$number" ] || [ -z "$login" ] || [ -z "$(jq -r '.html_url? // empty' <<<"$item")" ]; then
		echo "item is malformed, no number, author or link: $item" >&2
		echo malformed
		return 0
	fi
	# The number and the author shape what follows, in every mode: the
	# exact checks, not line ones, so a value holding a line break, with
	# which no GitHub payload arrives, matches nothing and fails red.
	if ! [[ $number =~ ^[0-9]+$ ]] || ! [[ $login =~ ^[A-Za-z0-9-]{1,39}(\[bot\])?$ ]]; then
		echo "item is malformed, its number or author is not one: $item" >&2
		echo malformed
		return 0
	fi
	# decision: a bot is told by its user type alone, which the event
	# payload holds in practice though GitHub does not promise it. A
	# payload without it would post one false notice, the safe direction;
	# take both this and the logins list off GitHub if bots ever file
	# like users here.
	if [ "$user_type" = Bot ]; then
		echo "skip #$number: $login is a bot" >&2
		echo skip
		return 0
	fi
	if printf '%s\n' "$known" | grep -qixF -e "$login"; then
		echo "skip #$number: $login is on the team" >&2
		echo skip
		return 0
	fi
	echo post
}

# after_post STATUS SIZE HTTP: prints delivered, unmark or keep for one curl
# answer. Only three outcomes prove the message was not delivered: nothing
# was uploaded, a redirect the post did not follow (hooks.slack.com
# redirects without keeping the message; a generic host that answers 303
# after taking it is why 303 keeps the mark), or a 4xx of Slack's own.
# Those unmark, so the next sweep tries again; every other failure keeps the
# mark, so a possibly delivered post cannot be posted twice.
# Pure: reads only its arguments.
after_post() {
	local status=$1 size=$2 http=$3
	if [ "$status" -eq 0 ] && [[ $http == 2* ]]; then
		echo delivered
		return 0
	fi
	if [ "${size:-x}" = 0 ]; then
		echo unmark
		return 0
	fi
	case "$http" in
	301|302|307|308|4*) echo unmark ;;
	*) echo keep ;;
	esac
}

# query REPO SINCE: the search that finds the sweep's pull requests, built
# here so the test checks every filter without a stand-in for gh.
query() {
	printf 'repo:%s is:pr is:open created:>=%s -label:%s' "$1" "$2" "$LABEL"
}

# notify_stdin: issue- and pull-request-shaped objects on stdin, one per line;
# each posted item's number to stdout. A pull request is told by its
# pull_request key, which the search API adds and the issue event never does.
# An item that fails is skipped with the run left red: its number prints only
# on its own delivery, so nothing claims what it did not deliver.
notify_stdin() {
	FAILED=0
	while IFS= read -r item || [ -n "$item" ]; do
		[ -n "$item" ] || continue
		decision=$(decide "$item" "$KNOWN_LOGINS")
		case "$decision" in
			malformed) FAILED=1; continue ;;
			skip) continue ;;
			post) ;;
			*) echo "decide answered neither post nor skip: $decision" >&2; FAILED=1; continue ;;
		esac
		number=$(jq -r '.number? // empty' <<<"$item")
		title=$(jq -r '.title? // empty' <<<"$item")
		login=$(jq -r '.user.login? // empty' <<<"$item")
		url=$(jq -r '.html_url? // empty' <<<"$item")
		kind=$(jq -r 'if has("pull_request") then "pull request" else "issue" end' <<<"$item")
		if [ -z "${SLACK_WEBHOOK_URL:-}" ]; then
			echo "no webhook configured; not posting #$number" >&2
			continue
		fi
		# The sweep marks before it posts, so a mark that keeps failing holds
		# its item back with nothing sent, rather than posting it every run.
		# A stale search index announcing an item its pull request already
		# wears is checked here, where the answer is fresh and one call, not
		# eventual.
		if [ "${LABEL_ON_POST:-}" = 1 ]; then
			if ! already=$(gh api "repos/$REPO/issues/$number" --jq '.labels[].name' </dev/null); then
				echo "reading #$number's labels failed: nothing was sent, so nothing needs retrying" >&2
				FAILED=1
				continue
			fi
			if [ "$(has_label "$already" "$LABEL")" = yes ]; then
				echo "skip #$number: it already wears the notification label" >&2
				continue
			fi
			if ! gh api -X POST "repos/$REPO/issues/$number/labels" -f "labels[]=$LABEL" >/dev/null </dev/null; then
				echo "marking #$number failed: nothing was sent; a mark that landed anyway holds this notice back, so take the red run's word with a look" >&2
				FAILED=1
				continue
			fi
		fi
		# esc: the three characters Slack markup reads, as slack.sh escapes
		# them, so a title cannot carry <!channel> or a disguised link, with
		# the control and invisible characters stripped first: bidi tricks
		# reorder a narrower channel than a ping reaches, and a title never
		# holds one. decision: the rest of an outsider's formatting still
		# shows, *bold* and plain bare URLs included -- a notice in a team
		# channel is expected to carry a stranger's words, and their link
		# names its real target. Wrap the title in a plain_text block if the
		# channel ever holds more than the team's eyes.
		payload=$(jq -nc --arg k "$kind" --arg n "$number" --arg l "$login" --arg t "$title" --arg u "$url" \
			'def esc: gsub("\\p{C}|\\p{Zl}|\\p{Zp}"; "") | gsub("&"; "&amp;") | gsub("<"; "&lt;") | gsub(">"; "&gt;");
			 {text: ":wave: New \($k) #\($n) from outside the team, by \($l | esc): \($t | esc)\n\($u | esc)",
			  unfurl_links: false, unfurl_media: false}')
		# The reply is captured and judged, so the red job says why Slack
		# refused: --fail-with-body is what hands the body over with the
		# failure, where plain --fail would swallow it, and --write-out adds
		# the bytes sent and the answer's code, which after_post reads. No
		# attempt is ever retried: a retry whose last try failed differently
		# than its first made a delivered post look refused, so the next
		# sweep is the retry.
		# A maintainer's own secret never deserves a curl configuration file
		# or its URL globbing: -q skips the first, --globoff the second, and
		# the proto stays https by default, so a plain-http secret never
		# travels in the clear.
		proto=${SLACK_CURL_PROTO:-=https}
		reply=""
		post_status=0
		reply=$(printf '%s' "$payload" | curl -q --silent --show-error --fail-with-body --globoff \
			--proto "$proto" \
			--connect-timeout "$CURL_CONNECT_SECONDS" --max-time "$CURL_MAX_SECONDS" --retry 0 \
			--write-out '\n%{size_upload} %{response_code}' \
			-H 'Content-Type: application/json' --data @- "$SLACK_WEBHOOK_URL" 2>&1) || post_status=$?
		# metrics: the two numbers curl writes last, of their own line -- the
		# bytes uploaded and the answer's HTTP code, 000 when none.
		metrics=$(printf '%s\n' "$reply" | grep -E '^[0-9]{1,7} [0-9]{3}$' | tail -n1 || true)
		size=${metrics% *}
		http=${metrics#* }
		outcome=$(after_post "$post_status" "$size" "$http")
		if [ "$outcome" != delivered ]; then
			# The reply is flattened before it reaches the log, both line
			# ends and the carriage return one: its body is the webhook
			# host's word, and a line of it could otherwise masquerade as a
			# workflow command. Every outcome is logged in every mode, so a
			# refused or kept post is seen with or without the sweep's
			# marks.
			flat=${reply//[$'\r\n']/ | }
			echo "posting #$number did not reach Slack (outcome $outcome): $flat" >&2
			if [ "${LABEL_ON_POST:-}" = 1 ]; then
				case "$outcome" in
				unmark)
					# Take the mark back, so the failed post is tried again
					# next sweep; a mark that outlives its delivery would
					# hold its item back.
					if ! gh api -X DELETE "repos/$REPO/issues/$number/labels/$LABEL" >/dev/null </dev/null; then
						echo "unmarking #$number failed: the post was refused and the mark still holds it back; removing the mark by hand re-queues it" >&2
					fi
					;;
				keep)
					echo "keeping #$number's mark: the failed post may have been delivered; removing the mark by hand re-queues it" >&2
					;;
				esac
			fi
			FAILED=1
			continue
		fi
		echo "$number"
	done
	return "$FAILED"
}

# event FILE: the one issue the event carries, as notify_stdin's first object.
event() {
	jq -c '.issue' "$1" | notify_stdin >/dev/null
}

# sweep: every open pull request of the last days without the notification
# label goes through notify_stdin, which marks each one before it posts and
# takes the mark back only when the post was provably not delivered, so no
# item is posted twice by sweeps. A run that dies between an item's mark
# and its post leaves that one item already marked and never posted -- the
# run's own timeout reddens it, but no red names the item, and the search's
# label filter keeps it out of later sweeps: one missed notice per death.
# An item that never succeeds ages out of the two-day lookback and is seen
# no more, red runs along the way its only trace.
sweep() {
	[ -n "${REPO:-}" ] || { echo "sweep needs REPO" >&2; exit 1; }
	local since complete q
	since=$(date -u -d "-$LOOKBACK_DAYS days" +%F)
	q=$(query "$REPO" "$since")
	# The search pages through more than one hundred open pull requests, so a
	# louder window drops nobody, and a first, cheap search asks whether
	# GitHub could finish thinking over the window at all -- its word for a
	# timed-out search, which a two-day window does not meet but a busy day
	# might, and posting some of an unfinished answer is worse than going
	# red. The same window, since, fixes this look and the real one alike.
	complete=$(gh api -X GET search/issues -f q="$q" \
		-F per_page=1 --jq '.incomplete_results' </dev/null)
	[ "$complete" = false ] || { echo "the search could not return its whole window" >&2; exit 1; }
	LABEL_ON_POST=1
	gh api -X GET search/issues -f q="$q" \
		-F per_page=100 --paginate --jq '.items[]' | notify_stdin
}

# Sourced by the test for its pure decisions; only a direct run has a mode.
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
	return 0
fi

case "${1:-}" in
event)  [ $# -eq 2 ] || usage; event "$2" ;;
notify) [ $# -eq 1 ] || usage; notify_stdin ;;
sweep)  [ $# -eq 1 ] || usage; sweep ;;
*)      usage ;;
esac
