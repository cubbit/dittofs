#!/usr/bin/env bash
# Arm a pull request's auto-merge only when its current head is approved and no
# review thread is open: the rule in .github/instructions/pr-opening.instructions.md.
#
# Usage: scripts/arm-pr.sh <PR>        check, print the verdict, and arm on a pass
#        scripts/arm-pr.sh --check <PR> check and print the verdict only
#        scripts/arm-pr.sh --verdict    judge the query's JSON answer read on
#                                       stdin, print the verdict, and arm nothing
#
# It prints the check's JSON. It arms the head it checked, with
# --match-head-commit, so a push between the check and the arm is not armed
# unchecked. Exit status: 0 armed (or passed, with --check or --verdict),
# 1 not ready, 2 usage, a failed query, an answer that yields no verdict, or an
# arm gh refused.
set -euo pipefail

# Each writer's latest verdict counts, so an approval from an account without
# write access does not, and neither does one followed by a request for
# changes. A thread the query did not fetch counts as open.
#
# The author resolves the threads they answered, so a resolved thread is no
# sign that its point is settled: the tags are read instead. A person (not a
# bot, not the PR's author) blocks while any review body of theirs, on any head,
# or the first comment of any thread they opened, resolved or not, names an
# issue or objection (blocking) and no review of theirs approves after it, by
# time, whatever head the approval names. A body or comment edited after that
# approval counts from its edit. A dismissed review blocks nothing, neither its
# body nor a thread it opened. An approving review's body blocks nothing, and
# that approval follows a thread it opened, so the thread blocks only from an
# edit made after it. A dismissed approval clears nothing either, so the points
# it cleared hold again. Past 100 reviews it never arms; a thread past 100
# counts as open, so it never arms either, though it names no one for a tag
# there. The tag's words may be separated by any white space jq's \s matches,
# a tab or a line break included, and "issue" starts a word.
#
# decision: a bot never approves, so its tag would hold for ever: its review
# body is not read, and its tagged thread blocks until someone other than the
# PR's author or the bot resolves it. GitHub lets only the PR's author and
# writers resolve a thread, so that is a writer; whether they checked the fix,
# the check cannot tell. GitHub answers an account that is gone as the User
# "ghost", which the check reads as no author: its body and threads are held as
# a bot's, named "(a deleted account)", as is the PR's author when theirs is
# gone, so that a gone account's thread is not taken for the author's own, and
# its resolve settles nothing. The approval side does not filter bots: GitHub
# counts only writers there, and a bot with write access that approves is
# trusted as a writer. Filter it if a bot ever approves on its own. An answer
# without its thread or review count, or a thread's first comment without its
# time, yields no verdict, since it cannot show that every thread and review
# was fetched, or what approval follows the comment.
# shellcheck disable=SC2016 # the $ names are jq's, not the shell's
verdict='walk(if type == "object" then (if .author.login? == "ghost" then .author = null else . end | if .resolvedBy.login? == "ghost" then .resolvedBy = null else . end) else . end)
    | .data.repository.pullRequest | .headRefOid as $h | (.author.login // "(a deleted account)") as $me | .latestOpinionatedReviews.nodes as $r | .reviewThreads as $t
    | if ([$t.totalCount, .reviews.totalCount] | all(type == "number")) and ([$t.nodes[] | .comments.nodes[0] // empty | .createdAt] | all(type == "string"))
      then . else error("an answer without its counts or a comment time") end
    | "\\b(issue|objection)\\s*\\(blocking\\)" as $tag
    | [.reviews.nodes[] | select(.author.__typename == "User" and .author.login != $me and .state != "DISMISSED")
       | .at = ([.submittedAt, .lastEditedAt // empty] | max)] as $v
    | [$t.nodes[] | . as $th | (.comments.nodes[0] // empty)
       | select(.author.login != $me and .pullRequestReview.state != "DISMISSED" and (.body | test($tag; "i")))
       | {who: (.author.login // "(a deleted account)"), bot: (.author.__typename != "User"), at: ([.createdAt, .lastEditedAt // empty] | max),
          own: (if .pullRequestReview.state == "APPROVED" then .pullRequestReview.submittedAt else null end),
          settled: ($th.isResolved and (($th.resolvedBy.login // $me) as $by | $by != $me and $by != .author.login))}] as $tt
    | {head: $h,
       approved: (any($r[]; .state == "APPROVED" and .commit.oid == $h) and all($r[]; .state != "CHANGES_REQUESTED")),
       open: (([$t.nodes[] | select(.isResolved | not)] | length) + $t.totalCount - ($t.nodes | length)),
       blocked: (((([$v[] | select(.state != "APPROVED" and (.body | test($tag; "i"))) | {who: .author.login, at}]
                       + [$tt[] | select((.bot | not) and (.own // "") < .at) | {who, at}])
                      | map(. as $b | select(any($v[]; .author.login == $b.who and .state == "APPROVED" and .submittedAt > $b.at) | not) | $b.who))
                     + [$tt[] | select(.bot and (.settled | not)) | .who]
                     | unique)
                 + (if .reviews.totalCount > (.reviews.nodes | length) then ["(reviews not fetched)"] else [] end))}'

# judge reads the query's answer on stdin and prints its verdict; it fails
# when the answer yields no verdict, and answers 1 when the verdict is not
# ready. The gate and the test run it alike, in one jq. An empty answer is
# refused before jq: jq 1.6 reads it with exit 0 and no output, where jq 1.7
# exits 4.
judge() {
	local in v
	in=$(cat)
	[[ $in =~ [^[:space:]] ]] || return 2
	v=$(jq -ce "$verdict" <<<"$in") || return 2
	echo "$v"
	if [ "$(jq -r '.approved and .open == 0 and (.blocked | length) == 0' <<<"$v")" != true ]; then
		echo "arm-pr: not ready: it needs an approved head, no open thread, and no review or thread naming a blocking point" >&2
		return 1
	fi
}

check=false
pr=""
for arg in "$@"; do
	case "$arg" in
	--check) check=true ;;
	--verdict) judge; exit ;;
	*) [ -z "$pr" ] || pr=bad; pr="${pr:-${arg#\#}}" ;;
	esac
done
if ! [[ "$pr" =~ ^[0-9]+$ ]]; then
	echo "usage: $0 [--check] <PR> | --verdict" >&2
	exit 2
fi

answer=$(gh api graphql -F n="$pr" -F owner='{owner}' -F name='{repo}' -f query='query($owner:String!,$name:String!,$n:Int!){
  repository(owner:$owner,name:$name){pullRequest(number:$n){headRefOid author{login}
  latestOpinionatedReviews(first:100,writersOnly:true){nodes{state commit{oid}}}
  reviews(last:100){totalCount nodes{author{__typename login} state body submittedAt lastEditedAt}}
  reviewThreads(last:100){totalCount nodes{isResolved resolvedBy{login}
    comments(first:1){nodes{author{__typename login} body createdAt lastEditedAt pullRequestReview{state submittedAt}}}}}}}}') || {
	echo "arm-pr: the query for #$pr failed" >&2
	exit 2
}
status=0
v=$(judge <<<"$answer") || status=$?
[ -z "$v" ] || echo "$v"
case "$status" in
0) ;;
1) echo "arm-pr: #$pr is not ready" >&2; exit 1 ;;
*) echo "arm-pr: the answer for #$pr yields no verdict" >&2; exit 2 ;;
esac
$check && exit 0
gh pr merge "$pr" --auto --match-head-commit "$(jq -r .head <<<"$v")" || {
	echo "arm-pr: gh pr merge refused #$pr" >&2
	exit 2
}
