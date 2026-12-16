#!/usr/bin/env bash
# Tests for grafana-dashboards.sh: a good dashboard passes, and each rule refuses the
# dashboard that breaks it, naming the rule's fault.
#
# Usage: test/grafana-dashboards_test.sh

set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/grafana-dashboards.sh"
FAILURES=0
ASSERTIONS=0

ok()   { ASSERTIONS=$((ASSERTIONS + 1)); echo "ok: $1"; }
fail() { FAILURES=$((FAILURES + 1));     echo "FAIL: $1"; }
skip() { echo "skip: $1"; }

WORK=$(mktemp -d) || exit 1
trap 'rm -rf "$WORK"' EXIT

cat >"$WORK/stats.go" <<'GO'
var (
	selfFences = engineDesc("self_fences_total", "help", "reason")
	pendingOps = engineDesc("pending_existence_ops", "help")
	readSecs   = engineDesc("read_seconds", "help")
	qEntries   = engineDesc(
		"queue_entries",
		"help",
		"state",
	)
)

	counter(selfFences, s.SelfFences, "store")
	counter(pendingOps, s.PendingExistenceOps)
	histogram(readSecs, s.Read)
	gauge(qEntries, 3, "pending")
	prometheus.CounterOpts{
		Namespace: "dittofs",
		Subsystem: "health",
		Name:      "export_partial_total",
	}
GO

# A dashboard: ID, DESCRIPTION and EXPR fill the one panel; the row holds no description.
dash() {
	jq -n --arg uid "$1" --argjson id "$2" --arg desc "$3" --arg expr "$4" '{
		uid: $uid,
		templating: {list: [{name: "instance"}]},
		panels: [
			{id: 1, type: "row", title: "Row", panels: []},
			{id: $id, type: "stat", title: "P", description: $desc,
			 datasource: {type: "prometheus", uid: "prometheus"},
			 targets: [{expr: $expr, datasource: {type: "prometheus", uid: "prometheus"}}]}
		]}'
}

# A dashboard whose only row is collapsed and holds the one panel: ID, DESCRIPTION and EXPR
# fill it. A panel at the top level, id 2, comes with it when the fourth argument is "top".
cdash() {
	jq -n --arg uid "$1" --argjson id "$2" --arg desc "$3" --arg expr "$4" --arg top "${5:-}" '{
		uid: $uid,
		templating: {list: [{name: "instance"}]},
		panels: ([
			{id: 1, type: "row", title: "Row", collapsed: true,
			 panels: [{id: $id, type: "stat", title: "Nested", description: $desc,
			           datasource: {type: "prometheus", uid: "prometheus"},
			           targets: [{expr: $expr, datasource: {type: "prometheus", uid: "prometheus"}}]}]}
		] + (if $top == "top" then [{id: 2, type: "stat", title: "Top", description: "d",
		         datasource: {type: "prometheus", uid: "prometheus"}}] else [] end))}'
}

# expect NAME WANT_EXIT WANT_TEXT [STATS]: runs the check on $WORK/d and checks the exit
# status and that the output holds WANT_TEXT, or "ok:" when it is empty. STATS defaults to
# $WORK/stats.go.
expect() {
	local name=$1 want=$2 text=$3 stats=${4:-$WORK/stats.go} got out
	out=$(bash "$SCRIPT" "$WORK/d" "$stats" 2>&1); got=$?
	if [ "$got" -ne "$want" ]; then
		fail "$name: exit $got, want $want; output: $out"
	elif [ -n "$text" ] && [[ "$out" != *"$text"* ]]; then
		fail "$name: output lacks \"$text\": $out"
	else
		ok "$name"
	fi
}

reset() { rm -rf "$WORK/d"; mkdir "$WORK/d"; }

reset; dash a 2 "what" 'up{instance="$instance"}' >"$WORK/d/a.json"
expect "a good dashboard passes" 0 "ok: 1 dashboards"

reset; echo '{' >"$WORK/d/a.json"
expect "invalid JSON is refused" 1 "a.json: not valid JSON"

reset; dash a 2 "what" 'up' >"$WORK/d/a.json"; dash a 2 "what" 'up' >"$WORK/d/b.json"
expect "a repeated uid is refused" 1 "uid a is used by two dashboards"

reset; dash a 1 "what" 'up' >"$WORK/d/a.json"
expect "a repeated panel id is refused" 1 "a.json: panel id 1 is used twice"

reset; dash a 2 "what" 'up{instance="$inst"}' >"$WORK/d/a.json"
expect "an undefined variable is refused" 1 'a query uses $inst, which the dashboard does not define'

