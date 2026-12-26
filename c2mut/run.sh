#!/bin/bash
export SLACK_DIR=/nonexistent
root=$PWD; o=$(mktemp -d); export o root; trap 'rm -rf "$o"' EXIT; echo "cpus $(nproc) $(go version)"
python3 c2mut/mk.py "$root" "$o/m" || exit 2
echo "##### vet"; go vet ./pkg/syncer/... ./pkg/engine/ 2>&1 | head -20; echo "gofmt: $(gofmt -l pkg/syncer pkg/engine/fetch.go pkg/engine/fetch_test.go)"
say() { { flock 9; cat; } 9>$o/lock; }
full() { n=$1; shift; s=$SECONDS; go test -count=1 -timeout 40m "$@" >$o/f-$n 2>&1; { echo "##### $n exit=$? ($((SECONDS-s)) s)"; grep -hE '^\s*--- FAIL|^ok|^FAIL|^panic|DATA RACE|INFO|build failed|_test\.go:[0-9]+: |\.go:[0-9]+:[0-9]+: ' $o/f-$n | cut -c1-600 | head -40; } | say; }
one() { b=$1; s=$SECONDS; if go test -overlay=$o/m/$b.json -count=1 -timeout 20m -skip '^TestC2' ./pkg/syncer/... >$o/$b.1 2>&1; then e="SURVIVED"; else e=KILLED; fi
	go test -overlay=$o/m/$b.json -count=1 -timeout 20m -run '^TestC2' ./pkg/syncer/pool/ >$o/$b.2 2>&1; c=$?
	{ echo "$e $b ($((SECONDS-s)) s) by $(grep -hE '^\s*--- FAIL|^panic|build failed|\.go:[0-9]+:[0-9]+: ' $o/$b.1 | sed 's/ (.*//;s/^ *--- FAIL: //' | head -6 | cut -c1-150 | paste -sd'|' -) ; my tests exit=$c"; } | say; }
export -f say full one
{ echo 'full mine -race -v -run ^TestC2 ./pkg/syncer/pool/'; echo 'full syncer -race -skip ^TestC2 ./pkg/syncer/... ./pkg/remote/...'; echo 'full engine -race ./pkg/engine/'; echo 'full resume-x30 -run Resume|ReGets|CutAround|Paused|WireBytes|NotRetried|NoChunksHash -count=30 ./pkg/syncer/pool/'; for f in $o/m/w*.json; do echo "one $(basename $f .json)"; done; } > $o/list
while read -r l; do printf '%s\0' "$l"; done < $o/list | xargs -0 -P 5 -I{} bash -c 'set -f; read -ra a <<< "$1"; "${a[@]}"' _ {}
