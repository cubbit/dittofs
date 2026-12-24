# SMB2 listings and file information: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `info` area
of `../../smb-record.sh`. It holds `QUERY_DIRECTORY`, `QUERY_INFO` of a file and of the filesystem,
and `SET_INFO`: attributes, a rename, a hard link, a delete, and named streams. Only the frames with
a payload on the member's port 445 are kept. `reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- Tests that list more than a few hundred names are left out for their size (`smb2.dir.find`, `smb2.dir.fixed`, `smb2.dir.file-index`, `smb2.dir.1kfiles_rename`).

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

smbtorture reports 11 of this area's tests as failed against this server (`smb2.dir.one`,
`smb2.ea.acl_xattr`, `smb2.fileid.fileid`, `smb2.getinfo.complex`, `smb2.getinfo.fsinfo`,
`smb2.getinfo.qfs_buffercheck`, `smb2.setinfo`, `smb2.streams.dir`, `smb2.streams.io`,
`smb2.streams.names`, `smb2.streams.rename`). The verdict is about Samba; the messages are its own
all the same.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> info
cp <outdir>/info/reference.pcap test/pcap-corpus/smb/info/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/info/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-info-querydirectory-{request,reply}.hex` | 59 | 60 |
| `samba-info-querydirectory-end-{request,reply}.hex` | 61 | 62 |
| `samba-info-queryinfo-file-{request,reply}.hex` | 29 | 30 |
| `samba-info-queryinfo-filesystem-{request,reply}.hex` | 211 | 212 |
| `samba-info-queryinfo-streams-{request,reply}.hex` | 35 | 36 |
| `samba-info-setinfo-rename-{request,reply}.hex` | 127 | 128 |
| `samba-info-setinfo-disposition-{request,reply}.hex` | 165 | 166 |
| `samba-info-setinfo-basic-{request,reply}.hex` | 79 | 80 |
| `samba-info-setinfo-link-{request,reply}.hex` | 121 | 122 |
| `samba-info-queryinfo-standard-{request,reply}.hex` | 309 | 310 |
| `samba-info-queryinfo-internal-{request,reply}.hex` | 361 | 362 |
| `samba-info-queryinfo-ea-{request,reply}.hex` | 381 | 382 |
| `samba-info-queryinfo-access-{request,reply}.hex` | 393 | 394 |
| `samba-info-queryinfo-mode-{request,reply}.hex` | 405 | 406 |
| `samba-info-queryinfo-alignment-{request,reply}.hex` | 417 | 418 |
| `samba-info-queryinfo-all-{request,reply}.hex` | 429 | 430 |
| `samba-info-queryinfo-compression-{request,reply}.hex` | 817 | 818 |
| `samba-info-queryinfo-networkopen-{request,reply}.hex` | 853 | 854 |
| `samba-info-queryinfo-attributetag-{request,reply}.hex` | 969 | 970 |
| `samba-info-queryinfo-fsvolume-{request,reply}.hex` | 53 | 54 |
| `samba-info-queryinfo-fssize-{request,reply}.hex` | 67 | 68 |
| `samba-info-queryinfo-fsdevice-{request,reply}.hex` | 209 | 210 |
| `samba-info-querydirectory-names-{request,reply}.hex` | 1521 | 1522 |