reset; dash a 2 "what" 'rate(x[$__rate_interval])' >"$WORK/d/a.json"
expect "a built-in variable is accepted" 0 "ok:"

reset; dash a 2 "" 'up' >"$WORK/d/a.json"
expect "a panel without a description is refused" 1 'panel "P" has no description'

reset; dash a 2 "what" 'up' | jq 'del(.panels[1].datasource)' >"$WORK/d/a.json"
expect "a panel without a datasource is refused" 1 'panel "P" does not name its datasource'

reset; dash a 2 "what" 'up' | jq 'del(.panels[1].targets[0].datasource)' >"$WORK/d/a.json"
expect "a query without a datasource is refused" 1 'a query in panel "P" does not name its datasource'

reset; dash dittofs-engine 3 "what" 'dittofs_engine_bogus_total' >"$WORK/d/engine.json"
expect "an undeclared engine series is refused" 1 "dittofs_engine_bogus_total is not a series"

reset; dash dittofs-server-overview 3 "what" 'dittofs_engine_bogus_total' >"$WORK/d/overview.json"
expect "an undeclared engine series in the server overview is refused" 1 "dittofs_engine_bogus_total is not a series"

reset; dash dittofs-server-overview 3 "what" 'dittofs_engine_read_seconds_sum' >"$WORK/d/overview.json"
expect "a declared engine series in the server overview is accepted" 0 "ok:"

reset; dash a 3 "what" 'dittofs_engine_bogus_total' >"$WORK/d/engine.json"
expect "series names are checked under the engine uid, not the file name" 0 "ok:"

reset; dash dittofs-engine 3 "what" 'rate(dittofs_engine_read_seconds_sum[1m]) / rate(dittofs_engine_read_seconds_count[1m])' >"$WORK/d/engine.json"
expect "a histogram's _sum and _count are accepted" 0 "ok:"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_pending_existence_ops_total' >"$WORK/d/engine.json"
expect "an ingested _total is accepted" 0 "ok:"

reset; dash dittofs-engine 3 "what" 'dittofs_health_export_partial_total{component="engine"}' >"$WORK/d/engine.json"
expect "a declared health series is accepted" 0 "ok:"

reset; cdash a 2 "what" 'up' top >"$WORK/d/a.json"
expect "a panel id repeated inside a collapsed row is refused" 1 "a.json: panel id 2 is used twice"

reset; cdash a 3 "" 'up' >"$WORK/d/a.json"
expect "a nested panel without a description is refused" 1 'panel "Nested" has no description'

reset; cdash a 3 "what" 'up{instance="$inst"}' >"$WORK/d/a.json"
expect "an undefined variable in a nested panel is refused" 1 'a query uses $inst, which the dashboard does not define'

reset; cdash dittofs-engine 3 "what" 'dittofs_engine_bogus_total' >"$WORK/d/engine.json"
expect "a nested undeclared series is refused" 1 "dittofs_engine_bogus_total is not a series"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_pending_existence_ops' >"$WORK/d/engine.json"
expect "a counter without the _total the stack adds is refused" 1 "dittofs_engine_pending_existence_ops is not a series"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_self_fences_total_sum' >"$WORK/d/engine.json"
expect "_sum on a counter is refused" 1 "dittofs_engine_self_fences_total_sum is not a series"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_self_fences_total_bucket' >"$WORK/d/engine.json"
expect "_bucket on a counter is refused" 1 "dittofs_engine_self_fences_total_bucket is not a series"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_read_seconds' >"$WORK/d/engine.json"
expect "a histogram's bare name is refused" 1 "dittofs_engine_read_seconds is not a series"

reset; dash dittofs-engine 3 "what" 'sum(rate(dittofs_engine_read_seconds_bucket[1m]))' >"$WORK/d/engine.json"
expect "a histogram's _bucket is accepted" 0 "ok:"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_self_fences_total' >"$WORK/d/engine.json"
expect "a counter declared with _total is accepted" 0 "ok:"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_self_fences_total2' >"$WORK/d/engine.json"
expect "a series name with a digit is read whole and refused" 1 "dittofs_engine_self_fences_total2 is not a series"

reset; printf '%s' '{"uid":"a","panels":[{"id":2,"type":"stat","title":""}]}' >"$WORK/d/a.json"
expect "a panel with an empty title and no description is refused" 1 'panel "id 2" has no description'

reset; printf '%s' '{"uid":"a","panels":[{"id":2,"type":"stat","title":"P","description":"d","targets":[{"expr":5},{"expr":"up{i=\"$nope\"}"}]}]}' >"$WORK/d/a.json"
expect "a malformed query is a failure, not a pass" 1 "a.json: could not read the queries"

