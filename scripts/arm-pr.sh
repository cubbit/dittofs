#!/usr/bin/env bash
# Arm a pull request's auto-merge only when its current head is approved and no
# review thread is open: the rule in .github/instructions/pr-opening.instructions.md.
#
# Usage: scripts/arm-pr.sh <PR>        check, print the verdict, and arm on a pass
#        scripts/arm-pr.sh --check <PR> check and print the verdict only
#
# It prints the check's JSON. It arms the head it checked, with
# --match-head-commit, so a push between the check and the arm is not armed
# unchecked. Exit status: 0 armed (or passed, with --check), 1 not ready,
# 2 usage, a failed query, or an arm gh refused.
set -euo pipefail

check=false
pr=""
for arg in "$@"; do
	case "$arg" in
	--check) check=true ;;
	*) [ -z "$pr" ] || pr=bad; pr="${pr:-${arg#\#}}" ;;
	esac
done
if ! [[ "$pr" =~ ^[0-9]+$ ]]; then
	echo "usage: $0 [--check] <PR>" >&2
	exit 2
fi

# Each writer's latest verdict counts, so an approval from an account without
# write access does not, and neither does one followed by a request for
# changes. A thread the query did not fetch counts as open.
#
# A review body is no thread, so the body read covers what the thread count
# cannot: a person (not a bot, not the PR's author) blocks while any review of
# theirs, on any head, names an issue or objection (blocking) in its body and
# no later review of theirs approves. A dismissed review blocks nothing. A
# bot never approves, so its tag would hold for ever: its blocking points
# reach the check as threads instead. Past 100 reviews it never arms.
verdict=$(gh api graphql -F n="$pr" -F owner='{owner}' -F name='{repo}' -f query='query($owner:String!,$name:String!,$n:Int!){
  repository(owner:$owner,name:$name){pullRequest(number:$n){headRefOid author{login}
  latestOpinionatedReviews(first:100,writersOnly:true){nodes{state commit{oid}}}
  reviews(last:100){totalCount nodes{author{__typename login} state body submittedAt}}
  reviewThreads(last:100){totalCount nodes{isResolved}}}}}' \
	--jq '.data.repository.pullRequest | .headRefOid as $h | .author.login as $me | .latestOpinionatedReviews.nodes as $r | .reviewThreads as $t
    | [.reviews.nodes[] | select(.author.__typename == "User" and .author.login != $me and .state != "DISMISSED")] as $v
    | {head: $h,
       approved: (any($r[]; .state == "APPROVED" and .commit.oid == $h) and all($r[]; .state != "CHANGES_REQUESTED")),
       open: (([$t.nodes[] | select(.isResolved | not)] | length) + $t.totalCount - ($t.nodes | length)),
       blocked: (([$v[] | select(.state != "APPROVED" and (.body | test("(issue|objection) *\\(blocking\\)"; "i"))) as $b
                  | select(any($v[]; .author.login == $b.author.login and .state == "APPROVED" and .submittedAt > $b.submittedAt) | not)
                  | $b.author.login] | unique)
               + (if .reviews.totalCount > (.reviews.nodes | length) then ["(reviews not fetched)"] else [] end))}') || {
	echo "arm-pr: the query for #$pr failed" >&2
	exit 2
}
echo "$verdict"

if [ "$(jq -r '.approved and .open == 0 and (.blocked | length) == 0' <<<"$verdict")" != true ]; then
	echo "arm-pr: #$pr is not ready: it needs an approved head, no open thread, and no review body naming a blocking point" >&2
	exit 1
fi
$check && exit 0
gh pr merge "$pr" --auto --match-head-commit "$(jq -r .head <<<"$verdict")" || {
	echo "arm-pr: gh pr merge refused #$pr" >&2
	exit 2
}
