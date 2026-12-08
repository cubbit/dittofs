#!/bin/sh
# One group of vfs-bench's nightly cell: bench-data.sh GROUP OUTDIR runs GROUP's benchmarks over
# the filesystem service as the node composes it, at the full scale unless DITTOFS_STRESS_SCALE
# names another, ten counts each (five for scenarios), and writes
# OUTDIR/GROUP.txt for dt's go-bench reader and benchstat, with its cpu, mutex, block and heap
# profiles beside it, as test/journal/bench-data.sh does for the journal.
set -u

group=$1
out=$2
test -n "${DITTOFS_BENCH_DIR:-}" || { echo "set DITTOFS_BENCH_DIR to a directory on the device under test" >&2; exit 2; }
dir=$DITTOFS_BENCH_DIR
# The profilers' sampling, one place: every 100 µs blocked, one mutex event in 100. Rate 1 would
# distort the figures recorded in the same run.
block_rate=100000
mutex_fraction=100

# Each group's benchmarks, its package and its -benchtime. Admission's runs over admission's own
# fixture, in ./internal/vfs/, for tens of seconds so that a run spans many of its raises, as
# caller-cache-bench says; ops over the composition, for go test's default second. Recall runs a
# fixed 2000 recalls a count, so every night's median comes from the same number of samples
# rather than from however many fit in a second on that night's box. Contention runs its legs at
# 16 callers alone; the manual cell runs the sweep over every N. Scenarios runs each scenario once
# a count, over a fresh composition, its figures from that one run, five counts rather than ten:
# ten of its seven scenarios take more than an hour on the dedicated host, clients=8 alone about
# 32 minutes, and five keep the night's group near half that, with go test's timeout raised to
# match.
pkg=./internal/vfs/integration/
benchtime=1s
count=10
timeout=40m
case $group in
ops) pattern='^BenchmarkOps$' ;;
recall) pattern='^BenchmarkRecall$' benchtime=2000x ;;
contention) pattern='^BenchmarkContention$/./^n=16$' ;;
admission) pattern='^BenchmarkAdmissionCallers$' pkg=./internal/vfs/ benchtime=20s ;;
scenarios) pattern='^BenchmarkStress$' benchtime=1x count=5 timeout=60m ;;
*) echo "bench-data.sh: unknown group $group" >&2; exit 2 ;;
esac

mkdir -p "$out" || exit 2

# A run that timed out or was killed leaves its vfs-bench-* directory behind; they would pile up
# on the device unseen, so the stale ones, by that name alone, go at the start.
rm -rf "$dir"/vfs-bench-*

# The binary go test keeps beside a profile goes to a scratch name in OUTDIR and is removed.
DITTOFS_BENCH_DIR=$dir DITTOFS_STRESS_SCALE=${DITTOFS_STRESS_SCALE:-full} go test -count="$count" -timeout="$timeout" \
	-tags=vfs_load -run '^$' -bench "$pattern" -benchtime "$benchtime" \
	-o "$out/$group.test" -outputdir "$out" \
	-cpuprofile "$group.cpu" -mutexprofile "$group.mutex" -mutexprofilefraction "$mutex_fraction" \
	-blockprofile "$group.block" -blockprofilerate "$block_rate" -memprofile "$group.heap" \
	"$pkg" > "$out/$group.txt"
status=$?
rm -f "$out/$group.test"
cat "$out/$group.txt"

# A group that wrote no benchmark line ran nothing, which is no pass.
test $status -ne 0 || grep -q '^Benchmark' "$out/$group.txt" || { echo "bench-data.sh: group $group ran no benchmark" >&2; exit 2; }

# The box the figures came from, beside them, written once by the first group that has it: the
# toolchain, then what the run printed before its first result (filesystem, mount options, the
# raw device's fsync probe, the scale and the concurrency). The commit is in dt's own summary.
if [ ! -s "$out/meta.txt" ] && grep -q '^goos:' "$out/$group.txt"; then
	{
		go version
		sed '/^goos:/q' "$out/$group.txt" | grep -v -e '^goos:' -e '^commit:'
	} > "$out/meta.txt"
fi

exit $status