reset; printf '%s' '"str"' >"$WORK/d/a.json"; dash b 2 "what" 'up' >"$WORK/d/b.json"
expect "a JSON file that is not an object is refused" 1 "a.json: not valid JSON"

reset; { dash a 2 "what" 'up'; dash b 3 "what" 'up'; } >"$WORK/d/a.json"
expect "two JSON documents in one file are refused" 1 "a.json: not valid JSON, or not exactly one JSON object"

reset; dash '' 2 "what" 'up' >"$WORK/d/a.json"
expect "a dashboard with no uid is refused" 1 "a.json: has no uid"

reset; dash 'a b' 2 "what" 'up' >"$WORK/d/a.json"; dash 'a b' 2 "what" 'up' >"$WORK/d/b.json"
expect "a repeated uid with a space is named whole" 1 "uid a b is used by two dashboards"

reset; dash '*' 2 "what" 'up' >"$WORK/d/a.json"; dash '*' 2 "what" 'up' >"$WORK/d/b.json"
expect "a repeated uid that is a glob is named as it is" 1 "uid * is used by two dashboards"

reset; dash a 2 "what" 'up' | jq '.templating.list += [{name: "class", query: "label_values(up{instance=\"$inst\"}, class)"}]' >"$WORK/d/a.json"
expect "an undefined variable in a template variable's query is refused" 1 'a query uses $inst, which the dashboard does not define'

reset; dash dittofs-engine 2 "what" 'up' | jq '.templating.list += [{name: "class", query: "label_values(dittofs_engine_bogus_total, class)"}]' >"$WORK/d/engine.json"
expect "an undeclared series in a template variable's query is refused" 1 "dittofs_engine_bogus_total is not a series"

reset; dash a 2 "what" 'up' | jq '.templating.list += [{name: "class", query: {query: "label_values(up{instance=\"$inst\"}, class)", refId: "A"}, definition: "label_values(up, class)"}]' >"$WORK/d/a.json"
expect "an undefined variable in an object-form template query is refused" 1 'a query uses $inst, which the dashboard does not define'

reset; dash a 2 "what" 'up' | jq '.templating.list += [{name: "class", query: {query: "label_values(up{instance=\"$inst\"}, class)", refId: "A"}}]' >"$WORK/d/a.json"
expect "an object-form template query with no definition is scanned" 1 'a query uses $inst, which the dashboard does not define'

cat >"$WORK/stats-digits.go" <<'GO'
var (
	reads2 = engineDesc("reads2_total", "help")
)
	counter(reads2, s.Reads2)
GO
reset; dash dittofs-engine 3 "what" 'dittofs_engine_reads2_total' >"$WORK/d/engine.json"
expect "a declared series name with a digit is accepted" 0 "ok:" "$WORK/stats-digits.go"

cat >"$WORK/stats-underscore.go" <<'GO'
var (
	read_seconds = engineDesc("read_seconds", "help")
)
	histogram(read_seconds, s.Read)
GO
reset; dash dittofs-engine 3 "what" 'dittofs_engine_read_seconds_sum' >"$WORK/d/engine.json"
expect "a Go identifier with an underscore is read" 0 "ok:" "$WORK/stats-underscore.go"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_self_fences_totalFOO' >"$WORK/d/engine.json"
expect "a series name with an uppercase suffix is read whole and refused" 1 "dittofs_engine_self_fences_totalFOO is not a series"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_self_fences_total:foo' >"$WORK/d/engine.json"
expect "a series name with a colon is read whole and refused" 1 "dittofs_engine_self_fences_total:foo is not a series"

reset; dash dittofs-engine 3 "what" 'up' >"$WORK/d/engine.json"
expect "a missing stats file is one FAIL line" 1 "FAIL: $WORK/missing.go" "$WORK/missing.go"

# The promise is one line, so count the FAIL lines, not only look for the text.
reset; dash dittofs-engine 3 "what" 'up' >"$WORK/d/engine.json"
out=$(bash "$SCRIPT" "$WORK/d" "$WORK/missing.go" 2>&1); n=$(grep -c '^FAIL:' <<<"$out")
if [ "$n" -eq 1 ]; then ok "a missing stats file gives exactly one FAIL line"; else fail "a missing stats file gives $n FAIL lines, want 1: $out"; fi

reset; dash dittofs-engine 3 "what" 'up' >"$WORK/d/engine.json"; chmod 000 "$WORK/stats.go"
if [ -r "$WORK/stats.go" ]; then
	skip "an unreadable stats file: this user reads files of mode 000"
else
	expect "an unreadable stats file is one FAIL line, not a sed error" 1 "FAIL: $WORK/stats.go: cannot be read"
fi
chmod 644 "$WORK/stats.go"

