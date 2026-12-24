# SMB2 session setup: Samba reference

`reference.pcap` is a Samba member server answering Samba's own client, recorded by the `session`
area of `../../smb-record.sh`. It holds `NEGOTIATE` at each dialect from 2.1 to 3.1.1 and from an
SMB1 client, `SESSION_SETUP`, `LOGOFF` and `ECHO`: NTLM, Kerberos, a wrong password, no user, a
reauthentication, a reconnect that names the previous session, and a second connection bound to a
session. Only the frames with a payload on the member's port 445 are kept. `reference.skel` is its
skeleton.

Every request is signed and none is encrypted, but for `NEGOTIATE`, `ECHO` and the
`SESSION_SETUP` of a session with no key yet, which Samba's client does not sign.

**Gaps:**

- The SMB1 client's `NEGOTIATE` and its reply, frames 93 and 94, are cut as
  `multi-protocol-negotiate-*.hex`, outside the area's `samba-session-*` files, as the first is no
  SMB2 message.
- The anonymous session's 2 requests are unsigned: it has no key.

## Servers and client

- Server: Samba `4.17.12-Debian`, the member server of `test/fsfuzz/fixture/smb`, joined to the
  domain controller of `test/integration/ad-dc` (realm `DITTOFS.AD`, domain `DITTOFS`).
- Client: `smbclient`, `rpcclient`, `smbcacls` and `smbtorture` 4.22.6, from
  `quay.io/samba.org/samba-toolbox:v0.8`, signing required.
- Credentials: the fixture's own, committed in `test/fsfuzz/fixture/smb/fixture.go`: `alice`, and
  `Administrator` where a test needs one. The domain was made for the recording and is gone.
- `cifs.keytab` holds the member's `cifs/ref.dittofs.ad` keys in that domain, so a test can decrypt
  the ticket in the captured Kerberos `SESSION_SETUP`. It protects nothing but this capture.
- Host: kernel `7.0.0-48-generic`, `tshark` 4.6.4.

## How it was produced

```bash
sudo SMB_RECORD_THROWAWAY_HOST=1 test/pcap-corpus/smb-record.sh <outdir> session
cp <outdir>/session/reference.pcap test/pcap-corpus/smb/session/
cp <outdir>/session/cifs.keytab test/pcap-corpus/smb/session/
tshark -r reference.pcap -T pdml | ../../normalize.py --proto smb2 > reference.skel
```

`smb-record.sh` lists every command and test the area runs.

## Golden files

Cut into `internal/adapter/smb/wire/testdata/golden/` with

```bash
test/pcap-corpus/cut-golden.sh test/pcap-corpus/smb/session/reference.pcap <frame> smb2 <file>
```

| File | Request | Reply |
| --- | --- | --- |
| `samba-session-negotiate210-{request,reply}.hex` | 1 | 2 |
| `samba-session-negotiate300-{request,reply}.hex` | 25 | 26 |
| `samba-session-negotiate302-{request,reply}.hex` | 49 | 50 |
| `samba-session-negotiate311-{request,reply}.hex` | 73 | 74 |
| `samba-session-setup-ntlmnegotiate-{request,reply}.hex` | 3 | 4 |
| `samba-session-setup-ntlmauthenticate-{request,reply}.hex` | 5 | 6 |
| `samba-session-setup-kerberos-{request,reply}.hex` | 113 | 114 |
| `samba-session-setup-wrongpassword-{request,reply}.hex` | 129 | 130 |
| `samba-session-setup-previous-{request,reply}.hex` | 157 | 158 |
| `samba-session-setup-bind-{request,reply}.hex` | 223 | 224 |
| `samba-session-logoff-{request,reply}.hex` | 21 | 22 |
| `samba-session-echo-{request,reply}.hex` | 19 | 20 |
