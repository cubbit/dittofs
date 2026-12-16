#!/usr/bin/env bash
#
# No Go comment names an issue, a pull request or a plan's ID.
#
# CLAUDE.md's comment rule: a comment says what the code does, in the code's own
# terms. A tracker's number or a plan's ID points out of the tree, goes stale when
# the issue closes or the plan moves on, and says nothing about the code. It
# belongs in the commit message, the pull request or .planning/.
#
# Matched in the text after a line's `//`, one not inside a URL's `://`:
#   - an issue or pull request: `#` and digits, or a GitHub issues/ or pull/ URL;
#   - a plan's subtask ID (a T, a number, a dot and a number) or an epic by number;
#   - a path into .planning/.
# The one-letter IDs CLAUDE.md also lists (an E, R, S or D and a number) are left
# out: the same shape names RFC rows and decisions, and the sessions and extents
# of tests, which a comment may cite. Block comments are not read. Files under
# testdata/ are inputs to tests, not the tree's own code.
#
# Usage: test/no-comment-references.sh [repo]   (default: this repository)
set -euo pipefail

repo="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

# A comment starts at `//` after the line's start or any character but `:` and
# `/`, so a URL's scheme in a string is not one.
comment='(^|[^:/])//'
issue='(^|[^[:alnum:]_&%])#[0-9]+|/(issues|pull)/[0-9]+'
plan='(^|[^[:alnum:]_.])T[0-9]+\.[0-9]+|(^|[^[:alnum:]_])[Ee]pics? [0-9]|\.planning/'

hits=$(git -C "$repo" grep -nE "${comment}.*(${issue}|${plan})" -- '*.go' ':(exclude,glob)**/testdata/**' || true)
if [ -z "$hits" ]; then
    echo "no Go comment names an issue, a pull request or a plan's ID"
    exit 0
fi

while IFS= read -r hit; do
    file=${hit%%:*}
    rest=${hit#*:}
    echo "::error file=$file,line=${rest%%:*}::a comment names an issue, a pull request or a plan's ID"
    echo "    $hit"
done <<<"$hits"
cat >&2 <<'MSG'

A comment says what the code does in the code's own terms (CLAUDE.md, "Code
comments"). For each line above, write out what the reference stood for: the
behaviour, the bug or the rule it points at. Then put the number or the ID in
the commit message or the pull request's description, where it stays true.
MSG
exit 1
