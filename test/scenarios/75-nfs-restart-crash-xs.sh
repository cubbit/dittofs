#!/usr/bin/env bash
# What NFS wrote survives a restart and a crash. A file written over NFSv3 reads back after a
# clean restart, once the node reports ready. With S3 paused, a, a directory d, a renamed into
# d, and b are written over NFSv3; the server is killed, S3 resumes and the server starts: within
# 3 min, once NFSv4's grace period ends, b and d/a read back over NFSv4, and the root lists d but
# no longer a. The NFS steps of 10 and 73 that develop serves, which this runs until RFC 22 serves
# SMB. d/a is read over NFSv4: libnfs over NFSv3 mounts a URL's directory, and the node answers
# MNT3ERR_ACCES for a path that is no share's. libnfs has no rename tool, so the scenario builds
# one. setup's /test is owned by nobody, so no AUTH_SYS client may create a file in it (33): the
# files go in a share of the scenario's own, w, on /test's namespace and owned by tester, once
# the node serves it.

N="$(dfsctl share get test -o json | jq -r .spec.namespace)"
dfsctl share create w --path /w --namespace "$N" --owner tester --group tester --mode 0775 --flavor sys --client 0.0.0.0/0=read-write
dfsctl grant set w --user tester --access read-write
timeout 30 bash -c "until dfsctl share get w -o json | jq -e '.status.applied.nodes == .status.applied.of' >/dev/null; do sleep 0.5; done"
W='nfs://127.0.0.1/w'
O3='?version=3&uid=1000&gid=1000&nfsport=2049&mountport=2049'
O4='?version=4&uid=1000&gid=1000'
cat >/tmp/nfs-rename.c <<'EOF'
#include <stdio.h>
#include <sys/time.h>
#include <nfsc/libnfs.h>
int main(int argc, char **argv) {
    struct nfs_context *nfs = nfs_init_context();
    struct nfs_url *url = nfs_parse_url_dir(nfs, argv[1]);
    if (url == NULL || nfs_mount(nfs, url->server, url->path) != 0 || nfs_rename(nfs, argv[2], argv[3]) != 0) {
        fprintf(stderr, "nfs-rename: %s\n", nfs_get_error(nfs));
        return 1;
    }
    return 0;
}
EOF
tcc -o /usr/local/bin/nfs-rename /tmp/nfs-rename.c -lnfs
head -c 8M /dev/urandom >/tmp/u.bin
head -c 48M /dev/urandom >/tmp/a.bin
head -c 40M /dev/urandom >/tmp/b.bin

# A clean restart
nfs-cp /tmp/u.bin "$W/u.bin$O3"
dfs-server stop
dfs-server start
timeout 60 bash -c "until dfsctl status -o json | jq -e '.ready == \"ready\"' >/dev/null; do sleep 0.5; done"
nfs-cp "$W/u.bin$O3" /tmp/u.back

# A crash with S3 paused
s3 pause
timeout 120 nfs-cp /tmp/a.bin "$W/a.bin$O3"
nfs-io mkdir "$W/d$O3"
nfs-rename "$W$O3" /a.bin /d/a.bin
timeout 120 nfs-cp /tmp/b.bin "$W/b.bin$O3"
dfs-server kill
s3 resume
dfs-server start
for _ in $(seq 1 180); do nfs-cat "$W/b.bin$O4" >/tmp/b.back 2>/tmp/b.err && break; sleep 1; done
nfs-cp "$W/d/a.bin$O4" /tmp/a.back
nfs-ls "$W$O3" | tee /tmp/root.ls

# Outcomes first, then the checks
cat /tmp/b.err
cmp /tmp/u.back /tmp/u.bin
cmp /tmp/b.back /tmp/b.bin
cmp /tmp/a.back /tmp/a.bin
grep -qw d /tmp/root.ls
test "$(grep -cw a.bin /tmp/root.ls)" -eq 0
