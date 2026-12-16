#!/usr/bin/env bash
#
# Every skipped Go test says why.
#
# A skip turns a test green without running it. One that gives no reason leaves
# the next reader nothing to judge whether it still holds, and it is the easiest
# way to make a red test quiet. Skip and Skipf carry their reason as a string, or
# as a value that holds one; SkipNow, a Skip with no argument and an empty reason
# carry none, so each needs a `decision:` comment on its own line or in the
# comment block just above it, saying why the test stops and what would let it
# run, as the tree's other decisions are written.
#
# Matched on any receiver (t, b, tb, a suite's T()), in code, not in comments.
# Files under testdata/ are inputs to tests, not the tree's own tests.
#
# Usage: test/skip-reasons.sh [repo]   (default: this repository)
set -euo pipefail

repo="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

# SkipNow(), Skip() or Skipf(), and an empty reason, "" or ``.
bare='\.(SkipNow\(\)|Skipf?\([[:space:]]*(""|``)?[[:space:]]*\))'

# decided FILE LINE: whether LINE of FILE, or the // block right above it, holds decision:.
decided() {
    awk -v n="$2" '
        NR < n { if ($0 ~ /^[ \t]*\/\//) { block = block $0 "\n" } else { block = "" } }
        NR == n { exit !(($0 block) ~ /decision:/) }
    ' "$repo/$1"
}

fail=0
while IFS= read -r hit; do
    [ -n "$hit" ] || continue
    file=${hit%%:*}
    rest=${hit#*:}
    line=${rest%%:*}
    case ${rest#*:} in [[:space:]]*//* | //*) continue ;; esac
    decided "$file" "$line" && continue
    fail=1
    echo "::error file=$file,line=$line::a skip with no reason and no decision: comment"
    echo "    $hit"
done < <(git -C "$repo" grep -nE "$bare" -- '*.go' ':(exclude,glob)**/testdata/**' || true)

if [ "$fail" -ne 0 ]; then
    cat >&2 <<'MSG'

Each skip above stops a test without saying why. Give it its reason:
t.Skip("why the test cannot run here"), or t.Skipf with the value that decides.
Where the call has to stay bare (SkipNow), put a `// decision:` comment on the
line above it that says why the test stops and what would let it run again.
MSG
    exit 1
fi
echo "every skip says why"
