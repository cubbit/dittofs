#!/usr/bin/env bash
# The one planted bug of the names tests that did not build, alone.
set -uo pipefail
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
ONLY="a waiting LOCK told" python3 ./zz-nm-mutants.py; rc=$?
echo "== mutants exit $rc"; exit $rc
