#!/usr/bin/env bash
# The Slack notice for an issue set to P0, or opened as develop gone red:
# one message per issue to the channel the webhook was made for, #dittofs-ci,
# so a P0 is seen when it is set rather than at the next triage. P0 is an
# issue's Priority on the project board, a field no repository event reports
# and the channel's GitHub subscription can't filter on, so a sweep reads it.
# Develop gone red is an open issue with the RED label, which the nightly
# runs put on the issue each opens for a failure on develop.
#
# decision: the develop-red issues post here, not through the channel's
# GitHub subscription, which posts each issue's close too, as a reply that
# also shows in the channel, and has no setting to drop the closes alone.
# The channel wants an issue when it opens, not when it is fixed, so the
# subscription leaves issues out and this posts their openings alone.
#
# Every decision is a function of its arguments or stdin alone, so the test
# judges each with nothing standing in for GitHub or Slack: check_board,
# pick, message, batch, plan, rest, payload and delivered. announce and run
# take the command that carries out a step as an argument, so the test runs
# them with each step's outcome given as data. The edge, read_board, act and
# send, calls gh and curl.
#
# The label is the mark: an issue posts only while it lacks the label, so it
# posts once however often the sweep runs, and whoever removes the label
# posts it again on the next sweep. Up to MAX_POSTS issues post one by one,
# each labelled first. A failed post gives its label back, and so does a
# failed label, which GitHub may have applied though it answered a failure,
# posting nothing; either ends the run red, and the next sweep tries the
# issue again. More post as one message first and are labelled after it. The
# ways a notice is lost: a run killed between an issue's label and its post,
# and a give-back that failed while the label stood, which its red names.
# The ways one posts twice: a post Slack kept though it answered a failure,
# an issue whose label failed after the batch's post, and the batch again
# after a run killed before its labels. With no webhook or no project token
# the run stays green and says so: the sweep is off until both secrets
# exist.
set -euo pipefail

# The mark of an issue posted, whichever kind it posted as: an issue P0 and
# red posts once.
LABEL=p0-posted
RED=develop-red
RED_ISSUES="https://github.com/cubbit/dittofs/issues?q=is%3Aopen+label%3A$RED"
BOARD=https://github.com/orgs/cubbit/projects/20
# The Priority options that alert: each whose name begins with this.
P0=P0
# decision: more new P0 issues than this in one sweep post as one message
# naming how many, not one each, so the first sweep, which finds every issue
# already P0, doesn't flood the channel. Raise it if a triage that sets more
# at once should still post a line for each.
MAX_POSTS=10
CURL_CONNECT_SECONDS=5
CURL_MAX_SECONDS=10
# Slack takes about one message a second from a webhook.
POST_GAP_SECONDS=1

# The open issues with their labels and, on every board they are on, their
# Priority and the board's Priority options, a page at a time. The $ names
# are GraphQL's variables.
# decision: only open issues are read, so an issue set to P0 and closed
# before the next sweep never posts: a closed issue needs nobody's eyes.
# Read closed ones too if a P0 fixed within a sweep should still be seen.
# ponytail: an issue's first 20 boards and 100 labels are read, so one on
# more boards may read as off this one, and one with more labels as not yet
# posted, posting again. Page those too if an issue ever comes near.
# shellcheck disable=SC2016
QUERY='query($owner: String!, $name: String!, $endCursor: String) {
  repository(owner: $owner, name: $name) {
    issues(states: OPEN, first: 100, after: $endCursor) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url
        labels(first: 100) { nodes { name } }
        projectItems(first: 20) {
          nodes {
            isArchived
            project { url field(name: "Priority") { ... on ProjectV2SingleSelectField { options { name } } } }
            fieldValueByName(name: "Priority") { ... on ProjectV2ItemFieldSingleSelectValue { name } }
          }
        }
      }
    }
  }
}'

usage() {
	echo "usage: $0 sweep" >&2
	exit 1
}

# check_board: of the pages on stdin, succeeds when an issue on BOARD has a
# Priority, of a field with a P0 option, and otherwise fails saying why. A
# renamed field or option, or a PROJECT_TOKEN that no longer sees the board,
# would read every issue as not P0, each run green and silent.
# decision: the field is seen only through an open issue's Priority, so a
# board where no open issue has one fails the run too, a false alarm taken
# so that a misspelled name in QUERY, which reads as no Priority anywhere,
# fails as well. Read the board's own fields if that alarm is ever seen.
check_board() {
	jq -se --arg board "$BOARD" --arg p0 "$P0" '
		any(.[].data.repository.issues.nodes[].projectItems.nodes[];
			.project.url == $board and .fieldValueByName.name != null
			and any(.project.field.options[]?; .name | startswith($p0)))' >/dev/null && return 0
	echo "no open issue on $BOARD has a Priority of a field with an option starting $P0: the field or the option was renamed, PROJECT_TOKEN no longer reads the board, or no open issue there has a Priority" >&2
	return 1
}

