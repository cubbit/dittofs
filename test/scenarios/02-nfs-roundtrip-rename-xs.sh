#!/usr/bin/env bash
# NFS alone, over NFSv3 and then NFSv4: a directory made, four random files of 1 to 33 MiB
# written, listed and read back byte for byte, the directory and a file renamed in the share's
# root, then all of it removed. The NFS half of 00 and 01, which this runs until RFC 22 serves SMB.
# setup's /test is owned by nobody, so no AUTH_SYS client may create a file in it (33): the
# scenario writes in its own share, w, on /test's namespace and owned by tester, once the node
# serves it. libnfs has no rename tool, so the scenario builds one.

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

mkdir /tmp/src /tmp/back3 /tmp/back4
head -c 1M /dev/urandom >/tmp/src/f1MiB.bin
head -c 4M /dev/urandom >/tmp/src/f4MiB.bin
head -c 16M /dev/urandom >/tmp/src/f16MiB.bin
head -c 33M /dev/urandom >/tmp/src/f33MiB.bin
(cd /tmp/src && sha256sum *.bin >/tmp/src.sha256)

# NFSv3: the directory and the files made, listed and read back, both renamed, then removed
nfs-io mkdir "$W/run$O3"
for F in f1MiB.bin f4MiB.bin f16MiB.bin f33MiB.bin; do nfs-cp "/tmp/src/$F" "$W/$F$O3"; done
nfs-ls "$W$O3" | tee /tmp/v3-made.ls
for F in f1MiB.bin f4MiB.bin f16MiB.bin f33MiB.bin; do nfs-cp "$W/$F$O3" "/tmp/back3/$F"; done
nfs-rename "$W$O3" /run /named
nfs-rename "$W$O3" /f1MiB.bin /g1MiB.bin
nfs-ls "$W$O3" | tee /tmp/v3-renamed.ls
nfs-cp "$W/g1MiB.bin$O3" /tmp/back3/g1MiB.bin
nfs-io rmdir "$W/named$O3"
for F in g1MiB.bin f4MiB.bin f16MiB.bin f33MiB.bin; do nfs-io unlink "$W/$F$O3"; done
nfs-ls "$W$O3" | tee /tmp/v3-removed.ls

# NFSv4: the same
nfs-io mkdir "$W/run$O4"
for F in f1MiB.bin f4MiB.bin f16MiB.bin f33MiB.bin; do nfs-cp "/tmp/src/$F" "$W/$F$O4"; done
nfs-ls "$W$O4" | tee /tmp/v4-made.ls
for F in f1MiB.bin f4MiB.bin f16MiB.bin f33MiB.bin; do nfs-cp "$W/$F$O4" "/tmp/back4/$F"; done
nfs-rename "$W$O4" /run /named
nfs-rename "$W$O4" /f1MiB.bin /g1MiB.bin
nfs-ls "$W$O4" | tee /tmp/v4-renamed.ls
nfs-cp "$W/g1MiB.bin$O4" /tmp/back4/g1MiB.bin
nfs-io rmdir "$W/named$O4"
for F in g1MiB.bin f4MiB.bin f16MiB.bin f33MiB.bin; do nfs-io unlink "$W/$F$O4"; done
nfs-ls "$W$O4" | tee /tmp/v4-removed.ls

# The checks, per version: the listing shows the directory and the four files, they read back
# byte for byte, the new names stand in place of the old, and nothing is left once removed
grep -qw run /tmp/v3-made.ls
test "$(grep -c 'f[0-9]*MiB\.bin' /tmp/v3-made.ls)" -eq 4
(cd /tmp/back3 && sha256sum -c --quiet /tmp/src.sha256)
cmp /tmp/back3/g1MiB.bin /tmp/src/f1MiB.bin
grep -qw named /tmp/v3-renamed.ls
grep -qw g1MiB.bin /tmp/v3-renamed.ls
test "$(grep -cwE 'run|f1MiB\.bin' /tmp/v3-renamed.ls)" -eq 0
test "$(grep -cE 'named|MiB\.bin' /tmp/v3-removed.ls)" -eq 0
grep -qw run /tmp/v4-made.ls
test "$(grep -c 'f[0-9]*MiB\.bin' /tmp/v4-made.ls)" -eq 4
(cd /tmp/back4 && sha256sum -c --quiet /tmp/src.sha256)
cmp /tmp/back4/g1MiB.bin /tmp/src/f1MiB.bin
grep -qw named /tmp/v4-renamed.ls
grep -qw g1MiB.bin /tmp/v4-renamed.ls
test "$(grep -cwE 'run|f1MiB\.bin' /tmp/v4-renamed.ls)" -eq 0
test "$(grep -cE 'named|MiB\.bin' /tmp/v4-removed.ls)" -eq 0
