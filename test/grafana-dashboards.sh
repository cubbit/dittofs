#!/usr/bin/env bash
# Checks the Grafana dashboards the local monitoring stack provisions.
#
# Every file in the dashboards directory:
#   1. is valid JSON;
#   2. has a uid no other file has, and panel ids that are unique in the file (rows
#      and the panels inside a collapsed row included);
#   3. uses in a query only template variables the dashboard defines, or the
#      built-ins Grafana fills in;
#   4. has a description on every panel that is not a row.
# engine.json also names, in its queries, only series the node exports:
#   5. each dittofs_engine_* and dittofs_health_* name is one the stack ingests from
#      internal/node/stats.go: a counter as name_total (the suffix is added when the
#      declared name lacks it), a histogram as name_sum, name_count or name_bucket.
#
# Usage: test/grafana-dashboards.sh [DASHBOARD_DIR] [STATS_GO]
# Exit 0 when every rule holds, 1 with one line per broken rule otherwise.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIR="${1:-$ROOT/scripts/monitoring/grafana/dashboards}"
STATS="${2:-$ROOT/internal/node/stats.go}"
BUILTINS='["__rate_interval","__interval","__interval_ms","__range","__range_s","__range_ms","__from","__to","__dashboard","__user","__org"]'
FAILURES=0

bad() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

# The names a query may use, as the stack ingests them. stats.go names each series with
# engineDesc("name", ...) and exports it with counter(var, ...) or histogram(var, ...):
#   a counter is ingested as name_total (name itself when it already ends so);
#   a histogram is ingested as name_sum, name_count and name_bucket, never as name.
# The health series is the partial counter's Subsystem "health" and Name "export_partial_total".
declared() {
	local vars kinds
	vars=$(sed -n 's/^[[:space:]]*\([A-Za-z]*\)[[:space:]]*=[[:space:]]*engineDesc("\([a-z_]*\)".*/\1 \2/p' "$STATS")
	kinds=$(sed -n 's/^[[:space:]]*\(counter\|histogram\)(\([A-Za-z]*\),.*/\2 \1/p' "$STATS")
	{
		awk 'NR == FNR { kind[$1] = $2; next }
			($1 in kind) {
				n = "dittofs_engine_" $2
				if (kind[$1] == "histogram") { print n "_sum"; print n "_count"; print n "_bucket" }
				else if (n ~ /_total$/) print n
				else print n "_total"
			}' <(printf '%s\n' "$kinds") <(printf '%s\n' "$vars")
		sed -n 's/^[[:space:]]*Name:[[:space:]]*"\(export_partial_total\)",.*/dittofs_health_\1/p' "$STATS"
	} | sort -u
}

files=("$DIR"/*.json)
[ -e "${files[0]}" ] || { echo "FAIL: no dashboards in $DIR"; exit 1; }

uids=""
for f in "${files[@]}"; do
	name=$(basename "$f")
	if ! jq -e . "$f" >/dev/null 2>&1; then
		bad "$name: not valid JSON"
		continue
	fi
	uids+="$(jq -r '.uid // empty' "$f")"$'\n'

	dup=$(jq -r '[.panels[]? | recurse(.panels[]?) | .id] | group_by(.) | map(select(length > 1) | .[0]) | .[]' "$f")
	for id in $dup; do bad "$name: panel id $id is used twice"; done

	while IFS= read -r v; do
		[ -n "$v" ] && bad "$name: a query uses \$$v, which the dashboard does not define"
	done < <(jq -r --argjson b "$BUILTINS" '
		([.templating.list[]?.name] + $b) as $ok
		| [.panels[]? | recurse(.panels[]?) | .targets[]? | .expr // empty
		   | scan("\\$\\{?([A-Za-z_][A-Za-z0-9_]*)") | .[0]]
		| unique | map(select(. as $v | $ok | index($v) | not)) | .[]' "$f")

	while IFS= read -r t; do
		[ -n "$t" ] && bad "$name: panel \"$t\" has no description"
	done < <(jq -r '.panels[]? | recurse(.panels[]?) | select(.type != "row")
		| select((.description // "") == "") | (.title // ("id " + (.id | tostring)))' "$f")

	if [ "$name" = engine.json ]; then
		known=$(declared)
		while IFS= read -r m; do
			grep -qxF -e "$m" <<<"$known" ||
				bad "$name: $m is not a series internal/node/stats.go declares, as the stack ingests it"
		done < <(jq -r '[.panels[]? | recurse(.panels[]?) | .targets[]? | .expr // empty
			| scan("dittofs_(?:engine|health)_[a-z_]+")] | unique | .[]' "$f")
	fi
done

for u in $(printf '%s' "$uids" | sort | uniq -d); do bad "uid $u is used by two dashboards"; done

[ "$FAILURES" -eq 0 ] && echo "ok: ${#files[@]} dashboards"
[ "$FAILURES" -eq 0 ]
