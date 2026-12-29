#!/usr/bin/env bash
# Tests for unit-shards.sh: the workflow passes as it is, and each way its shards can disagree
# fails with its own message.
#
# Usage: test/unit-shards_test.sh

set -uo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.." || exit 1
FAILURES=0

# expect NAME MESSAGE SED: the workflow edited by SED is refused with MESSAGE, or passes when
# MESSAGE is empty.
expect() {
	local out status=0
	out=$(sed -E "$3" .github/workflows/tests.yml | test/unit-shards.sh /dev/stdin 2>&1) || status=$?
	if [ -z "$2" ] && [ "$status" -eq 0 ]; then
		echo "ok: $1"
	elif [ -n "$2" ] && [ "$status" -eq 1 ] && [[ $out == *"$2"* ]]; then
		echo "ok: $1"
	else
		FAILURES=$((FAILURES + 1))
		echo "FAIL: $1: exit $status, want ${2:-a pass}; output: $out"
	fi
}

expect "the workflow" "" ""
expect "a third shard" "the cells of unit are not the matrix's" 's/^( *shard: \[1, 2)\]$/\1, 3]/'
expect "a step on every runner" "a unit step that names no shard" "/- name: Run unit\/whole-tree/,/run:/s/ && matrix\.shard == 2//"
expect "a step on no runner" "shard 3 is not in the matrix" "/- name: Run unit\/whole-tree/,/run:/s/matrix\.shard == 2/matrix.shard == 3/"
expect "no shard list" "the unit job has no shard list" '/^ *shard: \[/d'
expect "no cells" "nothing names the cells of unit" 's/if \. == "unit" then/if . == "x" then/'

exit "$((FAILURES > 0))"
