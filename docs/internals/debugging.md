# Debugging Protocol Interop (SMB / NFS)

When a conformance test fails against DittoFS but passes against Samba, Windows, or a Linux
NFS server, **go straight to a byte-level pcap diff.** Reading source alone misses the things
that actually break interop: SPNEGO token layout, NTLMSSP flag ordering, SMB2 error body
format (MS-SMB2 §2.2.2), `mechListMIC` presence, nonce derivation, and similar wire-level
details.

The reliable method is: run the same test against a reference server and against DittoFS,
capture both with `tcpdump`, and diff the decoded packets with `tshark`.

## Reference servers

| Image | Use |
|-------|-----|
| `dperson/samba:latest` | quick SMB reference |
| `quay.io/samba/samba:latest` | full SMB reference (DC-capable) |
| `erichough/nfs-server` | NFSv3 / NFSv4 reference |

On Apple Silicon, force `--platform linux/amd64` on every container.

## Workflow

```bash
# 1. Reference SMB server on port 11445 (DittoFS owns 12445 — keep them distinct)
docker run --rm -d --name ref-server --platform linux/amd64 -p 11445:445 \
  -v /tmp/ref-share:/share \
  dperson/samba:latest \
  -u "testuser;TestPassword01!" \
  -s "share;/share;yes;no;no;testuser"

# 2. Capture on the reference server (capture DittoFS traffic similarly on its port)
docker exec -u root -d ref-server tcpdump -i any -w /tmp/ref.pcap -s 0 port 445

# 3. Run the same test against each server

# 4. Diff the decoded packets with tshark.
#    DittoFS runs SMB on a non-standard port, so tshark needs the NBSS dissector hint.
docker run --rm -v /tmp:/tmp --platform linux/amd64 nicolaka/netshoot \
  tshark -r /tmp/ref.pcap -V \
  -Y "smb2.cmd==1 and smb2.nt_status==0 and smb2.flags.response==1" \
  -c 1 2>/dev/null | grep -iE "spnego|negtoken|mechListMIC|supportedMech"

docker run --rm -v /tmp:/tmp --platform linux/amd64 nicolaka/netshoot \
  tshark -r /tmp/dittofs.pcap -d tcp.port==12445,nbss -V \
  -Y "smb2.cmd==1 and smb2.nt_status==0 and smb2.flags.response==1" \
  -c 1 2>/dev/null | grep -iE "spnego|negtoken|mechListMIC|supportedMech"
```

## Pitfalls

- Force `--platform linux/amd64` on Apple Silicon.
- `tshark` needs `-d tcp.port==N,nbss` for SMB on any port other than 445.
- Always `docker compose down -v` between runs so stale state doesn't leak.
- Keep both pcaps for post-mortem comparison.

## Reference implementations

When in doubt about protocol correctness, compare against the canonical implementations — our
behavior sometimes drifts in subtle ways:

- NFS: <https://github.com/torvalds/linux/tree/master/fs/nfs>
- SMB: <https://github.com/samba-team/samba>

## Viewing metrics and traces

A dev node gives a laptop two kinds of telemetry to watch. Its series, on the
metrics listener the bootstrap's `metrics.listen` names — a start refuses an
empty one. And, behind the `DITTOFS_OTLP_ENDPOINT` environment gate, its
journals' spans, over OTLP/HTTP: no key in the configuration file turns tracing
on, the gate is the environment alone, and unset it leaves the node untraced.

On a dev or bench machine, start the local stack
([contributing.md](contributing.md#local-monitoring-stack)): Loki, Grafana,
Tempo and Prometheus in one image plus node-exporter, with Grafana on
`127.0.0.1:3000` and OTLP/HTTP on `127.0.0.1:4318`.

```sh
scripts/monitoring.sh start
```

Then start the node with the gate:

```sh
DITTOFS_OTLP_ENDPOINT=http://127.0.0.1:4318 dfs start
```

`scripts/monitoring.sh status` prints that endpoint. The export is
unauthenticated OTLP/HTTP to whatever the variable names, in clear for an `http`
URL, and every span carries the journal's identity: point it only at a collector
you trust, on a network you control. The receivers are published on loopback;
the raw-table rule for runtimes without a loopback guard is in
[contributing.md](contributing.md#local-monitoring-stack). Traces are stored
with the rest of the stack's data, in `MONITORING_DATA_DIR` or the default
volume.

For a run whose numbers you compare, leave `DITTOFS_OTLP_ENDPOINT` unset: with
it set, every journal sync opens and exports a span.

**Where `monitoring.sh` refuses to run** (non-Linux, Docker Desktop, a rootless
runtime), hand-start the same image instead. Do not run it beside the stack,
which already publishes Grafana 3000 and OTLP 4318; publish loopback only:

```sh
docker run --name otel-lgtm -p 127.0.0.1:3000:3000 -p 127.0.0.1:4318:4318 \
  -e GF_AUTH_ANONYMOUS_ENABLED=false \
  -v "$(pwd)/prometheus.yaml:/otel-lgtm/prometheus.yaml:ro" \
  grafana/otel-lgtm:0.41.1@sha256:1b852b77d7bcadb7699bfe7c78a51d059dff85168de674728cf7abf4474645e5
```

On Docker Desktop, `host.docker.internal` reaches the host's loopback, so the
same mount gives you the node's `dittofs_journal_*` series. Start from the
image's own Prometheus config (`docker/prometheus.yaml` in
`grafana/docker-otel-lgtm`, whose `otlp` and `storage` sections its dashboards
need) and append, for a node with `metrics.listen: 127.0.0.1:9090`:

```yaml
scrape_configs:
  - job_name: dittofs
    static_configs:
      - targets: ["host.docker.internal:9090"]
```

This hand-started container is a fallback without the repository dashboards
or the host-side collector. On a supported Linux host, use
`scripts/monitoring.sh` for the full stack; its host-side collector scrapes
the node's own listener (`127.0.0.1:9090` by default,
`MONITORING_NODE_METRICS_PORT` to change it), so the same series land in
Prometheus without publishing the listener.

What to look for, in the **Journal** and **Journal Traces** dashboards, or in
Grafana's Explore:

- **Series**, from Prometheus: every journal series is prefixed
  `dittofs_journal_` — `dittofs_journal_syncs_total` over a committed write,
  `dittofs_journal_reservation_refused_total` as a fill reaches the journal's
  limit — each labelled with the `journal` identity it belongs to.
- **Spans**, from Tempo, under the service `dittofs`: each journal opens one
  per sync (`journal.sync`), per refused reservation
  (`journal.reserve_refused`), per repack pass (`journal.repack_pass`), the
  open (`journal.open`, its phases `journal.open.*`) over a written segment
  on a restart. Every span carries the `journal` attribute — the same 32 hex
  characters of identity the series label holds — so a trace filters to one
  journal the same way its series do, by the same value. The outermost span
  of each journal subtree also carries `journal.root=true` (spans nested
  within the same journal's subtree carry `false`; another journal's span is
  still its own root), which is what the **Journal Traces** dashboard uses as
  its virtual root; the OTel parent and trace ID are unchanged.

The **Journal** dashboard, captured against a local node:

![Journal dashboard](../assets/observability/journal-dashboard.png)

The **Journal Traces** dashboard, with a journal-root trace selected:

![Journal traces](../assets/observability/journal-traces.png)

When the node stops and the start unwinds, the provider flushes what it
recorded within a five-second bound and shuts down — enough for a collector
on the same laptop, but a collector that will not answer loses that run's
spans rather than holding the exit, and a second termination signal ends the
process before the flush runs at all.
