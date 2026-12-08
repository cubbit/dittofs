# The wire scripts: knfsd references

Each `<script>.reference.pcap` is one wire script of
`internal/adapter/adaptertest/nfswire` run against the Linux kernel NFS server
(knfsd), recorded by `../nfs-wire.sh record`, and `<script>.reference.skel` is
its skeleton. `nfs-wire.sh diff` compares a candidate's run of the same script
against them, leaving `<script>.reference.skel` and `<script>.candidate.skel` in
its `--out`.

## Host

- Kernel `7.0.0-44-generic` (Ubuntu 26.04.1 LTS), host name `ditto0926`.
- `nfs-kernel-server` and `nfs-common` from nfs-utils 2.8.5; `tshark` 4.6.4.
- The server on the host at `10.51.0.1`, on a bridge; the script runs from a
  client network namespace at `10.51.0.2`, and only that host's packets are
  captured.
- Exported filesystem: a tmpfs at `/nfswire`, exported to `10.51.0.0/24` with
  `rw,sync,no_subtree_check,insecure,fsid=4242`; a tmpfs at `/wire-ref`,
  `referral`'s share, and a tmpfs at `/wire-ref/ref` exported with a `refer=`
  to `/nfswire`, a mount of its own since knfsd crosses into another export
  only at a mount point. mountd on port 20048, grace 10 s, lease 15 s.
  Recordings made before the referral moved to its own share were made with
  `/nfswire/referral` as the referral: no script lists the export's root,
  and `mount-null`'s EXPORT, which lists the exports, keeps neither their
  names nor their count in its skeleton.

## How it was produced

```bash
sudo test/pcap-corpus/nfs-wire.sh record --script <script> --target 10.51.0.1:2049 --out /var/tmp/<dir>
cp /var/tmp/<dir>/<script>.reference.{pcap,skel} test/pcap-corpus/nfs-wire/
```

`--out` must be under `/tmp` or `/var/tmp` on Ubuntu: its AppArmor profile for
`tshark` reads only files its user owns there. `record` sets knfsd up through
drop-ins it owns, records the run, writes the skeleton, and restores the host.

## Each script recorded twice

Every script was recorded twice, in two runs of `record` on the same host, and
the two skeletons of each are identical.

## Gap: `tls-probe` without `tlshd`

The recording host runs no `tlshd` (ktls-utils is not installed), so knfsd
cannot offer TLS. It answers `tls-probe`'s `NULL` call with the `AUTH_TLS`
flavour as an accepted call (`RPC executed successfully`) whose verifier is an
empty `AUTH_NULL`, not the `AUTH_NONE` verifier holding `STARTTLS` that RFC 9289
§4.1 has a server that supports TLS send. `tls-probe.reference.skel` is that
answer; the script stays registered.

## The divergence scripts

`udp-null`, `courtesy-lease` and `referral` each provoke the one difference
their entry in `divergences.yaml` excuses: no NFS or MOUNT over UDP (RFC 21
section 2.2), no courtesy client (section 5.1), no referral (section 7.4).
`nfs-wire.sh diff` ends by checking the diff against the list, and fails on a
line no entry of the script excuses and on an entry of the script no line of
the diff holds. knfsd's answers below are what the recordings on the host above show; an
entry's values are what the recordings show.

- `udp-null` needs UDP on (`udp=y`, which the recipe sets). knfsd answers both
  NULLs; DittoFS answers neither. The two NULLs carry distinct XIDs: the node
  serves NFS and MOUNT on one port, where a second call with the first's XID
  reads as its retransmission.
