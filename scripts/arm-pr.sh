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
# 2 usage or a failed query.
set -euo pipefail

check=false
if [ "${1:-}" = --check ]; then
	check=true
	shift
fi
pr="${1:-}"
pr="${pr#\#}"
if ! [[ "$pr" =~ ^[0-9]+$ ]]; then
	echo "usage: $0 [--check] <PR>" >&2
	exit 2
fi

# Each writer's latest verdict counts, so an approval from an account without
# write access does not, and neither does one followed by a request for
# changes. A thread the query did not fetch counts as open.
verdict=$(gh api graphql -F n="$pr" -F owner='{owner}' -F name='{repo}' -f query='query($owner:String!,$name:String!,$n:Int!){
  repository(owner:$owner,name:$name){pullRequest(number:$n){headRefOid
  latestOpinionatedReviews(first:100,writersOnly:true){nodes{state commit{oid}}}
  reviewThreads(last:100){totalCount nodes{isResolved}}}}}' \
	--jq '.data.repository.pullRequest | .headRefOid as $h | .latestOpinionatedReviews.nodes as $r | .reviewThreads as $t
    | {head: $h,
       approved: (any($r[]; .state == "APPROVED" and .commit.oid == $h) and all($r[]; .state != "CHANGES_REQUESTED")),
       open: (([$t.nodes[] | select(.isResolved | not)] | length) + $t.totalCount - ($t.nodes | length))}') || {
	echo "arm-pr: the query for #$pr failed" >&2
	exit 2
}
echo "$verdict"

if [ "$(jq -r '.approved and .open == 0' <<<"$verdict")" != true ]; then
	echo "arm-pr: #$pr is not ready: it needs an approved head and no open thread" >&2
	exit 1
fi
$check && exit 0
gh pr merge "$pr" --auto --match-head-commit "$(jq -r .head <<<"$verdict")"
