#!/bin/sh
# One test of the syncer's benchmark cells: bench.sh TEST OUTDIR runs TEST's benchmarks,
# writes go test's output to OUTDIR/TEST.txt for dt's go-bench reader and benchstat, prints
# it, and then checks that every sub-benchmark TEST expects printed one result line per count.
#
#   pool   B1, B3 and B4 (once it exists) in ./pkg/syncer/pool/, one workload per iteration
#   sched  B2 in ./pkg/syncer/pool/internal/sched/, at go test's default -benchtime, since one
#          of its iterations is one dispatch and at 1x its figure would be one cold dispatch
#
# SYNCER_BENCH_COUNT sets the counts, 10 by default. SYNCER_BENCH_TIMEOUT is go test's
# -timeout, 110m by default. The test binary's own alarm stops before its benchmarks run, so
# go test itself kills a hung one a minute past it, printing its goroutines: a minute past it
# stays under the cell's test limit, so a hang shows where it stuck before dt kills it.
# SYNCER_BENCH_SKIP, unset by default, is passed as go test -skip, so a check can drop one
# sub-benchmark through dt run: the guard still expects every name, and fails. OUTDIR is never
# emptied; each run truncates its TEST.txt.
set -u

test=$1
out=$2

n=${SYNCER_BENCH_COUNT:-10}
case $n in [!1-9]*|*[!0-9]*) echo "SYNCER_BENCH_COUNT must be a number of 1 or more, without a leading zero" >&2; exit 2;; esac

# Each test's go test arguments, and every sub-benchmark it must print, one per line. A new
# sub-benchmark, or B4 once it lands, joins its list here: one left off fails the guard.
case $test in
pool)
	pkg=./pkg/syncer/pool/
	set -- -benchtime=1x -bench='^Benchmark(B1|B3|B4)$'
	names=$(
		for link in fast/workers=16 working/workers=128; do
			for half in upload fetch; do
				for impl in syncer raw; do
					echo "BenchmarkB1/link=$link/half=$half/impl=$impl"
				done
			done
		done
		echo "BenchmarkB3/workers=128"
	)
	;;
sched)
	pkg=./pkg/syncer/pool/internal/sched/
	set -- -bench='^BenchmarkB2$'
	names=$(
		for waiting in 1 10 100 1000; do
			for flows in fresh debt; do
				echo "BenchmarkB2/waiting=$waiting/flows=$flows"
			done
		done
	)
	;;
*) echo "bench.sh: unknown test $test" >&2; exit 2 ;;
esac
test -z "${SYNCER_BENCH_SKIP:-}" || set -- "$@" -skip="$SYNCER_BENCH_SKIP"

mkdir -p "$out" || exit 2
go test -count="$n" -run='^$' -timeout="${SYNCER_BENCH_TIMEOUT:-110m}" "$@" "$pkg" > "$out/$test.txt"
status=$?
cat "$out/$test.txt"

# Count result lines, an iteration count followed by figures with ns/op among them as dt's
# go-bench reader parses them, per whole name with the -procs suffix stripped, under the last
# Benchmark name seen, since a benchmark that prints puts its figures on a later line, and
# at most once per name line and never after a name line that carries a failure, so a stray
# figures line never stands in for a missing result. Counted
# per name, since a total would hide one name's loss behind another's surplus. A name with
# result lines that the list lacks fails too, so a new sub-benchmark is never left unchecked.
printf '%s\n' "$names" | awk -v n="$n" -v file="$out/$test.txt" '
	BEGIN {
		while ((getline line < file) > 0) {
			k = split(line, f, " ")
			i = 1
			if (f[1] ~ /^Benchmark/) { name = f[1]; sub(/-[0-9]+$/, "", name); i = 2 }
			if (i == 2 && k > 1 && f[2] !~ /^[0-9]+$/) name = "" # a --- FAIL beside the name
			if (name == "" || f[i] !~ /^[0-9]+$/) continue
			for (j = i + 2; j <= k; j += 2) if (f[j] == "ns/op") { got[name]++; name = ""; break }
		}
	}
	{ want[$0] = 1 }
	got[$0] + 0 != n { printf "bench.sh: %s: %d result lines, want %d\n", $0, got[$0] + 0, n > "/dev/stderr"; bad = 1 }
	END {
		for (name in got) if (!(name in want)) { printf "bench.sh: %s: result lines, but no such sub-benchmark is expected\n", name > "/dev/stderr"; bad = 1 }
		exit bad
	}
' || exit 2
exit $status
