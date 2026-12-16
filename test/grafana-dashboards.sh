#!/usr/bin/env bash
# Checks the Grafana dashboards the local monitoring stack provisions.
#
# Every file in the dashboards directory, and in the folders below it:
#   1. is exactly one JSON document, and a JSON object;
#   2. has a uid no other file has (and has one), and panel ids that are unique in the file (rows
#      and the panels inside a collapsed row included);
#   3. uses in a query, and in a template variable's query, only template variables
#      the dashboard defines, or the built-ins Grafana fills in;
#   4. has a description on every panel that is not a row: a string that is not only whitespace
#      or zero-width characters (U+200B to U+200D, U+2060, U+FEFF);
#   5. names its datasource on every panel that runs a query, and on every query: a panel
#      without one is drawn from the default datasource and its series fall back to
#      "A-series"/"B-series" names, so its legendFormat is lost.
#
# The engine dashboard (uid dittofs-engine) and the server overview (uid
# dittofs-server-overview) also have their engine and health series checked against the node's
# exports:
#   6. each dittofs_engine_* and dittofs_health_* name is one the stack ingests from
#      internal/node/stats.go: a counter as name_total (the suffix is added when the
#      declared name lacks it), a histogram as name_sum, name_count or name_bucket, a gauge
#      as name itself.
#      The check reads stats.go line by line: a declaration breaks a line only right after
#      `engineDesc(`, with nothing after it, and a counter, gauge or histogram call names its
#      variable on the call's own line. A series written another way fails as "not a series".
#
# Usage: test/grafana-dashboards.sh [DASHBOARD_DIR] [STATS_GO]
# Exit 0 when every rule holds, 1 with one line per broken rule otherwise.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DIR="${1:-$ROOT/scripts/monitoring/grafana/dashboards}"
STATS="${2:-$ROOT/internal/node/stats.go}"
# A path that starts with a dash is an option to jq, basename and sed, so read it as ./path.
case $DIR in
  -*) DIR="./$DIR" ;;
esac
case $STATS in
  -*) STATS="./$STATS" ;;
esac
BUILTINS='["__rate_interval","__rate_interval_ms","__interval","__interval_ms","__range","__range_s","__range_ms","__from","__to","__dashboard","__user","__org"]'
QUERIES='def queries: [(.panels[]? | recurse(.panels[]?) | .targets[]? | .expr // empty),
	(.templating.list[]? | ((.query | if type == "object" then .query else . end), .definition) | strings)];
'
FAILURES=0

bad() { FAILURES=$((FAILURES + 1)); echo "FAIL: $1"; }

# The names a query may use, as the stack ingests them. stats.go names each series with
# engineDesc("name", ...) and exports it with counter(var, ...), gauge(var, ...) or
# histogram(var, ...):
#   a counter is ingested as name_total (name itself when it already ends so);
#   a gauge is ingested as name;
#   a histogram is ingested as name_sum, name_count and name_bucket, never as name.
# The health series is the partial counter's Subsystem "health" and Name "export_partial_total".
declared() {
	local vars kinds
	vars=$(sed -n 's/^[[:space:]]*\([A-Za-z0-9_]*\)[[:space:]]*=[[:space:]]*engineDesc("\([a-z0-9_]*\)".*/\1 \2/p' <(awk '{ if (join) sub(/^[[:space:]]+/, ""); printf "%s", $0; join = /engineDesc\($/; if (!join) printf "\n" }' "$STATS"))
	kinds=$(sed -nE 's/^[[:space:]]*(counter|gauge|histogram)\(([A-Za-z0-9_]*),.*/\2 \1/p' "$STATS")
	{
		awk 'NR == FNR { kind[$1] = $2; next }
			($1 in kind) {
				n = "dittofs_engine_" $2
				if (kind[$1] == "histogram") { print n "_sum"; print n "_count"; print n "_bucket" }
				else if (kind[$1] == "gauge") print n
				else if (n ~ /_total$/) print n
				else print n "_total"
			}' <(printf '%s\n' "$kinds") <(printf '%s\n' "$vars")
		sed -n 's/^[[:space:]]*Name:[[:space:]]*"\(export_partial_total\)",.*/dittofs_health_\1/p' "$STATS"
	} | sort -u
}

files=()
while IFS= read -r f; do files+=("$f"); done < <(find -- "$DIR" -type f -name '*.json' | sort)
[ "${#files[@]}" -gt 0 ] || { echo "FAIL: no dashboards in $DIR"; exit 1; }

