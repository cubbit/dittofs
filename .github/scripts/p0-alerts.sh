#!/usr/bin/env bash
# The Slack notice for an issue set to P0: one message per issue to the
# channel the webhook was made for, #dittofs-ci, so a P0 is seen when it is
# set rather than at the next triage. P0 is an issue's Priority on the
# project board (cubbit, project 20), a field no repository event reports and
# the channel's GitHub subscription can't filter on, so a sweep reads it. The
# modes, so the GitHub side stays an edge:
#
#   pick      the open issues' pages on stdin, as `gh api graphql --paginate`
#             prints them; prints each issue that is P0 on the board and not
#             labelled yet, one object a line
#   notify    those objects on stdin: labels each, then posts it, and prints
#             its number; more than MAX_POSTS at once post as one message
#   sweep     the scheduled step: the open issues, through pick, to notify
#
# The label is the mark: an issue is labelled, then posted, so it posts once
# however often the sweep runs, and whoever removes the label posts it again
# on the next sweep. A post that fails gives the label back and ends the run
# red, so the next sweep tries again; one Slack kept although it answered a
# failure then posts twice. A label that fails keeps its issue from being
# posted and ends the run red. With no webhook or no project token the run
# stays green and says so: the sweep is off until both secrets exist.
set -euo pipefail

LABEL=p0-posted
PROJECT=20
BOARD=https://github.com/orgs/cubbit/projects/20
# More new P0 issues than this in one sweep, as the first sweep finds every
# issue already P0, post as one message naming how many, not one each.
MAX_POSTS=10
CURL_CONNECT_SECONDS=5
CURL_MAX_SECONDS=10

# The open issues with their labels and their Priority on every board they
# are on, a page at a time. The $ names are GraphQL's variables.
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
            project { number }
            fieldValueByName(name: "Priority") { ... on ProjectV2ItemFieldSingleSelectValue { name } }
          }
        }
      }
    }
  }
}'

usage() {
	echo "usage: $0 pick | notify | sweep" >&2
	exit 1
}

# pick: of the pages on stdin, each issue whose Priority on PROJECT begins
# with P0 and that lacks LABEL, as {number, title, url}.
pick() {
	jq -c --argjson project "$PROJECT" --arg label "$LABEL" '
		.data.repository.issues.nodes[]
		| select(any(.projectItems.nodes[]; .project.number == $project and ((.fieldValueByName.name // "") | startswith("P0"))))
		| select(all(.labels.nodes[]; .name != $label))
		| {number, title, url}'
}

# message ITEM: the line posted for ITEM, its title's &, < and > escaped as
# Slack asks, so a title can make no link or mention.
message() {
	jq -r '"P0: <\(.url)|#\(.number)> \(.title | gsub("&"; "&amp;") | gsub("<"; "&lt;") | gsub(">"; "&gt;"))"' <<<"$1"
}

# post TEXT: TEXT to the webhook, failing unless Slack takes it. The secret
# gets no curl configuration file and no URL globbing, and stays on https.
post() {
	jq -n --arg text "$1" '{text: $text}' | curl -q --silent --show-error --fail-with-body --globoff \
		--proto "${SLACK_CURL_PROTO:-=https}" \
		--connect-timeout "$CURL_CONNECT_SECONDS" --max-time "$CURL_MAX_SECONDS" --retry 0 \
		-H 'Content-Type: application/json' --data @- -o /dev/null "$SLACK_WEBHOOK_URL"
}

mark() {
	gh api -X POST "repos/$REPO/issues/$1/labels" -f "labels[]=$LABEL" >/dev/null </dev/null
}

unmark() {
	gh api -X DELETE "repos/$REPO/issues/$1/labels/$LABEL" >/dev/null </dev/null ||
		echo "#$1: giving its label back failed too: remove it by hand to post it again" >&2
}

# notify: labels, then posts, each issue on stdin, and prints the numbers it
# posted; fails when a label or a post did.
notify() {
	local items count number n marked="" failed=0
	items=$(grep . || true)
	[ -n "$items" ] || return 0
	count=$(grep -c . <<<"$items")
	if [ "$count" -gt "$MAX_POSTS" ]; then
		for number in $(jq -r .number <<<"$items"); do
			if ! mark "$number"; then
				echo "#$number: labelling it failed, so none of the $count is posted" >&2
				for n in $marked; do unmark "$n"; done
				return 1
			fi
			marked="$marked $number"
		done
		if post "P0: $count issues are newly P0, too many to post one by one: see <$BOARD|the board>"; then
			for n in $marked; do echo "$n"; done
			return 0
		fi
		echo "the post of $count issues failed, so their labels are given back" >&2
		for n in $marked; do unmark "$n"; done
		return 1
	fi
	while IFS= read -r item; do
		number=$(jq -r .number <<<"$item")
		if ! mark "$number"; then
			echo "#$number: labelling it failed, so it isn't posted" >&2
			failed=1
			continue
		fi
		if post "$(message "$item")"; then
			echo "$number"
		else
			unmark "$number"
			echo "#$number: the post failed, so its label is given back" >&2
			failed=1
		fi
	done <<<"$items"
	return "$failed"
}

sweep() {
	if [ -z "${PROJECT_TOKEN:-}" ] || [ -z "${SLACK_WEBHOOK_URL:-}" ]; then
		echo "off: PROJECT_TOKEN or SLACK_WEBHOOK_URL is not set, so nothing is read or posted"
		return 0
	fi
	# The workflow's own token can't read an organisation's project: the read
	# takes the project token, the labels the workflow's.
	GH_TOKEN=$PROJECT_TOKEN gh api graphql --paginate -f query="$QUERY" -f owner="${REPO%/*}" -f name="${REPO#*/}" </dev/null |
		pick | notify
}

# Sourced by the test for its functions; only a direct run has a mode.
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
	return 0
fi

[ $# -eq 1 ] || usage
case "$1" in
pick)   pick ;;
notify) notify ;;
sweep)  sweep ;;
*)      usage ;;
esac
