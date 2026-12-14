#!/usr/bin/env bash
# Several shares, over NFSv3. Shares a and b on /test's namespace each get a file of their own
# and the same shared.bin; a's two are deleted and b's still read back whole. Shares export and
# cubbit, each on a store, bucket and namespace of its own, get the same d.bin, and each reads
# it back. The NFS half of 50 and 51, which this runs until RFC 22 serves SMB. The default build
# has no offload, so the buckets are not read: what GC keeps or frees there waits for a build
# with offload.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
for S in a b; do dfsctl share create "$S" --path "/$S" --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write; dfsctl grant set "$S" --user tester --access read-write; done
for B in export cubbit; do rclone mkdir "s3:$B"; S="$(dfs-store "$B")"; NB="$(dfsctl namespace create --store "$S" --setting "remote.prefix=$B/" --encrypts=false -o json | jq -er .id)"; dfsctl share create "$B" --path "/$B" --namespace "$NB" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write; dfsctl grant set "$B" --user tester --access read-write; done
for S in a b export cubbit; do timeout 30 bash -c "until dfsctl share get $S -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"; done
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
mkdir /tmp/a /tmp/b /tmp/back /tmp/back-export /tmp/back-cubbit
head -c 8M /dev/urandom >/tmp/a/only.bin
head -c 8M /dev/urandom >/tmp/b/only.bin
head -c 8M /dev/urandom >/tmp/a/shared.bin
cp /tmp/a/shared.bin /tmp/b/shared.bin
(cd /tmp/b && sha256sum only.bin shared.bin >/tmp/b.sha256)
head -c 4M /dev/urandom >/tmp/d.bin
(cd /tmp && sha256sum d.bin >/tmp/d.sha256)

# a and b on one namespace: written, a's deleted, b's read back
for S in a b; do for F in only.bin shared.bin; do nfs-cp "/tmp/$S/$F" "nfs://127.0.0.1/$S/$F$O3"; done; done
for F in only.bin shared.bin; do nfs-io unlink "nfs://127.0.0.1/a/$F$O3"; done
nfs-ls "nfs://127.0.0.1/a$O3" | tee /tmp/a.ls
for F in only.bin shared.bin; do nfs-cp "nfs://127.0.0.1/b/$F$O3" "/tmp/back/$F"; done

# export and cubbit on stores of their own: the same file on both, read back from each
for B in export cubbit; do nfs-cp /tmp/d.bin "nfs://127.0.0.1/$B/d.bin$O3"; done
for B in export cubbit; do nfs-cp "nfs://127.0.0.1/$B/d.bin$O3" "/tmp/back-$B/d.bin"; done

# The checks
test "$(grep -c '\.bin' /tmp/a.ls)" -eq 0
(cd /tmp/back && sha256sum -c /tmp/b.sha256)
(cd /tmp/back-export && sha256sum -c /tmp/d.sha256)
(cd /tmp/back-cubbit && sha256sum -c /tmp/d.sha256)
