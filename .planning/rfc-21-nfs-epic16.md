# Epic 16: NFS adapter v2 E2E green

**Sources:** [RFC 21](../docs/internals/rfcs/rfc-21-nfs.md) §11.5's totality sentence and its
"What runs while draining" paragraph, §11.6's "§11.1–§11.5 total mapping" row and its two
cross-protocol rows, §12's N13, N14, N17, N23 and N24 for one node, N22's held-I/O half and N26's totality clause (every neutral error maps to one NFS status; the translations' other clauses are E3's and each handler epic's), and
§13's opening, "What must not
stand in" and suites paragraphs with the rows that need the composed node, a restart, a kernel client
or both adapters: "§11.5 full journal", "§9.1 stability", "§9.1 loss verifier", "§9.1 failed stable
write *(1 node)*", "§9.2 close-to-open and WCC *(1 node)*", "§5.4 single-node restart", "§5.2, §5.4
lock across a restart *(1 node)*", "§5.4 NFSv4.0 signal", "§5.1 revoke across a restart *(1
node)*"'s NFSv4 steps, "§6.1 NLM grace", "§6 NLM", "§5.3 lock recall", "§5.3 handle-cached deny
mode", "§5.5, §6.1 conflict holder"'s SMB step, "§8.1 ctime", "§8.1 privilege *(1 node)*", "§11.1
refused credentials *(1 node)*" on the composed node, "§11.3 audit entries"' administrator
steps, "§11.3 read-only marker"'s SMB steps, "§9.3 NFSv4.2"'s steps other
than xfstests, "§9.3 copy and clone"'s steps that need a clone the engine runs, "§9.3 hold budget
*(1 node)*"'s NFSv4.1 steps on the composed node and its NFSv3 step, "§5.2 delegation stateid" under
Kerberos and "§2.2 TCP only"'s mount step;
[RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §6.10's pipeline micro-benchmark and end-to-end
benchmark for NFS, §7's `unit/adapter-allocs` sentence, §7.3, §7.4's NFS halves, §7.5's NFS halves
("§3.1 drain", "§3.2 reconnect", "§4.4 Kerberos and AD", "§5.5 TLS"), §8.5's suites paragraph and
§9's A7 and A18; [RFC 19](../docs/internals/rfcs/rfc-19-authorization.md) §9's rows through both
adapters, their NFS halves, with its "What must not stand in" and suites paragraphs;
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §10's Tier 2 rows that E7's document hands here:
"one uid, two proofs"' Kerberos read, the `sec=krb5` steps of "admin needs proof" and "owner
strings", "error is not "unknown"" on the composed node, and "client in the key", "root" and
"squash order follows the proof" over NFSv4; "disable takes effect" whole, through both adapters,
which E13's document hands here; and the `SP4_MACH_CRED` step of "no file spelling" with a Kerberos machine principal,
which E8's document hands here; [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §2's R10 and §4.10. From
[RFC 20's implementation plan](rfc-20-adapters-plan.md)'s deferral ledger (its §6.2): the
`test/required-tests.json` pins for the adapters' authorization gates, and "a `core` soak under real
traffic". Every RFC citation is `origin/feat/storage-v2`'s text. Of the sections owned, `develop`'s
copy lacks RFC 20 §6.10's sentence on goroutines per record, which this epic holds (R9), and the red
cell's name, `adapter-conformance`, in RFC 20 §8.5's suites paragraph; its RFC 29 §4.10 names
`unit --nonrace` where `feat/storage-v2` has "a non-race option of `unit`", and keeps the Slack
posting rules `feat/storage-v2` drops. The other way round, RFC 21 §13's release goal names pynfs
`nfs4.1` at minor 2 (`XATT*`, `ALLOC*`) and `nfs4.0` over `krb5` (`GSS*`, `SEC7`) only in
`develop`'s copy, where #5733 added them; `feat/storage-v2`'s names only the `nfs4.0` and `nfs4.1`
trees. This epic cites `develop`'s for those two cells (§1, §1.1).
Cited, not owned: RFC 21 §13's "Tests expected to fail" (the burn-down, §1.1); RFC 1 §1.3 on crashes
simulated beneath the code under test; RFC 24 §6.1.
**Track:** the team.
**Epic 16 estimate: 14 subtasks, 51.5 man-days.**
**Depends on:**
- **S5**, the composed in-process node, `internal/node/nodetest`, serving NFS (and SMB, for T16.6),
  for T16.1 to T16.6 and T16.14. Its test clock, `Harness.Clock`, which `nodetest` already passes
  to the node as its `Clock`, is what every in-process row advances.
- **E14**'s T14.1, whose XDR writer and reader the in-process rows, the pipeline benchmark and
  `nfsops` encode their calls with (pending Q5).
- **S7**, `dfs` serving NFS, and RFC 23's implementation plan's epic 7, which builds the server
  fixture the e2e tests start `dfs` through, and its epic 8, which rebuilds the e2e helpers on it,
  takes `e2e` out of `tests.yml`'s data-path skip's suite list with its T8.2 and stops skipping the `e2e`
  cell by name with its T8.6a, its first green test (that plan's epic 8, its D2), for T16.7 to
  T16.10 and T16.13. T16.7 cannot land first: it needs that epic's T8.1, which lands with T8.6a.
  Not E15: by that epic's D2 a cell leaves the filter with its first green test, so `e2e/kerberos`
  and `e2e/cross-protocol`, skipped by name until then, leave with RFC 23's T8.8, with T16.8 or T16.9
  here, or with RFC 22's epic 16, whichever lands first. E15 takes out only `pjdfstest`, `pynfs`,
  `cthon04` and `nfstest`, which the burn-down waits for (§1.1).
- **S6b** and **E13** for every Kerberos step (T16.3, T16.6's "disable takes effect", T16.8, the
  Kerberos rows of T16.9 and T16.10).
- The handler epics whose rows these are: E4, E6 and E7 (their composed-node and end-to-end halves),
  E8 and E9 (sessions, stateids, reclaims), E10 (recalls, revokes), E11 (NLM, NSM, `rpcclient`), E12
  (`READ_PLUS`, `CLONE`, the hold budget), and every table for T16.11.
- Outside this programme's NFS epics: RFC 22's implementation plan for SMB on the composed node and
  its scripted client (T16.6), its negotiation epic's totality helper in `core`'s `errors.go`
  (T16.11), and its epic 16, which writes the SMB halves of the rows two adapters share (D2).
**Blocks:** nothing in this programme. RFC 21's release waits for the burn-down this epic gains
once E15 has turned the four suites on (§1.1; RFC 21 §13's release goal).

---

## 1. Goal

Epic 16 runs every NFS row no lower layer can show: on the composed node, faults and crashes
injected beneath it, across a restart and through both adapters; through Linux kernel clients, with
Kerberos and TLS; and the benchmarks and soak. It closes the totality test over every NFS table and
pins NFS's authorization gates so that removing one is a visible edit.

**At the end of the epic:**

- a test fails when any NFS table lacks a row for an error the service or `core` can return, for any
  operation and version the table distinguishes;
- on the composed node, a stable reply survives a crash, a lost unstable write reaches the next
  `COMMIT` as a new verifier, a full journal is answered retry-later and never "no space", and a
  quota at once;
- a restart of the one node opens a new grace instance that NFSv4.0, NFSv4.1 and NLM clients each
  see by their own signal, reclaim in, and cannot use to reclaim state an administrator revoked;
- a lock from another client recalls a delegation before it is decided, over NFSv4 and NLM alike, and
  a quiesced or netgroup-restricted share is refused on every NFS entry path;
- the rows reaching one file through NFS and SMB pass, in process for the wire answers and with
  `nfs4_setfacl` and `smbcacls` for RFC 19's;
- Linux kernel clients survive a drain under `tar`, a restart under a held lock and session, mount
  with `krb5`, `krb5i`, `krb5p` and `xprtsec=tls`, and see close-to-open consistency;
- the pipeline micro-benchmark gates NFSv3's and NFSv4.1's allocations per request in
  `unit/adapter-allocs`, a nightly cell measures NFS end to end against knfsd, and a soak under
  kernel traffic ends with nothing leaked;
- `test/required-tests.json` names NFS's authorization gates, and every package holding an
  allocation gate is in `unit/adapter-allocs`;
- after E15, `pjdfstest` (NFSv3, v4.0, v4.1), `pynfs` (`nfs4.0`, `nfs4.1` at minor 1, and the two
  cells E15 adds: `nfs4.1` at minor 2, `XATT*`, its `ALLOC*` excused by §13's `ALLOCATE` row, and
  `nfs4.0` over `krb5`, `all gss`, `GSS*` and `SEC7`), `cthon04` and `nfstest` pass every
  test outside RFC 21 §13's "Tests expected to fail" (its release goal); the subtask is added once E15
  has run them (D7).

### 1.1 In scope

The composed node's crash and fault seams; the in-process rows on the composed node (durability,
capacity, identity over NFSv4, restart and grace, locks and recalls, share entry, the rows through
both adapters whose assertions are wire answers); the kernel-client rows in `e2e`, `e2e/kerberos`
and `e2e/cross-protocol`, with a capture helper; RFC 19 §9's NFS halves with real tools; the
totality test; the pins; the pipeline micro-benchmark; the nightly end-to-end benchmark cell and the
soak; RFC 21 §13's suites paragraph amended to say where the in-process rows run (D1).

**The burn-down of `pjdfstest` (NFSv3, v4.0 and v4.1 mounts), `pynfs` (`nfs4.0`; `nfs4.1` at
minors 1 and 2, minor 2 running `XATT*` with `ALLOC*` excused by §13's `ALLOCATE` row; and `nfs4.0`
over `krb5`, `all gss`, running `GSS*` and `SEC7`), `cthon04` and `nfstest`** to RFC 21 §13's "Tests expected to fail": RFC 21 §13's release goal is
all four green at release with only those failures, and the burn-down is not done until they are.
`pjdfstest` has no expected-to-fail list yet: E15 fills it from its first v2 run, each entry citing
the RFC section whose decision fails it. It takes the pynfs steps of "§3.1, §3.2 sessions *(1
node)*", "§3.2 reply cache", "§4.2 v4.0 owners *(1 node)*", "§5.2 stateids *(1 node)*" and "§8
attributes", and cthon04 and nfstest over NFSv3.
It is planned after E15 (D7): v2's failures in those suites are known only once E15 turns them on,
so this document gains its subtask, sized then, by a pull request.

The burn-down starts from a known floor: tests the other RFC 21 epic reviews found red with no §13
row. Each leaves this list when its own epic fixes it or a §13 row records its decision; until then
it is the burn-down's.

- pynfs `nfs4.0`: the invalid-argument `OPEN` and `LOCK` tests that reuse the owner and meet the
  sequence ID left unadvanced by `NFS4ERR_INVAL` (E9's review); `CIDCF3` (E8's).
- pynfs `nfs4.1`: `EID6`, `EID6a` to `EID6h`, `RECC4`, `CSESS27` (E8's review).
- pynfs `nfs4.1` `DELEG24` and `DELEG25`, which need `CB_GETATTR`: E10's Q5, recommending a §13 row.
  `DELEG7`, `DELEG8` and `DELEG26` have rows in E10's T10.2, T10.7 and T10.4 now.
- nfstest's `delegation` module under NFSv4.0: E10's gap 6 widens §13's `DELEG*` row to it.
  nfstest's recalls on another client's `SETATTR`, `REMOVE` and `RENAME`: E10's R38.
- pynfs `nfs4.0` `GSS*` and `SEC7`, skipped today because the run uses `--security sys`: they run
  in E15's `krb5` cell (`all gss`, in RFC 21 §13's release goal), whose red tests are the
  burn-down's; the cell needs S6b and E13 for the server to accept a GSS context.

Not on it: pjdfstest's uid 65534 fixture and pynfs `ACL5` and `ACL10`'s uids, which E15's fixture
fixes cover; cthon04's `lock/tlocklfs` and `lock/tlock64` and nfstest's `lock` over NFSv3, which
wait on the cutover's rpcbind registration through E15 (E11's §1.2); pjdfstest at NFSv4.2, which the
pinned pjdfstest has no tests for (no xattr directory at `03eb257`).

### 1.2 Out of scope

- **Cross-node steps** of every row: the cluster stage, the RFC 21 implementation plan's deferral
  ledger, row "RFC 21's (cluster) parts". "§3.2 reply cache"'s node loss with no grace and "§9.2
  change info"'s two-node step among them.
- **"§11.5 full journal" with the store unreachable**: that ledger's row "A remote outage on the
  composed node", owned by RFC 8's second part. The step making the store deny puts needs the same
  remote tier and goes with it (§9, point 5).
- **xfstests and pynfs's reboot tests** (§9.3, "§5.4 reboot *(1 node)*"): that ledger's row "RFC 21
  §13's rows no suite runs".
- **RFC 20 §7.5's "§6.5 cancel" and "§6.2 order"**: each names SMB alone, so neither has an NFS
  step. RFC 22's implementation plan's epic 16 runs them (§9, point 4). "§6.1 slow client" reads
  over SMB as client A, but its client B runs `GETATTR`, an NFS operation, so whether it has an NFS
  step is open (Q6); until answered, RFC 22's epic 16 runs it.
- **The SMB halves** of the rows through both adapters: RFC 22's implementation plan's epic 16 (D2).
- **T16.6, T16.9, T16.10 and T16.11's pins on T16.6**: each needs the node to serve SMB, and T16.9
  and T16.10 RFC 23's implementation plan's epics 7 and 8 too. They are the RFC 21 implementation
  plan's deferral ledger rows "E16's T16.6", "E16's T16.9", "E16's T16.10" and "E16's T16.11",
  owned by RFC 22's implementation plan.
  "disable takes effect"'s SMB halves, the Kerberos session and the local NTLM one, are RFC 18's
  implementation plan's E9's (its T9.4, R10), as RFC 22's implementation plan's §1 sends RFC 18
  §10's Tier 2 SMB rows there; T16.6 runs the row through both adapters, so its SMB Kerberos step
  repeats T9.4's, as D2 accepts for a row two epics reach.
- **"§8.1 privilege"'s `tar xpf` steps over Kerberos** (R25, T16.8): no sign-in binds a Kerberos
  name to root yet, so root through a `sec=krb5` mount acts as anonymous. The RFC 21
  implementation plan's deferral ledger, row "E16's T16.8", owned by RFC 18.
- **RFC 18 §10's "`AUTH_SYS` from the directory", "mint from a claim, guarded" and "`ManageGIDs`"
  over NFSv4**: E7's T7.6 runs them through NFSv3 on the composed node, and their resolution is the
  same for every NFS version once E3's T3.1 has decoded the credential, and NFSv4's statuses for
  their answers are E5's table rows, tested there, so a second run over NFSv4 catches nothing the
  first misses (§9, gap 2).
- **The rows' halves on `memory.New`**, which the handler epics own: E4's NFSv3 steps, E6's RFC 19
  halves (its R43 and R44), E7's `AUTH_SYS` rows over NFSv3 (its T7.6), E9's "§11.3 read-only marker"
  with the marker set through the service, E10's lock met during a recall, E11's "§5.1 revoke across
  a restart"'s NLM steps, E12's NFSv4.2 rows and E13's Kerberos steps of "§8.1 privilege" against
  `memory.New`.
- **RFC 19 §9's rows with no NFS step**: "§3.3 walk and maximal access" (the service's, and the wire
  tests' against reference servers), "§2.3 deny-only", "§2.4 generic rights", "§2.8 no partial set",
  "§3.1 `via`", "§3.4 maximal access", "§3.4 what an open holds", "§2.8 lookup failure", and "§3.8
  locks outside an open", which names NFSv3's lock manager and is E11's.
- **The error label's list of sentinel names** (RFC 20 §7.3), which no protocol owns: the totality
  helper's owner, RFC 22's implementation plan's negotiation epic.

### 1.3 Names used here

- **E3**, the RPC layer and the scripted client, `adaptertest/nfsclient`.
- **E4**, NFSv3 and MOUNT. **E5**, the NFSv4 namespace, attributes and data path. **E6**, the NFSv4
  ACL attributes. **E7**, identity's NFS side.
- **E8**, clients and sessions. **E9**, opens, stateids and locks. **E10**, delegations and the back
  channel. **E11**, NLM, NSM and the datagram path. **E12**, the NFSv4.2 operations. **E13**,
  RPCSEC_GSS. **E14**, the capture diffs against knfsd.
- **E15**, the integration with the node: `settings.NFS`, and `pjdfstest`, `pynfs`, `cthon04` and
  `nfstest` out of the data-path skip. The `e2e` cells are not E15's (RFC 23's implementation plan's epic 8, its D2).
- **S5**, the composed in-process node, `internal/node/nodetest`, serving NFS.
- **S6b**, Kerberos sign-in behind `SignIn`: RFC 18's implementation plan's epic 5.
- **S7**, the node serves NFS through `dfs`: the cutover, which E15 and T16.7 to T16.10 and T16.13
  wait for.
- **RFC 22's epic 16**, the SMB counterpart of this epic in RFC 22's implementation plan.

## 2. How the general rules apply

The rules are those of [the RFC 21 implementation plan's §1.5](rfc-21-nfs-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests, under `-race` ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | T16.1 to T16.6, T16.11, T16.14 | the in-process rows run in `unit` under `-race` on the real composed node (T16.14's large steps in the non-race `unit/node-clone`), driven by E3's scripted client and RFC 22's; a fault is the journal kit's `kit.Seam` or `kvtest.FaultKV` around the real store (kind 3), time the node's test clock (kind 1); no other double |
| rule 2, fuzz tests where relevant | none | nothing here decodes a peer's bytes; the decoders' targets are the middle epics' |
| rule 3, observability follows RFC 25 and RFC 20 §10 | T16.2, T16.13 | no series is added; the soak reads `adapter_unmapped_errors_total` and `adapter_handler_panics_total`, and T16.2 reads none of the series pending the RFC's author |
| rule 4, profiling: leaks, allocations and contention | T16.2 to T16.6, T16.12 to T16.14 | every in-process row of T16.2 to T16.6 and T16.14 ends with `adaptertest.CheckLeaks`; T16.12 is RFC 20 §6.10's allocation gate; the soak asserts the pools empty and no goroutine growth (R15) |
| rule 5, public interface and internals, at the layer that consumes a value ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | each row asserts what a client reads: the status on the wire, the bytes read back, the file a kernel mount sees, the descriptor `smbcacls` prints |
| rule 6, known failures shrink | none, until the burn-down | `e2e` and `unit` keep no `known.yaml`; the burn-down's subtask, added after E15, removes entries (§1.1) |
| rule 7, v2 ignores v1 | all | the rows come from the RFCs; `develop`'s e2e tests are not ported, and only `test/e2e/framework`'s mount, Kerberos and netns helpers, which import nothing of v1, are reused |
| rule 8, real dependencies for properties of those dependencies | all | the composed node with Badger under `t.TempDir()` and the journal on a real directory for durability; Linux kernel clients, `tlshd`, a real KDC, `nfs4-acl-tools` and `smbcacls` for client behaviour; knfsd as the nightly reference |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T16.13 | the soak's `ponytail:` (D5); D3's and D6's `decision:` markers at their sites |
| rule 10, a test must be able to fail | all | each test names the change that fails it; the totality test fails on a row removed; the allocation gate on one allocation added; the cell check on a package dropped from the cell |
| rule 11, a symbol is exported only if an interface uses it | T16.1, T16.7 | exported: `nodetest`'s `Faults`, `Seam`, `KV` and `Crash`, for this epic's in-process rows and RFC 22's epic 16; `framework.Capture` and `framework.TsharkFields`, for T16.7 and T16.8. Nothing else |
| rule 12, each subtask creates only what it declares | all | each helper lands with its first consumer: the seams with T16.2 in PR 1 (T16.1's own tests reach them only through the service), the capture with T16.7 |
| rule 13, translate, never decide | none | no adapter code is written here; the rows assert the service's decisions as the adapter carries them |
| rule 14, nothing deferred is lost | all | every row's step left out is named in §1.2 with its owner; the burn-down is in scope, its subtask sized after E15 as a recorded decision (D7) |

## 3. Requirements and invariants

Every MUST and MUST NOT that RFC 20, RFC 21, RFC 19, RFC 18 and RFC 29 place on this epic, numbered
so that subtasks and tests can cite them. A section cited with no RFC named is RFC 21's.

**Totality and pins**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Every error of each NFS table's declared domain, the errors its callers can hand it, each sentinel of `vfs.Errors()` and `core.Errors()` it holds and one value of every typed kind, has a row in that table, for every operation and version the table distinguishes; a table with no declared domain fails; a new service error fails the test, in every table that declares the whole service, until NFS says what it means | MUST | RFC 20 §7.3, §9 (A7); §11.5, §11.6 ("§11.1–§11.5 total mapping"), §12 (N26) | T16.11 |
| R2 | The same test pins each NFS table's `NotFailure` rows: none | MUST | RFC 20 §7.3 | T16.11 |
| R3 | `ErrNotLast`, `ErrTooManyPending` and `ErrCancelled` map to the table's fault; `ErrNotNegotiated`, `ErrNoSession`, `ErrNoTree` and `ErrExpired` have rows with the session and GSS tables, and the totality test fails until they do | MUST | §11.5 ("What runs while draining") | T16.11 |
| R4 | NFS's authorization gates are named in `test/required-tests.json`, so a test guarding one cannot be removed unseen | MUST | RFC 20 implementation plan, deferral ledger (`test/required-tests.json` pins) | T16.11 |
| R5 | Every NFS allocation gate runs per change in the non-race cell, `unit/adapter-allocs`, since the gates skip under `-race` | MUST | RFC 20 §6.10, §7 | T16.11, T16.12 |

**Benchmarks and soak**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R6 | The pipeline micro-benchmark runs NFS's whole pipeline over loopback against a null service, for NFSv3 and NFSv4.1, per change in the non-race cell, reporting ns and allocations per request; ns carries no gate until a baseline is checked in | MUST | RFC 20 §6.10 | T16.12 |
| R7 | Allocations per request are asserted equal to a checked-in number that may only fall: a count below it fails until the number is lowered; tracing off | bound | RFC 20 §6.10 | T16.12 |
| R8 | At ratio 0.01, with `Deps.TraceIDs` returning only IDs the ratio rule rejects, warm-up included, `testing.AllocsPerRun` equals tracing off's | bound | RFC 20 §6.10 | T16.12 |
| R9 | Over every run, with tracing off and at ratio 0.01, each record starts one goroutine and leaves none running once its requests end | bound | RFC 20 §6.10; RFC 24 §6.1 | T16.12 |
| R10 | The end-to-end benchmark measures small operations (`GETATTR`, `LOOKUP`) per second on one connection and on the node, driven by the scripted client with a fixed number in flight, never by a kernel mount | MUST | RFC 20 §6.10 | T16.13 |
| R11 | Throughput uses kernel clients: `fio` sequential 1 MiB read and write on an NFSv3 and an NFSv4.1 mount, on one connection and on four with `nconnect` | MUST | RFC 20 §6.10 | T16.13 |
| R12 | Latency under load: the p99 of a 4 KiB write while a second client holds the node at half its request budget | MUST | RFC 20 §6.10 | T16.13 |
| R13 | The end-to-end benchmark runs nightly on the dedicated host, tracked and not gated; three nights below the 7-day median adds a note to the develop-status issue (pending Q3, whose (a) amends this to RFC 29 §4.10's flag, which fails nothing) | MUST | RFC 20 §6.10; RFC 29 §4.10 | T16.13 |
| R14 | A soak runs the node under real NFS traffic and fails on any unmapped error or handler panic | MUST | RFC 20 implementation plan, deferral ledger ("a `core` soak under real traffic"); RFC 20 §9 (A7) | T16.13 |
| R15 | Once the soak's traffic stops, the node's pools hold zero reserved bytes | invariant | RFC 20 §9 (A18) | T16.13 |

**The composed node: faults, durability and capacity**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R16 | A row that injects a fault below the server injects it beneath the single node composed as in production, through the composed harness, and a crash loses what the journal had not synced; nothing stands in for the node | MUST | §13 (opening, suites paragraph); RFC 1 §1.3 | T16.1 |
| R17 | "§9.1 stability": `DATA_SYNC` survives a crash with its `size` and `mtime`; 10^4 `FILE_SYNC` appends with the metadata store stalled are all answered; a `FILE_SYNC` overwrite of committed bytes with the store stalled gets no success before the store commits, `NFS4ERR_DELAY` within the deadline, and its reply follows the write's existence commit; the same for unstable overwrites and `COMMIT` | test row | §13 | T16.2 |
| R18 | "§9.1 loss verifier": unstable writes, the sync window holding them failed, then `COMMIT` succeeds with a verifier different from the writes', the client resends and the data reads back | test row | §13 | T16.2 |
| R19 | "§9.1 failed stable write *(1 node)*" on the composed node: the journal sync failed under a `FILE_SYNC` `WRITE` is `NFS4ERR_DELAY` / `NFS3ERR_JUKEBOX`, and the resent `WRITE` succeeds and reads back | test row | §13 | T16.2 |
| R20 | "§11.5 full journal"'s steps a single node without a remote tier can run, for the journal full and for one share's journal limit reached alike, as RFC 8 §10.2's table answers both: while the share's sync and repack can free room, bytes an overwrite or a removal left unreclaimed, `NFS4ERR_DELAY` (v4) and `NFS3ERR_JUKEBOX` (v3), never turned into `NOSPC` because a deadline ran out, and the writes succeed once room returns; with nothing either can free, every held byte live data, `NFS4ERR_NOSPC` / `NFS3ERR_NOSPC` at once; a user quota exceeded `NFS4ERR_DQUOT` at once, a project and a share-wide quota `NFS4ERR_NOSPC` at once | test row | §13; RFC 8 §10.2 | T16.2 |
| R21 | N17 on one node: a stability reply waits for its range's journal sync, for the existence commit of every pending overwrite of committed content in it, never for an append's or hole fill's, and, where its range covers committed content, for a recorded sync mark covering the sync; a transient capacity refusal is retry-later as long as it lasts, never "no space" because a deadline passed; only a logical quota or a permanent cause is answered at once; a `SETATTR` that grows a file is answered once its journal record is durable, its existence commit following lazily | invariant | §12 (N17) | T16.2 |
| R22 | N23: a loss of unstable writes reaches the next `COMMIT` as a changed verifier, never a success under the old one | invariant | §12 (N23) | T16.2 |

**Identity and authorization over NFSv4 on the composed node**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R23 | RFC 18 §10's Tier 2 rows over NFSv4.1 on the composed node: "one uid, two proofs"' Kerberos read granted through `Finance`; "admin needs proof"'s `sec=krb5` read granted; "owner strings"' `sec=krb5` `chown` to `alice@corp.example` succeeding and to `alice@other.example` refused `NFS4ERR_BADOWNER`, and a deleted user's file shown `nobody@…`; "client in the key" and "root" over NFSv4 with `AUTH_SYS`, and "squash order follows the proof" with its Kerberos steps | test row | RFC 18 §10; E7's document, §1.2 | T16.3 |
| R24 | RFC 18 §10's "error is not "unknown"" on the composed node: a store error on the `uid` index during an `AUTH_SYS` call to a share with an everyone grant of `read-write` is a retryable error, and nothing is created | test row | RFC 18 §10 | T16.3 |
| R25 | "§8.1 privilege *(1 node)*" over NFSv4: on `Squash=root` with uid 1500 granted `admin`, `AUTH_SYS` as 1500 is `NFS4ERR_PERM` for another's `chown` and `NFS4ERR_ACCESS` for another's mode-0600 file; root is squashed; over Kerberos as the `admin` principal both succeed; on a `sec=krb5` export, a principal mapped to uid 0 restores other owners with `tar xpf` under `no_root_squash` and is squashed, `NFS4ERR_PERM`, under `root_squash` | test row | §13 | T16.3, T16.8 |
| R26 | "§11.1 refused credentials *(1 node)*" on the composed node: a truncated `AUTH_SYS` credential, one with 17 gids, one with a 256-byte machine name, an `AUTH_DH` and an unknown flavour, each sent with a `CREATE` to a share with an everyone grant, are each `AUTH_BADCRED`, and nothing is created | test row | §13 | T16.3 |
| R27 | "§11.3 audit entries"' administrator step over the wire, as a proven caller, on NFSv4.0 and NFSv4.1: `sacl` and audit entries in `acl` read and set ("§11.3 ACL attributes" has no administrator step) | test row | §13 | T16.3 |
| R65 | "§5.2 delegation stateid" under Kerberos, as batch two's RFC 21 pull request amends it: alice opens a 0644 file over NFSv4.1 and gets a read delegation; bob, from the same client, `READ`s under its stateid, served; a second client quoting it, `NFS4ERR_BAD_STATEID`; under the write delegation alice gets on a second 0644 file, bob's `WRITE` `NFS4ERR_ACCESS`; alice's own `WRITE`, and `SETATTR` of the size, under the read delegation's stateid, `NFS4ERR_OPENMODE`, the files unchanged | test row | §13; E10's document, §9 | T16.3 |
| R66 | RFC 18 §10's "no file spelling", its `SP4_MACH_CRED` step with a Kerberos machine principal: a second machine principal's state operation on the first's `SP4_MACH_CRED` client record is refused | test row | RFC 18 §10; E8's document, §1.2 | T16.3 |

**Restart and grace on the one node**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R28 | "§5.4 single-node restart": after a client's `RECLAIM_COMPLETE` and lock, a restart raises the shard's incarnation, the client's reclaim is granted rather than `NFS4ERR_NO_GRACE`, and a second client's conflicting lock is refused until the reclaim | test row | §13 | T16.4 |
| R29 | "§5.2, §5.4 lock across a restart *(1 node)*": over NFSv4.0 the first `WRITE` after the restart is `NFS4ERR_STALE_STATEID`, never `NFS4ERR_BAD_STATEID`, `RENEW` is `NFS4ERR_STALE_CLIENTID`, and after `SETCLIENTID` and the confirm the lock's reclaim is granted in grace while a second client's conflicting lock is refused throughout; over NFSv4.1 the `SEQUENCE` carries `SEQ4_STATUS_RESTART_RECLAIM_NEEDED`; a Linux writer's I/O resumes without an error | test row | §13 | T16.4, T16.7 |
| R30 | "§5.4 NFSv4.0 signal" on a restart: an NFSv4.0 client's `RENEW` is `NFS4ERR_STALE_CLIENTID`, a `READ` under its open's stateid `NFS4ERR_STALE_STATEID`, and after `SETCLIENTID` and the confirm the client ID is unchanged and its reclaim granted; a Linux client completes recovery without looping | test row | §13 | T16.4, T16.7 |
| R31 | "§5.1 revoke across a restart *(1 node)*"'s NFSv4 steps: client X's open and lock revoked by an administrator and taken by Y, then a restart: X's reclaims `NFS4ERR_NO_GRACE`, Y's granted, X's new `OPEN` after grace granted and listing the shard again | test row | §13 | T16.4 |
| R32 | "§6.1 NLM grace" on a restart: with an NLM host and an NFSv4.1 client holding locks, the NFSv4.1 client's `RECLAIM_COMPLETE` does not end grace before its whole lease period | test row | §13 | T16.4 |
| R33 | "§6 NLM"'s `SM_NOTIFY` step on a restart: `SM_NOTIFY` reaches the host's statd, and the host reclaims | test row | §13 | T16.4 |
| R34 | RFC 20 §7.5's "§3.2 reconnect", its NFS half: a restart under an NFSv4.1 client holding a session and a lock: `NFS4ERR_BADSESSION`, a new session, the lock reclaimed in grace | test row | RFC 20 §7.5 | T16.4, T16.7 |
| R35 | N13 on one node: a restart opens a new grace instance, never a repeated one, signalled by `SEQ4_STATUS_RESTART_RECLAIM_NEEDED` or, to NFSv4.0, `NFS4ERR_STALE_CLIENTID` | invariant | §12 (N13) | T16.4 |
| R36 | N24 on one node: a stateid whose record is gone is `NFS4ERR_STALE_STATEID` when its bits name an earlier grace instance or its shard is in grace, `NFS4ERR_BAD_STATEID` otherwise; an administrator's revoke outlives a restart and is never reclaimed (its answers before a restart are E10's) | invariant | §12 (N24) | T16.4 |
| R37 | A single-node run tests only what binds one node: no row here is counted for a cross-node step, and the restart rows run against a restart of the single node. A review rule: no test can tell a row counted for a cross-node step | MUST NOT | §13 ("What must not stand in", opening) | T16.4 |

**Locks, recalls and share entry on the composed node**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R38 | "§5.3 lock recall": with A holding a write delegation, B's NLM lock and B's NFSv4 `LOCK` over a range A locked locally each send `CB_RECALL` before B's answer; after the recall B's `LOCK` is `NFS4ERR_DENIED`, a non-blocking NLM lock `NLM4_DENIED`, a blocking one `NLM4_BLOCKED` then `NLMPROC4_GRANTED` when A unlocks; with a read delegation and no local lock, `CB_RECALL` before B is granted; while A delays `DELEGRETURN`, `NFS4ERR_DELAY`, `NLM4_BLOCKED` then `NLMPROC4_GRANTED`, and `NLM4_DENIED_GRACE_PERIOD` for a non-blocking NLM lock, never `NFS4ERR_DENIED` or `NLM4_DENIED` | test row | §13 | T16.5 |
| R39 | N14: a lock request from another client recalls a read or write delegation before the lock is decided, and is meanwhile answered retry or blocked, never denied | invariant | §12 (N14) | T16.5 |
| R40 | A quiesced share and a netgroup-restricted one are refused on every NFS entry path: `PUTFH` of a held handle, a walk from `PUTROOTFH`, `LOCK` naming only an open, `MNT`, and an NFSv3 operation on a handle held from before the quiesce or the restriction | test row | RFC 20 §7.4, §4.10 (a handle through any entry path meets the same checks) | T16.5 |
| R41 | "§9.3 hold budget *(1 node)*"'s NFSv3 step: a write into a running `CLONE`'s source is held and answered success after the clone, not `NFS3ERR_JUKEBOX` | test row | §13 | T16.14 |
| R42 | "§9.3 NFSv4.2"'s steps other than xfstests: `READ_PLUS` over a file with holes reads zeros where holes are, and `ALLOCATE` is `NFS4ERR_NOTSUPP` | test row | §13 | T16.14 |
| R61 | "§9.3 copy and clone"'s steps that need a clone the engine runs, on the composed node: a `WRITE` into a running 512 MiB `CLONE`'s source answered success only after the `CLONE` is, never `NFS4ERR_DELAY` within its deadline, the destination equal to the source before the write; a `COPY` of a 4 GiB file under a continuous writer holding no source write longer than one 64 MiB chunk, and a `COPY` cut by its deadline answering a short `wr_count` the client continues from; a source with a Lost run cloned, the destination reading that run as Lost, not zeros; a crash mid-clone leaving the destination equal to the source at the clone's point | test row | §13; E12's document, §1.2 | T16.14 |
| R63 | "§9.3 hold budget *(1 node)*"'s NFSv4.1 steps on the composed node: a session of 16 fore-channel slots writing from 8 slots into a running 512 MiB `CLONE`'s source holds at most 4 calls, the others `NFS4ERR_DELAY` at once, while a `READ` of another file is served; on a session of 2 slots one call is held | test row | §13; E12's document, §1.2 | T16.14 |
| R64 | N22's held-I/O half on one node: I/O into a running clone's or chunk's ranges is held until it ends, and `NFS4ERR_DELAY` only past its own deadline | invariant | §12 (N22) | T16.14 |

**Through both adapters**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R43 | "§6.1 NLM against SMB": an NLM lock and an SMB byte-range lock over one range, in each order: the second refused; an SMB write into the NLM range admitted, an NFSv3 write into the SMB range refused | test row | §11.6 | T16.6 |
| R44 | "§11.4 SMB deny-write against an NFS write open": an SMB open with `FILE_SHARE_READ` only and no lease; an NFSv4 `OPEN` for write is `NFS4ERR_SHARE_DENIED` and an NFSv3 `WRITE` `NFS3ERR_ACCES`, both succeeding once the SMB open closes; the reverse, an NFSv4 `OPEN4_SHARE_DENY_WRITE` then an SMB `CREATE` for write, is `STATUS_SHARING_VIOLATION` | test row | §11.6 | T16.6 |
| R45 | "§5.3 handle-cached deny mode": with an SMB deny-write held only by an RWH lease's handle cache, an NFSv4 open for write and an NFSv3 write are each `NFS4ERR_DELAY` / `NFS3ERR_JUKEBOX` while the break runs, then succeed; with the handle in use, `NFS4ERR_SHARE_DENIED` and `NFS3ERR_ACCES` only after the break | test row | §13 | T16.6 |
| R46 | "§6 NLM"'s SMB steps: an NLM lock against an SMB byte-range lock, and an SMB deny mode against `NLMPROC4_SHARE` | test row | §13 | T16.6 |
| R47 | "§5.5, §6.1 conflict holder"'s step with the range held by an SMB byte-range lock: `LOCK` and `LOCKT` from NFSv4 decode as `NFS4ERR_DENIED`, client ID 0 and owner length 0 | test row | §13 | T16.6 |
| R48 | RFC 20 §7.4's other NFS halves: an NFS write against an SMB deny mode, an NFS lock against an SMB lease, a rename over NFS of a directory marked delete on close over SMB | test row | RFC 20 §7.4 | T16.6 |
| R49 | "§8.1 ctime": an SMB client sets −1 on all four times of an open and writes through it; an NFSv3 `GETATTR` shows `ctime` moved | test row | §13 | T16.6 |
| R50 | "§11.3 read-only marker"'s steps through SMB: the marker set over SMB on a file and an empty directory refuses NFS's writes, removes and opens for write as the row lists, and clearing it over SMB lets each succeed | test row | §13 | T16.6 |
| R67 | RFC 18 §10's "disable takes effect" through both adapters on the composed node: bob holds an SMB open and an NFS GSS context, both over Kerberos, and one call on each is a cache hit; bob disabled, the next call on each is still served before the `State` is applied, and once it is applied (the test clock advanced) every call from both is refused | test row | RFC 18 §10; E13's document, §1.2 | T16.6 |
| R51 | RFC 19 §9's rows on modes and ACLs, their NFS halves through both adapters with real clients' tools: "§2.3 well-known matching", "§2.3 kinds", "§2.7 stored order", "§2.8 server-built lists", "§2.8 count", "§4.1 what a mode bit grants", "§4.1 shown is evaluated", "§4.2 the two identities", "§4.2, §4.3 the group bits are a mask", "§4.3 the merge raises no allow a deny follows", "§4.2 everyone-like principals", "§4.4 inheritance", "§4.4 create-time ACL", "§5.2, Z8 round trip", "RFC 22 §11 fold", "§5.2 deleted principal", "Z1, §2.4 masks", "Z9", "Z11" | test row | RFC 19 §9 | T16.9 |
| R52 | RFC 19 §9's rows on evaluation, their NFS halves through both adapters: "§3.2 ceiling", "§3.1 read-only cause", "§3.1 through an open", "§3.1 creating open", "§3.1 order", "§3.1 sticky", "§3.1 traverse", "§3.4 privilege in access queries", "§3.5 system security", "§3.6 audit selection", "§3.7 access-based enumeration" | test row | RFC 19 §9 | T16.10 |
| R53 | A round trip proves Z8 only through the store between the write and the read, never through the translation alone; a check on the mode-only path stands in for none on the ACL path, nor the reverse | MUST NOT | RFC 19 §9 ("What must not stand in") | T16.9 |

**Kernel clients**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R54 | RFC 20 §7.5's "§3.1 drain", its NFS half: a source tarball extracted onto an NFSv3 hard mount while the node stops with a 30 s drain deadline and starts again finishes, and its tree matches a local extraction byte for byte | test row | RFC 20 §7.5 | T16.7 |
| R55 | "§9.2 close-to-open and WCC *(1 node)*"'s kernel step: two clients on the one node, one writes and closes, the other opens and reads the new data | test row | §13 | T16.7 |
| R56 | "§2.2 TCP only"'s mount step: a mount with `proto=udp` falls back or fails | test row | §13 | T16.7 |
| R57 | RFC 20 §7.5's "§4.4 Kerberos and AD", its NFS half: NFSv4.1 mounts with `sec=krb5`, `krb5i` and `krb5p` act as their principal; `krb5p` traffic is unreadable in a capture; a failed handshake never falls back to an anonymous mount; after the keytab is rotated a new mount succeeds while the first stays mounted | test row | RFC 20 §7.5 | T16.8 |
| R58 | RFC 20 §7.5's "§5.5 TLS": an NFSv4.1 mount with `xprtsec=tls` shows no readable RPC after the `AUTH_TLS` probe; with `mode: require` a plaintext mount fails; certificate files replaced, a new mount presents the new certificate while the first stays mounted | test row | RFC 20 §7.5 | T16.8 |
| R59 | Where each row runs: RFC 20 §7.5's in `e2e` (drain after every merge, the rest nightly), its Kerberos mounts in `e2e/kerberos`, RFC 19 §9's rows through both adapters with real tools in `e2e/cross-protocol`; RFC 21 §13's rows injecting a fault below the server, and those whose checks are wire answers, in `unit` on the composed node, and the steps that check what a kernel client does in `e2e`, those reaching one file over NFS and SMB in `e2e/cross-protocol` (D1, as batch two's RFC 21 pull request amends §13's suites paragraph). `e2e` runs at the merge tier and nightly, which meets both of §7.5's cadences, and its `cross-protocol`, `kerberos` and `stress` options, and the `restart-drain` and `restart` options T16.7 adds, select tests by name, so each test's name matches its option's `-run` | MUST | RFC 20 §7.5, §8.5; §13 (suites); RFC 19 §9 (suites) | T16.3, T16.7, T16.8, T16.9, T16.13 |
| R60 | Not run is never passed: a kernel-client row whose prerequisite the host lacks, a need unmet, fails the cell rather than passing by a skip (T16.7 to T16.9 name each tool they need) | MUST | RFC 29 §2 (R10) | T16.7, T16.8, T16.9 |
| R62 | "§9.3 copy and clone"'s Linux step: between shares in different namespaces, `cp` falls back after `NFS4ERR_XDEV` and copies the bytes | test row | §13; E12's document, §1.2 | T16.7 |

## 4. Decisions this epic takes

- **D1. Rows whose assertions are wire answers run in process; kernel clients only for what a
  client does.** **Decided** (Q1, its recommended option (a), by Lucian on 1 Dec 2026 under Marco's
  agreement to each epic's recommended option; batch two's RFC 21 pull request amends RFC 21 §13's
  suites paragraph). RFC 21 §13's suites paragraph puts in `unit` only the rows that inject
  a fault below the server, and its other single-node rows, and those reaching one file over NFS and
  SMB, in `e2e` and `e2e/cross-protocol`. Most of those rows assert bytes on the wire (a `CB_RECALL`
  before an answer, `NFS4ERR_STALE_STATEID` and not `BAD`, a deny mode `NFS4ERR_SHARE_DENIED`) or need
  an SMB request no Linux tool sends (−1 times, `FILE_SHARE_READ` alone, an RWH lease cached). Such a
  row runs in process on the composed node, driven by E3's scripted client and RFC 22's, in `unit`;
  a kernel client runs where the row asserts what the client does (recovery without looping, a
  drain under `tar`, close-to-open, mounts, `xprtsec`, `sec=krb5p`), and RFC 19 §9's rows run with
  real tools as RFC 19 says. A row with both halves is split that way, the wire half in T16.4 and the
  kernel half in T16.7. Batch two's one RFC 21 pull request carries the sentence for RFC 21 §13's
  suites paragraph (§9). Prior art: RFC
  18 §10's Tier 2 and RFC 20 §8.5's placement of §7.4 do exactly this; pynfs, the NFS conformance
  tool, is itself a scripted client (from memory). Changing it later costs moving test files between
  packages, nothing more.
- **D2. A row through both adapters is one test, written by whichever epic 16 reaches it first.**
  RFC 20's implementation plan's ledger gives the cross-protocol rows to the two plans jointly. One
  test per row lives in one file (`internal/node/crossproto_test.go`, `test/e2e/crossprotocol_*_test.go`);
  the first epic to land writes the row with its own steps and the other's as the RFC states them,
  using both scripted clients or both mounts; the second adds what its adapter still lacks and
  removes nothing. Each epic's figure counts the whole row, which double-counts at most the second
  epic's review of it. Prior art: the plans' rule for `translate` (RFC 22's implementation plan,
  §6.2, point 5).
- **D3. The composed node's crash and faults are the journal kit's seam and the store's fault
  wrapper, below the node.** `nodetest.Faults()` builds the journal device behind a `kit.Seam` and
  the KV behind `kvtest.FaultKV`; `Crash` fences the dead node's store and reports its later writes
  and syncs done and loses them, then stops it, which only frees its goroutines and its ports (a node abandoned
  without `Stop` would keep its NFS port and leak into the next row's leak check), crashes the
  seam, which drops what no sync covered, and builds a node again over what is left, as `journaltest.Fixture`'s
  `Crash` does for a journal alone. No node-level fault seam is added: `node.Config.Fault` is a row
  of RFC 23's implementation plan's deferral ledger, not this epic's. A `decision:` marker at
  `Faults` says a fault reaches the node only through its storage, and should be withdrawn if a row
  ever needs a fault above it. Settled now because RFC 22's epic 16 builds its durability rows on the
  same four symbols; changing them then rewrites both epics' rows. Prior art: `journaltest.Fixture`'s
  `Crash` over `kit.Seam`, and `kvtest.FaultKV`, both in the repository.
- **D4. The nightly NFS benchmark is a nightly cell of its own on the dedicated host, against
  knfsd, scored apart** (pending Q2). `nfs_night.sh` serves one share from DittoFS and one from
  knfsd on the dedicated host, in an order swapped from one date to the next as `night.sh` swaps
  DittoFS and Samba, and runs RFC 20 §6.10's points over NFSv3 and NFSv4.1, plus an untar of 10,000
  of the small files of RFC 21's "In plain words" (a quarter of its 40,000, so the cell fits its
  timeout on the dedicated host); `score.py` scores NFS's points as an area of their own
  against knfsd, outside SMB's night figure, so the 7-day medians of the existing figure stay
  comparable. It is `test/suites.yaml`'s `nfs-night`, registered after `perf-night` as
  `journal-bench-data` is, `tier: nightly`, `blocking: false`, `needs: [linux, root, host:dedicated,
  knfsd, fio]`, registered after `journal-bench-data`, with `timeout: { test: 45m }`: `perf-night`'s
  night of about 1 h 30 min and `journal-bench-data`'s cell of at most 100 minutes leave about 50
  minutes of RFC 29 §4.3's 4-hour nightly budget. It takes the scenarios' lock, `night.sh`'s `LOCK`
  (`/var/tmp/dittofs-scenarios`), so a run by hand never overlaps a night, waiting at most 10 minutes
  (`LOCK_WAIT=600`, not `night.sh`'s 1800 s, since the wait counts in its timeout) and recording
  `lock` `skipped` when it stays held. It writes its run to a directory of its own beside
  `night.sh`'s, with a `steps.tsv` in `night.sh`'s columns from a `step()` of its own, which
  `score.py` reads as it reads a night. It unexports and stops knfsd in an `EXIT` trap, and, since a
  kill at the timeout skips the trap, it begins with `exportfs -u` of its own export. `night.sh` is not changed: its `DEADLINE` is set before its lock wait, so any
  time a night overruns would come out of a last NFS step, and a step cut short records `timeout`,
  which fails the whole night, SMB's figure included. Prior art: `night.sh`'s own
  DittoFS-against-Samba design, and `journal-bench-data`'s cell after `perf-night`; RFC 20 Appendix
  C names knfsd as NFS's reference.
- **D5. The soak is a test of `e2e`'s `stress` option**, named `TestStressNFS…` under the `stress`
  tag, since the option runs `-tags=e2e,stress -run ^TestStress`. Kernel NFSv3 and NFSv4.1 mounts run `fio`
  mixed I/O and repeated untars for 20 minutes, then go idle; the test asserts the node's
  `adapter_unmapped_errors_total` and `adapter_handler_panics_total` at 0, the pools at zero reserved
  bytes and the goroutine count back at its start. `dfs` is a process of its own in `e2e`, so the
  test reads `go_goroutines` and `memory_pool_reserved_bytes` from the node's metrics: the start
  sample before the mounts are made, then, once they are unmounted, polled until the count is at
  most the start, with one 2-minute backstop that fails naming both counts, so the mounts' own
  per-connection goroutines hide no leak and their slow exit is no false one. A missing
  `go_goroutines` or `memory_pool_reserved_bytes` series fails the test rather than reading as 0. A `ponytail:` marker says the soak is bounded by
  the option's 30-minute cell, and to move it to the dedicated host for hours when a leak shows only
  past it (pending Q4). Prior art: the `stress` option already exists for this kind of run.
- **D6. The pins are a closed list of gates, and a check holds the allocation cell whole.** T16.11
  names in `test/required-tests.json` the top-level test asserting each of these refusals, and no
  others: the per-operation flavour gate (`LOCK`, `LOCKT` and `LOCKU` over `AUTH_SYS` on a
  Kerberos-only share, one top-level test each, E3 and E9's R39, T16.11 splitting E9's test into
  three if it still asserts them in one body); TLS under `require`, a plaintext call refused and the
  connection closed (E3's R31 and R37); `MNT`'s handle refused `AUTH_TOOWEAK` (E4); the `sacl` and `acl` administrator gate (E6);
  squash order and `admin` proof (E7); the `SP4_MACH_CRED` owner check (E8); delegation I/O
  authorised afresh (E10); `GET_DIR_DELEGATION`'s admitting call on the current filehandle (E10's
  R36); the NLM lock on a Kerberos-only share (E11); the `RPCSEC_GSS` service
  floor (E13); and this epic's own: the share entry on every path (R40, T16.5, one top-level test
  per path, each over both shares), refused credentials
  (R26), "admin needs proof" over NFSv4, its `AUTH_SYS` refusal in "§8.1 privilege" (R25) and its
  `sec=krb5` read (R23), both tests named, the delegation stateid under Kerberos (R65), the
  machine principal's owner check (R66), all T16.3's, and "disable takes effect" (R67, T16.6). Each
  pinned test is a top-level test of its own, since `test/required-tests.sh` matches top-level
  `--- PASS:` lines only. A gate added later joins the list in the change that adds its test. A test in
  `adaptertest` lists the packages under `internal/adapter` whose tests call `testing.AllocsPerRun`
  and fails when one is missing from `unit/adapter-allocs`'s command, since a gate that skips under
  `-race` and runs nowhere else is never run. A `decision:` marker at that test says it reads
  `test/suites.yaml` as text. Prior art: `test/required-tests.json`'s own comment.
- **D7. The burn-down is planned after E15.** Its size is v2's failures in four suites, unknown
  until they run; a figure now would be a guess. `develop`'s 58 pynfs entries are a reference point: v2 is a rewrite and may fail fewer or other tests.
- **D8. Captures in `e2e` are `tcpdump` on loopback, read with `tshark`.** `framework.Capture` writes
  a pcap of one port and `framework.TsharkFields` decodes fields with a display filter; T16.7 reads
  `NFS4ERR_BADSESSION` with them and T16.8 shows `krb5p` and TLS traffic unreadable. Prior art:
  `test/pcap-corpus/pcap-diff.sh` already depends on `tshark`.
- **D9. R61's Lost run cloned is held at the engine, not on the composed node.** The composed
  node's seams cannot make a run Lost: a failed window drops a pending write whole, and a torn
  record loses nothing, so a node row would need a journal hook that reports a corrupt, synced loss,
  built for this one row. The engine's `TestAnUncarvedSourceRunReadsLostInTheDestination`
  (`pkg/engine/cloned_test.go`) clones a source with a Lost run and reads the run as `ErrLost` in
  the destination, never zeros, and `internal/adapter/translate` and NFSv4's `READ` tests map
  `ErrLost` to a short read or `NFS4ERR_IO`. A `decision:` marker in `nfs_clone_test.go` says so;
  a fault seam that can report a synced loss brings the node row back.

## 5. Target tree

```text
internal/node/nodetest/
  harness.go                   T16.1  Faults option, Seam, KV, Crash (D3)
  harness_test.go              T16.1  the harness's tests again under Faults, nothing scheduled
internal/node/
  faults_test.go               T16.1  a crash drops unsynced bytes; a fault reaches the service
  nfs_durability_test.go       T16.2  §9.1 rows, full journal, N17, N23
  nfs_identity_v4_test.go      T16.3  RFC 18 Tier 2 over NFSv4, §8.1, §11.1, §11.3 admin steps
  nfs_restart_test.go          T16.4  restart, grace, revoke, NLM grace, SM_NOTIFY, reconnect
  nfs_locks_test.go            T16.5  lock recall, share entry gates
  nfs_clone_test.go            T16.14 NFSv3 hold, NFSv4.2, running clones, the hold budget
  race_race_test.go            T16.14 raceEnabled, so the large clone steps skip under -race
  race_norace_test.go          T16.14 its non-race value
  crossproto_test.go           T16.6  the rows through both adapters, in process (D2)
test/e2e/
  framework/capture.go         T16.7  Capture, TsharkFields (D8)
  nfs_kernel_test.go           T16.7  drain, reconnect, lock across a restart, v4.0 signal,
                                      close-to-open, proto=udp, cp across namespaces
  nfs_kerberos_test.go         T16.8  krb5, krb5i, krb5p, keytab rotation
  nfs_tls_test.go              T16.8  xprtsec=tls, require, certificate replaced
  crossprotocol_acl_test.go    T16.9  RFC 19 §9 mode and ACL rows (D2)
  crossprotocol_eval_test.go   T16.10 RFC 19 §9 evaluation rows (D2)
  stress_nfs_test.go           T16.13 the soak (D5)
internal/adapter/nfs/
  errors_total_test.go         T16.11 totality over every NFS table
  pipeline_bench_test.go       T16.12 pipeline micro-benchmark, NFSv3 and NFSv4.1
  testdata/pipeline-allocs.txt T16.12 the checked-in allocation counts
internal/adapter/adaptertest/
  allocs_cell_test.go          T16.11 every allocation gate's package is in unit/adapter-allocs
test/required-tests.json       T16.11 NFS's authorization gates (D6)
test/suites.yaml               T16.7  e2e needs tshark, its restart option; T16.8 the tls option,
                               needing tlshd; T16.9 e2e needs smbclient; T16.12 adapter-allocs gains
                               NFS's packages; T16.14 node-clone; T16.13 nfs-night
test/harness/registry/check.go T16.7  tshark and tlshd (T16.8) in the closed set of needs
test/harness/needs/needs.go    T16.7  their probes and packages
bench/ditto/
  nfs_night.sh                 T16.13 the NFS night against knfsd (D4)
  nfsops/main.go               T16.13 small operations by the scripted client
  score.py                     T16.13 NFS scored as its own area
  score_test.py                T16.13 score.py's first tests, run from lint-repo
```

RFC 21 §13's suites paragraph (D1, Q1's (a)) changes in batch two's one RFC 21 pull request, not
in a subtask (§9, gap 8).

## 6. Subtasks

### T16.1 The composed node's crash and fault seams

**Subtask T16.1 estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** S5.
- **Covers:** R16.
- **Deliverables:** in `internal/node/nodetest` (D3):
  - `func Faults() Option`: the journal device reached through a `kit.Seam` with `journal.WithStorage`,
    and the metadata KV wrapped in `kvtest.FaultKV`, on disk (not with `InMemory`);
  - `func (h *Harness) Seam() *kit.Seam` and `func (h *Harness) KV() *kvtest.FaultKV`, for a row to
    schedule a failed sync, hold a sync or a commit, fill the device, or fail an index read;
  - `func (h *Harness) Crash(t testing.TB, opts ...kit.CrashOption)`: the dead node's store fenced
    and its writes and syncs reported done and lost, the node stopped, the seam crashed, and a node built again
    over the same directories (D3). A call a row holds on the seam must be released before `Crash`
    returns, since the dead node's stop waits for it.
  Consumed by T16.2, T16.3 and T16.14, and by RFC 22's epic 16.
- **Acceptance criteria:**
  - After a write the journal synced and one it did not, `Crash` reopens a node that reads the
    first and not the second.
  - A fault scheduled on the seam or set on the KV reaches the node's service calls; with none set,
    the node behaves as without `Faults`.
- **Tests:** in `internal/node`'s `faults_test.go`, at the service the adapters call (the service
  is reachable only from that package's tests): a file written and synced,
  another written unsynced, then `Crash`, read back (catches a crash that is a clean stop, which
  keeps the unsynced bytes); a KV fault on one read failing the next `GetAttr` (catches a wrapper not
  on the node's path); in `harness_test.go`, the node's own harness tests run again under `Faults`
  with nothing scheduled (catches a wrapper that changes behaviour). Kind 3 doubles around the real journal and store.

### T16.2 Durability and capacity on the composed node

**Subtask T16.2 estimate: 4.25 man-days.**

- **Track:** the team. **Depends on:** T16.1, E4, E5, E8, E14's T14.1 (pending Q5).
- **Covers:** R17, R18, R19, R20, R21, R22.
- **Deliverables:** `internal/node/nfs_durability_test.go`, driving E3's scripted client over NFSv3
  and NFSv4.1 on a `Faults` node: "§9.1 stability", "§9.1 loss verifier", "§9.1 failed stable write
  *(1 node)*" and "§11.5 full journal"'s single-node steps (§1.2 names the parked ones), with the
  test clock advanced past each deadline. No later subtask consumes it. Each call's arguments are built with E14's T14.1 writer (Q5(a)); the builders this
  subtask's calls need land here, about 0.25 man-days, and later subtasks reuse them.
- **Acceptance criteria:**
  - Each row's statuses are those R17 to R20 list, on both versions where the row names both.
  - The journal filled to its limit and the share's limit reached are retry-later while the share's
    sync and repack can free room, until room returns, at the clock past the caller's deadline too,
    and `NOSPC` at once when nothing can (RFC 8 §10.2). The share-limit steps bind
    one share with a journal limit, through the share's `journal_limit` setting, and refuse it while
    another share on the node writes on.
- **Tests:** at the NFS reply the client reads: `DATA_SYNC` then `Crash` and read back (catches a
  stable reply before the sync, R17); 10^4 `FILE_SYNC` appends under a held KV commit, every reply
  arriving (catches an append waiting on a metadata transaction, R21); an overwrite under the held
  commit answered only after release (catches an overwrite answered before its existence commit,
  R21); a `SETATTR` of `size` growing a file with no group commit of its own in flight, under
  the held commit and before the self-fence threshold, answered before release, and reading back
  the new size after a `Crash` (catches a grow waiting for its existence commit, or answered
  before its journal record is durable, R21); a `FILE_SYNC` overwrite of committed bytes
  answered, then `Crash`, reading back the new bytes (catches a reply before the sync mark
  covering it is recorded, R21); a failed sync window then `COMMIT` (catches a loss answered as
  an error or under the old verifier, R18, R22); a failed sync under `FILE_SYNC` (R19); the journal filled, a write answered
  `NFS4ERR_DELAY` and `NFS3ERR_JUKEBOX` with the clock past the deadline (catches "no space" at a
  deadline, R20, R21); the journal filled with every held byte live, a write answered `NOSPC` at
  once (catches a refusal nothing can free answered retry, R20); each quota (catches a quota
  answered retry, R20). Each ends with
  `adaptertest.CheckLeaks`. Kind 3 faults only.
- **Rules:** rule 8: the journal on a real directory, the crash beneath it.

### T16.3 Identity and authorization over NFSv4 on the composed node

**Subtask T16.3 estimate: 5.5 man-days.**

- **Track:** the team. **Depends on:** T16.1, E5 (`WRITE`, `CREATE`, `READ`), E6, E7, E8, E10, E13, S6b, E14's T14.1 (pending Q5).
- **Covers:** R23, R24, R25, R26, R27, R59, R65, R66.
- **Deliverables:** `internal/node/nfs_identity_v4_test.go` on `nodetest` with `identitytest`'s
  directory, over E3's scripted client with `AUTH_SYS` and E13's `RPCSEC_GSS` driven by `gsstest`'s
  initiator with the test realm's tickets: R23's rows, "error is not "unknown"" through
  `KV().SetFault` on the `uid` index, "§8.1 privilege *(1 node)*"'s steps but `tar xpf`, the refused
  credentials with a `CREATE`, and the administrator's `sacl` and `acl` steps; "§5.2 delegation
  stateid" with alice and bob as Kerberos principals of one NFSv4.1 client, over E10's T10.4
  delegation; "no file spelling"'s `SP4_MACH_CRED` step with a Kerberos machine principal, over E8's
  T8.3 and T8.9. Every Kerberos step here and T16.6's R67 need the node to accept a GSS context,
  so the test realm's keytab reaches the node as `identity.keytab`: S5's `nodetest` takes it, as
  E13's document assumes; if S5 lands without it, this subtask adds that option to `nodetest`, about
  0.5 man-days not in its figure, and E13's T13.8 rows ("expiry", "disable takes effect"'s GSS half)
  come here too, with their figure (§9), advancing `Harness.Clock`, which `nodetest` already has.
  No later subtask consumes it. Each call's arguments are built with E14's T14.1 writer (Q5(a)); the builders this
  subtask's calls need land here, about 0.25 man-days, and later subtasks reuse them.
- **Acceptance criteria:**
  - Each step's NFSv4 status is the one its row gives, over NFSv4.1, and over NFSv4.0 where the row
    names it.
  - The refused credentials leave the share's directory empty.
- **Tests:** at the NFSv4 reply: the Kerberos read through `Finance` and the `AUTH_SYS` claim of the
  same uid refused (catches a cache keyed on numbers, R23); "admin needs proof"'s `sec=krb5` read of
  another user's mode-0600 file as the principal the grant names, granted, in its own top-level
  test (catches `admin` withheld from a proven caller, R23); "owner strings": over `sec=krb5` a
  `SETATTR` of `owner` to `alice@corp.example` succeeding and to `alice@other.example`
  `NFS4ERR_BADOWNER` with the owner unchanged, and a `GETATTR` of a file whose owner was deleted from
  the directory answering `nobody@` and the domain (catch a name mapped by guesswork across
  domains, or a deleted owner's stale name or number, R23); "client in the key": identical
  `AUTH_SYS` claims from three loopback addresses through `DialFrom`, the share admitting the
  first read-write and the second read-only and refusing the third: a `WRITE` from the first
  succeeds, from the second `NFS4ERR_ROFS`, and the third refused at admission, sent in that order
  so that a caller cache keyed without the address would serve the second and third the first's
  entry (catches the read-only narrowing shared across hosts, R23); "root": with `Squash` none,
  `AUTH_SYS` uid 0 with no user record `SETATTR`s another's `owner` and a file it creates is owned by
  uid 0, with `Squash` root the same `SETATTR` `NFS4ERR_PERM`, and a directory user whose
  `uidNumber` is 0 acting under an allocated uid, not 0 (catch root acting as anonymous, or a
  directory supplying uid 0, R23); "squash order follows the proof": with `Squash` all, alice
  granted `read-write`, bob `none` and everyone `read`, an `AUTH_SYS` claim of alice's uid refused a
  `WRITE`, alice over Kerberos writing a file owned by the anonymous owner, and bob over Kerberos
  refused at the share (catch a claimed uid given its principal's grant, or a proven principal's
  grant ignored on a squashed share, R23); the `uid` index faulted (catches an error
  read as not found, R24); the `admin` grant over `AUTH_SYS` and over Kerberos (catches `admin` from a
  uid, R25); each malformed credential (catches one served as anonymous, R26); `sacl` as owner and as
  administrator (catches the gate on one minor version, R27); bob's `WRITE` under alice's
  delegation (catches delegation I/O authorised by the stateid alone, R65); the second principal's
  `DESTROY_CLIENTID` on the machine principal's record answered `NFS4ERR_WRONG_CRED`, never
  `NFS4ERR_CLIENTID_BUSY`, which the record's session earns any caller (E8's R65), and the first
  principal's own state operation on it served (catches the owner check skipped for a Kerberos caller,
  or run after the busy check, or a refusal of
  every caller, R66). Each ends with the leak check. Kind 2 directory, kind 3 fault.

