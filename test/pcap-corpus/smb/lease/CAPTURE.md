# SMB2 leases and oplocks: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `lease` area
of `../../smb-record.sh`. It holds leases by both context versions, oplocks, their `OPLOCK_BREAK`
notifications, and the client's acknowledgements. Only the frames with a payload on the member's
port 445 are kept. `reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- `smb2.lease.break` is left out for its size; the breaks here come from the other tests.

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

smbtorture reports 4 of this area's tests as failed against this server (`smb2.dirlease.v2_request`,
`smb2.dirlease.v2_request_parent`, `smb2.lease.request`, `smb2.lease.unlink`). The verdict is about
Samba; the messages are its own all the same.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> lease
cp <outdir>/lease/reference.pcap test/pcap-corpus/smb/lease/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/lease/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-lease-create-lease1-{request,reply}.hex` | 15 | 16 |
| `samba-lease-create-lease2-{request,reply}.hex` | 155 | 156 |
| `samba-lease-create-oplock-{request,reply}.hex` | 488 | 489 |
| `samba-lease-leasebreak-{request,reply}.hex` | 90 | 91 |
| `samba-lease-oplockbreak-{request,reply}.hex` | 492 | 493 |
| `samba-lease-leasebreak-notification.hex` | | 84 |
| `samba-lease-leasebreak-v2-notification.hex` | | 406 |
| `samba-lease-oplockbreak-notification.hex` | | 491 |
