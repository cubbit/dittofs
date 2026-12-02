# NFSv4.0 and NFSv4.1 READDIR: knfsd reference

`reference.pcap` is the Linux kernel NFS server (knfsd) answering the Linux
kernel client over loopback, recorded by `../nfs-record.sh`'s `nfs4readdir`
area. Over each of NFSv4.0 and NFSv4.1 it holds two mounts of the export,
one `nordirplus` and one with the client's readdirplus default, and on each
an `ls -l` of `rd`, three files, as root, then of `rd-list`, three files in a
directory of mode `0744`, as `nobody` (uid 65534), who may read the directory
but not search it. So it holds `READDIR` with the client's plain attribute
request and with its readdirplus one, each answered with every entry's
attributes, and each answered for `nobody` with every entry carrying
`rdattr_error` `NFS4ERR_ACCESS` alone, with the mounts, `LOOKUP`s, `GETATTR`s
and `ACCESS` checks around them.
Only the frames `tshark` reads as RPC are kept. `reference.skel` is its
skeleton.

## Host

- A privileged `ubuntu:24.04` container on Docker Desktop, kernel
  `7.0.14-linuxkit`, server and client in the container, both over `127.0.0.1`.
  The area exports with `fsid=0`, so the client mounts `/` and walks no
  pseudo-root: a knfsd in a container names a mount it crosses from its
  host's root, which its `mountd` cannot match to the export.
- Host name `nfs-record`: it is the `AUTH_SYS` machine name in every
  credential and part of the client's owner and caller names, so it shapes
  the golden bytes; a recording on another host differs there.
- `nfs-kernel-server` and `nfs-common` from nfs-utils 2.6.4
  (`1:2.6.4-3ubuntu5.1`); `tshark` 4.2.2 in the container, 4.6.9 for the
  skeleton and the cuts.
- Exported filesystem: XFS on a 512 MiB loop image, `mkfs.xfs -m reflink=1`
  (xfsprogs 6.6.0), exported for the area with
  `exportfs -o rw,sync,no_subtree_check,no_root_squash,fsid=0 127.0.0.1:<dir>`.
- Client mount options: `vers=4.0` or `vers=4.1`, with and without
  `nordirplus`; `sec=sys`, so every credential is `AUTH_SYS` or `AUTH_NONE`.

## How it was produced

In the container, with `rpcbind -w`, `rpc.nfsd 8` and `rpc.mountd` started
and the `nfsd` filesystem mounted, since it runs no init:

```bash
NFS_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/nfs-record.sh <outdir> nfs4readdir
cp <outdir>/nfs4readdir/reference.pcap test/pcap-corpus/nfs4readdir/
tshark -r reference.pcap -T pdml | ../normalize.py --proto nfs > reference.skel
```

`nfs-record.sh` lists every command the area runs.

## Golden files

Cut into `internal/adapter/nfs/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/nfs4readdir/reference.pcap <frame> rpc <file>
```

| File | Frame | Framing |
| --- | --- | --- |
| `knfsd-nfs4-nfs40-readdir-call.hex` | 37 | `rpc` |
| `knfsd-nfs4-nfs40-readdir-reply.hex` | 38 | `rpc` |
| `knfsd-nfs4-nfs40-readdir-unsearchable-call.hex` | 53 | `rpc` |
| `knfsd-nfs4-nfs40-readdir-unsearchable-reply.hex` | 54 | `rpc` |
| `knfsd-nfs4-nfs40-readdirplus-call.hex` | 91 | `rpc` |
| `knfsd-nfs4-nfs40-readdirplus-reply.hex` | 92 | `rpc` |
| `knfsd-nfs4-nfs40-readdirplus-unsearchable-call.hex` | 101 | `rpc` |
| `knfsd-nfs4-nfs40-readdirplus-unsearchable-reply.hex` | 102 | `rpc` |
| `knfsd-nfs4-nfs41-readdir-call.hex` | 135 | `rpc` |
| `knfsd-nfs4-nfs41-readdir-reply.hex` | 136 | `rpc` |
| `knfsd-nfs4-nfs41-readdir-unsearchable-call.hex` | 151 | `rpc` |
| `knfsd-nfs4-nfs41-readdir-unsearchable-reply.hex` | 152 | `rpc` |
| `knfsd-nfs4-nfs41-readdirplus-call.hex` | 189 | `rpc` |
| `knfsd-nfs4-nfs41-readdirplus-reply.hex` | 190 | `rpc` |
| `knfsd-nfs4-nfs41-readdirplus-unsearchable-call.hex` | 199 | `rpc` |
| `knfsd-nfs4-nfs41-readdirplus-unsearchable-reply.hex` | 200 | `rpc` |
