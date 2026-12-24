# SMB2 security descriptors: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `sd` area of
`../../smb-record.sh`. It holds security descriptors queried and set by `smbcacls` and smbtorture,
whose access checks open files under many of them. Only the frames with a payload on the member's
port 445 are kept. `reference.skel` is its skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- `smb2.acls.INHERITANCE` and `smb2.acls.SDFLAGSVSCHOWN` are left out for their size.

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
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> sd
cp <outdir>/sd/reference.pcap test/pcap-corpus/smb/sd/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/sd/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-sd-querysecurity-{request,reply}.hex` | 33 | 34 |
| `samba-sd-setsecurity-{request,reply}.hex` | 110 | 111 |