- `courtesy-lease` waits two leases (30 s at the recipe's lease) before its
  last SEQUENCE: one for the lease to run out, one for knfsd's laundromat to
  keep the client as a courtesy client. It needs a kernel of 5.19 or later.
  knfsd answers `OK`; DittoFS answers `ERR_BADSESSION`.
- `referral` needs the `/wire-ref/ref` export above. knfsd lists a location
  and an `fs_root` naming `/nfswire`; DittoFS lists none.

## Running a script on the node

```bash
sudo test/pcap-corpus/nfs-wire.sh record --script <script> --target node --out /var/tmp/<dir>
test/pcap-corpus/nfs-wire.sh diff --script <script> \
  --reference test/pcap-corpus/nfs-wire/<script>.reference.pcap \
  --candidate /var/tmp/<dir>/<script>.node.pcap \
  --candidate-port "$(cat /var/tmp/<dir>/<script>.node.port)" --out /var/tmp/<dir>/diff
```

`record --target node` starts the composed node in `TestRunOnNode`, on
loopback at a port the system picks, with `nfswire` and `wire-ref` as shares
and `ref` an ordinary directory in `wire-ref`, and captures that port's TCP
and UDP. A lease wait advances the node's clock rather than sleeping. The
diff exits 0 only when every difference is an entry's and each of the
script's entries holds.

## Every script on the node

`TestRunOnNode` waits, before the first call, for the node's journal to hold
every spare its pool keeps (`nodetest.JournalSpares`, read off the
`dittofs_journal_spares` series): a pool still making its first spares
refuses a write retry-later, which NFSv3 answers `NFS3ERR_JUKEBOX`, so
`v3-io`'s first `WRITE` run straight after the node started was answered
10008 where knfsd answers `OK`. The node also offers NFS over TLS,
opportunistically on a certificate of its own, as `tls-probe` needs; no other
script probes, so no other answer changes.

Each script was run on the node without a capture (`TestRunOnNode`, every
script passing its own checks, under `-race`), then recorded with `record
--target node` on the host above and diffed against its knfsd recording.
"Clean" is `diff` exiting 0: every difference is an entry's and each of the
script's entries holds. A difference outside `divergences.yaml` is reported
to the epic that owns its area, never added as an entry. `tls-probe` diffs
clean against the recording made without `tlshd`: the skeleton keeps the
reply verifier's flavour, `AUTH_NULL` on both sides, and drops its body,
which holds `STARTTLS` on the node alone; the script itself checks the body.

| Script | On the node | Diff against knfsd |
| --- | --- | --- |
| `mount-null` | passes | red: `EXPORT` lists the share with no group, knfsd with the export's client (RFC 21 §6.3, epic 4). `MNT` of a path no share has was `ERR_NOENT (2)`, knfsd's `ERR_ACCESS (13)`; RFC 21 §11.5 now answers it `MNT3ERR_ACCES`, not yet re-recorded |
| `v3-names` | passes | red when recorded: no directory `wcc_data` carried `before` (`nfs.wcc_attr.size` on knfsd's side alone); RFC 21 §9.2 now sends a directory's `before` as knfsd does, not yet re-recorded |
| `v3-attrs` | passes | clean |
| `v3-io` | passes | clean |
| `v3-readdir` | passes | red when recorded: the directory `before` as in `v3-names`, now sent, not yet re-recorded; a mismatched cookie verifier is `ERR_BAD_COOKIE (10003)` (RFC 21 §7.2), where knfsd ignores it; a `count` one byte short of the first entry is `ERR_TOOSMALL (10005)`, where knfsd answers past the `count` RFC 1813 §3.3.16 bounds the reply by; both now `divergences.yaml` entries |
| `v41-session` | passes | clean |
| `v41-open-lock` | passes | red: `OPEN` with `WANT_NO_DELEG` is `OPEN_DELEGATE_NONE`, knfsd's `OPEN_DELEGATE_NONE_EXT` with its reason (RFC 8881 §18.16.3), which epic 10's delegations answer |
| `v4-readdir` | passes | clean |
| `v4-notsupp` | passes | clean |
| `tls-probe` | passes: `STARTTLS` | clean |
| `udp-null` | passes | clean: the entry holds |
| `courtesy-lease` | passes | clean: the entry holds |
| `referral` | passes | clean: the entry holds, once `normalize.py` drops `tshark`'s marker of the empty location list |
