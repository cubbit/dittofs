#!/usr/bin/env bash
# Tests for arm-pr.sh's verdict: each case builds the GraphQL answer the script
# reads and checks what it decides, and its exit status, through
# `arm-pr.sh --verdict`, the same judge the gate runs.
#
# Usage: ./arm-pr_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/arm-pr.sh"
FAILURES=0
HEAD=c0ffee
OLD=0ld

# answer REVIEWS THREADS [EXTRA]: the query's answer for a PR by "author" at
# HEAD. REVIEWS is a JSON array of [login, type, state, body, at, commit] with
# an optional seventh element, the body's last edit. The writers' latest
# verdicts are each User's last non-comment review, as GitHub's
# latestOpinionatedReviews gives them. THREADS is a JSON array of threads, each
# an isResolved value, or [isResolved, login, type, first comment, at,
# resolved by] with an optional seventh element, the comment's last edit,
# eighth, the state of the review it was posted in, and ninth, when that review
# was submitted; a null login is an account that is gone. EXTRA is a jq update
# applied last.
answer() {
	jq -n --arg h "$HEAD" --argjson rv "$1" --argjson th "$2" '
		[$rv[] | {author: {__typename: .[1], login: .[0]}, state: .[2], body: .[3], submittedAt: .[4], lastEditedAt: .[6], commit: {oid: .[5]}}] as $all
		| {data: {repository: {pullRequest: {
			headRefOid: $h, author: {login: "author"},
			latestOpinionatedReviews: {nodes: [$all | map(select(.author.__typename == "User" and .state != "COMMENTED"))
				| group_by(.author.login)[] | max_by(.submittedAt) | {state, commit}]},
			reviews: {totalCount: ($all | length), nodes: [$all[] | del(.commit)]},
			reviewThreads: {totalCount: ($th | length), nodes: [$th[] | if type == "boolean" then {isResolved: .} else
				{isResolved: .[0], resolvedBy: (if .[5] then {login: .[5]} else null end),
				 comments: {nodes: [{author: (if .[1] then {__typename: .[2], login: .[1]} else null end),
					body: .[3], createdAt: .[4], lastEditedAt: .[6],
					pullRequestReview: (if .[7] then {state: .[7], submittedAt: .[8]} else null end)}]}} end]}}}}}
		| '"${3:-.}"
}

