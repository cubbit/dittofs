# SMB2 files opened, read and written: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `io` area of
`../../smb-record.sh`. It holds `CREATE` with its contexts, `READ`, `WRITE`, `FLUSH`, `CLOSE`, and
chains of them, related and unrelated. Only the frames with a payload on the member's port 445 are
kept. `reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- Samba's client sends `FLUSH` in a chain alone here; `durable/` holds one of its own.

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

smbtorture reports 2 of this area's tests as failed against this server (`smb2.create.blob`,
`smb2.create.open`). The verdict is about Samba; the messages are its own all the same.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> io
cp <outdir>/io/reference.pcap test/pcap-corpus/smb/io/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/io/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-io-create-{request,reply}.hex` | 15 | 16 |
| `samba-io-create-nofile-{request,reply}.hex` | 51 | 52 |
| `samba-io-write-{request,reply}.hex` | 17 | 18 |
| `samba-io-read-{request,reply}.hex` | 25 | 26 |
| `samba-io-read-eof-{request,reply}.hex` | 335 | 336 |
| `samba-io-flush-chain-{request,reply}.hex` | 500 | 501 |
| `samba-io-close-{request,reply}.hex` | 19 | 20 |
| `samba-io-chain-{request,reply}.hex` | 390 | 391 |
| `samba-io-create-sd-{request,reply}.hex` | 261 | 262 |
| `samba-io-create-contexts-{request,reply}.hex` | 65 | 66 |
| `samba-io-create-ea-{request,reply}.hex` | 231 | 232 |
| `samba-io-setinfo-times-{request,reply}.hex` | 235 | 236 |
