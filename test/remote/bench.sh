#!/bin/sh
# One test of remote-bench: bench.sh GROUP OUTDIR runs GROUP's benchmarks of the remote tier over
# the target s3fault.Service names, LocalStack unless the DITTOFS_TEST_S3_* variables name a
# production service, and writes OUTDIR/GROUP.txt for dt's go-bench reader and benchstat. Every
# group but steady runs ten counts; steady runs once at -benchtime=1x, its row being a ten-minute
# window and a count of ten passing the merge tier's budget. A group where any of its benchmarks
# wrote no result line, as one that skipped writes none, exits 2: a skip is no pass. A count a
# benchmark breaks fails it through its b.Fatalf; no throughput or latency figure does.
#
# Against a production service the file is printed only once a grep of it finds neither
# credential, raw or URL-encoded, no signature and no DITTOFS_TEST_S3_PLANT, as remote-service's
# command does; on a hit it prints the file's name alone, deletes it and fails. The patterns
# reach grep on its standard input, never its arguments, which other users of the host can read.
# On LocalStack the credentials are public and the grep is skipped.
set -u

group=$1
out=$2

pkg=./pkg/remote/s3/
count=10
benchtime=1s
timeout=30m
case $group in
codec) pattern='^BenchmarkCodec(Put)?$' ran='BenchmarkCodec BenchmarkCodecPut' pkg=./pkg/remote/codec/ ;;
put) pattern='^BenchmarkPut$' ran=BenchmarkPut ;;
get) pattern='^Benchmark(Get|Health)$' ran='BenchmarkGet BenchmarkHealth' ;;
# Seeding 100,000 blocks takes minutes on LocalStack and longer on a service.
list) pattern='^BenchmarkList$' ran=BenchmarkList timeout=60m ;;
steady) pattern='^BenchmarkSteadyLoad$' ran=BenchmarkSteadyLoad count=1 benchtime=1x ;;
*) echo "bench.sh: unknown group $group" >&2; exit 2 ;;
esac

# dt passes a service need's variables to a go-json cell's go test only, so this exit-format cell
# reads LocalStack's endpoint from its own environment, defaulting to the address dt's
# localstack-https need checks.
LOCALSTACK_HTTPS_ENDPOINT=${LOCALSTACK_HTTPS_ENDPOINT:-https://localhost.localstack.cloud:4566}
export LOCALSTACK_HTTPS_ENDPOINT

mkdir -p "$out" || exit 2
file=$out/$group.txt
checked=
trap 'test -n "$checked" || rm -f "$file"' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM

# An explicit -timeout, as go test would otherwise stop a benchmark binary at 10 minutes.
go test -tags=integration -count=$count -benchtime=$benchtime -timeout=$timeout -run '^$' -bench "$pattern" "$pkg" > "$file" 2>&1
status=$?

if [ -n "${DITTOFS_TEST_S3_ENDPOINT:-}" ]; then
	patterns() {
		printf '%s\n' Signature= SignatureProvided
		for v in "${DITTOFS_TEST_S3_ACCESS_KEY_ID:-}" "${DITTOFS_TEST_S3_SECRET_ACCESS_KEY:-}" "${DITTOFS_TEST_S3_PLANT:-}"; do
			test -n "$v" || continue
			printf '%s\n' "$v"
			printf '%s\n' "$v" | sed 's/%/%25/g; s/+/%2B/g; s|/|%2F|g; s/=/%3D/g'
			printf '%s\n' "$v" | sed 's/%/%25/g; s/+/%2b/g; s|/|%2f|g; s/=/%3d/g'
		done
	}
	patterns | grep -qF -f - "$file"
	case $? in
	0) echo "bench.sh: a credential, a signature or the planted string is in $file, deleted unprinted" >&2; exit 1 ;;
	1) ;;
	*) echo "bench.sh: the grep of $file for credentials failed, so it is deleted unprinted" >&2; exit 2 ;;
	esac
fi
checked=1

cat "$file"
# A benchmark that skipped wrote no result line, and go test still passes.
test $status -ne 0 && exit $status
for b in $ran; do
	grep -q "^$b/" "$file" || { echo "bench.sh: $b of group $group ran no benchmark" >&2; exit 2; }
done
exit 0
