#!/usr/bin/env bash
#
# A pull request that fixes a defect names the issue it fixes.
#
# Defects are counted from their issues: an issue labelled bug, with flaky or
# regression when one applies (.github/instructions/issue-opening.instructions.md).
# A fix that closes no issue is a defect nobody counts, so a pull request titled
# fix(...) fails unless it closes an issue or names one with `Part of #N`. A
# defect that never reached develop, such as a fix of a lower PR in a stack,
# needs no issue: the PR takes the no-bug-issue label.
#
# The rest are warnings, never failures, because the title alone cannot tell
# a flake fix from any other test change:
#   - a fix(...) PR whose issues carry no bug label;
#   - a linked bug issue labelled both flaky and regression;
#   - a linked issue titled "flaky..." that lacks the flaky label;
#   - a test(...) PR that speaks of a flake and names no flaky issue.
#
# Two modes, so the judgement runs on a file and its tests need no network:
#
#   test/pr-bug-issue.sh fetch OWNER/REPO PR > pr.json   # reads the PR through gh
#   test/pr-bug-issue.sh judge pr.json                   # exit 1 on a failure
#
# pr.json: {"title", "body", "labels": [name], "linked": [{"number", "title",
# "labels": [name], "how": "closes" | "part-of"}]}.

set -euo pipefail

# The issues a `Part of #N` line of the body names, one number per line. The
# line may name several: `Part of #1, #2`.
part_of_numbers() {
	grep -iE '^[[:space:]]*Part of #[0-9]+' | grep -oE '#[0-9]+' | tr -d '#' | sort -un || true
}

fetch() {
	local repo=$1 pr=$2 owner name data
	owner=${repo%/*} name=${repo#*/}
	# closingIssuesReferences holds both the Closes keywords of the body and the
	# links made from the sidebar.
	data=$(gh api graphql -F owner="$owner" -F name="$name" -F n="$pr" -f query='
		query($owner: String!, $name: String!, $n: Int!) {
			repository(owner: $owner, name: $name) {
				pullRequest(number: $n) {
					title body
					labels(first: 50) { nodes { name } }
					closingIssuesReferences(first: 50) {
						nodes { number title labels(first: 50) { nodes { name } } }
					}
				}
			}
		}' --jq '.data.repository.pullRequest')

	local closes n issue parts='[]'
	closes=$(jq '[.closingIssuesReferences.nodes[] | {number, title, labels: [.labels.nodes[].name], how: "closes"}]' <<<"$data")
	for n in $(jq -r '.body // ""' <<<"$data" | part_of_numbers); do
		# A number that is a pull request, or no longer exists, is not an issue.
		issue=$(gh issue view "$n" -R "$repo" --json number,title,labels \
			--jq '{number, title, labels: [.labels[].name], how: "part-of"}' 2>/dev/null) || continue
		parts=$(jq --argjson i "$issue" '. + [$i]' <<<"$parts")
	done
	jq --argjson closes "$closes" --argjson parts "$parts" '{
		title, body: (.body // ""), labels: [.labels.nodes[].name],
		linked: ($closes + ($parts | map(select(.number as $n | $closes | all(.number != $n)))))
	}' <<<"$data"
}

judge() {
	local file=$1 title type failures=0
	title=$(jq -r .title "$file")
	# The conventional-commit type: `fix(nfs): ...`, `fix!: ...`, `test: ...`.
	type=$(sed -nE 's/^([a-z]+)(\([^)]*\))?!?:.*/\1/p' <<<"$title")

	warn() {
		if [ -n "${GITHUB_ACTIONS:-}" ]; then echo "::warning::$1"; else echo "warning: $1"; fi
	}
	refuse() {
		failures=$((failures + 1))
		if [ -n "${GITHUB_ACTIONS:-}" ]; then echo "::error::$1"; else echo "error: $1" >&2; fi
	}

	local linked exempt
	linked=$(jq '.linked | length' "$file")
	exempt=$(jq '.labels | index("no-bug-issue") != null' "$file")

	if [ "$type" = fix ] && [ "$exempt" = false ]; then
		if [ "$linked" -eq 0 ]; then
			refuse "a fix(...) pull request names the issue it fixes: Closes #N, or Part of #N for a part, in the body. Open the issue first if there is none (.github/instructions/issue-opening.instructions.md); a defect that never reached develop takes the no-bug-issue label instead."
		elif [ "$(jq '[.linked[] | select(.labels | index("bug"))] | length' "$file")" -eq 0 ]; then
			warn "no issue this fix names is labelled bug: $(jq -r '[.linked[] | "#\(.number)"] | join(", ")' "$file"). Label the defect's issue bug, with flaky or regression when one applies."
		fi
	fi

	local n
	for n in $(jq -r '.linked[] | select((.labels | index("flaky")) and (.labels | index("regression"))) | .number' "$file"); do
		warn "#$n is labelled both flaky and regression; it takes one, flaky when the defect shows as a flake."
	done
	for n in $(jq -r '.linked[] | select((.title | test("^flaky"; "i")) and ((.labels | index("flaky")) | not)) | .number' "$file"); do
		warn "#$n is titled as a flaky test but lacks the flaky label (and bug, if it lacks that too)."
	done

	if [ "$type" = test ] &&
		jq -e '(.title + "\n" + .body) | test("flak"; "i")' "$file" >/dev/null &&
		[ "$(jq '[.linked[] | select(.labels | index("flaky"))] | length' "$file")" -eq 0 ]; then
		warn "this pull request speaks of a flaky test but names no issue labelled flaky: Closes #N for the test's flaky issue, opened as .github/instructions/issue-opening.instructions.md says if there is none."
	fi

	[ "$failures" -eq 0 ]
}

case "${1:-}" in
fetch) fetch "$2" "$3" ;;
judge) judge "$2" ;;
*)
	echo "usage: $0 fetch OWNER/REPO PR | judge FILE" >&2
	exit 2
	;;
esac
