#!/bin/sh
# One group of the carver's benchmark cell: bench.sh GROUP OUTDIR. The speed group runs RFC 2
# §9.1's K1 to K3 (BenchmarkNextBoundary and BenchmarkCut, at every Target, each beside BLAKE3
# alone over the same bytes) in ten passes appended to OUTDIR/speed.txt, for dt's go-bench reader
# and the ratio checker, then writes OUTDIR/meta.txt. It exits with the first failing pass's
# status.
#
# Ten passes, not -count=10: -count runs all ten samples of one sub-benchmark before the next, so
# the two sides of a ratio would be minutes apart; one pass runs them back to back. -p 1 keeps the
# two packages' binaries from running at once, and -cpu=1 keeps go test from adding a -N suffix to
# the names the checker reads. -timeout bounds each test binary of each pass, so it only catches a
# hung one; the cell's own limit bounds the run.
set -u

group=$1
out=$2

case $group in
speed) ;;
*) echo "bench.sh: unknown group $group" >&2; exit 2 ;;
esac

mkdir -p "$out" || exit 2
: > "$out/speed.txt" || exit 2

for i in 1 2 3 4 5 6 7 8 9 10; do
	echo "bench.sh: pass $i of 10" >&2
	go test -p 1 -cpu=1 -count=1 -run '^$' -bench '^(BenchmarkNextBoundary|BenchmarkCut)$' -timeout=3m \
		./pkg/carver/internal/chunker/ ./pkg/carver/carve/ >> "$out/speed.txt" || exit
done
cat "$out/speed.txt"

# decision: the record is what go test heads its output with (goos, goarch, cpu), the commit in
# dt's own summary, and meta.txt: the toolchain, the kernel, the memory, the GOMAXPROCS in effect,
# the CPU, the SIMD extensions lukechampine.com/blake3/guts dispatches on, and that module's
# version. guts picks AVX-512 (avx512f with avx512vl), else AVX2, else SSE4.1 (sse4_1 with ssse3)
# on amd64, and runs its NEON assembly on every arm64 CPU. No device, filesystem or mount option
# is recorded: the inputs are built in memory before the timer starts and nothing measured touches
# a device. Withdraw that exemption if a carver benchmark ever reads a file.
{
	go version
	uname -srm
	case $(uname -s) in
	Linux)
		grep -m1 '^MemTotal' /proc/meminfo
		echo "cpu: $(grep -m1 '^model name' /proc/cpuinfo | sed 's/^[^:]*: //')"
		flags=$(grep -m1 -E '^(flags|Features)' /proc/cpuinfo | sed 's/^[^:]*://')
		;;
	Darwin)
		echo "MemTotal: $(sysctl -n hw.memsize) B"
		echo "cpu: $(sysctl -n machdep.cpu.brand_string)"
		flags=$(sysctl -n machdep.cpu.features machdep.cpu.leaf7_features 2>/dev/null | tr 'A-Z.' 'a-z_')
		;;
	*)
		flags=
		;;
	esac
	echo "GOMAXPROCS: 1 (go test -cpu=1)"
	case $(uname -m) in
	x86_64 | amd64)
		simd=
		for f in avx512f avx512vl avx2 sse4_1 ssse3; do
			case " $flags " in *" $f "*) simd="$simd $f" ;; esac
		done
		echo "simd:${simd:- none}"
		;;
	arm64 | aarch64) echo "simd: neon (guts' arm64 assembly, on every arm64 CPU)" ;;
	*) echo "simd: none (guts' generic Go)" ;;
	esac
	go list -m lukechampine.com/blake3
} > "$out/meta.txt"
