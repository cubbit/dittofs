#!/bin/sh
# One group of the carver's benchmark cell: bench.sh GROUP OUTDIR. Each group writes its own file
# under OUTDIR, for dt's go-bench reader, then OUTDIR/meta.txt.
#
# The speed group runs RFC 2 §9.1's K1 to K3 (BenchmarkNextBoundary and BenchmarkCut, at every
# Target, each beside BLAKE3 alone over the same bytes) in ten passes appended to OUTDIR/speed.txt,
# for the ratio checker too. It exits with the first failing pass's status.
#
# Ten passes, not -count=10: -count runs all ten samples of one sub-benchmark before the next, so
# the two sides of a ratio would be minutes apart; one pass runs them back to back. -p 1 keeps the
# two packages' binaries from running at once, and -cpu=1 keeps go test from adding a -N suffix to
# the names the checker reads. -timeout bounds each test binary of each pass, so it only catches a
# hung one; the cell's own limit bounds the run.
#
# The corpus group runs K4 and K5 (BenchmarkCorpus) once over the pinned corpus at
# $DITTOFS_CORPUS_DIR into OUTDIR/corpus.txt. The figures are a function of the bytes, so one count
# is the whole sample. It refuses an unset or missing directory before go test runs, since the
# benchmark would skip and pass having measured nothing, and fails a run that did not print all 35
# BenchmarkCorpus lines, one per corpus entry (5) and Target (7). A missed K4 or K5 target fails go
# test, which exits with its status: go test prints no result line for a failed row, so that row's
# figures are in its log, under its --- FAIL line, and only passing rows reach dt's reader.
set -u

group=$1
out=$2

case $group in
speed | corpus) ;;
*) echo "bench.sh: unknown group $group" >&2; exit 2 ;;
esac

if [ "$group" = corpus ]; then
	if [ ! -d "${DITTOFS_CORPUS_DIR:-}" ]; then
		echo "bench.sh: DITTOFS_CORPUS_DIR is unset or names no directory: fill one with go run ./pkg/carver/corpus/fetch <dir>" >&2
		exit 2
	fi
	# go test runs the benchmark in its package's directory, so a relative path is made absolute.
	DITTOFS_CORPUS_DIR=$(CDPATH='' cd -- "$DITTOFS_CORPUS_DIR" && pwd) || exit 2
	export DITTOFS_CORPUS_DIR
fi

mkdir -p "$out" || exit 2
status=0

case $group in
speed)
	: > "$out/speed.txt" || exit 2
	for i in 1 2 3 4 5 6 7 8 9 10; do
		echo "bench.sh: pass $i of 10" >&2
		go test -p 1 -cpu=1 -count=1 -run '^$' -bench '^(BenchmarkNextBoundary|BenchmarkCut)$' -timeout=3m \
			./pkg/carver/internal/chunker/ ./pkg/carver/carve/ >> "$out/speed.txt" || exit
	done
	cat "$out/speed.txt"
	;;
corpus)
	go test -cpu=1 -count=1 -benchtime=1x -run '^$' -bench '^BenchmarkCorpus$' -timeout=10m \
		./pkg/carver/carve/ > "$out/corpus.txt" || status=$?
	cat "$out/corpus.txt"
	# The entries of pkg/carver/corpus.Entries times carvetest.Targets; change it with either.
	want=35
	got=$(grep -c '^BenchmarkCorpus/' "$out/corpus.txt")
	if [ "$status" -eq 0 ] && [ "$got" -ne "$want" ]; then
		echo "bench.sh: $got BenchmarkCorpus lines in $out/corpus.txt, want $want" >&2
		exit 1
	fi
	;;
esac

# decision: the record is what go test heads its output with (goos, goarch, cpu) and meta.txt:
# the commit, since a hand run has no dt summary to hold it, the toolchain, the kernel, the
# memory, the GOMAXPROCS in effect, the CPU, the SIMD extensions lukechampine.com/blake3/guts
# dispatches on, and that module's version. guts picks AVX-512 (avx512f with avx512vl), else
# AVX2, else SSE4.1 (sse4_1 with ssse3) on amd64, and runs its NEON assembly on every arm64 CPU.
# No device, filesystem or mount option is recorded: the speed group's inputs are built in memory
# before the timer starts and nothing it measures touches a device. The corpus group reads files,
# but its figures are counts of the bytes read, untimed, which no device changes. Withdraw that
# exemption if a timed carver benchmark ever reads a file. The ratio checker reads the cpu and simd
# lines and refuses a run whose lines differ from RFC 2 §10.5's reference box, so a change to how
# either line is written changes that record too.
# Any command that fails fails the script, so a run never stands on a partial record. The block
# runs as a command of its own: set -e has no effect on the left side of ||.
(
	set -e
	commit=$(git rev-parse HEAD)
	echo "commit: $commit"
	go version
	uname -srm
	case $(uname -s)/$(uname -m) in
	Linux/*)
		grep -m1 '^MemTotal' /proc/meminfo
		cpu=$(lscpu | sed -n 's/^Model name: *//p')
		# lscpu prints "-" for an arm64 CPU it cannot name; /proc/cpuinfo still has its IDs.
		if [ "$(uname -m)" = aarch64 ] && { [ -z "$cpu" ] || [ "$cpu" = - ]; }; then
			cpu=$(awk -F': *' '/^CPU implementer/ { i = $2 } /^CPU part/ { p = $2 } END { if (i != "") print "implementer " i ", part " p }' /proc/cpuinfo)
		fi
		test -n "$cpu"
		echo "cpu: $cpu"
		;;
	Darwin/*)
		mem=$(sysctl -n hw.memsize)
		cpu=$(sysctl -n machdep.cpu.brand_string)
		echo "MemTotal: $mem B"
		echo "cpu: $cpu"
		;;
	*)
		echo "bench.sh: no record of the box for $(uname -s)" >&2
		exit 1
		;;
	esac
	echo "GOMAXPROCS: 1 (go test -cpu=1)"
	case $(uname -s)/$(uname -m) in
	Linux/x86_64)
		flags=$(grep -m1 '^flags' /proc/cpuinfo)
		simd=
		for f in avx512f avx512vl avx2 sse4_1 ssse3; do
			case "$flags " in *" $f "*) simd="$simd $f" ;; esac
		done
		echo "simd:${simd:- none}"
		;;
	*/arm64 | */aarch64) echo "simd: neon (guts' arm64 assembly, on every arm64 CPU)" ;;
	*) echo "simd: not recorded on $(uname -m)" ;;
	esac
	go list -m lukechampine.com/blake3
) > "$out/meta.txt"
meta=$?
[ "$meta" -eq 0 ] || exit "$meta"
exit "$status"
