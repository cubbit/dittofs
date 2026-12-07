#!/usr/bin/env bash
# Who may mount a share with default permission none, over NFSv3 and NFSv4. RFC 7 §7.4 (draft):
# Authorize evaluates the share grant on every call, "not only at mount or tree connect", and "Root
# takes the identity, and is authorised against the grant like every other call". An identity with
# no grant is therefore refused at mount, on every protocol. On setup's /test only tester has a
# grant; a mount at boot runs as root, which root squash makes nobody, and neither has one.
# NFSv4.1, which kernel mounts use, is out of libnfs's reach (5.0.2 sends minor version 0 only).
# The share stays empty: its top is owned by nobody, and a caller over AUTH_SYS is never the
# share's admin, so no client here may create a file in it. So a listing's outcome is read from
# its output and its exit status, not from a file it shows.

for v in 3 4; do for u in 0 65534 1000; do nfs-ls "nfs://127.0.0.1/test?version=$v&uid=$u&gid=$u&nfsport=2049&mountport=2049" >/tmp/v$v-$u.out 2>&1 || echo "nfs-ls exited $?" >>/tmp/v$v-$u.out; done; done

# Outcomes first, then the checks: tester lists the share over both versions; root and nobody are
# refused at mount, over both
for f in /tmp/v*.out; do echo "== $f: $(tr '\n' ' ' <"$f")"; done
test -z "$(grep 'nfs-ls exited' /tmp/v3-1000.out)"
test -z "$(grep 'nfs-ls exited' /tmp/v4-1000.out)"
grep -q 'Failed to mount' /tmp/v4-0.out
grep -q 'Failed to mount' /tmp/v4-65534.out
grep -q 'Failed to mount' /tmp/v3-0.out
grep -q 'Failed to mount' /tmp/v3-65534.out
