# SMB2 durable handles: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `durable`
area of `../../smb-record.sh`. It holds durable handles by both context versions, their reconnects,
replayed requests, and a create naming the app instance of another client's open. Only the frames
with a payload on the member's port 445 are kept. `reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- No persistent handle: Samba grants one only on a continuously available share, which the fixture's is not.
- The tests of which oplock or lease earns a durable handle are left out for their size (`open-oplock`, `open-lease`).

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
  For this area its share also has `kernel share modes = no` and `posix locking = no`, which
  `smb.conf(5)` requires for durable handles.
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

smbtorture reports 1 of this area's tests as failed against this server
(`smb2.durable-v2-open.app-instance`). The verdict is about Samba; the messages are its own all the
same.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> durable
cp <outdir>/durable/reference.pcap test/pcap-corpus/smb/durable/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/durable/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-durable-durable1-{request,reply}.hex` | 11 | 12 |
| `samba-durable-reconnect1-{request,reply}.hex` | 41 | 42 |
| `samba-durable-durable2-{request,reply}.hex` | 165 | 166 |
| `samba-durable-reconnect2-{request,reply}.hex` | 109 | 110 |
| `samba-durable-replay-{request,reply}.hex` | 410 | 411 |
| `samba-durable-appinstance-{request,reply}.hex` | 383 | 384 |
| `samba-durable-setinfo-position-{request,reply}.hex` | 131 | 132 |