# pick: of the pages on stdin, each issue P0 on BOARD, not archived there,
# or labelled RED, and without LABEL, as {number, title, url, kind}, one a
# line, its kind "P0" when it is P0 and "Develop red" otherwise. GitHub
# matches label names whatever their case, so this does too.
# decision: an issue keeps its label when it leaves P0, so one that goes
# P0, P1, then P0 again posts once. Remove the label to post it again.
pick() {
	jq -c --arg board "$BOARD" --arg p0 "$P0" --arg label "$LABEL" --arg red "$RED" '
		.data.repository.issues.nodes[]
		| ([.labels.nodes[].name | ascii_downcase]) as $labels
		| (any(.projectItems.nodes[]; .project.url == $board and (.isArchived | not)
			and ((.fieldValueByName.name // "") | startswith($p0)))) as $isp0
		| select($isp0 or any($labels[]; . == ($red | ascii_downcase)))
		| select(all($labels[]; . != ($label | ascii_downcase)))
		| {number, title, url, kind: (if $isp0 then "P0" else "Develop red" end)}'
}

# message ITEM: the line posted for ITEM, headed by its kind. Its title has each run of white
# space, a line break or separator included, made one space, and loses the
# control and bidi characters that could reorder or split the line; its &,
# < and > are escaped as Slack asks, so it makes no link or mention.
message() {
	jq -r '"\(.kind // "P0"): <\(.url)|#\(.number)> \(.title | gsub("\\s+"; " ") | gsub("\\p{C}"; "") | gsub("&"; "&amp;") | gsub("<"; "&lt;") | gsub(">"; "&gt;"))"' <<<"$1"
}

# batch COUNT: the one message for COUNT issues not yet posted, or nothing
# when they post one by one.
batch() {
	[ "$1" -gt "$MAX_POSTS" ] || return 0
	echo "P0 or develop red: $1 issues are not yet posted, too many to post one by one: see <$BOARD|the board> and <$RED_ISSUES|the develop-red issues>"
}

# plan ITEMS: the steps that announce ITEMS, pick's lines, in the order they
# run, one a line: "label N", or "post N TEXT" with N the issue TEXT
# announces, or "-" for the batch. One by one, an issue is labelled, then
# posted, so a label that fails posts nothing.
# decision: the batch posts first and is labelled after, so a run killed
# between them posts it again rather than losing every notice in it, and a
# label that fails after it posts that issue again on the next sweep. A
# label that keeps failing for more than MAX_POSTS issues then posts the
# batch every sweep, each run red: label first if that is ever seen.
plan() {
	local items=$1 summary item
	[ -n "$items" ] || return 0
	summary=$(batch "$(grep -c . <<<"$items")")
	if [ -n "$summary" ]; then
		echo "post - $summary"
		jq -r '"label \(.number)"' <<<"$items"
		return 0
	fi
	while IFS= read -r item; do
		jq -r '"label \(.number)"' <<<"$item"
		echo "post $(jq -r .number <<<"$item") $(message "$item")"
	done <<<"$items"
}

# rest STEPS OUTCOME: the steps left once the first of STEPS ran with
# OUTCOME, held or failed. One by one, a failed label or post gives its
# issue's label back first, and a failed label drops the post after it, so
# the next sweep tries the issue again. A failed batch post drops every
# label after it, so the next sweep tries them all again. Anything else
# leaves the rest as it was: a label that fails after the batch's post
# leaves its issue to post again on the next sweep.
# decision: a failed label is given back, as GitHub may have applied it
# though it answered a failure, and a label left standing would keep its
# issue from ever posting. Most never landed, so their give-back fails as
# well, one more red line in a run already red: read the label back instead
# if those lines ever mislead.
rest() {
	local action number tail
	read -r action number _ <<<"$1"
	tail=$(sed 1d <<<"$1")
	if [ "$2" = failed ]; then
		case "$action $number" in
		"post -") return 0 ;;
		post\ *)  echo "unlabel $number" ;;
		label\ *)
			if grep -q "^post $number " <<<"$tail"; then
				echo "unlabel $number"
				tail=$(grep -v "^post $number " <<<"$tail" || true)
			fi ;;
		esac
	fi
	[ -z "$tail" ] || echo "$tail"
}

# payload TEXT: the webhook's body for TEXT, with Slack's previews of the
# link off, so a notice stays one line.
payload() {
	jq -cn --arg text "$1" '{text: $text, unfurl_links: false, unfurl_media: false}'
}

# delivered STATUS OUTPUT: succeeds when curl's exit STATUS and its OUTPUT,
# Slack's answer with the HTTP code on a last line of its own, show Slack
# took the post, a 2xx and nothing else: a redirect, which curl doesn't
# follow and --fail-with-body doesn't fail, is no delivery. Otherwise it
# says why on one line.
# decision: every post not shown delivered gives its label back, one Slack
# kept though it answered a failure included, which then posts twice: for a
# P0, twice beats never.
delivered() {
	local http=${2##*$'\n'} answer=${2%$'\n'*}
	[ "$1" = 0 ] && [[ $http == 2[0-9][0-9] ]] && return 0
	echo "Slack did not take the post: curl exit $1, HTTP $http, answer: ${answer//[$'\r\n']/ | }" >&2
	return 1
}

# read_board: the open issues' pages, as pick and check_board read them. The
# workflow's own token can't read an organisation's project: the read takes
# the project token, the labels the workflow's.
read_board() {
	GH_TOKEN=$PROJECT_TOKEN gh api graphql --paginate -f query="$QUERY" -f owner="${REPO%/*}" -f name="${REPO#*/}" </dev/null
}

# send TEXT: posts TEXT to the webhook, failing unless delivered. The secret
# gets no curl configuration file and no URL globbing, and never leaves
# https.
send() {
	local output status=0
	output=$(payload "$1" | curl -q --silent --show-error --fail-with-body --globoff --proto =https \
		--connect-timeout "$CURL_CONNECT_SECONDS" --max-time "$CURL_MAX_SECONDS" --retry 0 \
		--write-out '\n%{response_code}' \
		-H 'Content-Type: application/json' --data @- "$SLACK_WEBHOOK_URL") || status=$?
	sleep "$POST_GAP_SECONDS"
	delivered "$status" "$output"
}

# act ACTION NUMBER TEXT: one step of plan's, through gh or curl.
act() {
	case $1 in
	label)   gh api -X POST "repos/$REPO/issues/$2/labels" -f "labels[]=$LABEL" >/dev/null </dev/null ;;
	unlabel) gh api -X DELETE "repos/$REPO/issues/$2/labels/$LABEL" >/dev/null </dev/null ||
		{ echo "#$2: giving its label back failed: if it still has $LABEL, remove that by hand to post it again" >&2; return 1; } ;;
	post)    send "$3" ;;
	*)       echo "unknown step: $1" >&2; return 1 ;;
	esac
}

