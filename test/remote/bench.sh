#!/bin/sh
# One test of remote-bench: bench.sh GROUP OUTDIR runs GROUP's benchmarks of the remote tier over
# the target s3fault.Service names, LocalStack unless the DITTOFS_TEST_S3_* variables name a
# production service, and writes OUTDIR/GROUP.txt for dt's go-bench reader and benchstat. Every
# group but steady runs ten counts; steady runs once at -benchtime=1x, its row being a ten-minute
# window and a count of ten passing the merge tier's budget. A group where any of its benchmarks
# wrote no result line, as one that skipped writes none, exits 2: a skip is no pass. A count a
# benchmark breaks fails it through its b.Fatalf; no throughput or latency figure does.
#
# Against a production service the output is written to a private temporary file and moved into
# OUTDIR, then printed, only once test/remote/s3run's check, holding the run's keys in its own
# memory, finds no credential in it; a run killed before that leaves nothing unchecked in OUTDIR.
# On LocalStack the credentials are public and the check is skipped.
set -u

group=$1
out=$2

# Each group's benchmarks, its package and its go test -timeout; the cell's limit in
# test/suites.yaml stays above their sum.
pkg=./pkg/remote/s3/
count=10
benchtime=1s
case $group in
codec) ran='BenchmarkCodec BenchmarkCodecPut' pkg=./pkg/remote/codec/ timeout=15m ;;
put) ran=BenchmarkPut timeout=20m ;;
get) ran='BenchmarkGet BenchmarkHealth' timeout=20m ;;
# Seeding 100,000 blocks takes minutes on LocalStack and longer on a service.
list) ran=BenchmarkList timeout=45m ;;
# The row's window is ten minutes.
steady) ran=BenchmarkSteadyLoad count=1 benchtime=1x timeout=20m ;;
*) echo "bench.sh: unknown group $group" >&2; exit 2 ;;
esac
pattern="^($(echo "$ran" | tr ' ' '|'))\$"

# ponytail: dt passes a service need's variables to a go-json cell's go test only, so this
# exit-format cell defaults LocalStack's endpoint itself, a copy of the address
# test/harness/needs/needs.go gives the localstack-https need. Drop it once dt passes service
# variables to exit-format cells too.
LOCALSTACK_HTTPS_ENDPOINT=${LOCALSTACK_HTTPS_ENDPOINT:-https://localhost.localstack.cloud:4566}
export LOCALSTACK_HTTPS_ENDPOINT

umask 077
mkdir -p "$out" || exit 2
file=$out/$group.txt
tmp=$(mktemp) || exit 2
trap 'rm -f "$tmp"' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM

# An explicit -timeout, as go test would otherwise stop a benchmark binary at 10 minutes.
go test -tags=integration -count=$count -benchtime=$benchtime -timeout=$timeout -run '^$' -bench "$pattern" "$pkg" > "$tmp" 2>&1
status=$?

if [ -n "${DITTOFS_TEST_S3_ENDPOINT:-}" ]; then
	go run ./test/remote/s3run check "$tmp" "$group.txt" || exit 2
fi
mv "$tmp" "$file" || exit 2

cat "$file"
# A benchmark that skipped wrote no result line, and go test still passes.
test $status -ne 0 && exit $status
for b in $ran; do
	grep -q "^$b/" "$file" || { echo "bench.sh: $b of group $group ran no benchmark" >&2; exit 2; }
done
exit 0
