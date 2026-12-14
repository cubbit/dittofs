#!/bin/sh
# run.sh CMD...: runs CMD, a dt run of remote-service or remote-bench, against the production
# service the DITTOFS_TEST_S3_* variables name, in a bucket of the run's own. It creates the bucket
# through test/remote/s3run, sets DITTOFS_TEST_S3_BUCKET to it and DITTOFS_TEST_S3_LEDGER to a
# private file where the bucket and each bucket the tests make is recorded before it is made, and
# on every exit, a failure or a signal among them, removes each recorded bucket with every object
# in it. It reaches no other bucket, and the tests list none while the ledger is set. The keys
# come from the source DITTOFS_TEST_S3_PROFILE names, or the key variables, and are loaded into
# each process that uses them, never into the environment, a command line or a file.
set -u
umask 077

dir=$(mktemp -d) || exit 2
s3run=$dir/s3run
ledger=$dir/ledger
go build -o "$s3run" ./test/remote/s3run || { rm -rf "$dir"; exit 2; }
# Removal runs whatever ends the run; the ledger is kept, naming what is left, if it fails.
trap '"$s3run" remove "$ledger" && rm -rf "$dir" || echo "run.sh: buckets kept, listed in $ledger" >&2' EXIT
trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM

bucket=$("$s3run" create "$ledger") || exit 2
echo "run.sh: running in bucket $bucket" >&2
DITTOFS_TEST_S3_BUCKET=$bucket DITTOFS_TEST_S3_LEDGER=$ledger "$@"
exit $?
