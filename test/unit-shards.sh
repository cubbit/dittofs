#!/usr/bin/env bash
#
# The unit job's shards agree wherever the workflow names them.
#
#   - each jq that names unit's cells names one per entry of the job's matrix,
#     so a shard whose job wrote no run is counted as not run;
#   - each `Run unit/…` step names one shard of the matrix in its if:, so it
#     runs once and not on every runner.
#
# Usage: unit-shards.sh [workflow]
set -euo pipefail

FILE="${1:-.github/workflows/tests.yml}"

awk '
	function bad(line, msg) { printf "%s:%d: %s\n", FILENAME, line, msg; fail = 1 }
	/^  [a-z0-9_-]+:$/ { job = $1 }
	job == "unit:" && /^ *shard: \[[0-9, ]+\]$/ {
		list = $0
		gsub(/^ *shard: \[|\]$| /, "", list)
		n = split(list, shards, ",")
		for (i = 1; i <= n; i++) {
			known[shards[i]] = 1
			want = want (i > 1 ? ", " : "") "\"unit/shard-" shards[i] "\""
		}
	}
	/^ *- name: / {
		if (step) bad(step, "a unit step that names no shard: it runs on every runner")
		step = /- name: Run unit\// ? NR : 0
	}
	step && /^ *if: / {
		if (match($0, /matrix\.shard == [0-9]+/)) {
			s = substr($0, RSTART, RLENGTH)
			sub(/.* /, "", s)
			if (!(s in known)) bad(NR, "shard " s " is not in the matrix")
			step = 0
		}
	}
	/if \. == "unit" then/ {
		cells++
		if (!index($0, "then " want " else")) bad(NR, "the cells of unit are not the matrix'\''s: " want)
	}
	END {
		if (step) bad(step, "a unit step that names no shard: it runs on every runner")
		if (!n) bad(NR, "the unit job has no shard list")
		if (!cells) bad(NR, "nothing names the cells of unit")
		exit fail
	}
' "$FILE"