uids=""
for f in "${files[@]}"; do
	name="${f#"$DIR"/}"
	if ! jq -es 'length == 1 and (.[0] | type == "object")' "$f" >/dev/null 2>&1; then
		bad "$name: not valid JSON, or not exactly one JSON object"
		continue
	fi
	uid=$(jq -r '.uid // empty' "$f")
	[ -n "$uid" ] || bad "$name: has no uid"
	uids+="$uid"$'\n'

	dup=$(jq -r '[.panels[]? | recurse(.panels[]?) | .id] | group_by(.) | map(select(length > 1) | .[0]) | .[]' "$f") ||
		{ bad "$name: could not read the panel ids"; continue; }
	while IFS= read -r id; do
		[ -n "$id" ] && bad "$name: panel id $id is used twice"
	done <<<"$dup"

	# QUERIES: every query of the file, the panels' targets and the template variables' queries.
	# A jq failure on a malformed query is a FAIL, since a process substitution would hide it.
	# [[name]] and [[name:format]] are variables only when closed by ]]: an unclosed [[name is not
	# read as one. The format stops at a bracket, so a run of "[[a:" is scanned in linear time.
	vars=$(jq -r --argjson b "$BUILTINS" "$QUERIES"'
		([.templating.list[]?.name] + $b) as $ok
		| queries | map(scan("\\$\\{?([A-Za-z_][A-Za-z0-9_]*)|\\[\\[([A-Za-z_][A-Za-z0-9_]*)(?::[^\\[\\]]*)?\\]\\]") | .[0] // .[1])
		| unique | map(select(. as $v | $ok | index($v) | not)) | .[]' "$f") ||
		{ bad "$name: could not read the queries"; continue; }
	while IFS= read -r v; do
		[ -n "$v" ] && bad "$name: a query uses \$$v, which the dashboard does not define"
	done <<<"$vars"

	# decision: only whitespace and the zero-width code points of rule 4 count as blank. Other
	# invisible code points are not listed and pass.
	titles=$(jq -r '.panels[]? | recurse(.panels[]?) | select(.type != "row")
		| select(.description | (type == "string" and test("[^\\s\\x{200B}-\\x{200D}\\x{2060}\\x{FEFF}]")) | not)
		| ((.title | select(type == "string" and test("\\S"))) // ("id " + (.id | tostring)))' "$f") ||
		{ bad "$name: could not read the panels"; continue; }
	while IFS= read -r t; do
		[ -n "$t" ] && bad "$name: panel \"$t\" has no description"
	done <<<"$titles"

	# Rule 5: a panel that runs a query, and every one of its queries, names the
	# datasource it is drawn from.
	missing=$(jq -r '.panels[]? | recurse(.panels[]?)
		| select(.type != "row" and .type != "text")
		| select(((.targets // []) | length) > 0)
		| ((.title | select(. != "")) // ("id " + (.id | tostring))) as $t
		| if ((.datasource // {}).type // "") == "" then "panel\t" + $t
		  else (.targets[] | select(((.datasource // {}).type // "") == "") | "query\t" + $t)
		  end' "$f") ||
		{ bad "$name: could not read the datasources"; continue; }
	while IFS=$'\t' read -r what t; do
		[ -n "$what" ] || continue
		if [ "$what" = panel ]; then
			bad "$name: panel \"$t\" does not name its datasource"
		else
			bad "$name: a query in panel \"$t\" does not name its datasource"
		fi
	done <<<"$missing"

	# The dashboards whose engine series are checked are found by uid, not by
	# file name: their folder and numeric prefix change, their uid does not.
	if [ "${uid:-}" = dittofs-engine ] || [ "${uid:-}" = dittofs-server-overview ]; then
		[ -f "$STATS" ] && [ -r "$STATS" ] || { bad "$STATS: cannot be read, so the engine series are not checked"; continue; }
		known=$(declared)
		names=$(jq -r "$QUERIES"'queries | map(scan("dittofs_(?:engine|health)_[a-zA-Z0-9_:]+")) | unique | .[]' "$f") ||
			{ bad "$name: could not read the queries"; continue; }
		while IFS= read -r m; do
			[ -n "$m" ] || continue
			grep -qxF -e "$m" <<<"$known" ||
				bad "$name: $m is not a series internal/node/stats.go declares, as the stack ingests it"
		done <<<"$names"
	fi
done

while IFS= read -r u; do
	[ -n "$u" ] && bad "uid $u is used by two dashboards"
done < <(printf '%s' "$uids" | sort | uniq -d)

[ "$FAILURES" -eq 0 ] && echo "ok: ${#files[@]} dashboards"
[ "$FAILURES" -eq 0 ]