### T16.4 Restart and grace on the one node

**Subtask T16.4 estimate: 4.75 man-days.**

- **Track:** the team. **Depends on:** S5, E5 (`WRITE`, `READ`), E8, E9, E10, E11, E14's T14.1 (pending Q5).
- **Covers:** R28, R29, R30, R31, R32, R33, R34, R35, R36, R37.
- **Deliverables:** `internal/node/nfs_restart_test.go` on an on-disk `nodetest`, with `Restart`:
  the wire steps of R28 to R34 by E3's scripted client over NFSv4.0 and NFSv4.1, an administrator's
  revoke through the node's API, and an NLM host played by the scripted client from its own
  address with an NSM listener for `SM_NOTIFY`, as "§5.1 revoke across a restart" has the harness
  do. Consumed by T16.7, whose kernel halves follow these. Each call's arguments are built with E14's T14.1 writer (Q5(a)); the builders this
  subtask's calls need land here, about 0.25 man-days, and later subtasks reuse them.
- **Acceptance criteria:**
  - Every status R28 to R34 lists, and the incarnation and grace instance after each restart higher
    than before.
  - Grace ends no earlier than one lease period after the restart, whatever `RECLAIM_COMPLETE`s
    arrive while the NLM host has not reclaimed.
- **Tests:** at the reply: a stateid from before the restart answered `STALE`; one never issued,
  quoted while the shard is in grace, `STALE`, and once grace has ended, `BAD` (catches the two
  swapped, or the shard's grace left out of the choice, R36); two restarts in a row, each signalled (catches a repeated
  instance, R35); X's reclaim after the revoke (catches a revoke forgotten at a restart, R31, R36);
  the NFSv4.1 client's `RECLAIM_COMPLETE` with the NLM host's lock unreclaimed, the clock advanced to
  just before the lease period (catches grace ended by a guess, R32); `SM_NOTIFY` received by the
  host's listener and its reclaim granted (catches no notification, R33); the session's
  next `SEQUENCE` `NFS4ERR_BADSESSION` and the reclaim in a new one (R34). Each ends with the leak
  check. No double: the restart is the node's own.

