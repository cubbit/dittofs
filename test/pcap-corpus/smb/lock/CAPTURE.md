# SMB2 locks and change notification: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `lock` area
of `../../smb-record.sh`. It holds `LOCK` granted, refused and waited for, `CHANGE_NOTIFY` answered
and cancelled, and `CANCEL`. Only the frames with a payload on the member's port 445 are kept.
`reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- `smb2.notify.mask`, `smb2.notify.tree`, `smb2.notify.overflow` and `smb2.lock.zerobytelength` are left out for their size, so no notification of an overflow is recorded.

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

smbtorture reports 1 of this area's tests as failed against this server (`smb2.notify.dir`). The
verdict is about Samba; the messages are its own all the same.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> lock
cp <outdir>/lock/reference.pcap test/pcap-corpus/smb/lock/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/lock/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-lock-lock-{request,reply}.hex` | 25 | 26 |
| `samba-lock-lock-list-refused-{request,reply}.hex` | 51 | 52 |
| `samba-lock-lock-conflict-{request,reply}.hex` | 157 | 158 |
| `samba-lock-lock-waited-{request,reply}.hex` | 247 | 251 |
| `samba-lock-lock-pending-{request,reply}.hex` | 298 | 299 |
| `samba-lock-cancel-request.hex` | 300 | none |
| `samba-lock-notify-{request,reply}.hex` | 496 | 502 |
| `samba-lock-notify-cancelled-{request,reply}.hex` | 586 | 588 |
| `samba-lock-notify-entries-{request,reply}.hex` | 617 | 618 |

The `lock-list-refused` and `notify-entries` files were cut without `tshark`, by reading each frame's
TCP payload out of `reference.pcap` and dropping its 4-byte Direct TCP header; the same reading of
frames 25, 26, 496 and 502 gives the bytes `cut-golden.sh` wrote. The first is a list of two elements,
the second a reply of four entries, each 36 bytes from the last: a multiple of 4 and not of 8.
