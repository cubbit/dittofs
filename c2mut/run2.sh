#!/bin/bash
export SLACK_DIR=/nonexistent
root=$PWD; o=$(mktemp -d); trap 'rm -rf "$o"' EXIT
python3 c2mut/mk.py "$root" "$o/m" || exit 2
key='^\s*--- FAIL|^ok|^FAIL|^panic|DATA RACE|INFO|build failed|_test\.go:[0-9]+: |\.go:[0-9]+:[0-9]+: '
echo "##### head -race"; go test -race -count=1 -v -run '^TestC2' ./pkg/syncer/pool/ 2>&1 | grep -hE "$key" | cut -c1-900 | head -30
echo "##### head x5"; go test -count=5 -run '^TestC2' ./pkg/syncer/pool/ 2>&1 | grep -hE "$key" | cut -c1-300 | head
echo "##### the PR's tests x30"; go test -count=30 -run 'Resumes|ReGets|CutAround|Paused|WireBytes|NotRetried|NoChunksHash' ./pkg/syncer/pool/ 2>&1 | grep -hE "$key" | cut -c1-300 | head
export o key; one() { b=$(basename $1 .json); go test -overlay=$1 -count=1 -run '^TestC2' ./pkg/syncer/pool/ >$o/$b.log 2>&1; echo "$b exit=$? $(grep -hE '^\s*--- FAIL|^panic|_test\.go:[0-9]+: ' $o/$b.log | grep -v INFO | head -2 | cut -c1-260 | paste -sd'|' -)"; }; export -f one
echo "##### breaks against my tests"; ls $o/m/w*.json | xargs -P 6 -I{} bash -c 'one {}' | sort
