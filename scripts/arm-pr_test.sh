#!/usr/bin/env bash
# Tests for arm-pr.sh's verdict: each case builds the GraphQL answer the script
# reads and checks what it decides, through `arm-pr.sh --verdict`.
#
# Usage: ./arm-pr_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/arm-pr.sh"
FAILURES=0
HEAD=c0ffee
OLD=0ld

# answer REVIEWS THREADS [EXTRA]: the query's answer for a PR by "author" at
# HEAD. REVIEWS is a JSON array of [login, type, state, body, at, commit];
# the writers' latest verdicts are each User's last non-comment review, as
# GitHub's latestOpinionatedReviews gives them. THREADS is a JSON array of
# isResolved values. EXTRA is a jq update applied last.
answer() {
	jq -n --arg h "$HEAD" --argjson rv "$1" --argjson th "$2" '
		[$rv[] | {author: {__typename: .[1], login: .[0]}, state: .[2], body: .[3], submittedAt: .[4], commit: {oid: .[5]}}] as $all
		| {data: {repository: {pullRequest: {
			headRefOid: $h, author: {login: "author"},
			latestOpinionatedReviews: {nodes: [$all | map(select(.author.__typename == "User" and .state != "COMMENTED"))
				| group_by(.author.login)[] | max_by(.submittedAt) | {state, commit}]},
			reviews: {totalCount: ($all | length), nodes: [$all[] | del(.commit)]},
			reviewThreads: {totalCount: ($th | length), nodes: [$th[] | {isResolved: .}]}}}}}
		| '"${3:-.}"
}

# check NAME WANT REVIEWS THREADS [EXTRA]: WANT is the verdict without its
# head, as jq prints it compactly.
check() {
	local name="$1" want="$2" got
	got=$(answer "$3" "$4" "${5:-}" | "$SCRIPT" --verdict | jq -c 'del(.head)')
	if [ "$got" = "$want" ]; then
		echo "ok: $name"
	else
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: got $got, want $want"
	fi
}

READY='{"approved":true,"open":0,"blocked":[]}'
APPROVED='["rif","User","APPROVED","Nothing blocks.","2026-12-10T10:00:00Z","'$HEAD'"]'

check "an approved head with no thread" "$READY" "[$APPROVED]" '[]'
check "an approval of an older head" '{"approved":false,"open":0,"blocked":[]}' \
	'[["rif","User","APPROVED","","2026-12-10T10:00:00Z","'$OLD'"]]' '[]'
check "a writer's later request for changes" '{"approved":false,"open":0,"blocked":[]}' \
	"[$APPROVED"',["simone","User","CHANGES_REQUESTED","","2026-12-10T11:00:00Z","'$HEAD'"]]' '[]'
check "an open thread" '{"approved":true,"open":1,"blocked":[]}' "[$APPROVED]" '[true,false]'
check "a thread past the page counts as open" '{"approved":true,"open":2,"blocked":[]}' "[$APPROVED]" '[true]' \
	'.data.repository.pullRequest.reviewThreads.totalCount = 3'

blocking() { # blocking NAME BODY: a person's review naming BODY on an older head, then rif's approval
	check "$1" '{"approved":true,"open":0,"blocked":["simone"]}' \
		'[["simone","User","COMMENTED",'"$2"',"2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
}
blocking "an issue (blocking) in a body" '"**issue (blocking):** the cap"'
blocking "an objection (blocking) in a body" '"objection (blocking): the rule"'
blocking "the tag in another case" '"Issue (Blocking): the cap"'
blocking "a tab inside the tag" '"issue\t(blocking): the cap"'
blocking "a line break inside the tag" '"issue\n(blocking): the cap"'

check "no space at all inside the tag" '{"approved":true,"open":0,"blocked":["simone"]}' \
	'[["simone","User","COMMENTED","issue(blocking)","2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
check "a later approval from the same person clears it" "$READY" \
	'[["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],["simone","User","APPROVED","","2026-12-10T12:00:00Z","'$HEAD'"],'"$APPROVED"']' '[]'
check "another person's approval does not clear it" '{"approved":true,"open":0,"blocked":["simone"]}' \
	'[["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],["rif","User","APPROVED","","2026-12-10T12:00:00Z","'$HEAD'"]]' '[]'
check "an approval before the block does not clear it" '{"approved":true,"open":0,"blocked":["simone"]}' \
	'[["simone","User","APPROVED","","2026-12-10T08:00:00Z","'$OLD'"],["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
check "a dismissed review blocks nothing" "$READY" \
	'[["simone","User","DISMISSED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
check "a bot's body blocks nothing" "$READY" \
	'[["copilot","Bot","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
check "the author's own body blocks nothing" "$READY" \
	'[["author","User","COMMENTED","issue (blocking): quoting the reviewer","2026-12-10T09:00:00Z","'$HEAD'"],'"$APPROVED"']' '[]'
check "an approving body naming the tag blocks nothing" "$READY" \
	'[["rif","User","APPROVED","No issue (blocking) left.","2026-12-10T10:00:00Z","'$HEAD'"]]' '[]'
check "a non-blocking issue blocks nothing" "$READY" \
	'[["simone","User","COMMENTED","issue (non-blocking): x","2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
check "reviews past the page never arm" '{"approved":true,"open":0,"blocked":["(reviews not fetched)"]}' "[$APPROVED]" '[]' \
	'.data.repository.pullRequest.reviews.totalCount = 101'

[ "$FAILURES" -eq 0 ] || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