### T16.5 Locks, recalls and share entry on the composed node

**Subtask T16.5 estimate: 2.75 man-days.**

- **Track:** the team. **Depends on:** S5, E4 (`MNT`), E5 (a walk from `PUTROOTFH`), E9, E10, E11, E14's T14.1 (pending Q5).
- **Covers:** R38, R39, R40.
- **Deliverables:** `internal/node/nfs_locks_test.go`: "§5.3 lock recall"'s three variants with
  client A a scripted NFSv4.1 client that holds the delegation, sends its local lock on
  `CB_RECALL` and returns or delays `DELEGRETURN`, and B both a scripted NLM host and an NFSv4
  client; RFC 20 §7.4's four NFS entry paths, and an NFSv3 `GETATTR` on a handle obtained before
  the change (RFC 20 §4.10), against a share quiesced through the API and one whose
  netgroup excludes the client's address. No later subtask consumes it. Each call's arguments are built with E14's T14.1 writer (Q5(a)); the builders this
  subtask's calls need land here, about 0.25 man-days, and later subtasks reuse them.
- **Acceptance criteria:**
  - In each variant the client's back channel receives `CB_RECALL` before B's reply is sent.
  - Each entry path is refused for both shares, and served once the share is enabled or the address
    admitted.
- **Tests:** at the reply and the back channel: the recall order (catches a lock decided before the
  recall, R38, R39); the read-delegation variant (catches only write delegations recalled, R39); B's
  answers while `DELEGRETURN` waits (catches "denied" during a recall, R38); each entry path (catches
  a path routing around the share gate, R40). Each ends with the leak check.

