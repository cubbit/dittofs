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
  `rw,sync,no_subtree_check,insecure,fsid=4242`, and `/nfswire/referral` with a
  `refer=` to it. mountd on port 20048, grace 10 s, lease 15 s.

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
