# SMB2 control codes: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `ioctl` area
of `../../smb-record.sh`. It holds `IOCTL`: `FSCTL_VALIDATE_NEGOTIATE_INFO`,
`FSCTL_QUERY_NETWORK_INTERFACE_INFO`, `FSCTL_SRV_REQUEST_RESUME_KEY`, `FSCTL_SRV_COPYCHUNK` and its
write form, `FSCTL_SET_SPARSE`, `FSCTL_SET_ZERO_DATA`, `FSCTL_QUERY_ALLOCATED_RANGES` and
`FSCTL_SRV_ENUMERATE_SNAPSHOTS`. Only the frames with a payload on the member's port 445 are kept.
`reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- No reparse point, DFS referral or trim is recorded.

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> ioctl
cp <outdir>/ioctl/reference.pcap test/pcap-corpus/smb/ioctl/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/ioctl/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-ioctl-validatenegotiate-{request,reply}.hex` | 428 | 429 |
| `samba-ioctl-networkinterfaces-{request,reply}.hex` | 400 | 401 |
| `samba-ioctl-resumekey-{request,reply}.hex` | 33 | 34 |
| `samba-ioctl-copychunk-{request,reply}.hex` | 77 | 78 |
| `samba-ioctl-copychunk-write-{request,reply}.hex` | 200 | 201 |
| `samba-ioctl-setsparse-{request,reply}.hex` | 224 | 225 |
| `samba-ioctl-setzerodata-{request,reply}.hex` | 322 | 323 |
| `samba-ioctl-allocatedranges-{request,reply}.hex` | 284 | 285 |
| `samba-ioctl-snapshots-{request,reply}.hex` | 15 | 16 |
