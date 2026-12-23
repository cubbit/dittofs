#!/bin/sh
# One test of the syncer's benchmark cells: bench.sh TEST OUTDIR runs TEST's benchmarks,
# writes go test's output to OUTDIR/TEST.txt for dt's go-bench reader and benchstat, prints
# it, and then checks that every sub-benchmark TEST expects printed one result line per count.
#
#   pool   B1, B3 and B4 (once it exists) in ./pkg/syncer/pool/, one workload per iteration
#   sched  B2 in ./pkg/syncer/pool/internal/sched/, at go test's default -benchtime, since one
#          of its iterations is one dispatch and at 1x its figure would be one cold dispatch
#
# SYNCER_BENCH_COUNT sets the counts, 10 by default. SYNCER_BENCH_SKIP, unset by default, is
# passed as go test -skip, so a check can drop one sub-benchmark through dt run: the guard
# still expects every name, and fails. OUTDIR is never emptied.
set -u

test=$1
out=$2

n=10
test -z "${SYNCER_BENCH_COUNT:-}" || n=$SYNCER_BENCH_COUNT
case $n in [!1-9]*|*[!0-9]*) echo "SYNCER_BENCH_COUNT must be a number of 1 or more, without a leading zero" >&2; exit 2;; esac

# Each test's go test arguments, and every sub-benchmark it must print, one per line. A new
# sub-benchmark, or B4 once it lands, joins its list here: one left off is never checked.
case $test in
pool)
	pkg=./pkg/syncer/pool/
	# go test stops a benchmark binary at ten minutes unless told otherwise; this sits under the
	# cell's test limit.
	set -- -benchtime=1x -bench='^Benchmark(B1|B3|B4)$' -timeout=110m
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
go test -count="$n" -run='^$' "$@" "$pkg" > "$out/$test.txt"
status=$?
cat "$out/$test.txt"

# A result line carries an iteration count and ns/op, as dt's go-bench reader parses it, under
# the name of the benchmark line it is on or follows: a benchmark that prints has its name and
# its figures on separate lines. A --- FAIL line is not one. Names are matched whole, the -procs
# suffix go test adds past one CPU stripped, since waiting=1 is a prefix of waiting=10, and
# counted per name, since a total would pass a run that lost one name's lines to another's surplus.
short=$(printf '%s\n' "$names" | awk -v n="$n" -v file="$out/$test.txt" '
	BEGIN {
		while ((getline line < file) > 0) {
			k = split(line, f, " ")
			i = 1
			if (f[1] ~ /^Benchmark/) { name = f[1]; sub(/-[0-9]+$/, "", name); i = 2 }
			if (name == "" || k - i + 1 < 3 || (k - i + 1) % 2 == 0 || f[i] !~ /^[0-9]+$/) continue
			for (j = i + 2; j <= k; j += 2) if (f[j] == "ns/op") { got[name]++; break }
		}
	}
	{ if (got[$0] + 0 != n) printf "%s: %d result lines, want %d\n", $0, got[$0] + 0, n }
')
if [ -n "$short" ]; then
	printf '%s\n' "$short" | sed 's/^/bench.sh: /' >&2
	exit 2
fi
exit $status
