#!/usr/bin/env bash
# The two planted bugs that opened only one of the gates, alone.
set -uo pipefail
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
ONLY="a write judged|a rename judged" python3 ./zz-ow-mutants.py; rc=$?
echo "== mutants exit $rc"; exit $rc
