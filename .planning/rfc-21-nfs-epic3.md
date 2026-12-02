# Epic 3: NFS adapter v2 RPC layer

**Sources:** [RFC 21](../docs/internals/rfcs/rfc-21-nfs.md) §2.1's `PROG_MISMATCH` row, §2.2 (TCP
only, and its paragraph on NFS over TLS), §11's paragraph on decoding (the credential with the RPC
header), §11.1, §11.2's retry identity for NFSv3 and NFSv4.0 and its duplicate-request cache, §11.5's
paragraphs on `core`'s own refusals, status layers, a reply carrying a status alone, malformed calls
and the fault status, and its `ErrWrongSecurity` and `ErrLogonFailure` rows, §11.6's golden vectors
and total mapping for §11.1 and those §11.5 rows, and its golden vectors for §11.2's retry identity as
the cache keys it (the request ID, §11.2's neutral value, is deferred: §3), §11.7's replay-hit row, §12's N1 for TCP and
N26's decode clause, §13's "§11.1 refused credentials *(1 node)*" row, and Appendix D's `NULL`;
[RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §3.6's TLS bullet, §4.4 (`Identity` and `Call`
per request), §4.5 (one table per protocol) for the rows above, §4.7's `ReplayCache`, `Conn` and
its stage table's Replay row, §5.4 for the `AUTH_SYS` fuzz target, §5.5's TLS paragraphs, §7.5's TLS
row as an in-process check, §8.2's scripted client, and §10.1's replay-hit counter;
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §3.2 for the credential's wire side;
[RFC 13](../docs/internals/rfcs/rfc-13-configuration.md) Appendix B's `adapters.nfs.tls` row;
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0's `Caps` profiles, one of which this epic
states on every call, and its protocol label.
Every citation is `develop`'s text, which holds the RFC 21 implementation plan's amendments A1 to
A4 and RFC 21 §11.2's cache, which closed RFC 21's former open question 5, and reaches
`feat/storage-v2` with the cherry-pick of RFC changes.
Cited, not owned: RFC 5531 for the RPC message, RFC 9289 for the `AUTH_TLS` probe, RFC 17 §3.0's
`Call` and §4.9's admission, RFC 20 §2.5's layout of `ops/`.
**Track:** A.
**Epic 3 estimate: 6 subtasks, 22 man-days.**
**Depends on:** **S2**, NFS's test foundations in CI: E1's request state, NFSv4 table and golden-file
vector check, E2's knfsd captures cut into golden files, and S0's `vfstest.Mutations`. It builds on
what RFC 20's epics already landed on `feat/storage-v2`: `core`'s pipeline and `ReplayCache` stage,
and NFS's scaffold, whose header stage and router already judge the RPC version, the credential's
flavour and `AUTH_SYS` body, the verifier, the program, its version and a `COMPOUND`'s minor
version, each refusal answered through the stages' table with its golden vector.
**Blocks:** E8, which extends T3.3's `Replay` stage with a session's slots; E13, which adds
`RPCSEC_GSS` beside T3.1's credentials; E14, whose scripts run on T3.2's client; S3 and S4, whose
mounts start with T3.4's `NULL` over T3.2's client. The middle epics that start from S2 alone build
their handlers on `nfsharness` and need this epic only for their loopback rows: E4 (T4.3, T4.6) and
E11 fill T3.4's `ops` packages, E5 (T5.9) and E10 rely on T3.4's `NFS4ERR_NOFILEHANDLE` and drain
rows, E4's T4.7, E5's T5.9 and E6's T6.5 drive T3.2's client, E4's T4.10 retransmits through T3.3's
cache, and E7 resolves the `Claimed` `Identity` T3.1 builds (T7.1) and drives T3.2's client from
three source addresses (T7.6).

---

## 1. Goal

Epic 3 builds what every NFS call meets before a handler and around it: the caller its credential
proves, built once per request as `r.Call`; `NULL` in every program; NFS over TLS; the answer each of
`core`'s own refusals gets in each program; the per-node duplicate-request cache that answers an
NFSv3 or NFSv4.0 retransmission its first reply; and the scripted client every loopback row of the
NFS epics is written against.

**At the end of the epic:**

- every routed call carries an `r.Call` whose `Identity` is RFC 21 §11.1's for its credential,
  `AUTH_NONE` or `AUTH_SYS`, with the connection's source address, whose `Caps` is the profile its
  program and procedure state, `HostCall` among them only for every NLM and NSM call and for MOUNT's
  `MNT` and `EXPORT`, and whose context carries its protocol label; `Route` still allocates once per call;
- over loopback through `core`, `adaptertest/nfsclient` sends exactly the bytes a script gives it and
  reads each reply: `NULL` is answered in NFS v3 and v4, MOUNT v3, NLM v4 and NSM v1, and §13's
  refused credentials are each `AUTH_BADCRED` with no mutating call reaching `memory.New`;
- a retransmission of a cacheable NFSv3 call, or of an NFSv4.0 `COMPOUND` that ran a cacheable member,
  from the same address,
  on another connection, is answered its first reply byte for byte, and the service is called once;
- with `adapters.nfs.tls.mode` `opportunistic` or `require`, a client's `AUTH_TLS` probe upgrades its
  connection to TLS 1.3, nothing after the probe is readable as RPC, a certificate replaced on disk
  is presented to the next handshake, and under `require` a plaintext call closes the connection;
- every table holds a row for each of `core`'s refusals this epic maps (R16 to R20), for `ErrLogonFailure`, and,
  in each NFSv3-family table, `ErrWrongSecurity` rejected `AUTH_TOOWEAK`, each with a golden vector.

### 1.1 In scope

`internal/adapter/core`'s `Conn.Remote` and `Conn.StartTLS`, with `testproto`'s cases for the second;
`pkg/vfs`'s three protocol constants; `internal/adapter/nfs/protocol`'s credentials, its `Replay`
stage and its `AUTH_TLS` probe; the packages `ops/v3`, `ops/mount`, `ops/nlm` and `ops/nsm` with
their `NULL` rows, and `ops/v4`'s `NULL`; the error rows of §3; the TLS configuration in `nfs.go`;
`settings.NFS`'s TLS validation; `adaptertest/nfsclient`; the golden files and fuzz target of each.

### 1.2 Out of scope

- The `AUTH_ERROR` and `AUTH_BADCRED` denial before the close under `require` (D8): #7088
  (part of #7077) brings it. First comes `core`'s `CloseAfter` (RFC 20 §4.7), which RFC 20's plan
  owns, then this adapter's typed refusal and its row. The plan's deferral ledger lists it (§6.6).
  T3.6 delivers the silent closes.
- An `RPCSEC_GSS` credential, its `Security` stage and context table, and the withdrawal of the
  scaffold's interim `AUTH_BADCRED` for it (`protocol/stages.go`'s `checkAuth`): E13.
- What a claim resolves to (uid and gid mapping, root, squash, `ManageGIDs`, the credential's gid as
  a new file's group): E7's T7.1, and E4 for the group a create passes. Until T7.1 lands,
  `memory.New`'s identity server refuses a `Claimed` caller `ErrAccess` at admission, so this
  epic's rows that need a call admitted send `AUTH_NONE` to a share granting everyone, and the
  `AUTH_SYS` `Identity` is asserted at the handler, before admission (T3.1).
- `r.Call.Client`, set by a row's `Resolve` for NFSv4.0 and NLM: E9's T9.4 and E11's T11.3.
  `r.Call.Session`, a session's `Level` and `SEQUENCE` read before dispatch: E8's T8.5.
- The duplicate-request cache's key for an `RPCSEC_GSS` call: this epic looks up and stores only
  `AUTH_NONE` and `AUTH_SYS` calls (R46). E13 extends the key with every field a GSS `Identity` adds
  if it caches GSS calls; until it does they are never cached.
- The level a resolved credential raises in `r.Level`: E8's D6, `Route` raising the session level for
  an NFSv4.0 `COMPOUND` and `SEQUENCE` for NFSv4.1. The `COMPOUND` row's `Needs` stays E1's
  `NeedsNothing`, each member checked against its own row, and no NFSv3-family row needs a level,
  since every call `Route` admits carries a resolved credential (RFC 20 §4.2).
- The slots and reply caches of NFSv4.1 sessions in the `Replay` stage: E8. Each NFSv3 row's
  `Cacheable` column, and the `REMOVE` retransmission row over loopback: E4, with each row. Each
  NFSv4.0 member's `Cacheable` column: the epic that adds the member (E5, E9), with its row.
- `ErrWrongSecurity`'s NFSv4 row and `SECINFO`: E5. `ErrUnknownPrincipal`'s rows: E4 for NFSv3's
  cell, E5 and E6 for NFSv4. `ErrNotNegotiated`, `ErrNoSession`, `ErrNoTree` and `ErrExpired`: the NFSv4 session
  errors are E8's T8.5, and the other tables' rows and `ErrExpired` E13's T13.7a, with the session
  and GSS tables, as RFC 21 §11.5 says.
- Each operation's drain `Role` and the drain test against Linux's compounds (RFC 21 §11.6): each
  operation's epic and E10's T10.9.
- MOUNT, NLM and NSM procedures past `NULL`: E4 and E11. NLM and NSM over UDP: E11. The call encoder
  and reply decoder in `wire` for the server's own outbound calls: E10's T10.1 moves them out of
  `nfsclient` into `wire/call.go` when the back channel first sends one, and E11's T11.2 only uses
  them (D11).
- The totality test of every table (E16's T16.11), the TLS row with a kernel client
  (`xprtsec=tls`, T16.8), and §13's refused-credentials row on the composed node, against a share
  with an everyone grant and a real `CREATE` (T16.3, R26): E16.
- The port mapper and rpcbind registration: the RFC 21 implementation plan's deferral ledger, its row
  for the port mapper, owned by the cutover.
- `adapter_translation_refused_total{reason="identity"}`, whose producer is T3.1's refusal: nothing
  here records it, as rule 3 has it while who records the series only NFS code can count is open
  with the RFC's author. If that settles before T3.1 lands, T3.1 adds it, about 0.5 man-days inside
  its figure; after, the epic the decision names.

### 1.3 Names used here

- **E1**, epic 1, the NFS surface: `protocol.State`, `ops/v4`'s `Table` with its `COMPOUND` and
  `ILLEGAL` rows, and the check that fails a row no golden file reaches.
- **E2**, epic 2, test foundations: `adaptertest/nfsharness` and knfsd's captures cut into golden
  files.
- **E3**, this epic: the RPC layer.
- **E4**, NFSv3 and MOUNT. **E5**, the NFSv4 namespace, attributes and data path. **E6**, the NFSv4
  ACL attributes. **E7**, identity's NFS side. **E8**, clients and sessions. **E9**, opens, stateids
  and locks. **E10**, delegations and the back channel, with the drain test. **E11**, NLM, NSM and
  the datagram path. **E13**, RPCSEC_GSS. **E14**, the capture diffs against knfsd. **E16**, E2E
  green: the suites, the totality test and the end-to-end rows.
- **S0**, the shared test pieces this plan's E2 builds for both adapters, `vfstest.Mutations`
  among them.
- **S2**, NFS's test foundations in CI, after E1, E2 and S0: what this epic starts from.
- **S6c**, the RFC 22 implementation plan's epic 4, which builds `gss`.
- **S3**, an NFSv3 mount over loopback, after E4's T4.7, which needs E3's T3.2, E4's T4.1, T4.5 and
  T4.6 (T4.6 needs E3's T3.4) and E7's T7.1. **S4**, an NFSv4.1 session over loopback, after E8's
  T8.8, which needs E3's T3.2, E5's T5.4, T5.8 and T5.9, and E8's T8.6 and T8.7.
- **A3**, an amendment to RFC 17 §4.9, agreed in #5166 and restated by #5726: admission lowers the
  minimums for a call whose `Caps` has `HostCall` (RFC 17 §3.0), by the method called. `Call` carries
  no protocol: it travels as a context label, `vfs.WithProtocol`, that only the access event and the
  metrics read.

## 2. How the general rules apply

The rules are those of [the RFC 21 implementation plan's §1.5](rfc-21-nfs-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests, under `-race` ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | stages tested without a socket on RFC 5531 and capture vectors; loopback rows through `core` on `memory.New` (kind 2) with S0's `vfstest.Mutations`, a recording wrapper that passes each call through; `StartTLS` on `core`'s `testproto`; the cache's bound and eviction on its own; no other double |
| rule 2, fuzz tests where relevant | T3.1 | `FuzzAuthSys`, beside `wire`'s `FuzzRecord`, which already checks `DecodeAuthSys`'s limits and that it takes the whole body, adds what RFC 20 §5.4 asks of a credential's own target: every decoded field equal to a second decoder written by hand from RFC 5531 Appendix A (R10). The scripted client reads only the server's replies in tests and has no target |
| rule 3, observability follows RFC 25 and RFC 20 §10 | T3.1, T3.3 | no recorder in NFS code; a cache hit is counted by `core` as `adapter_replay_hits_total{protocol="nfs3"}`, asserted over loopback (R27); no log line or attribute added here carries the source address or a claim (RFC 25 §5.4) |
| rule 4, profiling: leaks, allocations and contention | T3.1, T3.3, T3.5 | every loopback test starts with `adaptertest.CheckLeaks`; `Route` still allocates once per call, the claims' groups included (`TestHeaderStageAllocs`, D4); `Lookup` runs on every call, so a miss and an uncached flavour are pinned at 0 allocations and a miss is benchmarked under 64 goroutines; the cache is shared by every connection of the adapter, so T3.3 reports its mutex and block profiles under 64 connections; `StartTLS`'s handoff is checked for leaked goroutines |
| rule 5, public interface and internals, at the layer that consumes a value ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | T3.1, T3.3, T3.4, T3.6 | the `Identity` asserted on the `r.Call` a handler receives over loopback, not only at the function that builds it; the cache on the reply a client reads and the one call `memory.New` records; each row on the reply bytes and on `core`'s unmapped-error counter; TLS on the bytes a client sees on the socket |
| rule 6, known failures shrink | none | no `pynfs`, `cthon04` or `nfstest` test runs before the cutover |
| rule 7, v2 ignores v1 | all | nothing from `develop`'s `rpc` package; the TLS upgrade follows RFC 9289 and RFC 20 §5.5, through `Conn.StartTLS` and the shared `tlsconfig`, which RFC 20 Appendix B keeps |
| rule 8, real dependencies for properties of those dependencies | T3.2, T3.4, T3.6 | golden files written by hand from RFC 5531, RFC 1813 and RFC 9289, or cut from knfsd's captures, never vectors the encoder under test made; real TCP over loopback; real TLS 1.3 with certificates generated per test under `t.TempDir()` |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T3.1, T3.3, T3.4, T3.5, T3.6 | `decision:` and `ponytail:` markers named in §4 at their code sites; `stages.go`'s marker on `RPCSEC_GSS` kept as it is, for E13 to withdraw; `settings.go`'s comment on `StartTLS` rewritten; `nfs.go`'s marker on its empty tables removed with the last of them |
| rule 10, a test must be able to fail | all | each test names the break it catches; none asserts a stub's answer; a row whose status is the fault is asserted as a matched row, which the fault alone would not show |
| rule 11, a symbol is exported only if an interface uses it | T3.1, T3.2, T3.3, T3.4, T3.5 | `core.Conn.Remote` and `StartTLS` for `nfs/protocol`, in RFC 20 since #6239 (Q2); `vfs.ProtocolNFSv3`, `ProtocolNFSv4`, `ProtocolNLM` for the label `nfs/protocol` returns and `core.Request.Protocol`, which the Router sets and `core` reads to label the context with `vfs.WithProtocol`, in RFC 20 since #6616 (Q2); `nfsclient`'s surface for every NFS epic's tests; each `ops` package's `Table` for `nfs.go`; `protocol.ErrorTable` for the `ops` packages; `protocol.New`'s new argument for `nfs.go`. Nothing in `wire` is exported for a later epic (D11) |
| rule 12, each subtask creates only what it declares | all | each `ops` package arrives with its `NULL` row and test; `nfsclient` with its first loopback rows; no `Security` stage, since nothing here verifies a message (D1) |
| rule 13, translate, never decide | T3.1, T3.3 | the credential becomes a neutral `Identity` by a pure, total function (R4); the adapter maps no id, squashes nothing and decides no privilege (R7); the cache answers only what was already decided for that call |
| rule 14, nothing deferred is lost | all | §1.2 names the owner of each part of an obligation this epic leaves out; §9 the gaps |

## 3. Requirements and invariants

Every MUST and MUST NOT that RFC 21, RFC 20, RFC 18 and RFC 13 place on this epic, numbered so that
subtasks and tests can cite them.

**The caller**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `AUTH_NONE` becomes an `Identity` of `Proof` `None`, `Protection` `None`, no `Evidence` and no `Claims`; `AUTH_SYS` one of `Proof` `Claimed`, `Protection` `None`, no `Evidence`, and the uid, gid and groups it carried as `Claims` | MUST | RFC 21 §11.1 (the table); RFC 18 §3.2 | T3.1 |
| R2 | The `Identity` carries the connection's source address, which client rules are checked against | MUST | RFC 21 §11.1; RFC 20 §4.4 | T3.1 |
| R3 | An `AUTH_SYS` credential's machine name and stamp are ignored: two credentials that differ only there give the same `Identity` | MUST | RFC 18 §3.2 | T3.1, T3.3 |
| R4 | The credential's translation is a pure function of the decoded credential and the address, and total: every credential maps to an `Identity` or to a named refusal, never to a default | invariant | RFC 21 §11, §12 (N26) | T3.1 |
| R5 | The `Identity` and `r.Call` are built afresh for each request by the router, never by a handler; a `COMPOUND`'s members read the `r.Call` its route built | MUST | RFC 20 §4.4 | T3.1 |
| R6 | `r.Call` holds the `Identity` and the call's `Caps`; `Client` and `Session` are left zero for the rows and the session that set them. The protocol is no field of `Call` but a label on the call's context, set once per request with `vfs.WithProtocol` and read by no rule of the service: `nfs3` for NFS v3, MOUNT, NLM and NSM, `nfs4` for NFS v4 | MUST | RFC 20 §4.4 (the `Call`); RFC 17 §3.0 | T3.1 |
| R48 | `r.Call.Caps` is one profile chosen by the program and procedure alone, never a value built from a field of the request: `NFSv3Caps` for NFS v3 and MOUNT's procedures but `MNT` and `EXPORT`, `MountCaps` for those two, `NFSv4Caps` for NFS v4, `NLMCaps` for every NLM and NSM call; so `HostCall` is set on NLM, NSM, `MNT` and `EXPORT` alone, and `PrivilegeOnEveryCall` on every call | MUST | RFC 17 §3.0 (the capability table), §4.9 (step 2); RFC 21 §6.1, §6.3, §11.4 | T3.1 |
| R7 | The adapter maps no principal to ids, applies no squash and decides no privilege: a claimed uid 0 reaches the service as the claim it is, for RFC 18's root principal to be resolved there | MUST NOT | RFC 20 §4.4; RFC 21 §11.1 (root, what a claim reaches) | T3.1 |
| R8 | A credential whose body does not decode inside its opaque, an `AUTH_SYS` credential past RFC 5531's limits (more than 16 gids, a machine name over 255 bytes, bytes left after the group list), and every flavour but `AUTH_NONE`, `AUTH_SYS` and `RPCSEC_GSS` is rejected `AUTH_BADCRED` and runs nothing; none is ever treated as anonymous. The one exception is R30's probe, a `NULL` under `AUTH_TLS` as the first call of a connection whose mode is not off (D7, R47). Already enforced at the stage and the decoder by the scaffold's tests T3.2 names; this epic adds §13's row over loopback (R9) | MUST | RFC 21 §11.1 (refused credentials), §2.2 (NFS over TLS); RFC 18 §3.2 | T3.2, T3.6 |
| R9 | §13's row: a truncated `AUTH_SYS` credential, one with 17 gids, one with a 256-byte machine name, an `AUTH_DH` and an unknown flavour, each rejected `AUTH_BADCRED`, nothing created | test row | RFC 21 §13 (§11.1 refused credentials *(1 node)*) | T3.2 |
| R10 | The `AUTH_SYS` body's decoder has its own fuzz target: no panic, every read inside the buffer, and a decoded value that matches a second decoder written by hand | MUST | RFC 20 §5.4 | T3.1 |
| R11 | Where a credential is judged: decoding the header only bounds the credential and verifier, one past the record or past 400 bytes answered `GARBAGE_ARGS`; a call whose RPC version is not 2 is answered `RPC_MISMATCH` with neither read; the flavour and an `AUTH_SYS` body are judged at route; a verifier other than an empty `AUTH_NONE` beside `AUTH_NONE` or `AUTH_SYS` is `AUTH_BADVERF`. Already enforced at the stage by the scaffold's tests T3.2 names; this epic adds each over loopback | MUST | RFC 21 §11.1 (where they are judged), §11.5 (malformed calls) | T3.2 |
| R12 | A client certificate authenticates the connection, never the caller: the `Identity` of a call over mutual TLS is the one its credential gives. Enforced by the compiler: T3.1's translation takes no argument a certificate could reach | invariant | RFC 20 §5.5 (decision) | T3.1 |

**Malformed calls, layers and `core`'s refusals**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R13 | A record too short to hold its transaction ID and message type closes the connection. Already enforced at the stage by the scaffold's `TestTheNonCalls`; this epic adds it over loopback | MUST | RFC 21 §11.5 (malformed calls) | T3.2 |
| R14 | A status alone is written whole by the header codec: `PROG_MISMATCH` with the lowest and highest version the connection serves of that program (for NFS v2, 3 and 4 under the default range), `RPC_MISMATCH` with 2 and 2, a `COMPOUND`'s status with its tag and no results. Already enforced at the stage by the scaffold's tests T3.2 names; this epic adds each over loopback | MUST | RFC 21 §2.1 (the NFS v2 row), §11.5 (a reply carrying a status alone, malformed calls) | T3.2 |
| R15 | A status names its layer: 0 a program's status, 1 an accept state, 2 `RPC_MISMATCH`, 3 `AUTH_ERROR` with its `auth_stat`; no program's status reaches bit 30. This epic adds the first row of a program's table in layer 3 (R21) | invariant | RFC 21 §11.5 (a status names its layer) | T3.4 |
| R16 | The fault is `NFS3ERR_SERVERFAULT` in NFSv3's table, `NFS4ERR_SERVERFAULT` in NFSv4's, and `SYSTEM_ERR` in the stages' table and in MOUNT's, NLM's and NSM's, wherever each table lives | MUST | RFC 21 §11.5 (the fault status) | T3.4 |
| R17 | `ErrNotSupported` is `PROC_UNAVAIL` and `ErrDecode` `GARBAGE_ARGS` in every program's table, wherever each table lives | MUST | RFC 21 §11.5 (`core`'s own refusals) | T3.4 |
| R18 | `ErrNoFH` is `NFS4ERR_NOFILEHANDLE` in the NFSv4 members' table | MUST | RFC 21 §11.5 (`core`'s own refusals) | T3.4 |
| R19 | `ErrMoved` is `NFS4ERR_MOVED` for the NFSv4 operations that use the current filehandle, in a row naming them in `Ops`; `ErrDraining`, and `ErrMoved` for any other NFSv4 operation and in NFSv3's, MOUNT's and NLM's tables, send no reply, in every NFSv3-family table: NSM's too, which RFC 21 §11.5 does not name but which has no move signal either (§9). This epic writes the rows; E10 runs the drain against Linux's compounds | MUST | RFC 21 §11.5 (`core`'s own refusals), §7.4 | T3.4 |
| R20 | `ErrNotLast`, `ErrTooManyPending` and `ErrCancelled`, which never reach NFS, map to each table's fault | MUST | RFC 21 §11.5 (what runs while draining) | T3.4 |
| R21 | `ErrWrongSecurity` over NFSv3 and its auxiliary programs rejects the RPC with the `auth_stat` `AUTH_TOOWEAK` | MUST | RFC 21 §10, §11.1 (export flavour policy), §11.5 (`ErrWrongSecurity`) | T3.4 |
| R22 | `ErrLogonFailure`, never met by an operation, is the fault in each table: `NFS4ERR_SERVERFAULT`, `NFS3ERR_SERVERFAULT`, and `SYSTEM_ERR` in NLM's, MOUNT's and NSM's, each table's fault as R16 gives it (§11.5's row names NFSv3's and NLM's) | MUST | RFC 21 §11.5 (`ErrLogonFailure`, the fault status); RFC 20 §4.5 | T3.4 |

**The duplicate-request cache**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R23 | A gateway node keeps a duplicate-request cache for NFSv3 and NFSv4.0 in NFS's `Replay` stage, a bounded set of replies in the node's memory keyed by (client address, XID, procedure, checksum of the arguments), and answers a retransmission the reply its first send was given instead of running it again. A retransmission that arrives while its first send still runs, before its reply is stored, is answered with no reply, an NFSv4.0 `COMPOUND`'s by closing the connection, and the client's next retransmission finds the stored reply; `ReplayCache.Drop` clears the in-progress mark of a looked-up call that ended with nothing stored (D5, Q6, settled (a), RFC 20 §4.7 in #6239) | MUST | RFC 21 §11.2; RFC 20 §4.7 (the Replay row) | T3.3 |
| R24 | The key never names the connection: a retransmission on another connection from the same address is answered from the cache | MUST | RFC 21 §11.2 | T3.3 |
| R25 | The cache is not durable and the service's dedup is not widened: a retransmission after its entry was evicted, or after a restart, runs again | invariant | RFC 21 §11.2 | T3.3 |
| R26 | `Lookup` returns a fresh copy of the cached reply charged to a reply reservation of its size that waits under the request's context; `Store` keeps its own clear copy, taken before `Wrap`, of a cacheable row's reply only, and of a `COMPOUND` only when a member that ran has a cacheable row (D5, Q5). A call ran when its handler returned no error or one its table maps to a status other than the fault or a delay: a reply answering `ErrDelay` (`NFS3ERR_JUKEBOX`, `NFS4ERR_DELAY`), the fault (`NFS3ERR_SERVERFAULT`, `NFS4ERR_SERVERFAULT`) or a refusal of `core`'s before the call (`GARBAGE_ARGS`) is never stored, so its retransmission runs. `core` applies both conditions and calls `Store` only where a `Cacheable` row ran (RFC 20 §4.7); a later minor version's `COMPOUND` whose `SEQUENCE` ran reaches E8's slot cache through `SEQUENCE`'s `Cacheable` row. MOUNT, NLM and NSM have no cache, and an NFSv4.1 or later `COMPOUND` is not this cache's | MUST | RFC 20 §4.7 (`ReplayCache`, the Replay row); RFC 21 §11.2 (a retransmitted `REMOVE` or `CREATE`) | T3.3 |
| R27 | A hit is counted by `core` as `adapter_replay_hits_total{protocol="nfs3"}`, as `core` counts every replay hit; RFC 21 §11.7's row names a session's slot, and this cache's hits are counted the same way | MUST | RFC 21 §11.7; RFC 20 §10.1 | T3.3 |
| R46 | Any cache keyed on identity carries every field the `Identity` has: the key holds the credential's flavour and, for `AUTH_SYS`, its uid, gid and groups, beside the address; a call of any other flavour is neither looked up nor stored | MUST | RFC 20 §4.4 | T3.3 |
| R42 | A call `Route` would refuse for its credential is never answered from the cache: its RPC version, flavour, `AUTH_SYS` body and verifier are judged as `Route` judges them before the cache is read, and a refusal is a miss, answered as its first send would be; a refused call is never stored. Its program and version are not checked against the served set there: the key holds both, so only a reply stored before a `Reconfigure` narrowed the served range can answer a call of a version no longer served, until it is evicted (D5) | invariant | RFC 21 §11.1 (where they are judged), §11.2, §12 (N26) | T3.3 |

**`NULL` and NFS over TLS**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R28 | `NULL` is answered with no service call in every program served: NFS v3 and v4, MOUNT v3, NLM v4, NSM v1 | MUST | RFC 21 Appendix D (`NULL`), §2.1 | T3.4 |
| R29 | A row added to a table without a golden vector fails its suite | MUST | RFC 20 §5.4 | T3.4 |
| R30 | NFS over TLS (RFC 9289) is served: a `NULL` with the `AUTH_TLS` flavour is answered, and the same TCP connection is upgraded to TLS before any other request | MUST | RFC 21 §2.2 (NFS over TLS); RFC 20 §5.5 | T3.5, T3.6 |
| R31 | With `mode: opportunistic` a client that does not probe is served in plaintext; with `mode: require` any call before the upgrade but the probe is refused and the connection closed with no reply, except an `AUTH_TLS` call on another procedure, which is answered `MSG_DENIED` with `AUTH_ERROR` and `AUTH_BADCRED` first, then closed (D8, blocked by #7088; until then it is closed with no reply); with `mode: off` nothing is upgraded | MUST | RFC 21 §2.2; RFC 20 §5.5 (the settings table); RFC 9289 §4.1 | T3.6 |
| R32 | `Conn` offers the upgrade once, to the stage that asked; after it the reader and writer read and write through TLS, and the framer and every stage above are unchanged; `StartTLS` changes no existing signature | MUST | RFC 20 §5.5 | T3.5 |
| R33 | TLS 1.3 is the floor, fixed | bound | RFC 20 §5.5; RFC 13 Appendix B | T3.6 |
| R34 | `cert_file` and `key_file` are re-read when they change, and handshakes begun afterwards use the new pair while an upgraded connection keeps its session; `client_ca` applies to handshakes begun afterwards; `mode` to connections accepted afterwards | MUST | RFC 20 §5.5 (the settings table); RFC 13 Appendix B | T3.6 |
| R35 | Certificates are loaded and reloaded by the shared `tlsconfig` code; the adapter adds none | MUST | RFC 20 §5.5 | T3.6 |
| R36 | `Validate` reads no file, and accepts `opportunistic` and `require` with a certificate and key, and refuses `mode: off` with `cert_file`, `key_file` or `client_ca` set; an unloadable certificate fails at configured or is refused by `Reconfigure`, never at the first handshake | MUST | RFC 20 §3.6, §5.5 (the settings table); RFC 13 Appendix B | T3.6 |
| R37 | RFC 20 §7.5's TLS row, in process: after the probe no RPC is readable on the connection; under `require` a plaintext client fails; a replaced certificate is presented to a new connection while the first stays up | test row | RFC 20 §7.5 (§5.5 TLS) | T3.6 |
| R43 | A reply given over TLS is never sent in the clear: under `require` a call before the upgrade other than the probe is closed before the duplicate-request cache is read or filled; the `AUTH_TLS` denial of D8 (blocked by #7088) is answered before `Replay.Lookup`, so the cache is neither read nor filled for it; and a reply stored from an upgraded connection answers a retransmission only on an upgraded connection | MUST | RFC 21 §2.2 (NFS over TLS), §11.2; RFC 20 §5.5 | T3.3, T3.6 |
| R44 | The connection is upgraded only after a probe `Route` admitted and its row answered with success; a probe refused, answered from an error table or answered with no reply starts no handshake, and the connection reads on in plaintext | MUST | RFC 21 §2.2 (NFS over TLS); RFC 20 §5.5; RFC 9289 §4.1 | T3.5, T3.6 |
| R45 | A `client_ca` file replaced at its path applies to handshakes begun afterwards, as the certificate pair does | MUST | RFC 20 §5.5 (the settings table); RFC 13 Appendix B | T3.6 |
| R47 | The probe upgrades only a connection on which it is the first record read: a probe after any other record, a call answered or in flight, a record that does not decode or one that is not a call, is `AUTH_BADCRED` and starts no handshake, so no reply to an earlier call goes out during or after the upgrade; under `require` such a record closes the connection with no reply instead (D7, D8) | MUST | RFC 21 §2.2 (NFS over TLS: "before any other request") | T3.6 |
| R49 | Bytes read past the probe's record before the upgrade are never parsed as RPC: they are the TLS handshake's first input, so a plaintext call among them, pipelined by the client or appended by a party in the path, fails the handshake, closes the connection and runs nothing, and nothing is stored for it | MUST | RFC 21 §2.2 (NFS over TLS: the same connection upgraded before any other request); RFC 20 §5.5; RFC 9289 §4.1 | T3.5, T3.6 |

**Transport, decoding and vectors**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R38 | Every NFS program is served over TCP; no listener this epic adds reads UDP. Already enforced by the scaffold's test that Start binds one TCP port for every program, which T3.6 runs with TLS on | MUST | RFC 21 §2.2, §12 (N1) | T3.6 |
| R39 | Nothing the adapter cannot decode is acted on: a call refused at decode or route reaches no service call | invariant | RFC 21 §12 (N26) | T3.2 |
| R40 | Golden vectors per table: credentials (§11.1) to their `Identity`, retry identities (§11.2) to the key's fields each gives, and each §11.5 row this epic adds | test row | RFC 21 §11.6 (§11.1–§11.5 golden vectors *(1 node)*) | T3.1, T3.3, T3.4 |
| R41 | Scripts drive the protocol through a scripted client that sends exactly what it is told | MUST | RFC 20 §8.2 | T3.2 |

Not obligations of this epic: RFC 21 §11.1's rows for `RPCSEC_GSS` and §10 (E13), the credential's
group and root's resolution (E7), §11.2's request ID from the retry identity, `vfs.WithRequestID`,
which the RFC 21 implementation plan's deferral ledger gives the cluster stage, and §11.2's NFSv4.1
row (E8); RFC 20 §4.4's `gss` package, but for D1's reading of it (Q1).

## 4. Decisions this epic takes

- **D1. The router builds the caller, in `nfs/protocol`.** RFC 20 §4.4 has the `Router` build
  `r.Call`, and its §11 question 7 notes that `Security` is nil for `AUTH_SYS`: nothing here verifies
  a message, so this epic adds no `Security` stage, and `Route` builds the `Identity` from the
  credential `checkAuth` already decodes, which `checkAuth` now returns rather than drops, through one
  pure, unexported function in `protocol/auth.go`. RFC 20 §4.4's pieces table gives "`Identity` from
  an `AUTH_SYS` or `AUTH_NONE` credential" to the "NFS adapter, `nfs/protocol`: a pure function the
  RPC `Router` stage calls", and `gss.Identity` builds from a context only, so this epic waits for
  no part of S6c: settled (a), RFC 20 §4.4 in #6239 (Q1). Prior art: knfsd's `svcauth_unix` sets the
  request's credential in the RPC layer before dispatch (from memory). No marker: it is the RFC's
  text.
- **D2. `Call.Caps` by program and procedure, the protocol a context label.** `Route` states one
  of RFC 17 §3.0's profiles on each call, through `callCaps(prog, proc uint32) vfs.Caps` (R48):
  `NFSv3Caps` for NFS v3 and MOUNT's other procedures, `MountCaps` for `MNT` and `EXPORT`, which
  reach the service as `Root` and `ListShares` (RFC 17 §4.9's step 2), `NFSv4Caps` for NFS v4 and
  `NLMCaps` for NLM and NSM. A whole profile, never a bit alone: privilege fails closed, so NFS's root
  keeps its privilege only through `PrivilegeOnEveryCall`, which every one of them sets. The protocol
  is a label on the call's context, `vfs.WithProtocol`, which `core` sets where it builds that
  context, as it sets `vfs.WithHold`, from `core.Request.Protocol`, a field the Router (NFS's
  `Route`) sets from `callProtocol(prog uint32) vfs.Protocol`: `ProtocolNFSv3` for NFS v3 and MOUNT, `ProtocolNLM` for
  NLM and NSM, both labelled `nfs3`, and `ProtocolNFSv4`. The field is `core`'s, so RFC 20 §4.7 gets
  it since #6616 (Q2), after #6239, which carried `Conn.Remote` but not `Request.Protocol`. `pkg/vfs` gets the three constants as aliases of `entity`'s, as it already
  aliases identity's enumerations, since an adapter imports `pkg/vfs` alone; `vfs.Caps` and its
  profiles are #5734's, which T3.1 waits for. Prior art: none found. A `decision:` marker at
  `callCaps`, naming RFC 17 §4.9's ceiling: admission fails open for a call that states `HostCall`
  by mistake, so the profile is chosen by the program and procedure only, and T3.1's table test
  holds every program and procedure to its profile.
- **D3. The source address comes from `core.Conn.Remote`.** `Conn` keeps the client's address,
  already without its port and unmapped, but exports none, and the router has no other way to it.
  `Remote() netip.Addr` returns it, added first to RFC 20 §4.7 by a pull request to the RFC (rule
  11): settled (a), RFC 20 §4.7 in #6239 (Q2). Prior art: knfsd's `rq_addr` (from memory). No marker: it is
  the RFC's text once amended.
- **D4. One allocation per call, the groups included.** `Claims.GIDs` is a slice, so `Route` points
  it into a `[16]uint32` held in the request's own allocation, beside E1's state, rather than
  allocating it. A `decision:` marker at the struct, overturned if `core` ever releases a request
  while a service call still reads its `Identity`.
- **D5. The duplicate-request cache's shape.** One cache per adapter, built by `protocol.New` and
  shared by every connection, so a retransmission on a new connection finds its entry (R24): one
  mutex over a map and a `container/list` least-recently-used list bounded at 64 MiB, each entry
  counted at its reply's size plus its key and bookkeeping, so the worst case holds 8192 replies of
  8 KiB and a write-heavy mix of small replies holds far more (Q5's turnover, measured in T3.3), each
  reply at most 8 KiB, the size RFC 21 §3.1 caches per slot; a reply over it is not stored and its
  retransmission runs again. The key is the client address, the XID and a 64-bit `hash/maphash` of the
  program, version, procedure, the arguments' length and their first 256 bytes, with the credential's
  flavour and, for `AUTH_SYS`, its uid, gid and groups, every field the `Identity` has (R46), so one
  caller's reply never answers another's call that shares an XID, while
  a retransmission whose `AUTH_SYS` stamp or machine name changed still hits, since RFC 18 §3.2
  ignores both; the key also holds whether the connection has upgraded to TLS, so a reply given over
  TLS never answers a plaintext retransmission (R43). `core` reads the cache before `Route`, so
  `Lookup` first judges the header with the function `Route` judges it with, the RPC version, the
  flavour, the `AUTH_SYS` body against RFC 5531's limits and the verifier, and a refusal is a miss
  (the program and version are left to the key, R42's ceiling, under a `decision:` marker overturned
  if a `Reconfigure` that narrows the range must withdraw stored replies at once):
  `Route` then refuses the retransmission as it refused, or would have refused, the first send
  (R42). Keying on those fields instead would still answer a call whose credential `Route` refuses
  once its first send had been admitted under another. The key is thus built in `Lookup`, from the
  header and the credential `wire.DecodeAuthSys` decodes strictly there, and a credential that fails
  it is never looked up. Hashing a bounded prefix keeps a 1 MiB `WRITE` from being read whole on
  every call, misses included: two calls from one address with one XID, procedure, length and first
  256 bytes are taken as one, which a client reusing an XID inside the cache's lifetime alone could
  meet. Only `AUTH_NONE` and `AUTH_SYS` calls, NFS v3 calls and NFSv4 `COMPOUND`s of minor version 0 are looked up or stored,
  and `Store` skips a later minor version, which E8's slots take. The `COMPOUND` row is not marked
  `Cacheable`: `core`'s compound runner stores a `COMPOUND`'s reply when a member that ran has a
  `Cacheable` row, one condition in `compound.go`: settled (a), RFC 20 §4.7 in #6239 (Q5), so GETATTRs, LOOKUPs
  and small READs do not turn the cache over and evict the `CREATE` and `REMOVE` replies the
  cache exists for (RFC 21 §11.2). A call counts as run, for a single call and for a `COMPOUND`'s
  member, when its handler returned no error or one its table maps to a status other than the fault
  or a delay:
  `core` stores no reply answering `ErrDelay`, the fault or its own refusal before the call
  (`ErrDecode`), at `pipeline.go`'s `Store` and in `compound.go`, RFC 20 §4.7's `stored(op, inv,
  err, st)`, so a delay or a fault is not replayed to a retransmission of a call that did not run,
  and a `COMPOUND` whose `CREATE` ran before a later member's delay is still stored. `core` decides:
  it calls `Store(h, reply)` only where a `Cacheable` row ran, and `Drop(h)` otherwise (RFC 20
  §4.7). The rule is the same for every minor version: a 4.1 `COMPOUND` reaches E8's slot through
  `SEQUENCE`'s `Cacheable` row, so every one whose `SEQUENCE` ran is handed to `Store`, a
  GETATTR-only one and one whose later member answered a delay included, and the slot keeps it as
  RFC 21 §3.1 says. That reaches
  `testproto`'s cacheable `Create` row and its compounds too, which the `core` change's own tests
  cover. `core`'s `ReplayCache` sees only the header, so `NewConn` hands every connection a
  wrapper of the one shared cache holding its `*Conn`, which gives the address (`Conn.Remote`) and the
  TLS state, and `Lookup` and `Store` build the key with one function. `Lookup` returns a miss at
  once, before any decode or hash, for an NFS v3 procedure whose row is not `Cacheable`, so `READ`
  and `GETATTR` pay neither the hash nor the lock; a `COMPOUND`'s members are not known there, so
  every NFSv4.0 `COMPOUND` is looked up. `Lookup` charges its copy to the reply pool of `Deps.Budgets`, which `nfs.New` hands
  `protocol.New`; when the reservation cannot be had it returns `ErrDelay`, which the stages' table
  answers with no reply, a row this epic adds to `newErrors`, so an NFSv3 client retransmits rather
  than meeting `SYSTEM_ERR` for a call that already ran. An NFSv4.0 client resends only on a new
  connection, and RFC 7530 §3.1.1 forbids the server to drop a request silently on TCP, so for a
  `COMPOUND` `Lookup` closes the connection through its wrapper's `*Conn` instead: the client
  reconnects and resends at once, and the resend finds the stored reply once the pool frees. The
  no-reply row maps every `ErrDelay` raised before `Route` (`core/protocol.go`), so E8's and E13's
  later ones inherit it; a `decision:` marker at the row names that, and that an NFSv4 refusal
  before `Route` needing the same must close the connection as `Lookup` does. Prior art: knfsd's DRC keys on address, XID, procedure, program, version and a
  checksum of the arguments' first 256 bytes, and drops a retransmission still in progress (from
  memory). A `ponytail:` marker on the one lock: shard by key when T3.3's mutex profile or a later one
  shows contention. A retransmission in progress is dropped as knfsd drops it: `Lookup` marks a call
  whose NFSv3 row is `Cacheable`, and every NFSv4.0 `COMPOUND`, in progress, `Store` completes the
  entry, and `ReplayCache.Drop`, which `core` calls when a looked-up call ends with nothing stored
  (refused at `Route` or before its handler, no reply, a reply `Store` is not handed, a call the
  connection's close ended itself), clears the mark (RFC 20 §4.7). A retransmission that finds the mark is answered with no
  reply, through a protocol error the stages' table (`newErrors`) maps to none, since `Lookup` runs
  before `Route` and `core` maps its error with `Stages.Errors`; for an NFSv4.0 `COMPOUND` `Lookup`
  closes the connection instead, as it does for `ErrDelay`. The client's next retransmission finds
  the stored reply (R23): settled (a), RFC 20 §4.7 in #6239 (Q6). The bounds stay uncharged under
  `core`'s own `ponytail:` on `ReplayCache.Store`.
- **D6. `NULL` moves each table into its `ops` package.** `nfs.go`'s `decision:` keeps each table
  there until its first row: `NULL` is that row for NFSv3, MOUNT, NLM and NSM, so `ops/v3`,
  `ops/mount`, `ops/nlm` and `ops/nsm` each arrive with `table.go` and `null.go`, one procedure per
  file as RFC 21 §11 lays them out, and `ops/v4` gets `null.go`. Their `Table()` takes no `Handlers`
  until a row calls the service (E4, E11), a change to one caller, `nfs.go`. The rows every
  NFSv3-family table shares, the fault, the two refusals and T3.4's, come from one exported helper,
  `protocol.ErrorTable`, which `nfs.go`'s `errorTable` becomes. Prior art: RFC 20 §2.5's layout.
- **D7. Where the upgrade is asked for.** RFC 20 §5.5 has the header stage call `StartTLS` "after
  the reply is sent", but by then `core`'s reader may already be reading the client's TLS
  `ClientHello` as a record mark. So the header stage asks in `Decode`, on the reader, for a `NULL`
  under `AUTH_TLS` that is the first call the connection has read, on a connection whose mode is not
  off; a probe after any other call, answered or still in flight, is `AUTH_BADCRED` like a flavour
  not served, since replies to calls read before it could otherwise go out in plaintext during the
  handshake or over TLS to a client that never asked (R47, RFC 21 §2.2's "before any other
  request"); and `core`'s
  reader reads no further record until that call has ended. Bytes the reader already holds past the
  probe's record, which one `fill` of up to 4 KiB reads with it, are never cut as records once the
  upgrade starts: they are the first bytes `crypto/tls` reads, through a `net.Conn` that returns them
  before the socket's, so a client that sent its `ClientHello` without waiting for the reply still
  upgrades, while a plaintext call pipelined behind the probe, or appended by a party in the path,
  fails the handshake and closes the connection, running nothing (R49): the STARTTLS
  command-injection class, CVE-2011-0411 (from memory). With no upgrade they are read on as
  plaintext records, as any other. The probe is the first record the connection read, whatever the
  records before it were (R47). `core` performs the upgrade after the
  call's reply is sent, on the same socket under the handshake deadline, which the probe leaves
  running: `Route` calls `Conn.Established()` for the first routed call, and that would stop the
  deadline before a `ClientHello` is read, so `Route` skips it for a probe that asked for the
  upgrade and `core` calls it once `Handshake` returns, only when `Route` admitted
  the call and its row answered with success; a probe `Route` refuses, one answered from an error
  table, and one that ends with no reply (a drain row) withdraw the request, the reader reads on in
  plaintext, and no handshake starts (R44). The request is a request until then: `Decode` has judged
  nothing but the header's shape. This changes when
  `StartTLS` is called, so RFC 20 §5.5's sentence is amended with `Remote` (Q2, merged in #6239). The reply's verifier
  is `AUTH_NONE` with the body `STARTTLS` (RFC 9289 §4.1), which the probe's `Encode`
  writes itself after `wire.AppendAccepted`'s header, leaving that function's callers as they are.
  `AUTH_TLS` on any other procedure, under `mode: off`, or after the upgrade stays `AUTH_BADCRED`, as
  every flavour not served is, except under `require` before the upgrade, where D8 applies: the
  close, and for `AUTH_TLS` on a procedure other than `NULL` the denial before it, which waits on
  the code of #7088. Prior art: RFC 9289; knfsd hands the socket to a user-space handshake
  daemon before reading on (from memory). A `decision:` marker at `StartTLS`, overturned if `core`
  ever reads ahead of a record's reply on another path.
- **D8. `require` refuses with a close; an `AUTH_TLS` call on another procedure is denied first.**
  RFC 21 §2.2 refuses a call under `require` before the upgrade and closes the connection. The check
  runs in the header stage's `Decode`, the first stage a call meets, so such a call reaches neither
  the duplicate-request cache's `Lookup` nor its `Store`, nor `Route` (R43). Three cases:
  - A plaintext call that does not use `AUTH_TLS` is closed with no reply. RFC 9289 §4.1 is silent
    on it, so local policy decides.
  - A misplaced probe, a plaintext `NULL` under `AUTH_TLS` that is not the first record read, is closed
    with no reply. RFC 9289 §4.1 is silent on it too, so local policy decides.
  - An `AUTH_TLS` call on a procedure other than `NULL` is answered `MSG_DENIED` with `AUTH_ERROR` and
    `AUTH_BADCRED`, then the connection closes. RFC 9289 §4.1 requires the denial: "If an RPC
    client uses the AUTH_TLS authentication flavor on any procedure other than the NULL
    procedure, or an RPC client sends an RPC AUTH_TLS probe within an existing (D)TLS session, the RPC
    server MUST reject that RPC Call by returning a reply_stat of MSG_DENIED with a reject_stat of
    AUTH_ERROR and an auth_stat of AUTH_BADCRED." The sentence has no condition on server policy, so
    the mode does not change it. The denial is answered before `Replay.Lookup`, so the cache is
    neither read nor filled for it (R43). `Decode` returns the header with a typed error that a row
    setting `CloseAfter` names, so `core` sends the denial and then closes (RFC 20 §4.7). The `core`
    code and this row come with #7088; until both land, such a call is closed with no reply.
  For the first two cases `Decode` returns no header, so `core` closes and answers nothing
  (RFC 20 §4.7).
  Prior art: RFC 9289 §4.1, which requires the denial and says nothing of the other two cases. A
  `decision:` marker at the first two cases, overturned if a supported client or RFC 9289 is shown to
  need a reply on them.
- **D9. How the certificates reach `New` and `Reconfigure`.** RFC 20 §3.6 leaves to RFC 21, with
  its `NULL` handler, how `Reconfigure`, which reads only `Common`, reaches the certificate files.
  `nfs.go` holds one `tls.Config` per distinct `settings.TLS` value, each from
  `tlsconfig.ServerConfig` with `MinVersion` 1.3, which already re-reads a rotated pair through its
  `CertReloader` and requires and verifies a client certificate where `client_ca` is set, plus
  `NextProtos` `sunrpc`, as RFC 9289 asks (from memory); each connection takes the one its settings
  snapshot names. `ServerConfig` reads `client_ca` once, so `tlsconfig` gains a CA reloader beside
  `CertReloader`, reached through `GetConfigForClient`, which returns a clone of the base
  configuration, `MinVersion` 1.3 and `NextProtos` kept, with the current pool. Both reloaders
  re-read a file whenever its modification time differs from the one loaded, earlier or later, so a
  replacement copied with `cp -p` and an older timestamp still loads: a CA replaced at its path applies
  to handshakes begun afterwards (R45). A file deleted from its path keeps the last good pool or pair,
  logged at `Error` once, as a file that does not parse is. A replacement that does not load keeps the last good pool, is reparsed at most once a second
  like the pair below, and is logged at `Error` once per modification time, under a `decision:` marker naming the ceiling: a CA withdrawn by a file that
  does not parse is still trusted until a loadable one lands, overturned if an operator needs a
  withdrawal to refuse every handshake at once. `CertReloader.GetCertificate` today drops its reload
  error and, since the recorded modification time advances only on success, parses a broken pair
  again on every handshake; it gets the same treatment, the failure logged at `Error` and the last good pair served, but
  a failure does not record the modification time: a truncated file read mid-copy and the finished
  file can share one timestamp tick, so recording it would never load the finished pair. Instead a
  failing pair, and a failing CA, are parsed at most once a second (an injected clock), and the
  `Error` line is logged once per modification time. `tlsconfig` is shared with the control plane's
  API listener (`api/server.go`), so the reloaders' changes reach it too, which T3.6's pull request
  names and whose tests run with it. Under `opportunistic`, `client_ca` authenticates only the connections that upgrade, since a
  client that does not probe is served in plaintext; a `decision:` marker at the mode's check says
  so, overturned if an operator needs `client_ca` to imply `require`. `New` loads its settings' before it returns, and the adapter `New` returns wraps
  `core.Server`'s `Reconfigure`: it loads the next settings' first, refuses the call if they do not
  load, then calls `core`'s, and drops the configurations no setting names after it. **Answered** (Q3,
  option (a), Victor's decision), with RFC 21 §2.2's sentence that states it. Prior art: the control plane's
  listener over `tlsconfig`. A `decision:` marker at the wrapper, overturned if `core` gains a hook
  `Reconfigure` calls before it applies a snapshot.
- **D10. Which operations `ErrMoved` answers `NFS4ERR_MOVED`.** RFC 21 §11.5 names "the NFSv4
  operations that use the current filehandle"; the row's `Ops` is every operation code RFC 8881 and
  RFC 7530 have read the current filehandle, written as a list in `ops/v4`'s `errors.go`, whether or
  not its row has landed, so no later epic edits the drain row. Prior art: knfsd answers
  `NFS4ERR_MOVED` from the filehandle check of each such operation (from memory). A `decision:`
  marker at the list.
- **D11. The call encoder and reply decoder start in the scripted client.** Their only consumer in
  this epic is `nfsclient`; the server's own outbound calls, the back channel's `CB_COMPOUND` (E10's T10.1)
  moves them into `wire/call.go` when it first sends one, and NLM's callbacks (E11's T11.2) only use them, with the fuzz target a
  decoder of a peer's bytes then needs. Exporting them from `wire` now would export for a later
  epic (rule 11). Prior art: `testproto`'s client, which keeps its codec to itself. No marker.

## 5. Target tree

```text
internal/adapter/core/
  conn.go                        T3.1  Remote; T3.5  StartTLS
  dispatch.go, middleware.go     T3.1  Request.Protocol, set on the call's context with vfs.WithProtocol
  reader.go, writer.go           T3.5  the reader's wait for the probe's reply, the handoff to TLS
  conn_tls_test.go               T3.5  StartTLS on testproto over loopback
  testdata/surface/core.golden   T3.1, T3.5
internal/adapter/adaptertest/testproto/
  stages.go, client.go           T3.5  a message that asks for the upgrade; the client's TLS handshake
pkg/vfs/types.go                 T3.1  ProtocolNFSv3, ProtocolNFSv4, ProtocolNLM
pkg/adapter/settings/settings.go T3.6  Validate accepts opportunistic and require
pkg/adapter/nfs/nfs.go           T3.6  New's comment
internal/adapter/nfs/
  nfs.go                         T3.3  the reply pool to protocol.New; T3.4  tables from ops/; T3.6  TLS configurations, Reconfigure
  nfs_test.go                    T3.2, T3.3, T3.4, T3.6  loopback cases
  protocol/
    auth.go                      T3.1  the credential's Identity, Caps by program and procedure, the protocol by program
    stages.go                    T3.1  checkAuth returns the credential, Route builds r.Call; T3.6  the probe in Decode, Route and Encode
    errors.go                    T3.4  ErrorTable and its shared rows
    replay.go                    T3.3  the Replay stage and its duplicate-request cache
  wire/
    const.go                     T3.4  AuthTooWeak, NFS4ErrNoFileHandle, NFS4ErrMoved; T3.6  AuthTLS
    fuzz_test.go                 T3.1  FuzzAuthSys
    testdata/golden/             T3.1, T3.3, T3.4, T3.6  rfc-*.hex: credentials, NULL calls and replies, the probe, each new row
  ops/
    v3/, mount/, nlm/, nsm/      T3.4  table.go, null.go, a test each
    v4/null.go                   T3.4
    v4/errors.go                 T3.4  ErrNoFH, ErrMoved's list, ErrDraining, ErrLogonFailure and the rest
internal/adapter/adaptertest/nfsclient/
  client.go, client_test.go      T3.2  the scripted client; T3.6  StartTLS
```

## 6. Subtasks

### T3.1 The credential as `Identity` and `r.Call`

**Subtask T3.1 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** S2; #5734, which adds `vfs.Caps` and its profiles.
- **Covers:** R1, R2, R3, R4, R5, R6, R7, R10, R12, R40 (credentials), R48.
- **Deliverables:**
  - The `Identity`'s source address is `Identity.Client`, the field client rules already read.
  - `core`: `func (c *Conn) Remote() netip.Addr`, the client's address as it reached this node,
    without its port and unmapped (D3, Q2), with `core.golden` updated. Consumed by `Route` here and
    T3.3's key.
  - `pkg/vfs`: `ProtocolNFSv3`, `ProtocolNFSv4`, `ProtocolNLM`, aliases of `entity`'s (D2), the
    label `Route` returns. `core`: `Request.Protocol`, which `core` sets on the call's context with
    `vfs.WithProtocol`, with `core.golden` updated. Consumed by `Route` and by the access event and
    `vfs_op_seconds`, which read the label.
  - `protocol/auth.go`: the unexported `identity(flavour uint32, sys *wire.AuthSysParms, addr
    netip.Addr) (vfs.Identity, error)`, its error the named refusal `Route` answers `AUTH_BADCRED`,
    `callCaps(prog, proc uint32) vfs.Caps` and `callProtocol(prog uint32) vfs.Protocol` (D2, R48),
    `callCaps`'s `HostCall` consumed by E4's T4.1, which lowers the minimums on it; `checkAuth` returning the credential it decoded;
    `Route` building `r.Call` from them in the one allocation (D4). Consumed by every handler from E4
    on, by E7's T7.1, which resolves the `Claimed` `Identity` it builds, and by E13, which adds the
    `RPCSEC_GSS` arm.
  - `wire/fuzz_test.go`: `FuzzAuthSys` against a second decoder written in the test from RFC 5531
    Appendix A.
  - Golden files of credentials and the `Identity` each gives (§11.6's credentials table).
- **Acceptance criteria:**
  - Each credential of the golden table gives its golden `Identity`; machine name and stamp change
    nothing; uid 0 stays a claim of 0.
  - Every flavour and every body, generated, gives an `Identity` or the named refusal, never both
    and never neither.
  - `Route` still allocates once per call, with 16 groups.
  - Every program and procedure RFC 21 Appendix D lists states the profile RFC 17 §3.0 gives it,
    and its call's context the label `nfs3` or `nfs4`.
- **Tests:** over loopback through `core`, with the scaffold's raw call helpers in `nfs_test.go`, on
  `memory.New` behind a test table whose one row records the `r.Call` its handler receives (the
  layer that consumes it): `AUTH_SYS` from uid 1000 with three groups gives `Claimed`, the claims and
  `127.0.0.1` (catches a claim dropped between `Route` and the handler, R1, R2, R5), and
  `vfs.ProtocolFrom` of the handler's context `nfs3` for NFS v3, MOUNT, NLM and NSM and `nfs4` for a
  `COMPOUND`'s member (catches a protocol by connection, or a label never set, R6), and `NLMCaps` for
  an NLM `TEST` and an NSM `SM_NOTIFY`, `MountCaps` for a MOUNT `MNT` and `EXPORT`, `NFSv3Caps` for
  MOUNT's `UMNT` and an NFS v3 `GETATTR`, `NFSv4Caps` for an NFSv4 `COMPOUND`'s member (catches a
  profile chosen by program alone, `HostCall` on NFS, or a profile without `PrivilegeOnEveryCall`,
  R48); at `callCaps`, a table over every program and procedure RFC 21 Appendix D lists, each
  against RFC 17 §3.0's profile (catches a procedure added later with a profile by default, R48); at `identity`, the golden table
  (catches a field mapped differently, R1, R3, R40) and a property test over flavours and bodies
  that each gives an `Identity` with no error or an error with a zero `Identity` (catches a default
  for an unknown flavour, R4); uid 0 kept as 0 (catches a root squash in the adapter, R7);
  `TestHeaderStageAllocs` with 16 groups (catches a second allocation, D4); `FuzzAuthSys` (R10). R12
  is held by `identity`'s signature. No test double: the recording row is the handler under test's
  own.
- **Rules:** rule 9's `decision:` markers for D2 and D4; rule 11's exports above; rule 13: the
  adapter states a profile from what its program does, and the service decides what it lowers.

### T3.2 The scripted client

**Subtask T3.2 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** S2.
- **Covers:** R8, R9, R11, R13, R14, R39, R41.
- **Deliverables:** `adaptertest/nfsclient`, with its call encoder and reply decoder unexported in
  it (D11):
  ```go
  type Client struct{ /* one TCP connection, its next XID */ }
  type Auth struct {
      Flavour uint32
      Body    []byte
  }
  type Call struct {
      XID              *uint32 // nil: the client's next; set to send any XID, 0 included
      Prog, Vers, Proc uint32
      Cred, Verf       Auth
      Args             []byte
  }
  type Reply struct {
      XID       uint32
      Denied    bool   // MSG_DENIED
      Stat      uint32 // the accept state, or the reject state's auth_stat or RPC_MISMATCH
      Verf      Auth   // an accepted reply's verifier
      Low, High uint32 // PROG_MISMATCH's or RPC_MISMATCH's range
      Body      []byte // an accepted success's results
  }
  func Dial(ctx context.Context, addr netip.AddrPort) (*Client, error)
  func DialFrom(ctx context.Context, from netip.Addr, addr netip.AddrPort) (*Client, error) // binds the source address
  func (c *Client) Do(ctx context.Context, call Call) (Reply, error) // send one call, read its reply
  func (c *Client) Send(rec []byte) error                           // one record, framed, as given
  func (c *Client) Write(b []byte) error                            // bytes as given, record marks included

  func (c *Client) Read(ctx context.Context) ([]byte, error)        // the next record's body; io.EOF once closed
  func (c *Client) Close() error
  func AuthSys(uid, gid uint32, gids ...uint32) Auth
  ```
  T3.6 adds `StartTLS`. A call's `Args` and a reply's `Body` are bytes, which each epic's tests
  encode and decode with that epic's generated structs. Consumed by T3.3 (`DialFrom`'s second
  address), every loopback row of E3 to E13 (E4's T4.7 and T4.10, E5's T5.9, E6's T6.5 among them),
  E7's T7.6 (`DialFrom` from `127.0.0.1`, `127.0.0.2` and `127.0.0.3`), E14's scripts and E16's
  benchmarks.
- **Acceptance criteria:**
  - `Do` writes the bytes of the hand-written golden calls for the same fields, and reads every
    reply golden file to its fields.
  - Over loopback through `core` on `memory.New`, with a test table whose one row makes one mutating
    call: §13's five refused credentials, each sent to that row, answered `AUTH_BADCRED` (R9); a call
    of RPC version 3 `RPC_MISMATCH` 2..2, a credential of 401 bytes `GARBAGE_ARGS`, an `AUTH_SYS`
    verifier `AUTH_BADVERF`, NFS v2 `PROG_MISMATCH` 3..4, NFS v3 under a 4.x range `PROG_MISMATCH`
    4..4 and MOUNT there `PROG_UNAVAIL`; each leaves `vfstest.Mutations` empty, while the same call
    under `AUTH_NONE`, to a share granting everyone, leaves one entry.
  - A record of seven bytes closes the connection: `Read` returns `io.EOF`.
  - A call written through `Write` as two fragments is answered as the same call sent whole.
- **Tests:** the loopback cases above against their golden replies, at the bytes a client reads,
  beside the scaffold's stage tests that hold them without a socket, `TestTheCredentials`,
  `TestTheDecodeRefusals`, `TestTheNonCalls`, `TestTheServedRanges`, `TestTheMinorVersions` and
  `TestASuccessIsTheHeaderAlone`, and `wire`'s `TestDecodeAuthSys` (catch a refusal answered as
  anonymous, R8, a credential judged after the program, R11, a short record answered, R13, a range
  read from the settings and not the connection, R14); the accepted call's one `Mutations` entry
  beside the refused calls' none (catches a refused call acted on, R39, and a row that never called,
  which would make the empty record vacuous); the golden encoder and decoder cases (catch a field out
  of place, R41); the call in two fragments (catches `Write` adding a record mark of its own). No test double: the mutating row is the test's own handler on the real service.
- **Rules:** rule 8, the golden files by hand from RFC 5531 or cut from E2's captures; rule 11's
  exports above.

### T3.3 The `Replay` stage and its duplicate-request cache

**Subtask T3.3 estimate: 5.25 man-days.**

- **Track:** A. **Depends on:** T3.1, T3.2.
- **Covers:** R3, R23, R24, R25, R26, R27, R40 (retry identities), R42, R43 (the key's TLS state), R46.
- **Deliverables:** `protocol/replay.go`: the cache of D5, implementing `core.ReplayCache`, set as
  every connection's `Stages.Replay` by `NewConn`; `protocol.New(t Tables, b *resources.Budgets)`,
  `nfs.go` passing `Deps.Budgets`; `core`'s compound runner storing a `COMPOUND` when a member that
  ran is `Cacheable`, and `core` storing no reply that answers `ErrDelay`, the fault or `ErrDecode`
  (D5, Q5), a change to `testproto`'s compounds and cacheable row that the pull request names;
  `ReplayCache.Drop`, which `core` calls where a looked-up call ends with nothing stored, and the
  cache's in-progress mark it clears (D5, Q6, RFC 20 §4.7);
  `newErrors`' rows answering `ErrDelay` and a retransmission in progress with no reply; the early miss for NFS v3 rows that are not
  `Cacheable`. Consumed by
  `core`'s pipeline, by E4's cacheable rows and by E8, which adds a session's slots beside it.
  Golden files of calls and the key's fields each gives, never the hash, which `hash/maphash` seeds
  per process (§11.6's retry-identity table).
  This subtask's RFC 21 pull request rewords §11.2's cache sentence to D5's key (§9, the bullet on
  §11.2) and is merged before this subtask's code starts.
- **Acceptance criteria:**
  - A cacheable NFS v3 call sent twice with one XID from one address, on two connections, is
    answered twice with the same bytes and calls the service once; so is an NFSv4.0 `COMPOUND` whose member is cacheable, while one whose
    members are not is never stored.
  - The same XID with other arguments, another uid, another procedure or from another address runs;
    the same call with another `AUTH_SYS` stamp hits; a MOUNT, NLM or NSM call and an NFSv4.1
    `COMPOUND` are never stored.
  - The 4097th entry evicts the least recently used, and a reply over 8 KiB is not stored; either
    retransmission runs again.
  - A retransmission that arrives while its first send is still running gets no reply, an NFSv4.0
    `COMPOUND`'s connection is closed, and a retransmission after the first send's reply is stored
    is answered it; a looked-up call that ends with nothing stored leaves no mark (D5, Q6).
  - Two calls with one XID that differ only past their first 256 bytes of arguments hit; a call of
    a flavour other than `AUTH_NONE` and `AUTH_SYS` is neither looked up nor stored.
  - After a cacheable call is answered, its retransmission with RPC version 3, with an `AUTH_SYS`
    credential carrying 17 gids, or with an `AUTH_SYS` verifier is refused as its first send would
    be, not answered the cached reply.
  - A cacheable call answered `NFS3ERR_JUKEBOX` once, or the fault, is not stored: its
    retransmission runs and is answered what the second run returns.
  - A retransmission whose cached copy cannot be reserved gets no reply, and is answered the cached
    reply byte for byte once the reservation can be had.
- **Tests:** over loopback through `core` on `memory.New`, with a test table whose one cacheable row
  makes one mutating call, and a test `COMPOUND` row at minor version 0 whose one member makes one,
  each call under `AUTH_NONE` to a share granting everyone, so admission passes before E7's T7.1:
  the two sends on two connections give one entry in `vfstest.Mutations`, identical replies, and
  `adapter_replay_hits_total{protocol="nfs3"}` up by one, for each (catch a key on the connection,
  R24, a second run, R23, a hit not counted, R27, a cacheable member's `COMPOUND` left unstored);
  the same with an uncacheable member gives two entries (catches every `COMPOUND` stored, D5); the same at
  minor version 1 gives two entries (catches a session's compound cached here, R26); the second send
  from `127.0.0.2` through `DialFrom` gives two entries (catches the key's address dropped between
  `Conn.Remote` and the cache, R23); a cacheable call answered, then resent with the same XID and
  arguments but RPC version 3, 17 gids or an `AUTH_SYS` verifier, is answered `RPC_MISMATCH`,
  `AUTH_BADCRED` or `AUTH_BADVERF` and the hit counter stays put (catches the cache read before the
  header is judged, R42); a cacheable call whose test row waits on a channel, resent from a second
  connection before the row is released, gives one entry, the second send gets no reply and
  `adapter_unmapped_errors_total` stays 0, and a third send after the row is released is answered
  the stored reply (catch the in-progress case run again, R23, and the row put in a program's table
  rather than the stages' one); the same with an NFSv4.0 `COMPOUND` closes the second connection with
  nothing written (catches a v4.0 call dropped silently, RFC 7530 §3.1.1); a cacheable call whose
  context ends before its handler answers, resent, runs (catches a mark `Drop` leaves set, Q6). Without a
  socket, on header vectors: a property test that any field of the key changed misses and a stamp or
  machine name changed hits (catch a field left out of the key, R23, or the stamp in it, R3), and the
  connection's TLS state changed misses (catches a TLS reply answered in plaintext, R43); a change
  past the first 256 bytes of the arguments hits (catches the whole arguments hashed, D5); a `Store`
  and a `Lookup` under `RPCSEC_GSS` hold and find nothing (catches a GSS call keyed without its
  principal, R46); the
  eviction and size cases (catch an unbounded cache, R25); a `Lookup` miss, and a `Lookup` of a flavour that is not cached, each allocate 0 under
  `testing.AllocsPerRun` (catches an allocation every NFS call would pay, rule 4); a `Lookup` whose reply reservation cannot
  be had before an ended context returns `ErrDelay` of `DelayResources` (catches an uncharged copy,
  R26); the retry-identity golden table (R40); a reflection test over `vfs.Identity`'s fields
  against the key function's list of the fields it keys and the ones it leaves out by name (catches a
  field added to `Identity` and not keyed, R46). Over loopback, the test row answering `ErrDelay` on
  its first call and success on its second: the retransmission runs, two entries in
  `vfstest.Mutations`, and is answered the success (catches a delay stored, R26, and a mark `Drop`
  leaves set after a reply `Store` is not handed); the same with the
  fault (catches a fault stored); a cacheable call answered, then the adapter's reply pool held by the
  test's own reservation in `Deps.Budgets` and the call resent: the test waits until
  `adapter_refusals_total{stage="replay_check"}` counts it, releases the pool, resends, and the first
  record the client reads is the cached reply byte for byte, with
  `adapter_unmapped_errors_total` at 0 (catches `ErrDelay` answered `SYSTEM_ERR` at the bytes the
  client reads, D5); the same with an NFSv4.0 `COMPOUND` of a `Cacheable` member: the connection
  is closed with nothing written, and the `COMPOUND` resent on a new connection once the pool frees
  is answered the cached reply (catches a v4.0 call dropped silently, RFC 7530 §3.1.1); a 4.1
  `COMPOUND` of a test `SEQUENCE` row marked `Cacheable` and `GETATTR`, and one whose later member
  answers a delay, each reach `Store` through `SEQUENCE`'s row, asserted on a wrapper around the
  cache that records each call and passes it through (catches `core`'s rule applied to minor version
  0 only, RFC 20 §4.7); a `READ` row that is not `Cacheable` misses at 0 allocations with no hash
  computed (catches the early miss lost). The entries' expected lifetime under a measured write-heavy mix (NFSv3 `WRITE`, `CREATE` and
  `REMOVE` replies and NFSv4.0 `WRITE` compounds at their real sizes) is a pass bar, not a report:
  at 2000 cacheable replies a second the 64 MiB must hold at least 60 s of them, Linux's default
  `timeo` over TCP (from memory), and the test fails otherwise (catches a mix that defeats Q5, now
  that `WRITE` is `Cacheable`). A benchmark of a
  `Lookup` miss under 64 goroutines, and the mutex and block profiles under 64 connections, are
  reported in the pull request (rule 4). No test double.
- **Rules:** rule 9's `ponytail:` and `decision:` markers of D5.

### T3.4 `NULL`, and every table's refusals

**Subtask T3.4 estimate: 3.5 man-days.**

- **Track:** A. **Depends on:** T3.2.
- **Covers:** R15, R16, R17, R18, R19, R20, R21, R22, R28, R29, R40 (these rows).
- **Deliverables:**
  - The packages `ops/v3`, `ops/mount`, `ops/nlm` and `ops/nsm`, each with `func Table()
    *core.OpTable` labelled `nfs3` and its `NULL` row, procedure 0, `Needs` nothing, no service call;
    `ops/v4/null.go`, procedure 0 in E1's table; `nfs.go` building `Tables` from the five packages
    (D6).
  - `protocol.ErrorTable(fault core.Status, rows ...core.ErrorRow) *core.ErrorTable`, `nfs.go`'s
    helper moved, holding for every NFSv3-family table its two refusals and `ErrMoved` and
    `ErrDraining` with no reply, `ErrNotLast`, `ErrTooManyPending`, `ErrCancelled` and
    `ErrLogonFailure` at the fault, and `ErrWrongSecurity` as `AUTH_ERROR` `AUTH_TOOWEAK`.
  - In `ops/v4`'s `memberErrors` only, since D10's member operation codes (3 and up) never match
    `compoundErrors`' procedures (0 and 1): `ErrNoFH` `NFS4ERR_NOFILEHANDLE` and `ErrMoved`
    `NFS4ERR_MOVED` over D10's list. In both tables, as rows with no operation list that a
    whole-compound refusal and a member's call can each return: `ErrMoved` with no reply (after
    the listed row in `memberErrors`), `ErrDraining` with no reply, the three at the fault,
    `ErrLogonFailure` at `NFS4ERR_SERVERFAULT`.
  - `wire`'s `AuthTooWeak`, `NFS4ErrNoFileHandle`, `NFS4ErrMoved`; hand-written golden calls and
    replies for each `NULL` E2's captures do not already hold, and for each answered row.
  - This subtask's RFC 21 pull request adds NSM's `ErrMoved` case, no reply (R19), and MOUNT's and
    NSM's `ErrLogonFailure` case, `SYSTEM_ERR` (R22), to §11.5, whose text names NFSv3, MOUNT and
    NLM for the first and NFSv3 and NLM for the second, and is merged before this subtask's code
    starts. E4's RFC 21 pull request writes MOUNT's other cells (E4's D3 and §9, point 10). This
    subtask's goes first, since E4's T4.3 and T4.6 build on the table T3.4 creates (they depend on
    T3.4, and T4.4 on T4.3). E4's rebases on it, adds its cells beside the ones T3.4 wrote and
    adapts to the table as T3.4 left it (E4's D2).
  - Consumed by `nfs.go`, T3.6's probe, E4 and E11, which fill the packages, E5 (a member before any
    `PUTFH`), E10's T10.9 (the drain), S3's and S4's first call, and E16's totality test (T16.11).
- **Acceptance criteria:**
  - Over loopback, `NULL` in each of the five programs under `AUTH_NONE` and under `AUTH_SYS` is
    answered an accepted success with an empty `AUTH_NONE` verifier and no results, and
    `vfstest.Mutations` stays empty.
  - Each table keeps its fault and its two refusals, and maps each row above to its status or to no
    reply; an error whose answer is the fault is mapped by its row, not by the fault's fallback.
  - `AUTH_TOOWEAK` from an NFSv3 table is written as a denied reply, `AUTH_ERROR` with `auth_stat` 5.
  - E1's vector check passes with the five new rows.
- **Tests:** the loopback `NULL` cases against their golden replies, which replace the
  empty-table cases of `TestEachRefusalIsAnswered` (MOUNT's, NLM's and NSM's `NULL`, and "a NULL
  after it") and the stage tests that use a v3 or MOUNT `NULL` as a call answered `PROC_UNAVAIL`,
  rewritten to name a procedure no table holds (catch a program left without `NULL`, R28); new cases
  of `TestEachTableMapsCoresRefusals` per table and row, each asserting the status and that
  `core`'s `adapter_unmapped_errors_total` stays 0, so a row at the fault cannot be missing unseen
  (catch a row missing or answering another status, R16 to R22, and `ErrMoved` answered
  `NFS4ERR_MOVED` outside D10's list); at the header stage's `Encode`, the `AUTH_TOOWEAK` and
  `NFS4ERR_NOFILEHANDLE` statuses against hand-written golden replies (catch a layer-3 status written
  as a program's, R15, R40); over loopback, a `COMPOUND` whose first member is a test row needing a
  filehandle answered `NFS4ERR_NOFILEHANDLE` (catches the row unreached through `core`, R18); E1's
  vector check, which fails for a row with no golden file (R29). No test double.
- **Rules:** rule 12: each package arrives with its first row and test; rule 9's `decision:` marker
  for D10, and `nfs.go`'s marker removed with its last empty table; rule 14: `ErrNotNegotiated`,
  `ErrNoSession`, `ErrNoTree` and `ErrExpired` named in §1.2 for E8 and E13.

### T3.5 `Conn.StartTLS`

**Subtask T3.5 estimate: 4 man-days.**

- **Track:** A. **Depends on:** S2.
- **Covers:** R30, R32, R44, R49.
- **Deliverables:** `core`: `func (c *Conn) StartTLS(cfg *tls.Config) error`, asked from a header
  stage's `Decode` and performed after the reply to that call is sent, only when the router admitted
  the call and its row answered with success (D7): the reader makes no socket `Read` until the call
  has ended, and the bytes it already holds past that record are handed to `crypto/tls` as its first
  input, never cut as records (R49); a call refused, answered from an error table or ending with no reply withdraws the
  request and the reader reads on in plaintext; otherwise the writer sends that reply in plaintext, the socket is handed to
  `crypto/tls`'s server side, the handshake runs under the handshake deadline, which `Established`
  stops only once it has returned, and reader and writer
  then read and write through it; a second call, or one after the connection began closing, is
  refused; a failed handshake closes the connection. Core calls `Established` after a successful
  handshake, so the accept-time deadline stops there (the shared core change, PR #6975). `Conn.TLS`
  is added to `Conn`'s surface, and `core.golden` updated for both. `testproto`: a message
  kind whose `Decode` asks for the upgrade, and its client's TLS handshake. Consumed by T3.6.
- **Acceptance criteria:**
  - On `testproto` over loopback, a message that asks for the upgrade is answered in plaintext, the
    next message is read only after a TLS 1.3 handshake, and every later message and reply is TLS.
  - A client that sends plaintext after the reply has its connection closed by the handshake's
    failure; a second `StartTLS` is refused.
  - A message that asks for the upgrade, written in one write with the next message, is answered
    alone: the next message is never served, the handshake fails and the connection closes. A
    message that asks for the upgrade written in one write with the client's `ClientHello` is
    upgraded.
  - While the message that asks for the upgrade is still running, the reader makes no socket
    `Read`, whatever the client writes; a client that sends the message and never a `ClientHello`
    has its connection closed at the handshake deadline.
  - A message that asks for the upgrade and is then refused by the router, or answered with no
    reply, leaves the connection in plaintext: the next message is read and answered, and no
    handshake starts.
  - No goroutine outlives the connection.
- **Tests:** on `testproto` over loopback: the upgrade request and the next message in one write,
  after which the test handler has recorded the upgrade request alone, the client reads the upgrade's
  reply and then `io.EOF` (catches a reader that reads past the probe, R32, or cuts the bytes it holds
  as records after the upgrade, R49); the upgrade request and the client's `ClientHello` in one write,
  after which a message over TLS is answered (catches the held bytes dropped rather than handed to
  `crypto/tls`, R49); a `-race` run of upgrades
  while replies are queued (catches a writer sending a reply in plaintext after the handoff, R30);
  a message asking for the upgrade with a route that refuses it, and one whose row sends no reply,
  each followed by a plaintext message that is answered (catch an upgrade begun before the route's
  judgement, or a reader left waiting on a call with no reply, R44);
  the probe's row held on a channel while the client writes a `ClientHello`, under a
  pass-through `net.Conn` that records each `Read` it passes on: no `Read` between the probe's
  record and the row's release (catches a reader that reads on during the probe, D7); the probe
  answered and no `ClientHello` sent, the injected clock advanced past the handshake deadline: the
  connection is closed (catches `Established` stopping the deadline before the handshake, D7);
  `adaptertest.CheckLeaks` (rule 4). No test double.
- **Rules:** rule 9's `decision:` marker for D7.

### T3.6 NFS over TLS

**Subtask T3.6 estimate: 4.25 man-days.**

- **Track:** A. **Depends on:** T3.4, T3.5.
- **Covers:** R8 (the probe's exception), R30, R31, R33, R34, R35, R36, R37, R38, R43, R44, R45, R47, R49.
- **Note:** R31 and R43 close entirely only with #7088 (the denial then the close, D8). Until then the
  silent closes under `require` are delivered and the denial is not part of T3.6's acceptance.
- **Deliverables:** `stages.go`: `Decode` asking `StartTLS` for the probe (a `NULL` under `AUTH_TLS`,
  mode not off, the first call the connection read), a later probe `AUTH_BADCRED` (R47), `Route` admitting it, the probe's `Encode` writing the
  `STARTTLS` verifier and so confirming the upgrade (D7); `Decode` refusing under `require`,
  before the cache is read, any call before the upgrade but the probe, with a close and no reply
  (D8), an `AUTH_TLS` call on another procedure included for now; the `AUTH_BADCRED` denial before
  that close waits on #7088 (D8); `wire.AuthTLS`; `nfs.go`: the TLS configurations of D9 loaded in
  `New`, the `Reconfigure` wrapper (Q3); `tlsconfig`'s CA reloader and `CertReloader`'s logged,
  remembered reload failure (D9), which the
  control plane's listener then shares; `settings.NFS.Validate` accepting `opportunistic` and
  `require` with `cert_file` and `key_file`, and refusing either mode without both (its refusal of
  `off` with a certificate, key or CA file is already built); `nfsclient`'s `func (c
  *Client) StartTLS(ctx context.Context, cfg *tls.Config) error`, which sends the probe, checks its
  verifier and handshakes. Consumed by E16's TLS row (T16.8) and by every later script that runs over TLS.
- **Acceptance criteria:**
  - Under `opportunistic`, a client that probes is upgraded and then served; one that does not is
    served in plaintext. Under `require`, a plaintext `NULL` closes the connection with no reply,
    and `AUTH_TLS` on a procedure other than `NULL` closes it with no reply too. Once #7088 lands, the
    latter is answered `MSG_DENIED` with `AUTH_ERROR` and `AUTH_BADCRED` and then closed (D8); until then the denial is not
    part of T3.6's acceptance. Under `off`, the probe is `AUTH_BADCRED`.
  - Under `require`, a cacheable call answered over TLS and resent on a new plaintext connection
    from the same address closes the connection with no reply; the hit counter stays put.
  - A probe refused by `Route` (a malformed `AUTH_TLS` body) or under `off` leaves the connection in
    plaintext with no handshake.
  - A probe sent while an earlier call on the connection is still running is `AUTH_BADCRED`, the
    earlier call's reply is read in plaintext, and no handshake starts; so is a probe after a record
    that did not decode.
  - A probe and a cacheable mutating call in one write: the client reads the probe's reply, the
    handshake fails, the connection closes and `vfstest.Mutations` stays empty; the same call sent
    afterwards over an upgraded connection runs, one entry, with the hit counter put (nothing was
    stored for it).
  - A certificate pair replaced by a file that does not parse leaves the old certificate presented,
    logs one `Error`, and the next loadable replacement is presented to the handshake after it, also
    when that replacement has the broken file's modification time.
  - A `client_ca` file replaced at its path refuses the next handshake by a client certificate the
    old CA signed and the new one did not, while a connection upgraded before keeps serving; so does
    one replaced by a file with an older modification time. A `client_ca` deleted from its path keeps
    the old pool and logs one `Error`.
  - A `Reconfigure` from `off` to `require` leaves a connection accepted before it in plaintext and
    makes the next one require the upgrade; one that sets `client_ca` refuses the next handshake
    without a client certificate.
  - A client offering TLS 1.2 only fails the handshake, before and after a `client_ca` reload.
  - Replacing the certificate files changes the certificate the next connection is presented, while
    the first connection keeps serving.
  - `New` with an unreadable `cert_file`, and `Reconfigure` naming one, are refused, and the adapter
    keeps serving with what it had; `Validate` reads no file.
- **Tests:** over loopback through `core` with certificates generated under `t.TempDir()`: after the
  probe the client's bytes on the socket begin with a TLS record, and a `NULL` on the upgraded
  connection is answered (catch an upgrade skipped, R30, R37); the three modes (catch a `require`
  serving plaintext or an `opportunistic` refusing it, R31); `AUTH_TLS` on `GETATTR` under `require`
  before the upgrade read as `io.EOF` (the interim assertion, D8); once #7088
  lands, the same call read as the `AUTH_BADCRED` denial, then `io.EOF` (catches a close that cuts the
  denial off, D8); the call
  answered over TLS and resent in plaintext under `require` (catches the cache read before the mode's
  close, R43); the refused probe followed by a plaintext `NULL` that is answered (catches an upgrade
  begun before `Route`, R44); a probe behind a call whose test row waits on a channel, answered
  `AUTH_BADCRED` with that call's reply then read in plaintext (catches an upgrade with a call in
  flight, R47), and one behind a call of RPC version 3, which decodes far enough to be answered `RPC_MISMATCH`
  (catches a probe counted first after a record that was refused; a garbage record of a few bytes
  carries no XID to answer, so `serve` closes the connection before the probe is read, R47); the probe and a `CREATE` test row's call in one write, read as the
  probe's reply then `io.EOF` with `vfstest.Mutations` empty, then that call over an upgraded
  connection recorded once with `adapter_replay_hits_total` unchanged (catches pipelined plaintext
  run after the upgrade, or stored under the upgraded key, R49); the corrupt and then good replacement of the pair, at the certificate a client sees
  (catches a reload error swallowed or a broken pair served, D9); a truncated pair and then the
  complete one with the same modification time (set with `os.Chtimes`), the clock advanced a second,
  after which the next handshake presents the new certificate (catches a failure's modification
  time recorded, D9); the CA replaced at its path, at the handshake a client sees (catches a
  CA read once, R45), with an older modification time set by `os.Chtimes` (catches a reload only on a
  later time), and deleted (catches a deletion that drops the pool or logs nothing); the two `Reconfigure` cases (catch a
  mode or `client_ca` applied to a connection already accepted, or never applied, R34); TLS 1.2
  refused, and again after a `client_ca` reload (catches `tlsconfig`'s 1.2 default left in place,
  or a configuration `GetConfigForClient` builds without the base's floor, R33); the certificate replaced (R34,
  R35); `New` and `Reconfigure` with an unloadable file (R36); settings tests for the modes, `require` without `key_file` refused
  naming `TLS.KeyFile` and `opportunistic` without `cert_file` naming `TLS.CertFile` (R36);
  `TestStartBindsOneTCPPortForEveryProgram` with TLS on (R38). No test double.
- **Rules:** rule 9's `decision:` markers for D8 and D9 (the CA kept on a bad file, `client_ca`
  under `opportunistic`), and `settings.go`'s comment rewritten; rule
  7: the upgrade through `StartTLS` and `tlsconfig`, nothing from `develop`'s `rpc` package.

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 NFS test foundations in CI"]):::sync --> T3_1["T3.1 Credential as Identity and r.Call"]
  S2 --> T3_2["T3.2 Scripted client"]
  S2 --> T3_5["T3.5 Conn.StartTLS"]
  T3_1 & T3_2 --> T3_3["T3.3 Replay stage, duplicate-request cache"]
  T3_2 --> T3_4["T3.4 NULL, and every table's refusals"]
  T3_4 & T3_5 --> T3_6["T3.6 NFS over TLS"]
  T3_2 --> C1(["after T3.2: loopback rows run"]):::sync
  T3_3 --> C2(["after T3.3: E8 extends the Replay stage"]):::sync
  T3_4 --> C3(["after T3.4: E4's and E11's rows reach their tables"]):::sync
  T3_2 & T3_4 --> S3(["S3 needs T3.2 and T3.4, with E4 and E7's T7.1"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T3.2 and T3.1 come first, with T3.4 between them (below): every handler's loopback rows read T3.1's
`r.Call` and run on T3.2's client. T3.3 follows on the same path because it is what E8, on this
track's critical path, extends. T3.4 gives E4, E5, E10 and E11 their tables and rows. E4's T4.3 and
T4.6 depend on it, so it goes right after T3.2 on track A (plan D12), ahead of T3.1 and T3.3, so E4
does not wait. T3.5 waits for nothing but is needed only by T3.6, which E16's TLS row (T16.8)
consumes alone; S3 waits for neither, so T3.6 comes last although it is the epic's riskiest subtask,
and T3.5 can run beside any of the others.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T3.1, T3.2 | 5 | — | the caller every handler receives, and the client every loopback row is written on, tested together over loopback |
| 2 | T3.3 | 5.25 | PR 1 | the duplicate-request cache, the piece E8 extends |
| 3 | T3.4 | 3.5 | T3.2 (PR 1 split, if T3.4 goes first) | every program's table in its package, with `NULL` and every refusal of `core` and of the caller |
| 4 | T3.5, T3.6 | 8.25 | PR 3 | NFS over TLS, from `core`'s upgrade to the probe and the certificates; T3.5 can open beside PR 1 |

A suggestion only: one pull request per subtask works as well; PR 2 and PR 3 can be open at once.

## 9. Open points

Questions, each with its answer. Q1, Q5 and Q6 are settled (a), written into RFC 20 by #6239, and Q2 too, `Conn.Remote` by #6239 and `Request.Protocol` by #6616;
Q4 is settled by RFC 17; Q3 is answered by Victor, option (a). Each chosen or recommended option is
written in place above.

- **Q1. Where an `AUTH_SYS` credential becomes an `Identity`** (D1). Settled (a), RFC 20 §4.4 in
  #6239. RFC 20 §4.4 named
  `gss.Identity(c *Context, sys *SysCred, …)` as the one place either protocol builds one, but `gss`
  is S6c, after this epic on another plan.
  - (a) **Chosen:** `nfs/protocol/auth.go`, a pure function `Route` calls; RFC 20 §4.4
    amended so `gss.Identity` builds from a context only and an `AUTH_SYS` or `AUTH_NONE` credential
    is NFS's own translation (RFC 18 §3.2 already says the NFS adapter decodes it). Only NFS has the
    arm, so nothing can drift. knfsd keeps `AUTH_UNIX` in its RPC layer apart from its GSS code
    (from memory).
  - (b) This epic creates `internal/adapter/gss` with `SysCred` and `Identity`'s `AUTH_SYS` arm,
    which RFC 22's epic 4 extends; the RFC unchanged, two plans touching one package.
  - (c) This epic waits for S6c; every loopback row that reads `r.Call` waits too.
- **Q2. `Conn.Remote`, and when `StartTLS` is asked for** (D3, D7). Settled (a): `Conn.Remote`
  in RFC 20 §4.7 and §5.5's sentence in #6239; `Request.Protocol` in §4.7 by #6616. Rule 11 adds a symbol `core`
  lacks to RFC 20 §4.7 first, and `StartTLS`'s timing is RFC 20 §5.5's text.
  - (a) **Chosen, merged in #6239:** one RFC 20 pull request adding `func (c *Conn) Remote() netip.Addr // the
    client's address as it reached this node, unmapped` to §4.7's `Conn` list, and changing §5.5's
    "called by NFS's `Header` stage after the reply is sent" to "asked by NFS's `Header` stage when it
    decodes the probe, and performed by `core` once the probe's reply is sent, if the router admitted
    it and its row answered with success".
  - (b) `core` fills `r.Call.Identity.Client` itself after `Route`, with no new method, and `StartTLS`
    is called after the reply with `core`'s reader told separately not to read on; each writes or
    splits what RFC 20 gives one stage.
- **Q3. How `Reconfigure` reaches the certificate files** (D9). RFC 20 §3.6 leaves it to RFC 21 with
  its `NULL` handler; RFC 21 §2.2 states it in the docs pull request that carries this text, since
  Victor chose (a).
  - (a) **Chosen (Victor's decision):** the adapter `nfs.New` returns wraps `Reconfigure`, loading the next
    settings' certificates before `core`'s, and each connection takes the configuration its snapshot
    names. In RFC 21 §2.2: "The adapter loads the certificate files `adapters.nfs.tls` names
    when it is built, and again before a `Reconfigure` that names others applies, refusing it when
    they do not load."
  - (b) A hook on `core.Listener` that `NewServer` and `Reconfigure` call with the snapshot before
    applying it, amended into RFC 20 §4.7; the same check for any protocol, one more `core` surface.
- **Q4. The protocol of an NSM call** (D2). Settled by RFC 17 §3.0 (#5735, #5736): `Call` carries
  no protocol, NSM states `NLMCaps`, and its context's label is `ProtocolNLM`, written `nfs3`, which
  only the access event and the metrics read.
- **Q5. Which NFSv4.0 `COMPOUND`s the cache stores** (D5). Settled (a), RFC 20 §4.7 in #6239. With the whole `COMPOUND` row
  `Cacheable`, every reply up to 8 KiB goes in, and at about 2000 compounds a second 4096 such
  entries would turn over in about 2 s, so a `REMOVE` retransmitted after a 3 s timeout runs again;
  D5's byte bound and T3.3's lifetime pass bar now hold the same line for a write-heavy mix, since
  `WRITE` is `Cacheable`.
  - (a) **Chosen:** the row unmarked, and `core`'s compound runner storing a reply when a member
    that ran has a `Cacheable` row; one condition in `compound.go`, with RFC 20 §4.7's
    `if op.Cacheable` sentence amended in #6239, and each NFSv4.0 member's column set by
    the epic that adds it (E5, E9). knfsd stores no NFSv4.0 compound in its cache at all
    (`NFSPROC4_COMPOUND` is `RC_NOCACHE` in `fs/nfsd/nfs4proc.c`) and relies on the open-owner
    seqid replay instead, so storing only compounds with a non-idempotent member is the closer of
    the two options to it.
    - (b) The whole row `Cacheable`, as RFC 20 §4.7 reads today, with the entry count raised until
    T3.3's measured lifetime passes a client's retransmission timeout; the bound grows with it.
- **Q6. A retransmission that arrives while its first send still runs** (D5, R23). Settled (a),
  RFC 20 §4.7's `ReplayCache.Drop` in #6239, priced in T3.3's figure. RFC 21 §11.2's
  MUST has no exception, but over TCP a client that reconnects and resends while the server is slow
  meets exactly this case, and the cache cannot drop it without knowing when a call it looked up
  ends with nothing stored.
  - (a) **Chosen:** an in-progress entry, made at `Lookup` for a call whose NFSv3 row is
    `Cacheable` and for an NFSv4.0 `COMPOUND`, and completed by `Store`; a retransmission that finds
    it is answered with no reply, through a protocol error mapped to no reply in the stages' table
    (`protocol/stages.go`'s `newErrors`), since `Lookup` runs before `Route` and `core` maps its
    error with `Stages.Errors`, never a program's table; the client's next retransmission finds the stored reply. For
    an NFSv4.0 `COMPOUND` the connection is closed instead, as D5 does for `ErrDelay`, since a v4.0
    client resends only on a new connection (RFC 7530 §3.1.1). `ReplayCache` gains a call
    `core` makes when a looked-up call ends unstored (a refusal at route, no reply, a call the
    connection's close ended itself), amended into RFC 20 §4.7 in #6239 (`ReplayCache.Drop`); about 0.75 man-days in T3.3, plus
    `core`'s change. knfsd drops a retransmission it finds in progress (`RC_INPROG` answers `RC_DROPIT` in `fs/nfsd/nfscache.c`).
  - (b) R23 narrowed as written: the in-progress case runs again, under D5's `decision:` marker, and
    RFC 21 §11.2 would be amended to say so, were this taken.

Gaps, not questions:

- RFC 21 §11 said the `Identity` and `r.Call` are built "once per member", and RFC 20 §4.4 that a
  `COMPOUND`'s route runs once and its members pass its `r.Call`. This epic follows RFC 20 (R5). Settled by #6616,
  which rewords RFC 21 §11's clause to "once for the whole `COMPOUND`" (RFC 21, line 2222 on develop).
- RFC 21 §11.5 maps `ErrReplyTooBig` for NFSv4 only, but `core` also returns it for a single reply
  charged past a quarter of the reply pool, which an NFSv3 `READ` could meet. E4's RFC 21 pull
  request proposes its NFSv3 row (E4's §9, point 3), and E4's T4.3 adds it once agreed; E16's
  totality test (T16.11) fails until it has one.
- Which pull request carried which RFC amendment: #6239 carried `Conn.Remote` in RFC 20 §4.7 and §5.5's
  `StartTLS` sentence (verified on develop). #6616 carried `Request.Protocol` in §4.7 (RFC 20, line
  3142 on develop) and RFC 21 §11's "once for the whole `COMPOUND`" clause (RFC 21, line 2222).
  Q1's option (a), the §4.4 rewording, is in #6239 (its AUTH_SYS translation is verified on
  develop); RFC 20 §4.4 keeps the protocol out of the `Call` on develop. RFC 17 §3.0's label
  sentence is on develop (RFC 17, line 754). Q3's sentence for RFC 21 §2.2 is in the NFS-over-TLS
  docs pull request (#7085), which follows #6975 and merges after it. §11.5's NSM and
  MOUNT cases (bullet below) go in T3.4's RFC 21 pull request and §11.2's key (bullet below) in
  T3.3's, each merged before its subtask's code starts; neither is on develop. This plan's own pull
  request adds only a `.planning/` file and carries no RFC text.
  The next RFC 20 pull request, not opened yet, carries E8's Q3 (Q2 is in T8.7's pull request), E11's Q2 and E16's Q3; E8's Q1 is in
  #6637 and E13's Q3 in #6239. E5's pull
  request touches RFC 20 §4.10, and E4's and E5's other rows of RFC 21 §11.5.
- RFC 21 §11.5 sends `ErrMoved` to no reply in NFSv3's, MOUNT's and NLM's tables and names
  `ErrLogonFailure`'s fault for NFSv3 and NLM only; NSM and MOUNT follow the same rule (R16, R19,
  R22), and T3.4's RFC 21 pull request adds them to §11.5's text.
- RFC 21 §11.2 keys the cache "by the NFSv3 or NFSv4.0 row's retry identity", (client address, XID,
  procedure, checksum of the arguments). D5's key adds the program and version, the caller's
  `Identity` fields, which RFC 20 §4.4 requires of any cache keyed on identity (R46), and the
  connection's TLS state (R43), and checksums a bounded prefix of the arguments; a key with more
  fields only splits entries §11.2's would share. The request ID §11.2 derives from the retry
  identity is unaffected and deferred. T3.3's RFC 21 pull request rewords §11.2's sentence to "keyed by
  the retry identity, the program, version and caller".
- What sends no reply is counted nowhere: D8's close under `require`, and `ErrDraining` and
  `ErrMoved` where they send none. A reason label on an existing `core` series is RFC 20 §10's to
  define; unowned until RFC 20's plan takes it.
- Departures from the RFC 21 implementation plan, each updated in the plan by this pull request
  (its §2 row and total, §3.3's E3 row, §5's Epic 3 section, and Epic 13's line on
  `ErrWrongSecurity`):
  - 6 subtasks and 22 man-days against the plan's 7 and 17: the outline's credentials and
    malformed calls sit in T3.1 and T3.2, `NULL` and the tables in T3.4, TLS in T3.5 and T3.6, the
    cache in T3.3; the 5 man-days more are what the plan's outline did not name: the cache's
    refusal check and TLS ordering (R42 to R45), the identity fields in the key (R46), the probe as
    the first record (R47), the bytes held past it (R49), the statuses not stored and the delayed
    copy answered with no reply (D5), the in-progress mark `Drop` clears (Q6), and `tlsconfig`'s
    reload failure (D9).
  - No `AUTH_NONE` and `AUTH_SYS` `Security` stage: nothing here verifies a message, so `Route`
    builds the `Identity` (D1).
  - The call encoder and reply decoder stay in `nfsclient` until E10's T10.1 moves them into `wire`
    (D11), not in `wire` from the start.
  - `ErrWrongSecurity`'s NFSv3-family row, `AUTH_TOOWEAK`, is this epic's (R21); E13 drives it with
    a Kerberos caller (its R29), as E5's T5.1 owns the NFSv4 row.
  - The `COMPOUND` row is not `Cacheable` (D5, Q5).
- E8 owns the NFSv4.1 reply cache, which shares T3.3's stage: if E8 finds `core`'s `ReplayCache`
  cannot hold both behind one `Stages.Replay`, the split is E8's to propose.
