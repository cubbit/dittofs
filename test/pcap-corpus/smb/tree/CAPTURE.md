# SMB2 tree connects and named pipes: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `tree` area
of `../../smb-record.sh`. It holds `TREE_CONNECT` to the share, to `IPC$` and to a share that does
not exist, `TREE_DISCONNECT`, and `srvsvc`, `wkssvc` and `lsarpc` calls over `IPC$`. Only the frames
with a payload on the member's port 445 are kept. `reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-56-generic`, `tshark` 4.6.4.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> tree
cp <outdir>/tree/reference.pcap test/pcap-corpus/smb/tree/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/tree/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-tree-treeconnect-{request,reply}.hex` | 13 | 14 |
| `samba-tree-treeconnect-ipc-{request,reply}.hex` | 7 | 8 |
| `samba-tree-treeconnect-noshare-{request,reply}.hex` | 33 | 34 |
| `samba-tree-treedisconnect-{request,reply}.hex` | 11 | 12 |
| `samba-tree-pipetransceive-{request,reply}.hex` | 47 | 49 |
| `samba-tree-enumshares-{request,reply}.hex` | 50 | 52 |
| `samba-tree-srvinfo-{request,reply}.hex` | 69 | 70 |
| `samba-tree-enumshares-rpc-{request,reply}.hex` | 76 | 77 |
| `samba-tree-shareinfo1-{request,reply}.hex` | 83 | 84 |
| `samba-tree-shareinfo2-{request,reply}.hex` | 85 | 86 |
| `samba-tree-shareinfo501-{request,reply}.hex` | 87 | 88 |
| `samba-tree-shareinfo1005-{request,reply}.hex` | 89 | 90 |
| `samba-tree-srvinfo100-{request,reply}.hex` | 111 | 112 |
| `samba-tree-enumshares0-{request,reply}.hex` | 117 | 118 |
| `samba-tree-enumshares501-{request,reply}.hex` | 119 | 120 |
| `samba-tree-shareinfo0-{request,reply}.hex` | 125 | 126 |
| `samba-tree-wkstainfo100-{request,reply}.hex` | 147 | 148 |
| `samba-tree-wkstainfo101-{request,reply}.hex` | 149 | 150 |
| `samba-tree-openpolicy-{request,reply}.hex` | 189 | 190 |
| `samba-tree-lookupsids-{request,reply}.hex` | 191 | 192 |
| `samba-tree-closepolicy-{request,reply}.hex` | 193 | 194 |

`enumshares` is `smbclient -L`'s, at level 1, and `enumshares-rpc` `rpcclient`'s, at level 2. The other
numbers in a name are the level asked. `rpcclient` prints "unsupported info level" for `srvinfo100`,
`enumshares0`, `enumshares501` and `shareinfo0`: it can't show them, but it sends them, and the server
answers. Not recorded: `OpenPolicy2`, `OpenPolicy3`, `LookupSids2` and `LookupNames3` of `lsarpc`,
which neither client asked.