reset; dash dittofs-engine 3 "what" 'up' >"$WORK/d/engine.json"; mkdir -p "$WORK/statsdir"
out=$(bash "$SCRIPT" "$WORK/d" "$WORK/statsdir" 2>&1); got=$?; n=$(grep -c '^FAIL:' <<<"$out")
if [ "$got" -eq 1 ] && [ "$n" -eq 1 ]; then ok "a directory as the stats path is one FAIL line"; else fail "a directory as the stats path: exit $got, $n FAIL lines: $out"; fi

reset; dash dittofs-engine 3 "what" 'up' >"$WORK/d/engine.json"
cp "$WORK/stats.go" "$WORK/-s.go"
out=$(cd "$WORK" && bash "$SCRIPT" "$WORK/d" -s.go 2>&1); got=$?
if [ "$got" -eq 0 ] && [[ "$out" == *"ok: "* ]]; then
	ok "a stats path starting with a dash is read"
else
	fail "a stats path starting with a dash is read: exit $got; output: $out"
fi

reset; dash a 2 "what" 'up{i=~"[[a-f]]+"}' >"$WORK/d/a.json"
expect "a regex class that is not closed as a variable is not read as one" 0 "ok:"

reset; dash a 2 "what" 'up{instance="[[instance:csv]]"}' >"$WORK/d/a.json"
expect "a [[variable:format]] of a defined variable passes" 0 "ok:"

reset; dash a 2 "what" 'up{instance="[[nope:csv]]"}' >"$WORK/d/a.json"
expect "an undefined [[variable:format]] is refused" 1 'a query uses $nope, which the dashboard does not define'

reset; dash a 2 "what" 'up{x="[[instance:a]] [[nope:b]]"}' >"$WORK/d/a.json"
expect "the second of two [[variable:format]] is still read" 1 'a query uses $nope, which the dashboard does not define'

reset; dash a 2 "what" 'up{instance="[[nope"}' >"$WORK/d/a.json"
expect "an unclosed [[name is not read as a variable" 0 "ok:"

reset; dash a 2 "what" 'up' >"$WORK/d/a.json"
jq '.panels[1].description = "\u200b \u200d \u2060\ufeff"' "$WORK/d/a.json" >"$WORK/t.json" && mv "$WORK/t.json" "$WORK/d/a.json"
expect "a description of zero-width characters only is refused" 1 "has no description"

reset; dash a 2 5 'up' >"$WORK/d/a.json"
jq '.panels[1].description = 5' "$WORK/d/a.json" >"$WORK/t.json" && mv "$WORK/t.json" "$WORK/d/a.json"
expect "a numeric description is refused" 1 'panel "P" has no description'

reset; dash a 2 "x" 'up' >"$WORK/d/a.json"
jq '.panels[1].description = {}' "$WORK/d/a.json" >"$WORK/t.json" && mv "$WORK/t.json" "$WORK/d/a.json"
expect "an object description is refused" 1 'panel "P" has no description'

reset; printf '%s' '{"uid":"a","panels":[{"id":2,"type":"stat","title":"\n"}]}' >"$WORK/d/a.json"
expect "a panel whose title is only a newline and has no description is refused" 1 'panel "id 2" has no description'

reset; dash a 2 "   " 'up' >"$WORK/d/a.json"
expect "a whitespace-only description is refused" 1 'panel "P" has no description'

reset; dash a 2 "what" 'up{instance="[[nope]]"}' >"$WORK/d/a.json"
expect "an undefined [[variable]] is refused" 1 'a query uses $nope, which the dashboard does not define'

reset; dash a 2 "what" 'up' >"$WORK/d/a.json"
mkdir -p "$WORK/-d"; cp "$WORK/d/a.json" "$WORK/-d/a.json"
out=$(cd "$WORK" && bash "$SCRIPT" -d "$WORK/stats.go" 2>&1); got=$?
if [ "$got" -eq 0 ] && [[ "$out" == *"ok: 1 dashboards"* ]]; then
	ok "a dashboard directory starting with a dash is read"
else
	fail "a dashboard directory starting with a dash is read: exit $got; output: $out"
fi

reset; dash dittofs-engine 3 "what" 'dittofs_engine_queue_entries{instance="$instance"}' >"$WORK/d/engine.json"
expect "a declared gauge is accepted under its own name" 0 "ok:"

reset; dash dittofs-engine 3 "what" 'dittofs_engine_queue_entries_total' >"$WORK/d/engine.json"
expect "a gauge is not ingested as _total" 1 "dittofs_engine_queue_entries_total is not a series"

echo
echo "$ASSERTIONS passed, $FAILURES failed"
[ "$FAILURES" -eq 0 ]