# check NAME WANT REVIEWS THREADS [EXTRA]: WANT is the verdict without its
# head. The exit status must be 0 for a ready verdict and 1 for any other.
check() {
	local name="$1" want="$2" got status wantstatus=1
	got=$(answer "$3" "$4" "${5:-}" | "$SCRIPT" --verdict 2>/dev/null)
	status=$?
	[ "$want" != "$READY" ] || wantstatus=0
	if ! jq -en --argjson got "${got:-null}" --argjson want "$want" '($got | del(.head)) == $want' >/dev/null; then
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: got $got, want $want"
	elif [ "$status" -ne "$wantstatus" ]; then
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $name: exit $status, want $wantstatus"
	else
		echo "ok: $name"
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
blocking "no space at all inside the tag" '"issue(blocking)"'
blocking "a tab inside the tag" '"issue\t(blocking): the cap"'
blocking "a line break inside the tag" '"issue\n(blocking): the cap"'
blocking "a non-breaking space inside the tag" '"issue (blocking): the cap"'

notblocking() { # notblocking NAME REVIEW...: these reviews, then rif's approval, leave the PR ready
	local name="$1"
	shift
	check "$name" "$READY" "[$(IFS=,; echo "$*"),$APPROVED]" '[]'
}
notblocking "a word ending in issue is no tag" '["simone","User","COMMENTED","tissue (blocking)","2026-12-10T09:00:00Z","'$OLD'"]'
notblocking "a later approval from the same person clears it" \
	'["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"]' \
	'["simone","User","APPROVED","","2026-12-10T09:30:00Z","'$HEAD'"]'
notblocking "a dismissed review blocks nothing" '["simone","User","DISMISSED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"]'
notblocking "a bot's body blocks nothing" '["copilot","Bot","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"]'
notblocking "the author's own body blocks nothing" '["author","User","COMMENTED","issue (blocking): quoting the reviewer","2026-12-10T09:00:00Z","'$HEAD'"]'
notblocking "a non-blocking issue blocks nothing" '["simone","User","COMMENTED","issue (non-blocking): x","2026-12-10T09:00:00Z","'$OLD'"]'
check "an approving body naming the tag blocks nothing" "$READY" \
	'[["rif","User","APPROVED","No issue (blocking) left.","2026-12-10T10:00:00Z","'$HEAD'"]]' '[]'

check "another person's approval does not clear it" '{"approved":true,"open":0,"blocked":["simone"]}' \
	'[["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],["rif","User","APPROVED","","2026-12-10T12:00:00Z","'$HEAD'"]]' '[]'
check "an approval before the block does not clear it" '{"approved":true,"open":0,"blocked":["simone"]}' \
	'[["simone","User","APPROVED","","2026-12-10T08:00:00Z","'$OLD'"],["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"],'"$APPROVED"']' '[]'
check "a body edited to block after the approval blocks" '{"approved":true,"open":0,"blocked":["simone"]}' \
	'[["simone","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'","2026-12-10T13:00:00Z"],["simone","User","APPROVED","","2026-12-10T12:00:00Z","'$HEAD'"],'"$APPROVED"']' '[]'
check "reviews past the page never arm" '{"approved":true,"open":0,"blocked":["(reviews not fetched)"]}' "[$APPROVED]" '[]' \
	'.data.repository.pullRequest.reviews.totalCount = 101'

# The author resolves the threads it answered, so a thread's tag holds as a
# body's does, resolved or not, until its reviewer approves after it, on any
# head.
TAGGED='"**issue (blocking):** the cap","2026-12-10T09:00:00Z"'
check "a resolved thread naming a blocking point blocks its reviewer" '{"approved":true,"open":0,"blocked":["simone"]}' \
	"[$APPROVED]" "[[true,\"simone\",\"User\",$TAGGED,\"author\"]]"
check "an open thread naming a blocking point blocks and counts open" '{"approved":true,"open":1,"blocked":["simone"]}' \
	"[$APPROVED]" "[[false,\"simone\",\"User\",$TAGGED,null]]"
check "an objection (blocking) in a thread blocks" '{"approved":true,"open":0,"blocked":["simone"]}' \
	"[$APPROVED]" '[[true,"simone","User","objection (blocking): the goal","2026-12-10T09:00:00Z","author"]]'
check "the thread's reviewer approving later clears it" "$READY" \
	"[$APPROVED"',["simone","User","APPROVED","","2026-12-10T09:30:00Z","'$HEAD'"]]' "[[true,\"simone\",\"User\",$TAGGED,\"author\"]]"
check "an untagged resolved thread blocks nothing" "$READY" \
	"[$APPROVED]" '[[true,"simone","User","suggestion: a name","2026-12-10T09:00:00Z","author"]]'
check "the author's own tagged thread blocks nothing" "$READY" \
	"[$APPROVED]" '[[true,"author","User","issue (blocking): quoting the reviewer","2026-12-10T09:00:00Z","author"]]'
check "a bot's tagged thread the author resolved blocks" '{"approved":true,"open":0,"blocked":["copilot"]}' \
	"[$APPROVED]" "[[true,\"copilot\",\"Bot\",$TAGGED,\"author\"]]"
check "a bot's tagged thread another writer resolved clears it" "$READY" \
	"[$APPROVED]" "[[true,\"copilot\",\"Bot\",$TAGGED,\"rif\"]]"

check "a thread comment edited after the approval blocks" '{"approved":true,"open":0,"blocked":["simone"]}' \
	"[$APPROVED"',["simone","User","APPROVED","","2026-12-10T09:30:00Z","'$HEAD'"]]' \
	'[[true,"simone","User","issue (blocking): x","2026-12-10T09:00:00Z","author","2026-12-10T13:00:00Z"]]'
check "an approval of an older head after the point clears it" "$READY" \
	"[$APPROVED"',["simone","User","APPROVED","","2026-12-10T09:30:00Z","'$OLD'"]]' "[[true,\"simone\",\"User\",$TAGGED,\"author\"]]"
check "a dismissed review's tagged thread blocks nothing" "$READY" \
	"[$APPROVED]" '[[true,"simone","User","issue (blocking): x","2026-12-10T09:00:00Z","author",null,"DISMISSED"]]'
check "an approving review's own tagged thread blocks nothing" "$READY" \
	"[$APPROVED]" '[[true,"simone","User","issue (blocking): x","2026-12-10T09:00:00Z","author",null,"APPROVED","2026-12-10T09:00:00Z"]]'
check "a tag edited into an approving review's thread after it blocks" '{"approved":true,"open":0,"blocked":["simone"]}' \
	"[$APPROVED]" '[[true,"simone","User","issue (blocking): my approval missed this","2026-12-10T09:00:00Z","author","2026-12-10T13:00:00Z","APPROVED","2026-12-10T09:00:00Z"]]'
check "and a later approval of theirs clears that edit" "$READY" \
	"[$APPROVED"',["simone","User","APPROVED","","2026-12-10T14:00:00Z","'$HEAD'"]]' \
	'[[true,"simone","User","issue (blocking): my approval missed this","2026-12-10T09:00:00Z","author","2026-12-10T13:00:00Z","APPROVED","2026-12-10T09:00:00Z"]]'
check "a bot's tagged thread resolved by nobody blocks" '{"approved":true,"open":0,"blocked":["copilot"]}' \
	"[$APPROVED]" "[[true,\"copilot\",\"Bot\",$TAGGED,null]]"
check "a bot's open tagged thread blocks and counts open" '{"approved":true,"open":1,"blocked":["copilot"]}' \
	"[$APPROVED]" "[[false,\"copilot\",\"Bot\",$TAGGED,null]]"
check "a bot's tagged thread the bot resolved blocks" '{"approved":true,"open":0,"blocked":["copilot"]}' \
	"[$APPROVED]" "[[true,\"copilot\",\"Bot\",$TAGGED,\"copilot\"]]"
check "a tag in a reply blocks nothing" "$READY" \
	"[$APPROVED]" '[[true,"simone","User","suggestion: a name","2026-12-10T09:00:00Z","author"]]' \
	'.data.repository.pullRequest.reviewThreads.nodes[0].comments.nodes += [{author: {__typename: "User", login: "simone"}, body: "issue (blocking): x", createdAt: "2026-12-10T10:00:00Z"}]'

# GitHub answers a deleted account as the User "ghost".
check "a deleted account's tagged thread the author resolved blocks, named" '{"approved":true,"open":0,"blocked":["(a deleted account)"]}' \
	"[$APPROVED]" "[[true,\"ghost\",\"User\",$TAGGED,\"author\"]]"
check "a deleted account's tagged thread a writer resolved clears it" "$READY" \
	"[$APPROVED]" "[[true,\"ghost\",\"User\",$TAGGED,\"rif\"]]"
check "a deleted account's tagged thread blocks when the PR's author is gone too" '{"approved":true,"open":0,"blocked":["(a deleted account)"]}' \
	"[$APPROVED]" "[[true,\"ghost\",\"User\",$TAGGED,null]]" '.data.repository.pullRequest.author = {login: "ghost"}'
check "a thread a deleted account resolved stays held" '{"approved":true,"open":0,"blocked":["(a deleted account)"]}' \
	"[$APPROVED]" "[[true,\"ghost\",\"User\",$TAGGED,\"ghost\"]]"
notblocking "a deleted account's body blocks nothing" '["ghost","User","COMMENTED","issue (blocking): x","2026-12-10T09:00:00Z","'$OLD'"]'
check "an account answered as null is held the same way" '{"approved":true,"open":0,"blocked":["(a deleted account)"]}' \
	"[$APPROVED]" "[[true,null,null,$TAGGED,\"author\"]]"

# An answer that yields no verdict exits 2 and prints nothing, an empty one too,
# which jq 1.6 reads with exit 0.
for input in "" " " "not json" '{"data":null}'; do
	out=$(printf '%s' "$input" | "$SCRIPT" --verdict 2>/dev/null)
	status=$?
	if [ "$status" -ne 2 ] || [ -n "$out" ]; then
		FAILURES=$((FAILURES + 1))
		echo "FAIL: no verdict from \"$input\": exit $status, printed $out; want exit 2 and nothing"
	else
		echo "ok: no verdict from \"$input\""
	fi
done

# Nor does an answer without a count, which cannot show that all was fetched,
# or a thread's first comment without its time, which no approval could follow.
for missing in "the reviewThreads count" "the reviews count" "a comment's time"; do
	case "$missing" in
	"the reviewThreads count") in=$(answer "[$APPROVED]" '[]' '.data.repository.pullRequest.reviewThreads.totalCount = null') ;;
	"the reviews count") in=$(answer "[$APPROVED]" '[]' '.data.repository.pullRequest.reviews.totalCount = null') ;;
	*) in=$(answer "[$APPROVED]" '[[true,"simone","User","issue (blocking): x",null,"author"]]') ;;
	esac
	out=$(printf '%s' "$in" | "$SCRIPT" --verdict 2>/dev/null)
	status=$?
	if [ "$status" -ne 2 ] || [ -n "$out" ]; then
		FAILURES=$((FAILURES + 1))
		echo "FAIL: no verdict without $missing: exit $status, printed $out; want exit 2 and nothing"
	else
		echo "ok: no verdict without $missing"
	fi
done

[ "$FAILURES" -eq 0 ] || { echo "$FAILURES failed"; exit 1; }
echo "all passed"
