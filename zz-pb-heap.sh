#!/usr/bin/env bash
# Who holds the heap the pipelines' allocation gate ends with, and whether it goes when the runs are fewer.
set -uo pipefail
D=$(mktemp -d); C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}"
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
P=./internal/adapter/smb
go test -c -o $D/smb.test $P || exit 1
cd $P
mkdir $D/art
GODEBUG= $D/smb.test -test.run '^TestPipelineAllocs$' -test.v -test.timeout=2m -test.artifacts -test.outputdir $D/art 2>&1 | tail -15
H=$(find $D/art -type f -name '*heap*' | head -1); find $D/art -type f
echo "== inuse, by function"; go tool pprof -top -inuse_space -nodecount=25 $D/smb.test "$H" 2>/dev/null | head -34
echo "== inuse, cumulative"; go tool pprof -top -cum -inuse_space -nodecount=45 $D/smb.test "$H" 2>/dev/null | head -54
echo "== traces of the largest"; go tool pprof -traces -inuse_space $D/smb.test "$H" 2>/dev/null | head -120
echo "== exit 0"