### T16.14 Running clones and NFSv4.2 on the composed node

**Subtask T16.14 estimate: 2.75 man-days.**

- **Track:** the team. **Depends on:** S5, T16.1, E4, E5 (`WRITE`, `READ`), E8 (R63's sessions of 16 and 2 slots), E12, E14's T14.1 (pending Q5).
- **Covers:** R41, R42, R61, R63, R64.
- **Deliverables:** `internal/node/nfs_clone_test.go`: the NFSv3 write into a running `CLONE`'s
  source; `READ_PLUS` over a sparse file and `ALLOCATE`; the running-clone steps E12's document
  hands here: the `WRITE` held behind a 512 MiB `CLONE`, the 4 GiB `COPY` under a writer and cut by
  its deadline, a crash mid-clone through T16.1's `Crash`, and the NFSv4.1 hold
  budget on sessions of 16 and 2 slots; a Lost run cloned is the engine's (D9). A running clone is held by an event, not by its size: a
  `Seam().HoldFirst` on the journal write its copy makes (D3), since `Hold` would park every write
  it matches, the held `WRITE`s' own included; the held `WRITE`s are sent once the hold is reached,
  and the hold is released only once the pipeline's `Runs()` counts them in progress with no reply
  read, the signal that they are held; the 4 GiB `COPY` takes one `HoldFirst` per chunk, released in
  turn;
  the `COPY` is cut by advancing `Harness.Clock` past its deadline. The 512 MiB and 4 GiB steps, in tests named
  `TestNFSCloneLarge…`, skip under `-short` and under `-race` (the build-tagged constant pair
  `internal/vfs`'s `race_race_test.go` and `race_norace_test.go` use), so they never share `unit`'s
  raced `-timeout=25m` with the package's other tests; they run in a non-race option of `unit` this
  subtask adds, `node-clone`, `go test -timeout=30m -run ^TestNFSCloneLarge ./internal/node/`,
  nightly, as RFC 29 §4.10 places the gates that skip under `-race`. Before the first large step the
  test reads the free bytes under `t.TempDir()` and fails, naming them, below 12 GiB (the 4 GiB `COPY`'s
  source and destination, the 512 MiB clone's two, and the journal's room), rather than skip, and the cell declares `needs: [disk:12, host:dedicated]`, `disk:12` so the harness refuses a short runner
  before the build (the test's own check stays, since `disk:` measures the working directory and the
  test writes under `t.TempDir()`); the figure is provisional, measured on the cell's first run and revised then, and `host:dedicated` places the cell on ditto, the team's dedicated test box (16 cores, 61 GB), until a CI runner is chosen, since `disk:12` alone is under a hosted runner's disk and leaves it there; a `decision:` marker there names that ceiling. Their wall time is not measured yet: the
  option's first nights give it. Split from T16.5, since clones and locks share no code. No later
  subtask consumes it.
- **Acceptance criteria:**
  - Each row's statuses are those R41, R42, R61 and R63 list, and a held call is answered only once
    the clone or chunk it waited on ends.
- **Tests:** at the reply: the held NFSv3 write, counted in progress before the hold is released
  and answered after it (catches it refused at once for want of a session, R41); zeros in the holes and `NFS4ERR_NOTSUPP` (R42); the write's answer after the clone's, and
  the destination read before it (catches a write let into a running clone, or refused at once,
  R61, R64); a source write sent while a `COPY` chunk's hold is reached answered before that hold
  is released (catches a copy freezing the whole source, R61); the destination after the
  crash (catches a mix of old and new, R61); the held calls counted per session (catches a budget
  rounding to 0, R63); the large steps under too little free space (catches a full disk read as a
  clone failure). Each ends with the leak check.

### T16.6 Rows through both adapters, in process

**Subtask T16.6 estimate: 4.5 man-days.**

- **Track:** the team. **Depends on:** S5, E4 (NFSv3 `WRITE` and `GETATTR`), E5 ("§8.1 ctime"), E9, E10, E11, E13, S6b,
  E14's T14.1 (pending Q5), and RFC 22's implementation plan's SMB on the composed node with its scripted client.
- **Covers:** R43, R44, R45, R46, R47, R48, R49, R50, R67.
- **Deliverables:** `internal/node/crossproto_test.go`, one test per row (D2), with E3's scripted
  client and RFC 22's on one share of one `nodetest` node: R43 to R50, and "disable takes effect"
  (R67) with bob's GSS context from E13's `nfsclient` side and his SMB session signed in with
  Kerberos, the disable applied by advancing `Harness.Clock`. No later subtask consumes it.
- **Acceptance criteria:**
  - Each NFS step's status is the one its row gives, and each SMB step's the one its row gives, on
    one file reached through both adapters.
  - Undoing the SMB step (closing the open, releasing the lock, clearing the marker) lets every
    refused NFS step succeed.
- **Tests:** at the NFS reply: the deny-write in both directions (catches a deny mode enforced
  within one protocol, R44, R48); the cached handle's break before the answer (catches a refusal
  by a deny only a handle cache held, R45); NLM and SMB locks in each order and the writes across
  them (catches NFS locks treated as mandatory or SMB's as advisory, R43, R46); an
  `NLMPROC4_SHARE` asking write access against an SMB deny-write, and an SMB `CREATE` for write
  against an NLM share denying write, each refused (catches NLM's share reservations kept apart
  from SMB's deny modes, R46); the holder decoded
  as client 0 and owner length 0 (catches an internal owner encoded, R47); the rename of a directory
  marked delete on close (R48); an NFSv4 `LOCK` over a file an SMB client holds a lease on, the
  lease break sent before the `LOCK` is answered (catches an NFS lock decided around an SMB lease,
  R48); `ctime` after −1 times (catches SMB suspension freezing NFS's
  `ctime`, R49); the marker's refusals and their release (catches the marker enforced for SMB only,
  R50); bob's calls on both adapters served before the `State` is applied and refused after, and
  carol's, a control whose contexts are as old as bob's, still served after the same clock advance
  (catches a cached caller outliving a disable on either adapter, or every context expired by the
  advance rather than bob's by the disable, R67). Each ends with the leak
  check.

### T16.7 Kernel-client rows

**Subtask T16.7 estimate: 4.75 man-days.**

- **Track:** the team. **Depends on:** T16.4, E12 (R62's `NFS4ERR_XDEV`), S7, and RFC 23's implementation plan's epics 7 (the
  server fixture) and 8 (the e2e helpers, and its T8.2, which takes `e2e` out of the filter's suite list).
- **Covers:** R29, R30, R34, R54, R55, R56, R59, R60, R62.
- **Deliverables:** `test/e2e/framework/capture.go` (D8): `func Capture(t *testing.T, port int) (stop
  func() string)`, returning the pcap's path, and `func TsharkFields(t *testing.T, pcap string, port
  int, filter string, fields ...string) [][]string`, which passes `-d tcp.port==<port>,rpc` since
  DittoFS's port is not 2049, as `pcap-diff.sh` passes its own decode-as, consumed here and by T16.8; `Capture` runs `tcpdump -U`
  and returns once it reports listening, and each test logs the kernel and `tshark` versions beside
  its capture, since how many frames a recovery sends is the kernel's. `test/e2e/nfs_kernel_test.go`:
  the drain's NFS half under `tar` (joint with RFC 22's epic 16, D2); a Linux NFSv4.1 client holding
  a lock and a session through a restart, its `NFS4ERR_BADSESSION` read from the capture; the
  NFSv4.0 writer under a lock through a restart, and its recovery; two mounts, close-to-open; a
  `proto=udp` mount; `cp` between mounts of two shares in different namespaces. Each restart waits a
  real grace period, at least RFC 21 §5.1's fixed 90 s lease, so the four rows with a restart (the
  drain and the three recoveries) take about 10 to 15 minutes (estimated, not measured): their tests
  are named `…Restart…`, the drain's `TestNFSRestartDrain`, and `test/suites.yaml`'s `e2e` gains two
  options: `restart-drain`, `go test -tags=e2e -run ^TestNFSRestartDrain -timeout=15m ./test/e2e/`,
  at `e2e`'s merge tier, since RFC 20 §7.5 asks the drain after every merge, and `restart`, `go test
  -tags=e2e -run Restart -skip ^TestNFSRestartDrain -timeout=30m ./test/e2e/`, nightly, for the
  three recoveries; `e2e`'s own command gains `-skip Restart`, so they never share its 30 minutes; no test is named both `Restart` and
  `Kerberos` or `CrossProtocol`, so the `kerberos` and `cross-protocol` options need no `-skip`, and
  `./test/e2e/` without `...` is the package the other options run, which holds every row here. `test/suites.yaml`'s `e2e` gains `tcpdump` and `tshark` among its needs,
  and the harness's closed set of needs (`test/harness/registry/check.go`) gains both, with their
  probes and packages in `test/harness/needs/needs.go`, since the registry check refuses a need it
  does not know. The `e2e` cell is out of `tests.yml`'s data-path skip by then: RFC 23's T8.6a takes it
  out, and lands with T8.1, which this subtask needs (RFC 23's implementation plan's epic 8, its D2).
- **Acceptance criteria:**
  - The extraction's tree matches a local one byte for byte after the drain and the start.
  - After each restart the client's lock is still held against a second client, and its I/O
    resumes with no error returned to the application and no more than one recovery in the capture.
- **Tests:** in `e2e`, at the kernel client: the tree compared (catches a drained request dropped
  or answered with a final error, R54); the second client's lock refused throughout the restart
  (catches the reclaim skipped, R29, R34); the count of `SETCLIENTID` in the capture exactly one (catches a
  recovery loop, or a recovery that never ran, R30); the read after the other mount's close (R55); the UDP mount (catches a UDP
  listener left for NFS, R56); the copied file's bytes and `NFS4ERR_XDEV` in the capture (catches a
  cross-namespace copy attempted, or a client left without its fallback, R62). A missing `tshark`
  fails the cell (R60).

### T16.8 Kerberos and TLS mounts

**Subtask T16.8 estimate: 3.25 man-days**, set before "§8.1 privilege"'s `tar xpf` steps over
Kerberos were deferred (§1.2).

- **Track:** the team. **Depends on:** T16.7, E3, E13, S6b.
- **Covers:** R57, R58, R59, R60; R25's steps over Kerberos are deferred (§1.2).
- **Deliverables:** `test/e2e/nfs_kerberos_test.go`, added to the `kerberos` option's `paths:`,
  on the framework's KDC helper: mounts at
  `krb5`, `krb5i` and `krb5p`, a file created by each owned by its principal, `krb5p` read through
  `Capture`, a mount with a ticket the server refuses, and keytab rotation ("§8.1 privilege"'s `tar
  xpf` steps over Kerberos are deferred, §1.2); `test/e2e/nfs_tls_test.go`: an `xprtsec=tls`
  mount, `require`, the certificate files replaced. `test/suites.yaml`'s `e2e` gains a `tls` option
  running them, with `tlshd` among its needs, and the plain cell skips them, so dtc, whose kernel has
  no kernel TLS, still runs the rest; `tlshd` is added to the harness's set of needs and probed as
  T16.7 adds `tshark`. The Kerberos
  tests' names contain `Kerberos`, which `e2e`'s `kerberos` option selects. `tests.yml`'s data-path skip
  stops skipping `e2e/kerberos` by name if RFC 23's T8.8 or another protocol plan's Kerberos row has
  not already (RFC 23's implementation plan's epic 8, its D2). No later subtask consumes them.
- **Already there:** a stopgap over NFSv3, which serves before NFSv4.1 does:
  `test/e2e/admission_kerberos_test.go`'s `TestKerberosNFSv3`, in `e2e/kerberos`, mounts `krb5`
  against the framework's KDC with the server holding the realm's keytab, and checks a mount before
  the keytab refused with no mount left behind, the owner of a file the principal creates, and a
  group-only file read over `krb5` and refused to the same uid over `AUTH_SYS` without the group.
  T16.8 extends those rows to NFSv4.1.
- **Acceptance criteria:**
  - No NFS operation field decodes from the `krb5p` capture, and its GSS service reads privacy
    (RFC 2203 §5.3.2.3 leaves the RPC header and the GSS credential in clear); no RPC field decodes
    from the TLS capture after the probe, while the same capture holds the `AUTH_TLS` probe and
    bytes after it.
  - The first mount keeps working after the keytab and the certificates change, and a new mount
    presents the new certificate.
- **Tests:** in `e2e/kerberos` and `e2e/tls`, at the kernel client: the owner of each created file
  (catches a mount acting as anonymous, R57); `TsharkFields` empty for NFS operations in the `krb5p`
  capture, with the credential's service privacy (catches `krb5p` sent as integrity or in clear,
  R57); the mount with a refused ticket failing, with no mount left behind, and a mount without `sec=`
  on the Kerberos-only share negotiating `krb5`, the `SECINFO_NO_NAME` answer in its capture
  listing no `AUTH_SYS` (catches a fallback to an
  anonymous mount, R57); a new mount after the keytab is rotated, with the first still reading
  (catches a keytab read once, or a rotation that drops live contexts, R57); `TsharkFields` empty
  for RPC after the probe, with the probe decoded and TCP payload after it (catches TLS dropped,
  and an empty or undissected capture passing, R58); with `tlshd`'s trust store set to a second CA
  alone, a new mount failing against the old certificate, then, the certificate replaced by one from
  that CA, a new mount succeeding (catches the old certificate still presented, or a client that
  verifies nothing, R58); the plaintext mount refused under `require` and the same mount succeeding
  under `opportunistic` (R58). A missing KDC or `tlshd`
  fails the cell, as `DITTOFS_E2E_REQUIRE_KERBEROS` already does for Kerberos (R60).

### T16.9 RFC 19's mode and ACL rows through both adapters

**Subtask T16.9 estimate: 3.5 man-days.**

- **Track:** the team. **Depends on:** E6, S7, S6b and E13 (its Kerberos rows), and RFC 23's
  implementation plan's epics 7 and 8.
- **Covers:** R51, R53, R59, R60.
- **Deliverables:** `test/e2e/crossprotocol_acl_test.go` (D2), with `test/e2e/crossprotocol_*_test.go`
  added to the `cross-protocol` option's `paths:`, since its tests are named for what they check: one NFS mount and one SMB mount of
  one share, users and groups made through the API, and R51's rows driven with `chmod`, `nfs4_setfacl`,
  `nfs4_getfacl`, `smbcacls` and file operations; every test named `…CrossProtocol…`, which the
  `cross-protocol` option's `-run` selects, and those needing an administrator or an authenticated
  caller named `…Kerberos…` as well, so `e2e/kerberos` runs them and `cross-protocol` skips them.
  `test/suites.yaml`'s `e2e` gains `smbclient` among its needs, the need that installs `smbcacls`,
  beside `smb-client`, which mounts; its `cross-protocol` and `kerberos` options, which set no needs
  of their own, inherit it, and the main cell runs the same tests. `tests.yml`'s data-path skip stops
  skipping `e2e/cross-protocol` by name if RFC 22's epic 16 has not already (RFC 23's implementation
  plan's epic 8, its D2). The fixture of users, groups and mounts is consumed by T16.10.
- **Acceptance criteria:**
  - Each row's NFS step answers as the row says, and each read over the other protocol shows what
    the store holds.
- **Tests:** in `e2e/cross-protocol` and `e2e/kerberos`, at the tool's output: Z8's byte-equal
  descriptors after an NFSv4 read and write-back (catches an entry left out, R51, R53); the fold read
  over SMB and back (R51); `chmod` to the file's own mode and the ACL read over SMB unchanged
  (catches the merge raising an allow, R51); 64 and 65 `OWNER@` entries (R51). Each round trip goes
  through the store (R53). A missing `smbcacls` or `nfs4-acl-tools` fails the cell (R60).

### T16.10 RFC 19's evaluation rows through both adapters

**Subtask T16.10 estimate: 3.5 man-days.**

- **Track:** the team. **Depends on:** T16.9, S6b and E13 (its Kerberos rows).
- **Covers:** R52.
- **Deliverables:** `test/e2e/crossprotocol_eval_test.go` on T16.9's fixture: R52's rows, the
  share's grant, read-only policy and audit settings changed through the API; audit events read
  from the node's audit output. No later subtask consumes it.
- **Acceptance criteria:**
  - Each refusal R52's rows name happens over NFS, and over SMB where the row says both.
- **Tests:** in `e2e/cross-protocol` and `e2e/kerberos`: the ceiling's refusals over NFS as the
  file's owner (catches an owner bypassing the share's grant, R52); a write through an open after
  the grant is removed (catches authorization at open only, R52); the sticky and traverse removals
  (R52); `ACCESS` as uid 0 on a mode-000 file (R52); one audit event per refused write and none for
  `ACCESS` (R52); access-based enumeration listing both folders over NFS (R52).

### T16.11 Totality, pins and the allocation cell

**Subtask T16.11 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** E3, E4, E5, E6, E7, E8, E9, E10, E11, E12, E13, and T16.3,
  T16.5 and T16.6, whose refusal tests D6's list names.
- **Covers:** R1, R2, R3, R4, R5.
- **Deliverables:** `internal/adapter/nfs/errors_total_test.go`, which takes every table `nfs.New`'s
  tables carry, the stages' table among them, through the totality helper in `core`'s `errors.go`;
  `test/required-tests.json` gaining NFS's authorization gates (D6);
  `internal/adapter/adaptertest/allocs_cell_test.go` (D6). If RFC 22's negotiation epic has not
  built the helper, this subtask builds it at that epic's figure (§9, point 6). No later subtask
  consumes them.
- **Acceptance criteria:**
  - Every table has a row for every error of its declared domain, operation and version, and no
    `NotFailure` row.
  - `test/required-tests.json` names one test for each gate on D6's list, and
    `test/required-tests.sh` passes with them.
- **Tests:** the totality test, failing with any row removed (R1, R3) or a `NotFailure` row added
  (R2); `required-tests.sh` failing when a named test is renamed (R4); the cell check failing when a
  package holding `testing.AllocsPerRun` is dropped from the cell's command (R5).

### T16.12 The pipeline micro-benchmark

**Subtask T16.12 estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** E4, E8, E14's T14.1 (pending Q5).
- **Covers:** R5, R6, R7, R8, R9.
- **Deliverables:** `internal/adapter/nfs/pipeline_bench_test.go`: NFS's pipeline built with
  `vfstest.Null` as `Deps.VFS`, driven over loopback by E3's scripted client with an NFSv3 `GETATTR`
  and an NFSv4.1 `SEQUENCE, PUTFH, GETATTR` with `sa_cachethis` false, each request encoded once
  before the measured closure, which only rewrites its XID and the `SEQUENCE`'s seqid in place,
  writes it and reads the reply into one buffer allocated beforehand, and waits until
  the pipeline's `Runs()` is 0 and the reply pool holds no reserved bytes before the next run. A
  resent seqid would be a replay, answered from the slot (RFC 21 §3.2), and a resent XID the
  duplicate-request cache's to answer, so neither is resent; with `sa_cachethis` false the slot
  keeps no reply, so the reply pool empties after each run. Each run's reply is checked `NFS4_OK`
  and `NFS3_OK`, so a run answered `NFS4ERR_RETRY_UNCACHED_REP` or `NFS4ERR_SEQ_MISORDERED` fails
  the gate rather than being counted. So
  `testing.AllocsPerRun` counts the server's allocations, its last run's tail included, and not the
  client's, as `internal/adapter/core/bench_test.go`'s gate does (prior art
  for R7 to R9); the benchmark reporting ns and allocations per request;
  the gate tests asserting allocations against `testdata/pipeline-allocs.txt`, tracing off and at
  ratio 0.01, and the goroutines started and left per record. `unit/adapter-allocs` gains
  `./internal/adapter/nfs/` and every `ops` package holding a codec gate. No later subtask consumes
  it.
- **Acceptance criteria:**
  - The two counts equal the checked-in ones; the ratio 0.01 count equals tracing off's.
  - Each record starts one goroutine, and none is left once its requests end.
- **Tests:** in `unit/adapter-allocs`, without `-race`: one allocation added to a request's path
  fails the gate, and one removed fails it until the file is lowered (R7); a trace ID admitted by
  mistake fails the ratio check (R8); a goroutine leaked per record fails its count (R9).

### T16.13 Nightly benchmark and soak

**Subtask T16.13 estimate: 5 man-days.**

- **Track:** the team. **Depends on:** S7, RFC 23's implementation plan's epics 7 and 8, and E14's
  T14.1 (pending Q5) for `nfsops`.
- **Covers:** R10, R11, R12, R13, R14, R15, R59.
- **Deliverables:** `bench/ditto/nfs_night.sh` (D4), run by `test/suites.yaml`'s `nfs-night`
  cell after `perf-night` (Q2(a)): knfsd exporting a directory on the host's data drive and DittoFS,
  each serving one share, in an order swapped by date;
  `nfsops/main.go`, a program driving E3's scripted client at fixed depths for `GETATTR` and `LOOKUP`
  on one connection and across the node; `fio` 1 MiB sequential read and write on NFSv3 and NFSv4.1
  mounts with `nconnect` 1 and 4; the 4 KiB write p99 with a second client at half the request
  budget; the untar of 10,000 files; each run's length set so the cell fits its timeout. `score.py`
  scoring them as an NFS area against knfsd, apart from SMB's figure, which means making its
  hard-coded `TARGETS`, `AREAS`, `STEP_AREAS` and headline geomean per protocol, and `bench/ditto/score_test.py`, the script's first tests, a `unittest` module over
  fixture nights that `lint-repo` runs. `test/e2e/stress_nfs_test.go` (D5): `TestStressNFS…` under
  the `stress` tag, which the option's `-run ^TestStress` selects; as `e2e/stress`'s first green
  test it takes the cell out of `tests.yml`'s data-path skip's skip by name (RFC 23's implementation
  plan's epic 8, its D2). The estimate holds knfsd's setup
  on the host, `nfsops` with MOUNT and session setup, `score.py`'s areas made per protocol, a
  calibration week of NFS nights, and the soak.
- **Acceptance criteria:**
  - A night reports each NFS point for both targets and NFS's area score, with the 7-day flag
    `score.py` already applies (Q3(a); under (b), also the develop-status note R13 names).
  - The soak ends with zero unmapped errors, zero panics, empty pools and its starting goroutine
    count.
- **Tests:** `score_test.py`, at the score `score.py` gives a night: an NFS night scored apart and flagged below its median
  (catches NFS points folded into SMB's figure, R13); a night missing any of R10's, R11's or R12's
  points scored as an incomplete NFS area, as `score.py` already marks an SMB area whose step failed
  (catches a point dropped from the step, R10 to R12); the soak's final assertions, each failing on a
  leaked buffer or goroutine (R14, R15); every step name `nfs_night.sh` writes is a key of NFS's
  `STEP_AREAS` (catches a step renamed in the script and scored as nothing). The benchmark's figures
  gate nothing (R13).
- **Rules:** rule 9: D5's `ponytail:` at the soak.

## 7. Order of work

```mermaid
flowchart TD
  S5(["S5 composed node serves NFS"]):::sync --> T16_1["T16.1 Crash and fault seams"]
  T16_1 --> T16_2["T16.2 Durability and capacity"]
  T16_1 --> T16_3["T16.3 Identity over NFSv4"]
  S6b(["S6b Kerberos sign-in"]):::sync -.-> T16_3
  S5 --> T16_4["T16.4 Restart and grace"]
  S5 --> T16_5["T16.5 Locks, recalls, share entry"]
  S5 --> T16_14["T16.14 Running clones, NFSv4.2"]
  T16_1 --> T16_14
  S5 --> T16_6["T16.6 Both adapters, in process"]
  S6b -.-> T16_6
  T16_2 & T16_3 & T16_4 & T16_5 & T16_14 & T16_6 --> C1(["after T16.6: every in-process row green"]):::sync
  S7(["S7 dfs serves NFS"]):::sync --> T16_7["T16.7 Kernel-client rows"]
  T16_4 --> T16_7
  T16_7 --> T16_8["T16.8 Kerberos and TLS mounts"]
  S6b -.-> T16_8
  E12(["E12 NFSv4.2: R62's NFS4ERR_XDEV"]):::sync -.-> T16_7
  E3E13(["E3 TLS, E13 RPCSEC_GSS"]):::sync -.-> T16_8
  S7 --> T16_9["T16.9 RFC 19 mode and ACL rows"] --> T16_10["T16.10 RFC 19 evaluation rows"]
  S6b -. "Kerberos rows" .-> T16_9
  T16_8 & T16_10 --> C2(["after T16.10: e2e rows green"]):::sync
  T14_1(["E14's T14.1 XDR writer and reader (pending Q5)"]):::sync -.-> T16_2 & T16_3 & T16_4 & T16_5 & T16_6 & T16_14
  T16_3 & T16_5 & T16_6 --> T16_11["T16.11 Totality, pins, allocation cell"]
  T14_1 -.-> T16_12["T16.12 Pipeline micro-benchmark"]
  S7 --> T16_13["T16.13 Nightly benchmark and soak"]
  T14_1 -.-> T16_13
  EH(["handler epics E4 to E13, as each subtask's Depends on names them"]):::sync -.-> T16_2 & T16_3 & T16_4 & T16_5 & T16_14 & T16_6 & T16_9 & T16_11 & T16_12
  RFC23P(["RFC 23's plan, epics 7 and 8: the server fixture, the e2e helpers, the e2e cell (T8.2, T8.6a)"]):::sync --> T16_7 & T16_9 & T16_13
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

The handler epics' node stands for the edges each subtask's **Depends on** line lists (T16.12 on
E4 and E8, T16.14 on E4 and E12, T16.9 on E6, and so on); that line is the one to schedule from.
Checkpoint after T16.6: every in-process row passes in `unit`. Checkpoint after T16.10: every
kernel-client row passes in `e2e`, `e2e/kerberos` and `e2e/cross-protocol`. T16.11 needs its
handler epics and this epic's refusal tests (T16.3, T16.5, T16.6); T16.12 can start as soon as E4
and E8 serve their first procedures and T14.1 has landed.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T16.1, T16.2, T16.3 | 12.25 | — | the composed node's seams with the rows that need them |
| 2 | T16.4, T16.5, T16.14 | 10.25 | PR 1 | NFS's own state across a restart, under recalls and behind running clones |
| 3 | T16.6 | 4.5 | — | the in-process rows through both adapters |
| 4 | T16.7, T16.8 | 8 | PR 2 | the kernel-client rows and the capture helper they share |
| 5 | T16.9, T16.10 | 7 | — | RFC 19's rows on one fixture |
| 6 | T16.11, T16.12 | 4.5 | PR 1, PR 2, PR 3 | the per-change gates: totality, pins, allocations |
| 7 | T16.13 | 5 | — | the nightly cell and the soak |

A suggestion only: one pull request per subtask works as well. PR 2 follows PR 1, whose `Crash`
T16.14's crash mid-clone uses. PR 6 follows PR 1, 2 and 3, whose refusal tests its pins name. PR 1
and 3 can be open at once; PR 4, 5 and 7 wait for S7 and RFC 23's implementation plan's epic 8.

## 9. Open points

Questions pending the user's answer, but for Q1, decided by Lucian on 1 Dec 2026 under Marco's
agreement to each epic's recommended option. Each recommended option is written in place above,
except in an R row, which keeps the RFC's text until the RFC changes.

The burn-down (D7) grew from three suites to four when RFC 21 §13 named pjdfstest in its release
goal. That adds work, a pjdfstest run over each of NFSv3, v4.0 and v4.1 and whatever it fails that
RFC 21 §13 does not list, and it has no figure: nothing is known of v2's failures until E15 turns the
suites on, and the burn-down is planned after E15.

- **Q1. Where RFC 21's wire-answer rows run** (D1). **Decided** (Q1, its recommended option (a), by
  Lucian on 1 Dec 2026 under Marco's agreement to each epic's recommended option; batch two's RFC 21
  pull request amends §13's suites paragraph). RFC 21 §13's suites paragraph placed the
  non-fault single-node rows and the cross-protocol rows in `e2e` and `e2e/cross-protocol`.
  - (a) **Recommended:** in process in `unit` on the composed node, kernel clients only for client
    behaviour, and §13's suites paragraph amended: "Rows whose checks are wire answers, and the
    rows through both adapters that need a request no client's tool sends, run in `unit` on the
    composed single-node harness, driven by the scripted clients; the steps that check what a
    kernel client does run in `e2e`." RFC 18 §10's Tier 2 and RFC 20 §8.5 already place theirs so.
  - (b) As the RFC is: every such row in `e2e`, the scripted client run against the `dfs` the e2e
    fixture starts; slower, after merge only, and each row waits for S7 and for the `e2e` cell to leave the V2
    filter (RFC 23's T8.6a).
  - (c) Both: in process per change and again in `e2e`; twice the work for no failure the first
    cannot catch.
- **Q2. The nightly NFS reference and its host** (D4).
  - (a) **Recommended:** `nfs_night.sh` against knfsd on the dedicated host, its own area in
    `score.py`, as a nightly cell of its own, `nfs-night`, after `perf-night`, as
    `journal-bench-data` runs; needs knfsd installed there. Not a step inside `night.sh`: its
    `STOP_AFTER` of 2 h 55 min less its 10-minute `RESERVE`, against a night of about 1 h 30 min and
    RFC 22's implementation plan's 60-minute SMB step, would leave 15 minutes as the whole slack,
    and its `DEADLINE` is set before its lock wait, so an overrun cuts the last step, whose
    `timeout` fails the whole night.
  - (b) A nightly cell of its own with `fio` and the scripted client against DittoFS only, tracked by
    `dt history`, no reference server; no host change.
  - (c) NFS's points folded into the SMB figure; breaks the 7-day medians' continuity.
- **Q3. RFC 20 §6.10's "three nights below the 7-day median adds a note to the develop-status
  issue"** against RFC 29 §4.10, where a flag fails nothing and the dedicated host posts nothing
  there.
  - (a) **Recommended:** RFC 20 §6.10 amended to RFC 29 §4.10's flag, for both protocols; R13 is
    rewritten to the flag once that amendment merges, and T16.13 is written for it.
  - (b) This epic adds the note to `score.py` and a post from the host, for SMB too.
- **Q4. The soak's length** (D5).
  - (a) **Recommended:** 20 minutes in `e2e`'s `stress` option, nightly on a hosted runner, with its
    `ponytail:`.
  - (b) Hours on the dedicated host, after `perf-night`; needs the host's time.
- **Q5. How the in-process rows encode their calls.** E3's scripted client takes a call's arguments
  and returns a reply's body as bytes, and E3's document has each epic encode them with its
  generated structs; but those structs stay unexported in their `ops` packages (E4's rule 11 row),
  and a test in `internal/node`, in `internal/adapter/nfs` or in `bench/ditto/nfsops` cannot reach
  them, nor can a test in an `ops` package import the node, which imports it.
  - (a) **Recommended, written in place:** E14's T14.1 exports its hand-built XDR writer and
    bounds-checked reader from `adaptertest/nfswire`, and T16.2 to T16.6, T16.12, T16.13 and T16.14
    build each call's arguments with it, as the capture scripts do; a request written apart from
    the server's codec is what RFC 20 §5.4 asks of a check. About 1 man-day of argument builders,
    which E14's document leaves to this epic, priced as 0.25 man-days in each of T16.2 to T16.5,
    whose builders the later subtasks reuse; under (b) the figure falls by that.
  - (b) The generated structs exported for tests; a change to the RFC 21 implementation plan's
    rule 11, and a row encoded by the codec it checks.
  E7's T7.6, which codes its composed-node calls with E4's structs, meets the same question.
- **Q6. Whether RFC 20 §7.5's "§6.1 slow client" has an NFS step.** Client A reads over SMB; client
  B runs `GETATTR`, an NFS operation, in a loop on another connection.
  - (a) The row is SMB's, and RFC 20 §7.5 is amended to `QUERY_INFO` for B; nothing here.
  - (b) B is an NFS client: this epic takes B's loop with A from RFC 22's scripted client, in
    process in T16.6 under D2, about 0.5 man-days.
  No recommendation: the RFC's author's intent decides. Until answered, §1.2 leaves it to RFC 22's
  epic 16.

Gaps, not questions:

1. **This epic's figure is 51.5 man-days against the plan's earlier 25.5.** The rows the middle epics'
   documents hand here (E3's composed-node refused credentials, E4's composed-node stability rows
   and NFSv3 hold step, E5's "§8.1 ctime", E6's RFC 19 halves through both adapters and its
   administrator steps, E7's Kerberos and NFSv4 halves, E8's Kerberos machine principal, E10's
   "§5.2 delegation stateid" under Kerberos, E12's running-clone steps, E13's "disable takes
   effect" through both adapters) and RFC 19 §9's thirty rows
   through both adapters account for most of the difference. Not in the figure, each moving it only
   if it happens: Q6(b), 0.5 man-days; the totality helper if T16.11 builds it (point 6), at RFC
   22's implementation plan's figure; `nodetest`'s keytab option if S5 lacks it (T16.3), 0.5; and
   E13's T13.8 rows with their figure. The plan's figure now follows this epic's.
2. **What the middle epics hand here, and where each lands.** Accepted, by subtask: E3's
   refused credentials on the composed node, T16.3 (R26); E4's §9.1 rows on the composed node, T16.2
   (R17 to R19), its NFSv3 hold step, T16.14 (R41), its close-to-open step, T16.7 (R55), its
   pipeline micro-benchmark, T16.12, and the totality test, T16.11; E5's "§8.1 ctime", T16.6 (R49),
   and its "§9.1 loss verifier", T16.2 (R18); E6's RFC 19 halves, T16.9 and T16.10, and its
   administrator steps, T16.3 (R27); E7's Kerberos and NFSv4 halves and "error is not "unknown"",
   T16.3 (R23, R24) and T16.8 (R25); E8's "no file spelling" with a Kerberos machine principal,
   T16.3 (R66), and its restart rows, T16.4; E9's restart rows, T16.4, and its handle-cached deny
   mode and conflict holder's SMB step, T16.6; E10's "§5.2 delegation stateid" under Kerberos, T16.3
   (R65), and "§5.3 lock recall", T16.5; E11's NLM grace and `SM_NOTIFY`, T16.4, its NLM against SMB,
   T16.6, its `proto=udp` mount, T16.7, and its lock recall, T16.5; E12's running-clone steps, T16.14
   (R61, R63, R64) and T16.7 (R62), and its "§9.3 NFSv4.2" steps, T16.14 (R42);
   E13's Kerberos mounts, T16.8, and "disable takes effect" whole, T16.6 (R67). Accepted if S5's node lacks what
   the giver assumes: E13's T13.8 rows (no keytab), in T16.3, with their figure. E11's T11.11
   "§6.1 waiter lifetime" 5-minute steps stay E11's: the node's clock already reaches the waiter
   (E11's document). Not taken: E4's §9.2 two-node change-info step, which is the deferral ledger's row "RFC
   21's (cluster) parts" (§1.2), and every pjdfstest, pynfs, cthon04 and nfstest step, which the
   burn-down takes (§1.1, D7). Of E7's "Tier 2 rows over NFSv4", "`AUTH_SYS` from the directory", "mint from a
   claim, guarded" and "`ManageGIDs`", which E7's T7.6 runs over NFSv3 (§1.2). Nor these consumers
   other documents name, which no row asks for: E5's T5.9 and E12's T12.8 loopback rows rerun on
   the composed node (E12's running-clone steps are taken, above), E6's T6.5 rows "run on the
   composed node" by T16.9, which runs RFC 19's rows instead, E8's T8.9 "unmount rows", and E11's
   T11.11 rows run again through a kernel client. Not taken either: E14's proposal that the totality test list each status no
   capture script provokes (its §9, point 4), since T16.11 reads the tables and not the scripts;
   that question is the user's.
3. **The burn-down's subtask** is added by a pull request once E15 lands (D7).
4. **The plan's expected content names "slow client, cancel, order" as NFS halves** of RFC 20 §7.5,
   but cancel and order name SMB alone, and slow client is Q6 (§1.2); the plan's line is corrected
   by a pull request against it once Q6 is answered.
5. **"§11.5 full journal"'s step making the store deny puts** needs a remote tier as the parked
   unreachable-store step does, but the ledger row names only the latter; widening the row is a
   pull request against the plan. On a journal-only node, the row's "once offload resumes" is read
   as "once room returns": T16.2 frees it by removing files, pending the RFC's author's confirmation.
6. **The totality helper** is RFC 22's implementation plan's negotiation epic's. If it has not
   landed when T16.11 starts, T16.11 builds it and that plan's figure moves, as the plans' shared
   pieces do.
7. **The e2e prerequisites** (`tlshd` for `xprtsec=tls`, `tcpdump` and `tshark`, `smbclient` for
   `smbcacls`) are host setup the runners lack today; each is named in `e2e`'s `needs:`, which its
   options inherit (`tlshd` in its `tls` option's alone), and `tcpdump`, `tshark` and `tlshd` added to the harness's closed set of needs
   (T16.7, T16.8), so a runner without one fails rather than skips. knfsd is `nfs-night`'s need, on
   the dedicated host (D4). T16.14's large clones
   need 12 GiB free under the nightly `unit/node-clone` cell's temporary directory, and fail
   naming the free bytes when it is not there; the figure is provisional, measured on the cell's first run and revised then. The cell runs on ditto, through its `host:dedicated` need, until a CI runner is chosen (rif, 25 Nov). `tests.yml`'s `schedule` trigger runs on the default
   branch, `develop`, so the hosted nightly cells this epic adds (the soak) run there; the dedicated host's cron runs
   `develop` too (`bench/ditto/README.md`), so `nfs-night` and `unit/node-clone` run there the same way.
8. **Which pull request carries which RFC amendment.** D1's sentence for RFC 21 §13's suites
   paragraph (Q1) is in batch two's one RFC 21 pull request. Q3's RFC 20 §6.10 change joins the next RFC 20 pull request, not opened yet, with RFC 20 §8.5's "No suite runs yet … §6.10's end-to-end benchmark", which T16.13's
   `nfs-night` cell makes untrue for NFS.
