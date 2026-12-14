#!/usr/bin/env bash
# Truncation over NFSv3: a 10 MiB file cut to 5 MiB and grown back to 10 reads as its first
# 5 MiB, then zeros; three files with the same 8 MiB, two cut to 3000000 bytes and one to
# 6000000, each read back as its head; a 64 MiB file cut to 16 MiB reads back as its first
# 16 MiB. The NFS half of 24, 25 and 46, which this runs until RFC 22 serves SMB. The default
# build has no offload, so the bucket is not read: whether a GC frees a cut tail there waits for
# a build with offload. setup's /test is owned by nobody, so no AUTH_SYS client may create a file
# in it (33): the files go in a share of the scenario's own, w, on /test's namespace and owned by
# tester, once the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
mkdir /tmp/back
head -c 10M /dev/urandom >/tmp/f
(head -c 5M /tmp/f && head -c 5M /dev/zero) >/tmp/f-want
head -c 8M /dev/urandom >/tmp/a.bin
cp /tmp/a.bin /tmp/b.bin
cp /tmp/a.bin /tmp/c.bin
head -c 3000000 /tmp/a.bin >/tmp/ab-want
head -c 6000000 /tmp/a.bin >/tmp/c-want
head -c 64M /dev/urandom >/tmp/big.bin
head -c 16M /tmp/big.bin >/tmp/big-want

# f cut and grown back
nfs-cp /tmp/f "$W/f$O3"
nfs-truncate "$W/f$O3" 5242880
nfs-truncate "$W/f$O3" 10485760
nfs-cp "$W/f$O3" /tmp/back/f

# Three files with the same content, cut; b's cut is tried again for up to 10 s
for F in a.bin b.bin c.bin; do nfs-cp "/tmp/$F" "$W/$F$O3"; done
nfs-truncate "$W/a.bin$O3" 3000000
for _ in $(seq 1 10); do nfs-truncate "$W/b.bin$O3" 3000000 && break; sleep 1; done
nfs-truncate "$W/c.bin$O3" 6000000
for F in a.bin b.bin c.bin; do nfs-cp "$W/$F$O3" "/tmp/back/$F"; done

# The large file cut to a quarter
nfs-cp /tmp/big.bin "$W/big.bin$O3"
nfs-truncate "$W/big.bin$O3" 16777216
nfs-ls "$W$O3" | tee /tmp/ls
nfs-cp "$W/big.bin$O3" /tmp/back/big.bin

# The checks: each listed at its cut size, and each read back as its head, f with its zeros
stat -c '%n %s' /tmp/back/*
test "$(awk '$NF == "f" {print $5}' /tmp/ls)" -eq 10485760
test "$(awk '$NF == "a.bin" {print $5}' /tmp/ls)" -eq 3000000
test "$(awk '$NF == "b.bin" {print $5}' /tmp/ls)" -eq 3000000
test "$(awk '$NF == "c.bin" {print $5}' /tmp/ls)" -eq 6000000
test "$(awk '$NF == "big.bin" {print $5}' /tmp/ls)" -eq 16777216
cmp /tmp/back/f /tmp/f-want
cmp /tmp/back/a.bin /tmp/ab-want
cmp /tmp/back/b.bin /tmp/ab-want
cmp /tmp/back/c.bin /tmp/c-want
cmp /tmp/back/big.bin /tmp/big-want
