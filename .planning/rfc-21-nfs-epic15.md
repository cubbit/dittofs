# Epic 15: NFS adapter v2 integration with the node

**Sources:** [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §3.6 (changing settings while serving: the shapes, `Validate`, `Reconfigure`,
the port's restart class), §3.4's node build (`node.New` builds the adapter through the
protocol's `New`) and §3.5's system rpcbind registration (Q1 (a), §9);
[RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B's rows for NFS:
`adapters.<protocol>.enabled`, `.port`, `.drain_timeout`, `.idle_timeout`, `.write_timeout`,
`.handshake_timeout`, `.read_timeout`, `.disabled_operations`, `adapters.nfs.tls`,
`adapters.nfs.versions`, and the "sidecar enabled" row for `rpcbind`;
[RFC 21](../docs/internals/rfcs/rfc-21-nfs.md) §13's release goal, "Tests expected to fail" and
suites paragraphs; [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §2's R11 and §4.9 (each
RFC names its suites, which `dt docs --check` holds to the registry) and §4.7 (the known-failure
entries). Every citation is `develop`'s text.
Cited, not owned: RFC 14 §4.1 (the NFSv4 lease, fixed at 90 s); RFC 18 §4.5 (an owner no record
holds answers `NFS4ERR_BADOWNER`); RFC 23's implementation plan's epic 8, its D2 (who takes each
cell out of `tests.yml`'s data-path skip).
**Track:** B (the plan's team epic, taken by track B).
**Epic 15 estimate: 8 subtasks, 16.5 man-days.**
**Depends on:**
- **S7**, the node serves NFS: reconcile builds the NFS adapter through `nfs.New` while its record
  enables it, and `dfs` serves it. Reached on `develop`: RFC 20's epic 7 (#3968) is closed and
  `internal/node/adapters.go` builds the adapter through `pkg/adapter/nfs.New`.
- **E5**, **E8** and **E9** for NFSv4 (T15.1 and T15.3 to T15.6), and **E12** for the NFSv4.2 the `default` sets of `cthon04` and `nfstest` negotiate (T15.5, T15.6): `PUTROOTFH`, `LOOKUP`, `OPEN`,
  sessions and `SEQUENCE`, all on `develop`; E8's T8.7 (#6505) and E9's T9.11 (#6906) closed on
  4 Dec.
- **E11** for NLM and NSM, which the rpcbind registration (T15.2) points clients at.
- **S6b** and **E13** for T15.8's Kerberos cell: both on `develop`, `e2e/kerberos` already mounting
  NFSv3 over `sec=krb5`.
- RFC 23's implementation plan's epic 8, its T8.5 (the fixture serves NFS and its users) and T8.9
  (`pjdfstest` on `badger` over NFSv3 out of the skip), both on `develop`.
**Blocks:** E16, whose burn-down of `pjdfstest`, `pynfs`, `cthon04` and `nfstest` is sized from
the known failures this epic writes (E16's D7).

---

## 1. Goal

Epic 15 turns the four NFS conformance suites on against the node `dfs` runs: every cell RFC 21
§13's release goal names runs in CI, each graded against a known-failure file rewritten for v2, so
that a failure outside it is red and E16's burn-down starts from a known, listed set.

**What already exists on `develop`, and is not built here:**

- **The settings and the node build.** `pkg/adapter/settings.NFS` holds every RFC 13 Appendix B
  key for NFS (`port`, the timeouts, `disabled_operations`, `tls`, `versions`), with RFC 13's
  defaults, its class tags and its `Validate`; the node's settings table declares the
  `adapters.nfs` section, `nfsSection`, which adds `enabled` beside the shape
  (`internal/node/settings.go`); the node's NFS slot builds the adapter through `nfs.New`, applies a
  live change through `Reconfigure` and a port change by a new adapter
  (`internal/node/adapters.go`); `internal/adapter/nfs.Server.Reconfigure` loads the next TLS pair
  before core applies the move. Each is held by a test, named in §3's first table.
- **`adapter.Deps` for NFS:** `node.New` fills `DialClient`, `Server`, `Retry`, `Clock` and the
  budgets, which NLM's grants and notices and NFSv4.1's server identity read.
- **D11's settings.** The v1 NFS settings RFC 13 does not carry are dropped; no key was added under
  `adapters.nfs` since, so this epic adds none (D1).
- **`pjdfstest` over NFSv3.** `pjdfstest/badger/3` runs on the node, out of the skip, with its
  `known.yaml` written for v2 (RFC 23's T8.9); its two fixture fixes, uid 65534 dropped from `users`
  and a grant admitting the anonymous caller on a share that squashes nobody
  (`test/harness/fixture/server.go`'s `addShare`), are in.
- **dt's namespaced clients, its KDC and its knfsd fixture**, built for v1 and kept on `Server`
  for a fixture serving through the node (the `decision:` on `fixture.Server`).

**At the end of the epic:**

- `pjdfstest` runs on `badger` at NFSv3, v4.0 and v4.1; `pynfs` runs its `nfs4.0` tree, its
  `nfs4.1` tree at minors 1 and 2, and its `nfs4.0` tree over `krb5` with `all gss`; `cthon04` and
  `nfstest` run every mount-option set on `badger`;
- each cell is out of `tests.yml`'s data-path skip, but those on the `badger-s3` profile, which no
  node composes before the remote tier;
- each suite's known file lists RFC 21 §13's "Tests expected to fail" by name, with `fix: wontfix`
  and the section that decides them, and every other v2 failure of its first run with `fix:
  planned` and an epic issue (D3);
- an NFSv3 client finds MOUNT, NLM and NSM through the host's rpcbind while NFS serves;
- RFC 21 §13's suites paragraph names the two new pynfs cells, and `dt docs --check` holds it.

### 1.1 In scope

dt's fixture serving NFSv4 mounts and namespaced clients; the system rpcbind registration sidecar; the four suites' cells on `badger`,
their known files rewritten for v2 and their entries in the data-path skip removed; `pynfs`'s
fixture users for `ACL5` and `ACL10`; `pynfs`'s minor-2 and `krb5` cells, dt's Kerberos fixture for
NFS and pynfs built with GSS; RFC 21 §13's suites paragraph amended to them.

### 1.2 Out of scope

- The burn-down of the four suites to RFC 21 §13's list: E16 (its D7), sized from what this epic
  lists.
- The `e2e`, `e2e/kerberos` and `e2e/cross-protocol` cells: each leaves the skip with its first
  green test (RFC 23's implementation plan's epic 8, D2): RFC 23's T8.6a and T8.8, or E16's
  T16.7 to T16.9.
- The cells on `badger-s3`: they need a remote store a share's blocks reach, which ships with RFC 8's
  second part in v1.1; they stay in the skip by name (D2).
- The port mapper sidecar, which answers `GETPORT` on a host without its own rpcbind: a row of the
  RFC 21 implementation plan's §6.6 deferral ledger ("The port mapper answering on UDP and TCP,
  rpcbind registration"), owned by the cutover; this epic takes that row's rpcbind half only
  (Q1 (a)). mDNS and WS-Discovery, and the four sidecars' live enabled setting (RFC 13 Appendix B's "sidecar
  enabled" row): RFC 20's implementation plan's ledger row for the concrete sidecars, the cutover;
  until then the runner enables every sidecar it is built with, RFC 13's default (D5).
- The user guide's NFS pages: the RFC 21 implementation plan's §6.6 row "The user guide's NFS
  pages (E15)", owned by the cutover. The suites' own READMEs under `test/` are in scope.
- Suites RFC 21 §13 says no suite runs yet: xfstests and pynfs's reboot tests (the same ledger's
  row "RFC 21 §13's rows no suite runs").
- A lease setting for tests (D8): RFC 14 §4.1 fixes it.

### 1.3 Names used here

- **E3**, epic 3, the RPC layer, with NFS over TLS and its `Reconfigure` load.
- **E5**, epic 5, the NFSv4 namespace, attributes and data path.
- **E6**, epic 6, the NFSv4 ACL attributes, whose document hands this epic pynfs's `ACL5` and
  `ACL10` uids.
- **E8**, epic 8, clients and sessions. **E9**, epic 9, opens, stateids and locks. **E10**, epic 10,
  delegations and the back channel. **E11**, epic 11, NLM, NSM and the datagram path. **E12**, epic
  12, the NFSv4.2 operations. **E13**, epic 13, RPCSEC_GSS.
- **E15**, this epic: the integration with the node.
- **E16**, epic 16, E2E green, with the burn-down of the four suites.
- **S6b**, Kerberos sign-in behind `SignIn`: RFC 18's implementation plan's epic 5.
- **S7**, the node serves NFS through `dfs`: RFC 20's implementation plan's epic 7.
- **The cutover**, the programme's stage 7, which wires the adapters into `dfs` and owns the
  ledger rows for the sidecars and the user guides.
- **The data-path skip**, the `jq` filter in `.github/workflows/tests.yml`'s "Plan the cells" step,
  with its `decision:`, that drops the cells no adapter could serve.
- **RFC 22's epic 15**, the SMB counterpart of this epic in RFC 22's implementation plan, which
  takes dt's shares files.

## 2. How the general rules apply

The rules are those of [the RFC 21 implementation plan's §1.5](rfc-21-nfs-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests, under `-race` ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T15.2, T15.3, T15.8 | dt's changes are tested in its own `unit` tests (`TestUnserved`, the Kerberos fixture's table); the sidecar's calls against RFC 1833's layout in `unit`, and against the host's rpcbind in `integration/portmap`; no double. The suites are not unit tests: they are the cells |
| rule 2, fuzz tests where relevant | T15.2 | the sidecar decodes rpcbind's `DUMP` reply, a peer's list of mappings each with a netid, a universal address and an owner: a fuzz target holds every length inside the reply and the list's end, and checks each decoded address against `netip.ParseAddrPort` of the same text; dt reads a YAML file in the repository, not a peer's bytes |
| rule 3, observability follows RFC 25 and RFC 20 §10 | T15.2 | no series; a failing `Sync` raises `sidecar_failed` through the runner that is already on `develop` |
| rule 4, profiling: leaks, allocations and contention | none | no request path is touched; the sidecar runs once per adapter change |
| rule 5, public interface and internals, at the layer that consumes a value ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | each cell is the consumer: a kernel client mounting, pynfs's calls, NLM found through rpcbind by cthon04's lock programs |
| rule 6, known failures shrink | T15.1, T15.4 to T15.8 | this epic writes the four known files; a test that passes leaves its entry in the change that makes it pass, which RFC 29 §4.7's grading enforces |
| rule 7, v2 ignores v1 | all | v1's entries are not carried over: each file is rewritten from its first v2 run and RFC 21 §13; the sidecar comes from RFC 20 §3.5 and RFC 1833, never `develop`'s v1 `portmap` code |
| rule 8, real dependencies for properties of those dependencies | all | pjdfstest, pynfs, cthon04, nfstest, the Linux kernel client, a real rpcbind and a real KDC; nothing stands in |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T15.1, T15.2, T15.3, T15.7, T15.8 | the data-path skip's `decision:` narrowed to what it still drops; `Unserved`'s and `NotSetUp`'s `decision:` narrowed; D2's `decision:` at each matrix; D5's `decision:` and `ponytail:` in the sidecar |
| rule 10, a test must be able to fail | all | each subtask names what fails its test; a cell fails on a fixture fix reverted (an `ACL5` answered `NFS4ERR_BADOWNER` is in no entry) and on any entry whose test starts passing |
| rule 11, a symbol is exported only if an interface uses it | T15.2 | `rpcbind.New`, for `node.New`; nothing else |
| rule 12, each subtask creates only what it declares | all | the sidecar package lands with its first consumer, `node.New`; each option of `pynfs` lands with its cell |
| rule 13, translate, never decide | none | no handler is touched |
| rule 14, nothing deferred is lost | all | the `badger-s3` cells, the port mapper, the guides and the e2e cells are named in §1.2 with their owners; every v2 failure is an entry naming its issue (D3) |

## 3. Requirements and invariants

Every MUST and MUST NOT that RFC 20, RFC 13, RFC 21 and RFC 29 place on this epic, numbered so that
subtasks and tests can cite them. A section cited with no RFC named is RFC 21's.

**The node build and live settings, already on `develop`**

These are obligations of the owned sections that nothing in this epic changes. Each names the test
that holds it on `develop`, which fails if it breaks.

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The node builds the NFS adapter through the protocol's `New`, with its `NFS` shape, while the node's section for the protocol has `adapters.<protocol>.enabled` on; off by default, a node with no enabled adapter serves no file protocol | MUST | RFC 20 §3.4, §3.6; RFC 13 Appendix B | none: on `develop`, held by `TestAdaptersOffByDefault` and `TestALiveSettingReachesOnlyConnectionsAcceptedAfterIt` (`internal/node`) |
| R2 | Every adapter setting is live but `port`: a live change reaches the serving adapter by `Reconfigure` and applies to connections set up afterwards; a connection loads the snapshot once, at accept | MUST | RFC 20 §3.6; RFC 13 Appendix B | none: on `develop`, held by `TestALiveSettingReachesOnlyConnectionsAcceptedAfterIt` and core's `TestALiveSettingReachesConnectionsAcceptedAfterTheChange` |
| R3 | A changed `port` builds a new adapter, which drains and replaces the old one; `Reconfigure` refuses one with `adapter.ErrPortChanged` and leaves the adapter as it was | MUST | RFC 20 §3.6 | none: on `develop`, held by `TestPortRowMovesAdapter`, which moves SMB's port through the slot NFS shares, and core's `TestReconfigureRefusesAndLeavesTheServerAsItWas` |
| R4 | The certificate files `adapters.nfs.tls` names are loaded by `New` and before `Reconfigure` applies; a pair that does not load is refused, and a serving adapter keeps what it ran | MUST | RFC 20 §3.6; RFC 13 Appendix B | none: on `develop`, held by `TestNewRefusesAnUnreadableCertFile` (`pkg/adapter/nfs`) for `New`; the `Reconfigure` half has no test on `develop` (§9 point 8) |
| R5 | `Validate` checks every field, naming the field and the rule, never clamps or fills a default, reads no file; `adapters.nfs.versions` refuses an unknown value or `min` above `max`; the defaults are RFC 13's | MUST | RFC 20 §3.6; RFC 13 Appendix B | none: on `develop`, held by `TestValidateRefusesNamingTheField`, `TestVersionRangesAccepted` and `TestDefaultsAreRFC13s` (`pkg/adapter/settings`) |
| R6 | Every field names its key with a `json` tag and its class with a `class` tag, `restart` on `Port` and `live` on the rest; `Addrs` is no record's | MUST | RFC 20 §3.6 | none: on `develop`, held by `TestEveryFieldNamesItsKey` (the `json` tags), `TestAppendixBMatchesTheTable` (`internal/node`, the classes) and `TestNoRecordCarriesAddrs` |

**The suites run**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R7 | pjdfstest runs POSIX semantics through a kernel mount at NFSv3, v4.0 and v4.1 | MUST | §13 (release goal) | T15.3, T15.4 (v3 on `develop`) |
| R8 | pynfs runs its `nfs4.0` tree and its `nfs4.1` tree at minor version 1 | MUST | §13 (release goal) | T15.1 |
| R9 | pynfs runs its `nfs4.1` tree at minor version 2, which runs the NFSv4.2 tests (`XATT*`, `ALLOC*`) | MUST | §13 (release goal) | T15.7 |
| R10 | pynfs runs its `nfs4.0` tree again over `krb5`, which runs the RPCSEC_GSS tests (`GSS*`) that `--security sys` skips, and `SEC7`, which `all` never names | MUST | §13 (release goal) | T15.8 |
| R11 | cthon04 and nfstest run against the node | MUST | §13 (release goal) | T15.5, T15.6 |
| R12 | No suite in the list runs over UDP | invariant | §13 | T15.5, T15.6 (their option sets keep `tcp`); held besides by §2.2's own check, E11's T11.10, under which a UDP mount of NFS finds no listener |
| R13 | A suite's fixture fails none of its tests by itself: pynfs `ACL5` and `ACL10` set an ACL naming uids 123 and 10000 to 10019, which must each be a user record, since an owner no record holds answers `NFS4ERR_BADOWNER` | MUST | §13 (release goal); RFC 18 §4.5; E6's document §1.2 ([`rfc-21-nfs-epic6.md`](rfc-21-nfs-epic6.md)), for the tests and uids | T15.1 |

**Grading**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R14 | Each suite's known file lists RFC 21 §13's "Tests expected to fail" that apply to it, by name, each citing the section whose decision fails it: `DELEG*` under `nfs4.0` and nfstest's `delegation` module under NFSv4.0 (§5.3); `DELEG24`, `DELEG25` (§5.3); `OPENATTR` and named attributes (§8.2); `GET_DIR_DELEGATION` and `CB_NOTIFY` (§5.3); `SP4_SSV` (§3.3); `ALLOCATE` (§9.3); `sec_label` (§8.2) | MUST | §13 ("Tests expected to fail") | T15.1, T15.6, T15.7 |
| R15 | pynfs's courtesy-client tests are listed one by one, by their pynfs codes, each citing §5.1 | MUST | §13 ("Tests expected to fail") | T15.1 |
| R16 | No pjdfstest entry cites §13's list; its entries come from its first runs, each citing the section whose decision fails it or naming its issue | MUST | §13 ("Tests expected to fail") | T15.4 (v3's on `develop`) |
| R17 | Every entry says `fix: planned` or `fix: wontfix`, a category and a reason; a planned entry names its issue | MUST | RFC 29 §4.7 | T15.1, T15.4 to T15.8 |
| R18 | A failure outside the list is a defect or a missing decision, never left ungraded: each v2 failure of a first run is an entry, planned, naming the issue that fixes it (D3) | MUST | §13 (release goal); RFC 29 §4.7 | T15.1, T15.4 to T15.8 |

**The suites paragraph**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R19 | RFC 21's suites paragraph names the suites and options that cover it, and says which planned checks no suite runs yet; `dt docs --check` fails on a name that is not a suite, group or option | MUST | RFC 29 §2 (R11), §4.9; §13 (suites) | T15.7, T15.8 |

**The system rpcbind registration**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R20 | While `nfs` is serving, on a host that runs its own rpcbind, the sidecar registers the NFS auxiliary services' ports, per program and network, from what `Serving`'s `Listeners` holds | MUST | RFC 20 §3.5 | T15.2 |
| R21 | It unregisters them before the adapter drains: `Sync` with no adapter serving leaves none registered, and the node calls it then | MUST | RFC 20 §3.5 | T15.2; the order held by `TestStopSyncsTheEmptySetThenStopsEveryAdapter` (`internal/node`) for a stop and `TestTheRunnerSyncsAroundEachAdapterCall` (`internal/sidecar`) for a disable |
| R22 | `Sync` returns once the sidecar matches, and is idempotent | MUST | RFC 20 §3.5 | T15.2 |
| R23 | A failing sidecar fails only itself: `sidecar_failed` names it and the adapters keep serving; its `Sync` is retried with the last set | MUST | RFC 20 §3.5 | T15.2; the retry held by the runner on `develop` (`internal/sidecar`'s tests) |
| R24 | It is built by `node.New`, in a package of its own under `internal/sidecar/`, imports no adapter, and speaks XDR through the protocol's `wire` package only | MUST | RFC 20 §3.5 | T15.2; the imports held by `TestImports` (`internal/adapter/adaptertest`), whose rule refuses a sidecar importing an adapter package |
| R25 | The node calls `Sync` after the adapter is serving, before a `Reconfigure` that removes an address, again after every `Reconfigure` returns, and before the adapter starts draining | MUST | RFC 20 §3.5 | none: on `develop`, held by `TestTheRunnerSyncsAroundEachAdapterCall` (`internal/sidecar`) |
| R26 | Its enabled flag is a live setting, installation default with a node override; disabled, it is synced with the empty set | MUST | RFC 20 §3.5; RFC 13 Appendix B ("sidecar enabled") | none here: the setting is the cutover's, for all four sidecars at once (§1.2, D5); the runner's `SetEnabled`, on `develop`, syncs a disabled sidecar with the empty set, held by `internal/sidecar`'s tests |

Not obligations of this epic: §13's opening, its "What must not stand in" and its rows (each in the
epic whose **Done when** names it); the release goal's "green when this RFC's implementation is
done" (E16's burn-down); the cluster run's session-trunking entry (the cluster); RFC 20 §3.5's
mDNS, WS-Discovery and port mapper rows (§1.2); RFC 20 §3.4's interface, which RFC 20's epics built;
RFC 13 Appendix B's `connection_limit` (the node's, on `develop`).

## 4. Decisions this epic takes

- **D1, no settings work.** Every RFC 13 Appendix B key for NFS is on `develop` (§1), and D11 of the
  RFC 21 implementation plan drops the v1 settings RFC 13 does not carry, so this epic adds no key
  and changes no shape. RFC 20's implementation plan's ledger already closes four of D11's rows
  ("none: closed by that decision"); its row for the NFS lock grace setting still reads "the RFC 21
  plan, with the NFS adapter", and its closing by D11 is proposed in §9 point 5 rather than made
  here. No marker: nothing is built. Prior art: knfsd keeps these as module parameters (from
  memory); RFC 21 and RFC 14 fix each instead.
- **D2, a `badger` cell beside each `badger-s3` one.** `pynfs`, `cthon04` and `nfstest` run only on
  `badger-s3`, which dt cannot set up until a remote store ships (v1.1). Each gains `badger` in its
  `profile` axis; the `badger-s3` cells stay in the data-path skip, named, until that store lands.
  A `decision:` at each matrix says so and when to drop `badger`, as `pjdfstest`'s already does.
  Prior art: `pjdfstest`'s own matrix in `test/suites.yaml`, the same choice.
- **D3, the issue a v2 failure's entry names.** RFC 29 §4.7 makes a planned entry name its issue.
  Each names the open epic issue of the RFC 21 epic whose area fails (E10's #6957 for a delegation
  test, for example), and E16's #6959, the burn-down's, when that epic is closed or no epic owns the
  area; E16's burn-down replaces it with a defect's own issue when it files one. A comment at the
  top of each known file says so. No code marker. Prior art: `test/posix/known.yaml` on `develop`,
  whose entries name an issue per defect (#7171); smbtorture's known file the same.
- **D4, no shares file for NFS.** `cthon04` and `nfstest` name `test/nfs-mount/shares.yaml`, which
  holds one share, `/export`, the fixture's default share already, and `default-permission: read`,
  a v1 key nothing in v2 reads. T15.3 drops `shares:` from both fixtures and deletes the file;
  `users: [self]` already grants the suites' user read-write, and `addShare` grants everyone read on
  a share that squashes root, so a squashed root can mount it, beside its existing grant of
  read-write when nobody is squashed. `Unserved` keeps refusing a shares file, which RFC 22's epic 15
  takes with the SMB keys. The `decision:` at `addShare` names the new grant and its ceiling. Prior
  art: the same function's grant to everyone when nobody is squashed.
- **D5, what the rpcbind sidecar registers (Q1 (a), Q2 (a)).** RFC 20 §3.5 names "the NFS auxiliary
  services": MOUNT version 3, NLM version 4 and NSM version 1, on each network their `Socket`
  carries and each address family the adapter bound (netids `tcp` and `udp` for IPv4, `tcp6` and
  `udp6` for IPv6), at the port the listener bound, with the family's unspecified address as the
  universal address. The calls are rpcbind version 4's `SET` and `UNSET` over the host's local socket, encoded
  with `wire`'s RPC header and record mark. A mapping is this node's by its **address, not its
  owner**: rpcbind records every uid-0 caller as the one owner `superuser` and lets it unset any
  owner's mapping, and the shipped unit runs the node as root, so an owner check would let the node
  take over a host's `lockd` and would read two nodes of one user as one. Before each `SET` and
  each `UNSET` the sidecar reads rpcbind's whole table with one `DUMP` (version 4, procedure 4),
  every mapping with its netid, universal address and owner; `GETADDR` cannot serve, since
  rpcbind answers it for the netid of the transport the query came on, so over the local socket
  every `tcp`, `udp`, `tcp6` and `udp6` mapping reads as none. Per program, version and netid: no
  mapping, or one whose port is one this node's `Serving` `Listeners` holds for that program (a node killed and started again on its
  configured ports), is the node's to set or unset; any other port is another owner's (a host's
  own `lockd` or `rpc.statd`, or a second node on this host) and is never set over or unset. The
  sidecar registers every mapping it may and then fails naming each one held, so `sidecar_failed`
  shows the clash while the rest are registered; a stopping node unsets only its own, so the first
  of two nodes to stop leaves the other's; the failure names each holder by its owner and address,
  as `DUMP` gives them. A `ponytail:` says the read and the call are two requests: rpcbind refuses
  a `SET` over a mapping at another address, so the window is the `UNSET`'s, a mapping read at this
  node's port, then unset and set again by another process at its own port, which the node's
  `UNSET` then removes; rpcbind offers no compare-and-set, and the window is one round trip on a
  local socket.
  **NSM on a host with its own `rpc.statd`.** NSM version 1 is program 100024, which `rpc.statd`
  holds on every host that runs it (ditto's rpcbind lists `100024 1 tcp6,udp6,tcp,udp status 105`). There the
  sidecar registers MOUNT and NLM and fails naming NSM's holder: a client's `SM_NOTIFY` after its
  reboot then reaches the host's `rpc.statd`, not the node, so the node never learns of the reboot
  and keeps the NLM locks that client held before it. A `decision:` at the failure names that
  ceiling; a DittoFS host that serves NFSv3 locks runs no `rpc.statd` of its
  own (`test/nfs-mount/README.md` and the cutover's user guide say so), and the failure stays
  visible until it does. A host with no rpcbind socket is synced as matched, with nothing
  registered: that host is the port mapper's (§1.2), and a sidecar failing there for good would
  hold `sidecar_failed` on every such host; a `decision:` says so, withdrawn when the port mapper
  lands. A `ponytail:` says one universal address per netid is registered whatever `Addrs`
  holds, since rpcbind keys a mapping by program, version and network and a client asks for a
  port; the upgrade is per-address mappings, if a client is seen to need them. Prior art: knfsd's
  `rpc.mountd`, `lockd` and `rpc.statd` each register their own program through the host's rpcbind
  over its local socket, unsetting first (from memory); NFS-Ganesha registers NFS, MOUNT, NLM and
  rquota at start (from memory).
- **D6, `pynfs`'s minor-2 cell is an option.** The cell's command calls `pynfs-4.{minor}`, and the
  flake builds no `pynfs-4.2`, so minor 2 cannot join the `minor` axis. It is an option with its own
  command, `pynfs-4.1 … --minorversion 2`, on the `badger` profile. Prior art: `smbtorture`'s
  `kerberos` option, an option with its own command.
- **D7, `pynfs`'s Kerberos cell.** An option with its own command, `nfs4.0` with `--security krb5`
  and `all gss`, on a fixture with `kerberos: true`. dt's KDC holds the `nfs/` principal of
  `{server}` beside the `cifs/` one, the node takes the keytab as the `identity.keytab` setting
  through the API's `SetKeytab`, as `e2e/kerberos` already does, not through its bootstrap,
  which has no keytab key, and dt puts `{user}`'s ticket in a credential cache pynfs reads
  through `KRB5CCNAME`, with `KRB5_CONFIG` naming `{krb5-conf}`, since pynfs runs on the host, not in
  an image. pynfs is built with Python's `gssapi` package, which its RPCSEC_GSS client imports.
  `NotSetUp`'s `decision:` is narrowed to what is left. Prior art: pynfs's `--security krb5` uses the
  caller's ticket cache through `gssapi` (from memory).
- **D8, the lease stays 90 s.** RFC 14 §4.1 fixes it, and the fixture's `decision:` already says the
  node takes no lease setting, so T15.1 drops `lease: 30s` from `pynfs`'s own fixture; its knfsd
  option keeps its own. pynfs's lease tests wait about a lease and a half each, so a cell may
  need a longer `timeout.cell`; T15.1 sets it from the first run's time. No test-only setting, which
  would be a departure from RFC 13's class for the row. Prior art: pynfs's own default run against
  knfsd at its 90 s lease (from memory).
- **D9, the known files are written by hand from the runs.** dt has no command that writes entries
  from a run (`dt known` has `grade`, `import` and smbtorture's `baseline`), and these four files are
  written once; a `jq` over each cell's results lists the failures. No new command. Overturned if
  E16's burn-down rewrites them often enough to want one.

## 5. Target tree

```text
.github/workflows/tests.yml                  T15.1, T15.3, T15.4,  the data-path skip: pynfs, cthon04, nfstest
                                             T15.5, T15.6          and pjdfstest leave it but their badger-s3 cells
test/suites.yaml                             T15.1                 pynfs: badger in profile, users 123 and 10000-10019
                                             T15.5, T15.6          cthon04, nfstest: badger in profile (D2)
                                             T15.7, T15.8          pynfs's options: minor 2 (D6), krb5 (D7)
test/nfs-conformance/pynfs/known.yaml        T15.1, T15.7, T15.8   rewritten for v2 (D3)
test/nfs-conformance/pynfs/README.md         T15.1, T15.7, T15.8   the cells and how to run them
test/posix/known.yaml                        T15.4                 the NFSv4.0 and v4.1 cells' entries
test/nfs-mount/cthon04/known.yaml            T15.5                 rewritten for v2
test/nfs-mount/nfstest/known.yaml            T15.6                 rewritten for v2
test/nfs-mount/README.md                     T15.2, T15.5          who registers with the host's rpcbind
test/harness/fixture/spec.go                 T15.3, T15.8          Unserved and NotSetUp narrowed (D7)
test/harness/fixture/server.go               T15.3, T15.8          clients brought up and torn down; the
                                                                   everyone-read grant (D4); the keytab
test/nfs-mount/shares.yaml                   T15.3                 deleted (D4)
test/integration/portmap/                    T15.2                 the v1 test replaced by the sidecar's
test/harness/fixture/kerberos.go             T15.8                 the nfs/ principal, the ticket cache
flake.nix                                    T15.8                 pynfs with gssapi
internal/sidecar/rpcbind/rpcbind.go          T15.2                 the system rpcbind registration (D5)
internal/node/node.go                        T15.2                 the sidecar built by New
docs/internals/rfcs/rfc-21-nfs.md            T15.7, T15.8          §13's suites paragraph
```

## 6. Subtasks

### T15.1 pynfs at minors 0 and 1 on the node

**Subtask T15.1 estimate: 3 man-days.**

- **Track:** B. **Depends on:** S7, E5, E8, E9.
- **Covers:** R8, R13, R14, R15, R17, R18.
- **Deliverables:**
  - `test/suites.yaml`: `pynfs`'s matrix gains `badger` in `profile` (D2), with its `decision:`;
    its fixture's `users` gains 123 and 10000 to 10019 beside 1 (R13), and drops `lease: 30s`, which the node ignores (D8). Consumed by this cell and by
    T15.7 and T15.8, which reuse the fixture.
  - `tests.yml`: `pynfs` leaves the data-path skip's suite list; its `badger-s3` cells are skipped by
    name; the skip's `decision:` narrowed.
  - `test/nfs-conformance/pynfs/known.yaml` rewritten for v2: v1's entries dropped; §13's rows by
    name (R14), the `nfs4.1` `DELEG24` and `DELEG25`, the `SP4_SSV`, `GET_DIR_DELEGATION`,
    `sec_label` and named-attribute codes, each `fix: wontfix` citing its section; `DELEG*` at minor 0 and the courtesy
    codes one by one (R15), each `status: fail` now that the cell names their flags; the skips pynfs itself makes (`--security sys`'s `GSS*`, flags `all`
    does not name), kept as `status: skip` with their reasons; every other failure of the first
    runs `fix: planned`, naming its issue (D3). Consumed by E16's burn-down.
  - The cell's `names` gains the flags `all` leaves out where §13 lists their tests, `delegations`
    and `courteous`, so `DELEG*` at minor 0 and the courtesy tests run and fail by decision rather
    than being skipped by pynfs; their entries are `status: fail`, never skips.
  - The cell's `timeout.cell` set from the first run (D8); the README's run and comparison lines.
- **Acceptance criteria:**
  - `dt run pynfs/badger/0` and `pynfs/badger/1` grade green against the file; CI runs both on pull
    requests.
  - No entry carries a v1 reason or a v1 issue; every planned entry's issue is open.
  - `ACL5` and `ACL10` are in no entry, unless they fail for a reason other than the owner.
- **Tests:** the two cells, at the consumer, pynfs's own client: a fixture uid removed fails `ACL5`
  or `ACL10` on its assertion, outside every entry; an entry whose test passes fails the cell (RFC
  29 §4.7), so a stale entry cannot stay. dt's registry check (`dt list`) refuses an entry without
  `fix` or a planned one without `issue`.
- **Rules:** rule 6: the file is written here, and the subtask that turns a test green removes its
  entry; rule 7: no v1 entry survives without a v2 failure behind it.

### T15.2 The system rpcbind registration

**Subtask T15.2 estimate: 3 man-days.**

- **Track:** B. **Depends on:** S7, E11.
- **Covers:** R20, R21, R22, R23, R24.
- **Deliverables:**
  - `internal/sidecar/rpcbind`: `func New() *Sidecar`, whose `Name` is `rpcbind`, whose
    `Adapters` is `{"nfs"}` and whose `Sync(ctx, serving []adapter.Serving) error` sets and unsets
    the mappings D5 names through the host's rpcbind on its local socket (RFC 1833's `RPCBPROC_SET`
    and `RPCBPROC_UNSET`, version 4), with `internal/adapter/nfs/wire`'s `AppendCall`,
    `AppendRecordMark` and `ParseReply`, and `RPCBPROC_DUMP` to read the table's mappings,
    netid, universal address and owner, before changing one (D5). The program numbers MOUNT, NLM and NSM register under are an input:
    a field of the `Sidecar`, defaulting to 100005, 100021 and 100024, set per instance from
    `export_test.go`'s `SetPrograms`, so a test calls `Sync` itself under unused program numbers
    and never touches a host's real mappings. Consumed by `node.New`.
  - `node.New` builds it: `sidecar.New(rpcbind.New(socket))`, the socket's path from a bootstrap
    field that defaults to `/run/rpcbind.sock`; an empty path is a host with no rpcbind socket
    (D5). `nodetest` and dt's fixture set it empty, and dt's fixture sets the host's path only
    for a cell that `needs: [rpcbind]`, which dt's `conflict` already keeps apart, so no test's
    node registers on the host's rpcbind unless its cell asks. No settings section (R26, §1.2).
  - `test/integration/portmap/`: v1's system test replaced by the sidecar's, in the existing
    `integration/portmap` cell (`needs: [linux, rpcbind]`), no new registry entry.
  - `test/nfs-mount/README.md`: the server, not dt, registers with the host's rpcbind, and a host
    serving NFSv3 locks runs no `rpc.statd` of its own (D5).
- **Acceptance criteria:**
  - With NFS serving on a host with no `rpc.statd`, `rpcinfo -s` on the host lists MOUNT 3, NLM 4
    and NSM 1 on each netid the adapter bound, at its ports; after a stop, none.
  - On a host whose `rpc.statd` holds NSM, MOUNT and NLM are registered, NSM's mapping is left as
    it was, and `Sync` fails naming NSM.
  - A mapping at one of this node's ports, which a killed node left, is replaced on the next
    `Sync`; one at any other port is left alone, set or unset, and the `Sync` fails naming it,
    whoever owns it, the root user included.
  - Of two nodes on one host, the second's `Sync` fails naming the first's mappings, and the first
    to stop leaves the other's mappings in place.
  - A `Sync` repeated with the same set sends no call that changes a mapping.
  - On a host with no rpcbind socket, or with the socket's path empty, `Sync` returns nil and
    registers nothing (D5's `decision:`).
- **Tests:**
  - In `unit`: the SET and UNSET calls' bytes against golden hex written from RFC 1833 §2.2's `rpcb`
    layout, in `wire/testdata/golden`'s style, not produced by the encoder (catches a wrong netid or
    universal address, which rpcbind would accept and clients would not find).
  - In `unit`: a fuzz target over the `DUMP` reply's list decoder (rule 2).
  - In `integration/portmap`, against the host's rpcbind, as root and as a user: `rpcbind.New`
    with `SetPrograms` giving three unused program numbers, then `Sync` with one `Serving` named
    `nfs` whose `Listeners` hold TCP and UDP on IPv4 and IPv6 (catches a `Serving` turned into the
    wrong program, version, netid or universal address). After it, GETPORT for each program and
    version over `tcp`, `udp`, `tcp6` and `udp6` answers the port bound, and `rpcinfo -s` lists the
    three programs at versions 3, 4 and 1 on each of the four netids (the first acceptance
    criterion; `-s`, since `-p` asks portmap version 2, which shows no `tcp6` or `udp6`). Then
    `Sync` with the same set again, `Sync` over a stale mapping at the node's port (replaced), over
    a mapping at another port (left alone and named; catches the owner check that root defeats),
    the other owner's mapping set over that netid's own loopback transport (catches a read blind to
    every netid but the local socket's), and last `Sync(ctx, nil)`, after which GETPORT answers
    none for each (catches a registration missing, left behind or not replaced).
  - At the consumer, through T15.5: cthon04's `lock/tlocklfs` over NFSv3 finds NLM through the host's
    rpcbind (catches a registration a kernel client cannot use).
- **Rules:** rule 2: the `DUMP` reply's fuzz target; rule 9: D5's two `decision:` markers and its `ponytail:`; rule 11: `New` and the `Sidecar` type alone;
  rule 7: nothing from v1's `portmap` package.

### T15.3 The fixture serves what the mounting suites need

**Subtask T15.3 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** S7, E5, E8, E9.
- **Covers:** R7, R11.
- **Deliverables:**
  - `fixture.Unserved` stops refusing an NFS mount at a version other than 3 (E5, E8 and E9 serve
    NFSv4's file operations) and a namespaced client; its `decision:` narrowed to the `badger-s3`
    profile, SMB and a shares file.
  - The namespaced clients wired into the node's fixture: `Start` brings them up through the
    existing `upClients` and mounts from them, and the teardown removes them. Nothing calls
    `upClients` on `develop`, and `Server.clients` is never set, so this is wiring, not a flag.
  - D4: `shares:` dropped from `cthon04`'s and `nfstest`'s fixtures, `test/nfs-mount/shares.yaml`
    deleted, and `addShare`'s grant of read to everyone on a share that squashes root.
  - Consumed by T15.4, T15.5 and T15.6.
- **Acceptance criteria:**
  - A fixture mounting at NFSv4.0, v4.1 or by `vers=4.2`, or with `client: namespace`, is no longer
    refused; one on `badger-s3`, serving SMB or naming a shares file still is.
  - A `client: namespace` fixture mounts from the client's namespace and leaves no bridge, namespace
    or mount after its teardown.
- **Tests:** `TestUnserved`'s table flipped for the withdrawn refusals (catches a refusal left);
  `client_unix_test.go`'s tests extended to a fixture started through `Start` (catches clients never
  brought up, or left behind); `grants`' table for the squashed share (catches the everyone-read
  grant missing, which would refuse a squashed root's mount). The cells of T15.4 to T15.6 are the
  consumers.
- **Rules:** rule 9: the `decision:` narrowed in the same change.

### T15.4 pjdfstest at NFSv4.0 and v4.1

**Subtask T15.4 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T15.3.
- **Covers:** R7, R16, R17, R18.
- **Deliverables:** `tests.yml`: `pjdfstest/badger/4` and `pjdfstest/badger/4.1` leave the skip,
  which keeps the `badger-s3` cells by name; `test/posix/known.yaml`: each failure of the two cells'
  first runs, each citing the RFC section whose decision fails it or naming its issue (R16, D3),
  `where: {nfs: ["4", "4.1"]}` where it applies to both; its header no longer says only the NFSv3
  cell runs. Consumed by E16's burn-down.
- **Acceptance criteria:**
  - Both cells grade green on pull requests; the NFSv3 cell's entries are unchanged unless an entry
    now also applies to NFSv4.
- **Tests:** the cells, through the kernel client; an entry whose file passes fails the run.
- **Rules:** rule 6.

### T15.5 cthon04 on the node

**Subtask T15.5 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T15.2, T15.3, E12.
- **Covers:** R11, R12, R14, R17, R18.
- **Deliverables:** `cthon04` gains `badger` in its `profile` axis (D2); it leaves the skip but its
  `badger-s3` cells; `test/nfs-mount/cthon04/known.yaml` rewritten from the six cells' first runs:
  v1's `special/op_chmod` and `basic/test6` entries dropped unless v2 fails them too, §13's
  named-attribute row if a program fails by it, each other failure planned with its issue (D3).
  Consumed by E16's burn-down.
- **Acceptance criteria:**
  - The six cells grade green on pull requests; the `v3` cell's `lock/tlocklfs` and `lock/tlock64`
    run, reaching NLM through the host's rpcbind (T15.2), and either pass or are entries naming
    E16's issue.
  - Every option set keeps `tcp` or a version that runs over TCP only (R12).
- **Tests:** the cells, through the Linux kernel client in its own namespace: the `v3` lock
  programs fail if the registration is missing, since the client's lock manager then finds no NLM
  (the consumer-layer test of T15.2).
- **Rules:** rule 6; rule 8: the kernel client, its own `rpcbind` and `rpc.statd`, and the host's.

### T15.6 nfstest on the node

**Subtask T15.6 estimate: 2 man-days.**

- **Track:** B. **Depends on:** T15.2, T15.3, E12.
- **Covers:** R11, R12, R14, R17, R18. Its `v3` cell needs T15.2 for MOUNT as well as NLM: nfstest
  mounts by itself, with no `mountport=`.
- **Deliverables:** `nfstest` gains `badger` in its `profile` axis (D2); it leaves the skip but its
  `badger-s3` cells; `test/nfs-mount/nfstest/known.yaml` rewritten from the six cells' first runs:
  the `delegation` module under `v4.0` as §13's `DELEG*` row (§5.3, `fix: wontfix`), each other
  failure planned with its issue (D3), v1's entries dropped unless v2 fails them. Consumed by E16's
  burn-down.
- **Acceptance criteria:**
  - The six nightly cells grade green in a dispatched run on `develop` (the suite's tier is
    nightly); the two-client modules (`cache`, `delegation`) reach the second client.
- **Tests:** the cells, through two Linux kernel clients in their own namespaces; an entry whose
  test passes fails the run.
- **Rules:** rule 6.

### T15.7 pynfs at minor 2

**Subtask T15.7 estimate: 1 man-days.**

- **Track:** B. **Depends on:** T15.1.
- **Covers:** R9, R14, R17, R18, R19.
- **Deliverables:** a `pynfs` option with its own command, `pynfs-4.1 … --minorversion 2`, on
  `badger` (D6); its entries in `known.yaml` under the option's `where`: `ALLOC*` as §13's
  `ALLOCATE` row (§9.3, `fix: wontfix`), each other failure, `XATT*` among them, planned with its
  issue (D3); RFC 21 §13's suites paragraph names the option and no longer lists "pynfs at minor 2"
  among what no suite runs. Consumed by E16's burn-down.
- **Acceptance criteria:**
  - The cell grades green on pull requests; `XATT*` runs, which no minor-0 or minor-1 cell reaches.
  - `dt docs --check` passes with the option named.
- **Tests:** the cell; `dt docs --check` in `lint-repo` fails if the paragraph names an option the
  registry lacks.
- **Rules:** rule 6.

### T15.8 pynfs over Kerberos

**Subtask T15.8 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T15.1, S6b, E13.
- **Covers:** R10, R17, R18, R19.
- **Deliverables:**
  - dt's Kerberos fixture for NFS (D7), the first caller of `startKDC` on the node's path, which
    nothing calls on `develop`: `NotSetUp` stops refusing Kerberos without SMB on Linux; the
    KDC holds `nfs/{server}`; the node takes its keytab through the API's `SetKeytab`;
    `{user}`'s ticket in a cache the cell's command reads. Consumed by this cell.
  - `flake.nix`: pynfs built with `gssapi`.
  - A `pynfs` option, `nfs4.0` with `--security krb5` and `all gss`, `kerberos: true`, on `badger`;
    its entries in `known.yaml`: the minor-0 skips of `GSS*` and `SEC7` no longer apply to it, and
    each failure is planned with its issue (D3, E13's tests by E16's issue). RFC 21 §13's suites
    paragraph names the option and drops "pynfs over Kerberos" from what no suite runs.
- **Acceptance criteria:**
  - The cell grades green on pull requests; pynfs's `GSS*` and `SEC7` run in it.
  - A fixture that cannot get a ticket fails its setup, never runs pynfs under `sys`.
- **Tests:** dt's `unit` table for the Kerberos fixture's principals and environment (catches the
  `cifs/` principal alone or a missing `KRB5CCNAME`); the cell itself, whose `GSS*` tests fail if the
  server is reached under `sys`; `dt docs --check` as in T15.7.
- **Rules:** rule 8: a real KDC; rule 9: `NotSetUp`'s `decision:` narrowed.

## 7. Order of work

```mermaid
flowchart TD
  S7(["S7 the node serves NFS"]):::sync --> T15_1["T15.1 pynfs at minors 0 and 1"]
  S7 --> T15_2["T15.2 rpcbind registration"]
  S7 --> T15_3["T15.3 Fixture: NFSv4 mounts, namespaced clients"]
  EV4(["E5, E8, E9: NFSv4 served"]):::sync --> T15_1
  EV4 --> T15_3
  E11(["E11: NLM and NSM"]):::sync --> T15_2
  E12(["E12: NFSv4.2 operations"]):::sync --> T15_5
  E12 --> T15_6
  T15_3 --> T15_4["T15.4 pjdfstest at NFSv4.0 and v4.1"]
  T15_2 --> T15_5["T15.5 cthon04"]
  T15_3 --> T15_5
  T15_2 --> T15_6["T15.6 nfstest"]
  T15_3 --> T15_6
  T15_1 --> T15_7["T15.7 pynfs at minor 2"]
  T15_1 --> T15_8["T15.8 pynfs over Kerberos"]
  S6b(["S6b and E13: GSS contexts accepted"]):::sync --> T15_8
  T15_4 --> C1(["after T15.4: pjdfstest whole"]):::sync
  T15_6 --> C2(["after T15.5 and T15.6: the mount suites on"]):::sync
  T15_5 --> C2
  T15_8 --> C3(["after T15.7 and T15.8: every cell of RFC 21 §13 runs"]):::sync
  T15_7 --> C3
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T15.1, T15.2 and T15.3 are the blockers, each with two or three subtasks on it, and none depends on
another, so they come first: T15.1 first as the riskiest (pynfs's first full run on the node
decides the largest known file and the cell's time), T15.2 next (new code against a system daemon),
then T15.3. From T15.3 the mounting path runs on: pjdfstest, then cthon04 and nfstest, which also
wait for T15.2; then pynfs's two options, which build on T15.1. Checkpoint after T15.4: pjdfstest
runs every version the release goal names; after T15.5 and T15.6: the mount suites run; after T15.7
and T15.8: every cell runs, and E16 can size its burn-down.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T15.1 | 3 | S7 | pynfs on the node, its fixture and its known file: the largest list, alone |
| 2 | T15.2 | 3 | S7 | the sidecar, node code with its own tests |
| 3 | T15.3, T15.4 | 3 | S7 | the fixture's refusals withdrawn and the first suite that needs them |
| 4 | T15.5, T15.6 | 3.5 | PR 2, PR 3 | the two mount-option suites, which share the namespaced clients and the rpcbind registration |
| 5 | T15.7, T15.8 | 4 | PR 1 | pynfs's two new cells and the one amendment to RFC 21 §13's suites paragraph |

A suggestion only: one pull request per subtask works as well. PR 1, PR 2 and PR 3 can be open at
once.

## 9. Open points

1. **Q1, who builds the system rpcbind registration: answered (a) in review.** No issue owns it:
   the RFC 21 implementation plan's §6.6 row gives the port mapper and rpcbind registration to the
   cutover, and E11's §1.2 says E15 turns cthon04's and nfstest's NFSv3 lock tests on "after the
   cutover's registration, never before". Without it no Linux NFSv3 client reaches NLM, on CI or in
   production, unless it mounts with `nolock`, and one that mounts without `mountport=` finds no
   MOUNT. Options:
   (a) E15 builds it, as T15.2 (`internal/sidecar/rpcbind`, `rpcbind.New()` built by `node.New`,
   3 man-days, and the ledger row keeps the port mapper and the sidecars' enabled setting;
   (b) T15.2 is dropped; cthon04's `v3` lock programs become planned entries naming a new deferred
   issue for the row, and nfstest's whole `v3` cell too, since nfstest mounts by itself with no
   `mountport=` and finds MOUNT only through rpcbind; the epic is 13.5 man-days;
   (c) T15.2 is dropped and the `v3` cells of `cthon04` and `nfstest` stay in the skip by name until
   the cutover registers, as E11's §1.2 reads.
   Answer: (a), written in place. RFC 20 §3.5 specifies the sidecar whole, the runner is on
   `develop` waiting for a sidecar, and an NFSv3 server whose locks no client
   finds is not the release RFC 21 §6 describes; knfsd's daemons and NFS-Ganesha register the same
   programs (from memory). Under (a), E11's §1.2 sentence needs
   amending to name T15.2, proposed in point 5.
2. **Q2, whether NFS itself is registered too: answered (a) in review.** RFC 20 §3.5 names the
   auxiliary services only (D5). knfsd registers NFS as well (from memory), which lets an NFSv3
   mount without `port=` find a server on a port other than 2049, such as the default 12049.
   Options: (a) the auxiliary services only, as written; (b) NFS versions 3 and 4 too, with RFC 20
   §3.5's row amended. Answer: (a), written in place: NFSv4 clients never ask rpcbind, and
   `port=` is already needed for them on 12049; (b) costs a quarter of a man-day if chosen.
3. **Q3, turning pynfs on while E10 is open: answered (a) in review.** E10 has eight of its nine
   subtasks open, so T15.1's first runs list its delegation tests as planned entries naming #6957,
   and each E10 pull request that turns one green must remove its entry in the same change (rule
   6), or its cell fails. Options: (a) T15.1 runs at S7 as written, the entries the cost of starting
   now; (b) T15.1 waits for E10 to close, so pynfs's file starts smaller and E10's pull requests
   carry no entries. Answer: (a): S7 is reached, a failure outside a known file is visible only
   once the cell runs, and E8's and E9's last subtasks merged the same way, while their cells were off.
4. **The estimate's least certain parts.** T15.1, T15.4, T15.5 and T15.6 size the writing of known
   files whose length is unknown until the first runs: pynfs's v1 file held 58 entries and v2 has
   more areas open. T15.8 carries dt's first Kerberos fixture for NFS and a `gssapi` build of pynfs,
   neither tried. Fixing what the files list is E16's, not here.
5. **Proposals to other documents, not made here.** This document's pull request touches only
   `.planning/rfc-21-nfs-epic15.md`. It proposes, for a follow-up the user asks for: the RFC 21
   implementation plan's E15 row and heading set to this figure (8 subtasks, 16.5 man-days, from
   "planned after S7"), and its "Plan estimate" line counting epic 15; RFC 20's implementation
   plan's ledger row for the NFS lock grace setting closed by the RFC 21 plan's D11 (D1); the three
   places Q1 (a), the decision recorded in this document's review, moves the rpcbind registration
   from the cutover to T15.2:
   - the RFC 21 plan's §6.6 row "The port mapper answering on UDP and TCP, rpcbind registration"
     (`.planning/rfc-21-nfs-plan.md`, line 1404), narrowed to the port mapper;
   - E11's §1.2 sentence "E15 turns those cells on after the cutover's registration, never before"
     (`.planning/rfc-21-nfs-epic11.md`, line 105), naming T15.2 instead of the cutover;
   - the RFC 20 plan's ledger row "concrete sidecars: mDNS, WS-Discovery, the port mapper, rpcbind
     registration, with their enabled settings …" (`.planning/rfc-20-adapters-plan.md`, line 992),
     narrowed to everything but the rpcbind registration;

   the RFC 21 plan's §1.4, which keeps the four suites off "until the cutover, when E15 rewrites their
   `known.yaml`", while T15.1 turns them on at S7; and E16's §1.3 line on E15, which names
   `settings.NFS` among what E15 delivers, though it is on `develop` (D1).
6. **The `badger-s3` cells have no owner.** They stay skipped by name until a remote store ships
   (D2). RFC 23's implementation plan gives its own `badger-s3` scenarios to its T8.10, in v1.1, but
   no document turns on `pjdfstest`'s, `pynfs`'s, `cthon04`'s or `nfstest`'s `badger-s3` cells.
   Proposed: a row of the RFC 21 implementation plan's §6.6 deferral ledger, owner RFC 8's second
   part (the remote tier), trigger a node composing a remote store, added in the follow-up of point
   5.
7. **`nfstest` is nightly.** `test/suites.yaml` gives it the nightly tier, so its cells run on
   `develop` and in a dispatched run, never on a pull request; T15.6's acceptance is a dispatched
   run.
8. **A gap in R4's enforcement, outside this epic's subtasks.** No test on `develop` refuses a
   `Reconfigure` whose certificate pair does not load and checks the serving adapter unchanged:
   `TestReconfigureModes`, `TestCertPairRotated` and `TestOverlappingReconfiguresPruneNothingTheOtherApplies`
   reconfigure with pairs that load. The code is there (`Server.Reconfigure` loads first). Proposed:
   a quarter-day test in `internal/adapter/nfs`, filed against E3's area as a follow-up, rather
   than a subtask here, since nothing in this epic touches it.
