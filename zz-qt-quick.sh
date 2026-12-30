#!/usr/bin/env bash
# The short check of the quotas: generate, format, vet and the packages' own tests; the files changed come back as base64.
set -uo pipefail
D=$(mktemp -d); rc=0
C=$(go env GOCACHE); export GOCACHE="$C-job-${SLURM_JOB_ID:-$$}" # a hard-linked copy, dropped at the end, so the run adds nothing to the disk
trap 'rm -rf "$D" "$GOCACHE"' EXIT; trap 'exit 143' TERM INT
cp -al "$C" "$GOCACHE" || exit 1
gens() { cat internal/adapter/smb/ops/*gen.go internal/adapter/smb/ops/ioctl/*gen.go internal/adapter/smb/wire/*gen.go 2>/dev/null | cksum; }
stale=0; was=$(gens)
go generate ./internal/adapter/smb/ops/ ./internal/adapter/smb/wire/ || { echo "GENERATE FAILED"; exit 1; }
[ "$was" = "$(gens)" ] || stale=1 # a committed codec the generator writes otherwise
echo "== codec exit $stale"
gofmt -s -w internal/adapter/smb internal/adapter/translate internal/vfs pkg/vfs
echo "== FILES"; { cat zz-files; printf "%s\n" internal/adapter/smb/ops/codec_gen.go internal/adapter/smb/wire/codec_gen.go; } | sort -u > $D/files
tar czf - -T $D/files | base64 -w 200; echo "== ENDFILES"
rc=0
go vet ./internal/adapter/smb/... ./internal/adapter/translate/ ./internal/vfs/ ./pkg/vfs/...; echo "== vet exit $?"
go test -count=1 ./internal/adapter/smb/ops/ ./internal/adapter/smb/protocol/ ./internal/adapter/smb/wire/ ./internal/adapter/translate/ ./internal/vfs/ 2>&1 | tail -150 | cut -c1-700; echo "== test exit ${PIPESTATUS[0]}"