# run STEPS DO...: runs STEPS in order, each through the command DO with
# the step's ACTION NUMBER TEXT added, as act takes them, and each followed
# by what rest leaves after its outcome. Prints each step's outcome; fails
# when any step did.
run() {
	local steps=$1 action number text outcome failed=0
	shift
	while [ -n "$steps" ]; do
		read -r action number text <<<"$steps"
		if "$@" "$action" "$number" "$text"; then outcome=held; else outcome=failed failed=1; fi
		echo "$action $number: $outcome"
		steps=$(rest "$steps" "$outcome")
	done
	return "$failed"
}

# announce PAGES DO...: what a sweep does with the pages read_board gave:
# fails when check_board does, and otherwise runs plan's steps for pick's
# issues through DO, as run does.
announce() {
	local pages=$1 items steps
	shift
	check_board <<<"$pages" || return 1
	items=$(pick <<<"$pages")
	steps=$(plan "$items")
	run "$steps" "$@"
}

sweep() {
	if [ -z "${PROJECT_TOKEN:-}" ] || [ -z "${SLACK_WEBHOOK_URL:-}" ]; then
		echo "off: PROJECT_TOKEN or SLACK_WEBHOOK_URL is not set, so nothing is read or posted"
		return 0
	fi
	local pages
	pages=$(read_board)
	announce "$pages" act
}

# Sourced by the test for its functions; only a direct run has a mode.
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
	return 0
fi

[ $# -eq 1 ] || usage
case "$1" in
sweep) sweep ;;
*)     usage ;;
esac
