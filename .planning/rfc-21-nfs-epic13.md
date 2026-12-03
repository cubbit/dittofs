# Epic 13: NFS adapter v2 RPCSEC_GSS

**Sources:** [RFC 21](../docs/internals/rfcs/rfc-21-nfs.md) §10 (RPCSEC_GSS), §11's paragraph on
decoding (the credential with the RPC header), §11.1's `RPCSEC_GSS` rows, "Where they are judged",
"Export flavour policy" and "GSS contexts" bullets, §8.1's privilege over `RPCSEC_GSS`, §11.5's
`ErrWrongSecurity` row as a Kerberos caller meets it and its sentence leaving `ErrNotNegotiated`,
`ErrNoSession`, `ErrNoTree` and `ErrExpired` to the session and GSS tables, §12's N3 for GSS contexts, §13's
rows "§10 context table *(1 node)*", "§8.1 privilege *(1 node)*"'s Kerberos steps and "§6.3 `MNT` on
a Kerberos-only share *(1 node)*"'s `sec=krb5` step, and §14's `nfs_gss_contexts` row;
[RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.4 (the `gss` package as NFS drives it:
`Mechanism`, `Context` with its `MIC`, `Wrap` and `Unwrap`, `Exchanges` and `Identity`; the pieces
table's NFS column, its Kerberos mechanism, `Exchanges`, per-message token, `Identity` and failure
rows; the `Identity` per request; and its tests without a domain, the Kerberos initiator and RFC
4121's vectors among them), §2.3 for what `gss` imports, §4.5 for the rows above, §4.7's `Security` and `HeaderCodec.ReplyLen` contracts and its stage table's Security row,
§5.2 and §5.4 for the credential's decoder and the tokens' targets, §6.4's handshake timeout for
`Exchanges`, and §5.5's rows for the
`RPCSEC_GSS` header verifier, `krb5i` and `krb5p`;
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §3.1's sign-in contract and `Keys` as the adapter meets them,
§3.3's NFS wire half (an AP-REQ handed to `SignIn` for the NFS service name), §3.7 and §3.8 as an
NFS context meets them, §7.3's sentence on GSS contexts, and §10's rows "expiry" over `sec=krb5`
and "disable takes effect"'s GSS half. Every clause cited reads the same on `develop` and on
`feat/storage-v2`.
Cited, not owned: RFC 2203 for the RPCSEC_GSS messages, RFC 4121 for the per-message tokens, RFC
5531 for `auth_stat`, RFC 17 §4.9's admission, RFC 24's connection-state pool.
**Track:** B.
**Epic 13 estimate: 13 subtasks, 28 man-days.**
**Depends on:**
- **S2**, NFS's test foundations in CI, with E2's capture recipe, which T13.1 extends to a KDC.
- **S6c**, `gss`'s Kerberos side, is no longer outside: T13.9 to T13.12 build it here (D14), so
  no subtask waits on another plan for it.
- **S6b**, Kerberos sign-in behind `SignIn`, which already holds on `feat/storage-v2`
  (`internal/identity`'s `signInKerberos`, with `identitytest.Realm` minting tickets), so this epic's
  rows where an `INIT` succeeds do not wait for it. **S6a** holds as well, so a Kerberos caller
  resolves.
- E3's T3.1 (`Route` builds `r.Call`), T3.2 (the scripted client), T3.3 (the duplicate-request
  cache) and T3.4 (every table's shared rows), which T13.5 and T13.7a extend.
- For T13.7a's rows only: E4's T4.4 and T4.6 (`GETATTR`, `MNT`), E11's T11.1 (NLM's and NSM's error
  tables, which T13.7a adds rows to).
- For T13.7b's rows only: E5's T5.1, T5.4, T5.5 and T5.8 (`PUTFH`, `GETATTR`, `SETATTR`, `READ`), E7's
  T7.2 (the owner schemes a `chown` parses under).
- **S5**, the composed in-process node, for T13.8 only.

**Blocks:** E16, which runs `e2e/kerberos` with the Linux kernel client once E15 has turned the
suites on: the `sec=krb5`, `krb5i` and `krb5p` mounts, `tar xpf` of §8.1's row, and the Kerberos
halves of E7's rows over NFS. It also blocks the RFC 22 implementation plan's epic 4, whose NTLM and SPNEGO
mechanisms, `Exchanges`' second leg and SMB's Kerberos rows build on T13.9 to T13.12's `gss` (D14).

---

## 1. Goal

Epic 13 serves Kerberos on NFS: an `RPCSEC_GSS` context set up through `gss`'s Kerberos mechanism and
the service's `SignIn`, held in a bounded table on the node, checked on every call by NFS's
`Security` stage, and its per-message protection, `krb5i` and `krb5p`, applied in place.

**At the end of the epic:**

- over loopback through `core` on `memory.New`, a client of `gsstest`'s Kerberos initiator sets up a
  context with `INIT`, then sends NFSv3, MOUNT and NFSv4 calls under it at `krb5`, `krb5i` and
  `krb5p`; each reaches the handler with an `r.Call` whose `Identity` is `Ticket` with the matching
  protection and the principal `SignIn` bound, and each reply verifies at the client;
- §13's context-table row holds: a forged `DESTROY` changes nothing, a forged call above the window
  leaves it where it was, `MAXSEQ` and a ticket's end delete the context, one principal looping
  `INIT` evicts only its own contexts, and a context survives a reconnect;
- a `sec=krb5` `GETATTR` on the handle an `AUTH_SYS` `MNT` returned is served, a `krb5` call on a
  share requiring `krb5i` is refused `AUTH_TOOWEAK` over NFSv3 and `NFS4ERR_WRONGSEC` over NFSv4,
  and §8.1's Kerberos steps give an `admin` principal the answers RFC 18's resolution gives it,
  and `root@REALM` linked to nothing no context (a principal linked to root: §1.2);
- the scaffold's interim `AUTH_BADCRED` for every `RPCSEC_GSS` credential is gone;
- `gss` exists for both adapters with its `Context`, the Kerberos mechanism, `Exchanges` over one
  leg, `Identity` and RFC 4121's `MIC`, `VerifyMIC`, `Wrap` and `Unwrap`, and `gsstest` with the
  Kerberos initiator, which SMB's NTLM and SPNEGO then join (D14);
- after S5, RFC 18's "expiry" and "disable takes effect" rows hold for an NFS GSS context on the
  composed node.

### 1.1 In scope

`gss`'s Kerberos side, S6c, built here (D14): its first commit with `Mechanism` and `Context`, the
Kerberos mechanism and `gsstest`'s Kerberos initiator, `memory.New`'s `SignIn` accepting a test
realm's tickets, `Exchanges` over one leg, and `Identity` from a context; RFC 4121's `MIC`,
`VerifyMIC`, `Wrap` and `Unwrap`, lifted from `develop`'s `rpc/gss` with their crypto made in place
(D11, Q3), with their initiator side in `gsstest`; `nfs/wire`'s `RPCSEC_GSS` credential, control bodies and protected
bodies; `nfs/protocol`'s context table, `Security` stage and control table; the `Identity` of a GSS
call, a machine principal's among them, which E8 hands here (RFC 18 §2.4); the duplicate-request cache's key for a GSS call; the rows for `ErrExpired`, `ErrNoSession`,
`ErrNotNegotiated` and `ErrNoTree` that §1.2 does not give to E8; the scripted client's
`RPCSEC_GSS` side; knfsd's `RPCSEC_GSS` captures; the rows of §3 over loopback and, for RFC 18's
two rows, on the composed node.

### 1.2 Out of scope

- `gss`'s NTLM and SPNEGO mechanisms and their initiators, SPNEGO's mechanism-list MIC,
  `Exchanges` holding an exchange across legs (its handshake deadline, pool charge and cleanup on
  close), `Identity`'s `Secret` arm and the anonymous and guest path, and SMB's captured Kerberos
  exchange: the RFC 22 implementation plan's epic 4, over this epic's `gss` (D14). `Identity`'s
  `AUTH_SYS` arm: E3's, by its Q1. Verifying a ticket, the keytab, the replay cache, AES only, the logon throttle and
  logon events: the authenticator behind `SignIn` (RFC 18 §3.1, §3.3), built.
- `ErrWrongSecurity`'s rows: E3's T3.4 (`AUTH_TOOWEAK` in the NFSv3-family tables) and E5's T5.1
  (`NFS4ERR_WRONGSEC`). This epic drives them with a Kerberos caller below a share's level (R29).
- `SECINFO` and `SECINFO_NO_NAME`, which list the `krb5` pseudo-flavours: E5's T5.1.
- The back channel's security, where `RPCSEC_GSS` is not offered (RFC 21 §3.4): E8's T8.4 (its D11)
  and E10's T10.2.
- `ErrNotNegotiated`, `ErrNoSession` and `ErrNoTree` in NFSv4's members' table, which turn on what
  a session means for an NFSv4.1 member: E8's T8.5, by its D6.
- The `e2e/kerberos` rows with the Linux kernel client, `tar xpf` of §8.1's row among them, and the
  Kerberos halves of RFC 18 §10's rows E7 runs over `AUTH_SYS`: E16, after E15.
- "disable takes effect"'s SMB half: the RFC 22 implementation plan, and E16 for the row whole.
- pynfs's `GSS*` tests, which check this epic's server side (the bad sequence number, checksum,
  version, procedure and service, `MAXSEQ`; R6, R7, R9, R21, D2): `feat/storage-v2`'s
  `test/nfs-conformance/pynfs/known.yaml` skips them at minor 0 because the run uses `--security
  sys`, and RFC 21 §13's release goal does not excuse them. E15 adds a pynfs `nfs4.0` cell run with
  `--security krb5` against the harness's KDC and drops the `GSS*` entry; E16's burn-down owns any
  that still fail.
- `nfs_gss_contexts`, whose producer is T13.4's table: nothing records it while who records the
  series only NFS code can count is open with the RFC's author, as rule 3 has it. If that settles
  before T13.4 lands, T13.4 adds it, about 0.5 man-days inside its figure; after, the owner of the
  RFC 21 implementation plan's §6.1 point 4 row. The counts of dropped calls, `INIT`s refused for want of budget and evictions, per reason, which
  would make D5's, D8's and R4's silent paths visible, go with it, to the same owner; until then
  they leave no trace, as no log line may carry the principal or handle that would explain them.
- The `require_kerberos` boot refusal, which the RFC 20 implementation plan's deferral ledger gives
  here: not built, pending the user's answer (Q4); if the answer is to build it, a subtask of its own
  is added after T13.7b.
- R36's steps of a Kerberos name linked to root over NFSv4.0 (the `SETATTR` of `owner` served with
  no squash, `NFS4ERR_PERM` with root squashed): no sign-in binds a `krb` link to root yet (RFC 18
  §4.2 step 1; `resolve.go`'s `decision:` on root), so no context can act as it. The RFC 21
  implementation plan's deferral ledger (§6) gives them to RFC 18.

### 1.3 Names used here

- **E2**, test foundations: NFS's handler harness and knfsd's captures, recorded from the client
  network namespaces of `test/nfs-mount/netns.sh`.
- **E3**, the RPC layer: the credential as `Identity` (T3.1), the scripted client (T3.2), the
  duplicate-request cache (T3.3) and every table's shared rows (T3.4).
- **E4**, NFSv3 and MOUNT. **E5**, the NFSv4 namespace, attributes and data path. **E7**, identity's
  NFS side, with its owner schemes (T7.2). **E8**, clients and sessions. **E10**, delegations and the
  back channel. **E11**, NLM, NSM and the datagram path. **E12**, the NFSv4.2 operations. **E13**, this epic. **E14**, the capture diffs against knfsd. **E15**, integration
  with the node, which turns the NFS suites on. **E16**, E2E green.
- **S0**, the shared test pieces RFC 21's E2 builds for both adapters, `test/pcap-corpus`'s cut
  script among them.
- **S2**, NFS's test foundations in CI: what every middle epic starts from.
- **S5**, the composed in-process node, `internal/node/nodetest`, serving NFS.
- **S6a**, `Spell`, `Find` and resolution through `vfs.Service`: RFC 18's plan's S2.
- **S6b**, Kerberos sign-in behind `SignIn`: RFC 18's plan's epic 5.
- **S6c**, `gss`'s Kerberos side: `Context`, the Kerberos mechanism, `Exchanges`, `Identity`, RFC
  4121's MIC token and `gsstest`'s Kerberos initiator, which the RFC 22 implementation plan's epic 4
  was to build; built here, T13.9 to T13.12 (D14).

## 2. How the general rules apply

The rules are those of [the RFC 21 implementation plan's §1.5](rfc-21-nfs-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests, under `-race` ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | `gss`'s Kerberos mechanism, `Exchanges` and `Identity` through `memory.New`'s `SignIn` with a test realm's keytab, `SignIn`'s errors through `vfstest.Faults` (kind 3); the table as a state machine on an injected clock (kind 1, D6); the stage on golden vectors and capture vectors with no socket; loopback rows through `core` on `memory.New` (kind 2) with `vfstest.Mutations`, a recording wrapper that passes each call through; `gsstest`'s Kerberos initiator and `identitytest.Realm`'s tickets, real Kerberos messages under test keys; RFC 18's rows on `nodetest`. No other double |
| rule 2, fuzz tests where relevant | T13.2, T13.9, T13.12, T13.3 | `FuzzGSSCred` over the credential and the control and protected bodies, against a second decoder written by hand from RFC 2203 and re-encoding each decoded value (R32); `FuzzKrb5Token` over the initial context token's framing, against a parser written in the test from RFC 2743 §3.1, with the same re-encode check; `FuzzMICToken` and `FuzzWrapToken` over RFC 4121's token parsing in `gss`, seeded with the capture's tokens, against a token parser written in the test from RFC 4121 §4.2.6's layout, with the same re-encode check |
| rule 3, observability follows RFC 25 and RFC 20 §10 | T13.4 | no recorder in NFS code; `nfs_gss_contexts` is §1.2's; no attribute or log line added here carries a principal, a handle or an address (RFC 25 §5.4) |
| rule 4, profiling: leaks, allocations and contention | T13.12, T13.3, T13.4, T13.5, T13.6, T13.7a, T13.7b, T13.8 | the table's mutex and block profiles under 64 connections and 1 000 contexts, reported in T13.4's pull request; T13.5's, T13.6's, T13.7a, T13.7b's and T13.8's loopback tests end with `adaptertest.CheckLeaks`; at `krb5i` and `krb5p`, `MIC`, `VerifyMIC`, `Wrap` and `Unwrap` allocate the same bytes per call for a 4 KiB and a 1 MiB message, so none copies it (R23, D11), counted as heap bytes (`runtime.MemStats.TotalAlloc`) over a fixed number of calls, not through `testing.Benchmark` |
| rule 5, public interface and internals, at the layer that consumes a value ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | T13.5, T13.6, T13.7a, T13.7b, T13.8 | the `Identity` asserted on the `r.Call` a handler receives over loopback, the window and eviction on the replies a client reads, a forged call on `vfstest.Mutations` staying empty, each reply's verifier checked by the client that reads it |
| rule 6, known failures shrink | none | no `pynfs`, `cthon04` or `nfstest` test runs before the cutover |
| rule 7, v2 ignores v1 | all | `develop`'s `rpc/gss` per-message code and mechanism code are what RFC 20 Appendix B keeps: T13.9 lifts `framework.go`'s token framing (`extractAPReq`) and not its `Krb5Verifier`, since the ticket is `SignIn`'s; T13.12 and T13.3 lift the per-message code into `gss`, keeping its token layout, rotation, key usages and flags and replacing its `gokrb5` crypto calls, which copy the message (D11); and T13.4 lifts its `sequence.go` window (D5); nothing else from `develop`'s adapter, behaviour from RFC 21 §10, RFC 2203 and RFC 4121 |
| rule 8, real dependencies for properties of those dependencies | T13.1, T13.2, T13.9, T13.12, T13.3, T13.6 | knfsd's captures with the Linux client and a real KDC, decrypted under the test realm's committed keytab (D13); RFC 2203's layouts written by hand; RFC 4121's tokens checked against the Linux client's and knfsd's; real TCP over loopback. A real KDC with a kernel client runs at `e2e/kerberos`, E16's |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T13.10, T13.12, T13.3, T13.4, T13.5, T13.7a, T13.7b | RFC 21 §10's `ponytail:` on the cap and idle timeout at the table's constants; the `decision:` markers of §4 at their sites; `stages.go`'s marker on `RPCSEC_GSS` removed with the refusal it explains |
| rule 10, a test must be able to fail | all | each test names the break it catches; a forged call is asserted on the table's state and on the service never called, not only on the status |
| rule 11, a symbol is exported only if an interface uses it | T13.2, T13.9, T13.10, T13.11, T13.12, T13.3, T13.5 | `gss`'s `Mechanism`, `Context`, `Kerberos`, `Exchanges` and `Identity` (RFC 20 §4.4), and `gsstest`'s initiator, for `nfs/protocol`, `nfsclient` and SMB's sign-in; `gss`'s wrong-mechanism sentinel for `nfs/protocol` (D10); `gss.Context`'s `MIC`, `VerifyMIC`, `Wrap` and `Unwrap` for `nfs/protocol` (RFC 20 §4.4, Q3); `gss`'s `WrapHeadroom` and `WrapTailroom`, the room `Wrap` seals a message in, for T13.6's `ReplyLen` (R26); `wire`'s GSS codec for `nfs/protocol` and `nfsclient`; `nfsclient`'s GSS calls for every later Kerberos row; nothing else |
| rule 12, each subtask creates only what it declares | all | `gss.Context` gains `MIC` and `VerifyMIC` with T13.12 and `Wrap` and `Unwrap` with T13.3, each with its vectors; the codec lands with its fuzz target and its first consumer's vectors; the table with its state-machine tests before the stage that drives it; the control table with `INIT`, its first row |
| rule 13, translate, never decide | T13.11, T13.5, T13.7a, T13.7b | a GSS call becomes a neutral `Identity` by a pure function of the context and the client's address, `gss.Identity`, the protocol setting `Protection` (R16, R46, D9); the adapter maps no principal and decides no privilege, and §8.1's answers come from resolution (R19) |
| rule 14, nothing deferred is lost | all | §1.2 names the owner of each part of an obligation this epic leaves out, §9 the assumptions and gaps |

## 3. Requirements and invariants

Every MUST and MUST NOT that RFC 21, RFC 20 and RFC 18 place on this epic, numbered so that
subtasks and tests can cite them.

**`gss`'s Kerberos side**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R41 | `gss` holds no secret: it reads no keytab, opens no connection to a KDC, a domain controller or an LDAP server, and imports neither the identity component nor another adapter's package, so NFS and SMB both drive it | MUST NOT | RFC 20 §4.4 (Kerberos, Active Directory and LDAP; one authentication layer), §2.3 | T13.9 |
| R42 | `Exchanges` keys each exchange in progress by the protocol's handle for one, bounded by the handshake deadline and charged to the connection-state pool, and cleans it up on close or at the deadline. This epic's part is the key over a mechanism that completes in one leg; holding an exchange across legs, with its deadline, charge and cleanup, is the RFC 22 implementation plan's epic 4's, with NTLM, the first mechanism to take a second leg (D14) | MUST | RFC 20 §4.4 (`Exchanges`, the pieces table's `Exchanges` row), §6.4 (handshake timeout) | T13.10 |
| R43 | The Kerberos mechanism, the same for both protocols, hands the AP-REQ to `Service.SignIn` and answers the AP-REP from what `SignIn` returned; it accepts no ticket itself | MUST | RFC 20 §4.4 (the pieces table's Kerberos mechanism and AP-REQ acceptance rows); RFC 18 §3.3 | T13.9 |
| R44 | `Context.Keys` are those `SignIn` returned, `Session` the context key RFC 18 §3.1 names, kept whole; they key the context's per-message tokens and are never copied into an `Identity` | MUST | RFC 20 §4.4 (`Context`); RFC 18 §3.1 (`Keys`) | T13.9, T13.11 |
| R45 | Every error of an exchange, `SignIn`'s and the mechanism's own, is the logon failure, decided once in `gss`, and never yields an anonymous or guest context | MUST NOT | RFC 20 §4.4 (the failure handling row; guest and anonymous sessions) | T13.9, T13.11 |
| R46 | `gss.Identity` is the one place a request's `Identity` is built from a context: from a Kerberos context, `Proof` `Ticket`, its `Evidence` with the expiry, no `Claims` and the client's address, the protection the protocol's per request | MUST | RFC 20 §4.4 (`Identity`, the pieces table's `Identity` row); RFC 21 §11.1 | T13.11 |
| R47 | `gss` carries the Kerberos initiator, for tests only: with no KDC, a test mints a service ticket under the test keytab's key and the initiator turns it into an AP-REQ, so acceptance, the AP-REP, subkeys and expiry run in process on real Kerberos messages | test row | RFC 20 §4.4 (tested without a domain) | T13.9 |
| R48 | RFC 4121's MIC token is `gss.Context`'s `MIC`: the `RPCSEC_GSS` verifier and `krb5i`'s checksum, and over Kerberos SMB's mechanism-list MIC | MUST | RFC 20 §4.4 (`Context`, the pieces table's per-message row) | T13.12 |

**The context and its table**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | A GSS context is held in the memory of the gateway node that created it, and is never shared or stored; after the node's loss, on one node its restart, the client's next call on the old handle is answered `RPCSEC_GSS_CREDPROBLEM` | MUST | RFC 21 §10, §12 (N3); RFC 20 §4.4 (the pieces table's context-table row) | T13.4, T13.5 |
| R2 | A context is keyed by its handle, not by the TCP connection that created it, so a reconnect or another connection keeps using it | MUST | RFC 21 §10 | T13.4, T13.5 |
| R3 | At most 10 000 contexts per gateway node, charged to RFC 24's connection-state pool | bound | RFC 21 §10; RFC 18 §7.3 | T13.4 |
| R4 | When the table is full, the same principal's least recently used context is evicted first, then the least recently used overall, so one principal looping `INIT` evicts only its own | MUST | RFC 21 §10 | T13.4 |
| R5 | A context idle 8 hours is evicted; only a call whose header MIC verified touches its idle time | MUST | RFC 21 §10 | T13.4, T13.5 |

**The sequence window and the checks of a call**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R6 | The window is 128. A call whose sequence number is below the window, or already seen within it, is dropped unanswered; one above it advances the window once its verifier checksum passes | MUST | RFC 21 §10 | T13.4, T13.5 |
| R7 | A call whose verifier checksum fails is rejected `RPCSEC_GSS_CREDPROBLEM` and leaves the window, and the context's idle time, as they were | MUST | RFC 21 §10 | T13.5 |
| R8 | Neither a dropped nor a rejected call runs | MUST | RFC 21 §10 | T13.5 |
| R9 | A call on a context at or past its ticket's end time, or with a sequence number at or above `MAXSEQ`, deletes the context and is answered `RPCSEC_GSS_CTXPROBLEM`; both are checked only after the header MIC verifies. Over NFS this is the expired-credential answer RFC 18 §3.1 asks for; the release calls RFC 18 §3.8 lets through are Q2's | MUST | RFC 21 §10; RFC 18 §3.1, §3.8 | T13.4, T13.5 |
| R10 | `RPCSEC_GSS_DESTROY` needs a valid header MIC and an in-window sequence number; one whose MIC fails is rejected `CREDPROBLEM` (R7), one outside the window dropped (R6), and either way the context is kept | MUST | RFC 21 §10 | T13.5 |

**Setting up a context**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R11 | The `RPCSEC_GSS` control procedures, `INIT`, `CONTINUE_INIT` and `DESTROY`, are routed by the RPC router, `INIT` and `CONTINUE_INIT` to `gss.Exchanges`; the context table and sequence window are the NFS adapter's, in `nfs/protocol`, in memory only | MUST | RFC 20 §4.4 (the pieces table) | T13.4, T13.5 |
| R12 | The ticket reaches the service's `SignIn` as an AP-REQ for the NFS service name with the connection's address as its `Client`; the adapter holds only the result, opens no connection to a KDC and reads no keytab. A ticket for another service name, `cifs/` over NFS among them, is refused by `SignIn` and answered as R13 says | MUST | RFC 20 §4.4; RFC 18 §3.1, §3.3 | T13.5 |
| R13 | Every failed `INIT` or `CONTINUE_INIT` whose token reached `gss.Exchanges`, whether `SignIn` returned `ErrLogonFailure`, `ErrInvalid` or `ErrUnavailable` or the exchange itself refused it, is answered by an accepted `rpc_gss_init_res` carrying the GSS major status D10 maps it to, and never becomes an anonymous or guest context | MUST NOT | RFC 20 §4.4 (failure handling); RFC 18 §3.1; RFC 21 §11.5 (`ErrLogonFailure`) | T13.5 |
| R14 | The evidence `SignIn` returned is the context's for its life: every call on the context acts as that principal, and the adapter never maps the name again | MUST NOT | RFC 18 §3.1 (evidence is bound) | T13.5 |
| R15 | Nothing of a GSS context reaches the core but the `Identity` `SignIn` returned: its keys and window stay on the node | invariant | RFC 21 §11.1 (GSS contexts); RFC 20 §4.4 | T13.5 |

**The caller**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R16 | An `RPCSEC_GSS` call becomes an `Identity` of `Proof` `Ticket`, `Protection` `None` at `krb5`, `Integrity` at `krb5i` and `Privacy` at `krb5p`, `Evidence.Principal` the ticket's principal from `Service.SignIn`, no `Claims`, and the connection's source address | MUST | RFC 21 §11.1 (the table); RFC 20 §4.4 | T13.5, T13.6 |
| R17 | The `Identity` is built afresh for each request from the GSS context, by the router, never by a handler; a `COMPOUND`'s members read the `r.Call` its route built | MUST | RFC 20 §4.4; RFC 21 §11 (decoding) | T13.5 |
| R18 | Any cache keyed on identity carries every field the `Identity` has: the duplicate-request cache never answers one context's call with another context's reply | MUST | RFC 20 §4.4 | T13.5 |
| R19 | The adapter maps no principal to IDs, applies no squash and decides no privilege: over `RPCSEC_GSS`, an `admin` grant and a Kerberos name linked to root reach privilege only through resolution | MUST NOT | RFC 20 §4.4; RFC 21 §8.1 (which NFS callers are privileged) | T13.5, T13.7b |
| R20 | The credential is decoded with the RPC header only as its `opaque_auth` envelope; an `RPCSEC_GSS` credential's body is judged by the GSS stage, at unwrap | MUST | RFC 21 §11 (decoding), §11.1 (where they are judged) | T13.2, T13.5 |
| R21 | An `RPCSEC_GSS` credential whose body does not decode inside its opaque, or whose version is not 1, on every call, context creation included, is rejected `AUTH_BADCRED` and runs nothing, never treated as anonymous; the scaffold's refusal of every `RPCSEC_GSS` credential is withdrawn | MUST | RFC 21 §11.1 (refused credentials), §10 (the version decision) | T13.5 |
| R40 | A machine principal (`host/` or `nfs/`, no record) sets up a context as any principal does, and its calls act on files as the share's anonymous principal through resolution, the adapter adding nothing (R19) | test row | RFC 18 §2.4 (machine principal); E8's §1.2 | T13.5 |

**Integrity, privacy and their answers**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | The `Security` stage checks the header verifier, a MIC over the call from its XID through the credential (RFC 2203 §5.3.1), so a changed XID, program, version, procedure or credential field fails it, and the sequence window and writes the reply verifier; at `krb5i` it checks the body's checksum and strips it, and appends the checksum to the results; at `krb5p` it decrypts the body and encrypts the results | MUST | RFC 20 §5.5 (the transforms table), §4.4 (step 3); RFC 21 §10; RFC 2203 §5.3.1 | T13.5, T13.6 |
| R23 | Unwrap runs on the reader, Wrap on the worker; both write into the buffer they read from, never a further copy | MUST | RFC 20 §5.5 | T13.12, T13.3, T13.6 |
| R24 | A failed integrity or privacy check is `GARBAGE_ARGS`, an accepted reply whose verifier is the checksum of the request's sequence number under the context its header verifier proved, with no results: signed, and not sealed | MUST | RFC 20 §5.5 | T13.6 |
| R25 | A refusal at unwrap comes back with its header and §5.5's verdict: `RPCSEC_GSS_CREDPROBLEM` carries no verifier; a refusal after unwrap is wrapped under the header `Unwrap` returned, as any reply is; `Unwrap` returns a header or an error, never neither | MUST | RFC 20 §4.7 (`Security`), §5.5 | T13.5 |
| R26 | `ReplyLen` covers the transform `Wrap` adds in place, so a reply's reservation holds its wrapped size | MUST | RFC 20 §4.7 (`HeaderCodec.ReplyLen`) | T13.6 |
| R27 | RFC 4121's `Wrap` and `Unwrap` are `gss.Context`'s, called from NFS's `Security` stage | MUST | RFC 20 §4.4 (`Context`, the pieces table) | T13.3 |
| R28 | Each transform is tested on its own with the specifications' vectors, RFC 4121 tokens against published vectors, and the pipeline's tests run every message kind through each transform and back | test row | RFC 20 §5.5, §4.4 (tested without a domain) | T13.12, T13.3, T13.6 |
| R29 | A call below the share's minimum level is refused by admission, `ErrWrongSecurity`, answered `NFS4ERR_WRONGSEC` over NFSv4 and by rejecting the RPC `AUTH_TOOWEAK` over NFSv3. The rows are E3's T3.4 and E5's T5.1; this epic drives them with a Kerberos caller | MUST | RFC 21 §10, §11.1 (export flavour policy), §11.5 (`ErrWrongSecurity`) | T13.7a, T13.7b |
| R30 | `ErrNotNegotiated`, `ErrNoSession`, `ErrNoTree` and `ErrExpired` have rows in every NFS table, settled with the session and GSS tables; the totality test fails until they do. Their answers are Q1's (b) | MUST | RFC 21 §11.5 (what runs while draining; `ErrExpired`'s row, as batch two's RFC 21 pull request adds it); RFC 20 §4.5 | T13.7a |

**Decoders and vectors**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R31 | The credential's decoder, and the control and protected bodies', check every length against the bytes remaining and the cap before they allocate or read | MUST | RFC 20 §5.2 | T13.2, T13.9 |
| R32 | The `RPCSEC_GSS` credential and `gss`'s Kerberos tokens each have a fuzz target: no panic, no read or allocation past the buffer or the cap, a decoded value that re-encodes to bytes decoding to the same value, and a decoded value checked against a second decoder written by hand | MUST | RFC 20 §5.4 | T13.2, T13.9, T13.12, T13.3 |
| R33 | Golden vectors come from the specifications' examples or from captures of the reference server, never only from the codec under test | MUST | RFC 20 §5.4 | T13.1, T13.2, T13.9, T13.12, T13.3 |

**The RFCs' rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R34 | "§10 context table": a `DESTROY` with a corrupted header MIC refused and the context still usable; a call above the window whose verifier fails `CREDPROBLEM` and the window unchanged, so a call at the old window's top still runs; a call at `MAXSEQ` `CTXPROBLEM` and the context gone; with the table's count cap set to four and a pool that holds every context, one principal opening a fifth evicts its own oldest, never another's; with the pool at the fixed cost plus one built context's trimmed size plus one `INIT`'s bound, a second `INIT` while the first is held in `SignIn` answered `MSG_DENIED` `AUTH_ERROR` `AUTH_REJECTEDCRED` (nothing charged; the held `INIT`, once released, still builds, since it was admitted, not retried), nothing evicted and the built context still answering; with the pool at the fixed cost plus four trimmed sizes plus one bound, a fifth `INIT` on the same ticket built; an `INIT` token past 64 KiB `GSS_S_DEFECTIVE_TOKEN` in an accepted `rpc_gss_init_res`, nothing charged; `SignIn` failing `ErrLogonFailure`, `ErrInvalid` and `ErrUnavailable` through a fault-injection wrapper, an `INIT` whose token names another mechanism's OID, an `INIT` whose token lacks the `0x60` tag, and a `CONTINUE_INIT` naming an established context each answered by an accepted `rpc_gss_init_res` with a NULL handle and token, carrying `GSS_S_FAILURE`, `GSS_S_DEFECTIVE_TOKEN`, `GSS_S_FAILURE`, `GSS_S_BAD_MECH`, `GSS_S_DEFECTIVE_TOKEN` and `GSS_S_NO_CONTEXT` in that order, with no context added, no guest call served, the connection-state pool's reserved bytes back to their value before the call, and the established context still answering; a reconnect on a new TCP connection keeps its context | test row | RFC 21 §13 (§10 context table *(1 node)*) | T13.5 |
| R35 | "§6.3 `MNT` on a Kerberos-only share"'s `sec=krb5` step: a `GETATTR` with the handle an `AUTH_SYS` `MNT` returned, over `sec=krb5`, answered | test row | RFC 21 §13 (§6.3 `MNT` on a Kerberos-only share *(1 node)*) | T13.7a |
| R36 | "§8.1 privilege"'s Kerberos steps: over Kerberos as the `admin` principal, `chown` of another user's file and a read of a mode-0600 file of another user both succeed; on a `sec=krb5` export, a principal the mapping links to uid 0 restores other owners with `no_root_squash`, and with `root_squash` is squashed and refused `NFS4ERR_PERM` | test row | RFC 21 §13 (§8.1 privilege *(1 node)*), §8.1 | T13.7b (the `admin` steps); the root steps deferred (§1.2) |
| R37 | "expiry": over `sec=krb5`, a context kept open past its ticket's `Expires` has its next request refused with the expired-credential answer | test row | RFC 18 §10 (expiry), §3.1 | T13.5, T13.8 |
| R38 | "disable takes effect"'s GSS half: bob's NFS GSS context, one call a cache hit; disable bob; before the `State` is applied the next call is served; once applied, every call refused | test row | RFC 18 §10 (disable takes effect), §3.7 | T13.8 |
| R39 | The NFS handshake end to end over loopback, driven by `gss`'s Kerberos initiator, which the package carries for tests only: the context's `Identity` asserted, and every authenticator error the logon failure, never a guest session | test row | RFC 20 §4.4 (tested without a domain) | T13.5 |

Not obligations of this epic: RFC 20 §5.5's check "what the client chose, the adapter checks" at
unwrap, since RFC 21 §10 puts the Kerberos level in admission (R29); RFC 18 §3.8's in-place
re-authentication, which `RPCSEC_GSS` does not have (a client sets up a new context, so
`SignInStep.Context` stays nil); the back channel's security (RFC 21 §3.4, E8 and E10); RFC 18 §3.3's
key rotation, AES-only rule, clock skew and replay cache, and §3.1's throttle and logon events, which
are the authenticator's and already tested at its Tier 1; `SECINFO`'s flavours (E5).

## 4. Decisions this epic takes

- **D1. One `Security` stage on every connection.** RFC 20 §4.7's stage table has "GSS where the
  flavour is `RPCSEC_GSS`, else nil", but `Stages` are fixed per connection at accept, and one
  connection carries both flavours: a Linux client's `NULL` pings and an `nconnect` peer's calls may
  be `AUTH_SYS` while its user's calls are `RPCSEC_GSS`. So `NewConn` sets NFS's GSS stage on every
  connection, and its `Unwrap` and `Wrap` return a call of any other flavour unchanged, one flavour
  compare per call. Prior art: knfsd chooses the authenticator per request by its flavour
  (`svc_authenticate`, from memory). A `decision:` marker at `NewConn`, overturned if `core` ever lets
  a stage be chosen per message.
- **D2. The control procedures get a table of their own.** `INIT`, `CONTINUE_INIT` and `DESTROY`
  are calls to procedure `NULL` whose credential names a control procedure (RFC 2203 §5.2); their
  replies carry RFC 2203's `rpc_gss_init_res` or nothing, not the program's `NULL` reply. `Route`
  returns `protocol`'s control table for a credential naming one, whatever the program, and
  refuses one naming another procedure than `NULL` `AUTH_BADCRED`. `INIT` and `CONTINUE_INIT` pass
  `Unwrap` unverified, since no context exists yet, and must carry an `AUTH_NONE` verifier;
  `DESTROY` is verified as a data call is (R10). `Exchanges` is opened with the Kerberos mechanism
  only, so an `INIT` whose token names SPNEGO's or NTLM's OID is refused `GSS_S_BAD_MECH` (D10).
  Kerberos completes in one leg, so no exchange is ever pending: a `CONTINUE_INIT` reaches
  `Exchanges.Step` with a handle naming none, an established context's included, and is refused
  `GSS_S_NO_CONTEXT` with the table unchanged. The table's error rows answer every error of the
  exchange, `SignIn`'s three, the mechanism's own refusals and `ErrNoExchange`, with the status
  D10 maps each to (R13). Prior art: knfsd's `svcauth_gss_accept`
  switches on the control procedure before dispatch and refuses one on a procedure other than
  `NULL` `AUTH_BADCRED` (from memory). A `decision:` marker at the `NULL`-only refusal, and one at
  the Kerberos-only mechanism list, overturned if a client is shown to need another mechanism over
  NFS.
- **D3. A context handle is 16 bytes from `crypto/rand`.** A node that restarts must never hand out
  a handle a client still holds for an old context (R1): with a counter, a restarted node's new
  context could take an old handle, and only the header MIC would then tell them apart. A handle of
  another length is unknown, `CREDPROBLEM` on a data call or a `DESTROY`; a `CONTINUE_INIT` is
  refused whatever its handle (D2). Prior art: RFC 2203 leaves the handle opaque; knfsd
  draws it from a counter seeded at boot (from memory). No marker: the code says it.
- **D4. The table: one mutex over a map, a global list and a list per principal.** `Insert`, `Get`
  and `Delete` are O(1): the map by handle, a `container/list` least-recently-used list over every
  context, and one per principal, so R4's eviction takes the principal's tail, else the global
  tail. Only a `check` whose verdict is run, which comes once the header MIC has verified and the window
  has taken the number, moves a context to the front of both lists, with its idle time, so a
  replayed call, whose MIC verifies and which the window drops, moves nothing; `Get` finds a context without reordering anything, since its
  handle travels in the clear, so a forged call neither keeps a context alive nor protects it from
  eviction, and the global list stays ordered by idle time. The idle eviction is lazy and relies on
  that order: every `Insert` and `Get` first evicts from the global tail while its context has been
  idle 8 hours, at most 16 contexts per call so one call never pays for a whole table gone idle,
  and `Get` also refuses the context it finds if that one is idle 8 hours, so no sweeper runs and
  an idle context is never served. The
  window lives in each context under the context's own mutex; `check` releases it before it takes
  the table's mutex to move the context in both lists, so the two are never held together and no
  lock order arises. Between the two, another call on the same context can reach `MAXSEQ` or the
  ticket's end and delete it, releasing its charge; so the move happens only if, under the table's
  mutex, the map still holds that context, and a deleted one is never linked back into a list. The
  call whose `check` passed still runs, as a call already past the stage runs when `DESTROY`
  arrives: it was verified while the context lived, it holds its own reference to the
  `gss.Context` for its reply's `Wrap`, and it takes no charge, so the budget is back to zero once
  the table is empty whichever call finished last. Calls on two contexts therefore share the table's mutex, held for the map
  lookup and the two list moves, and nothing else. A `ponytail:` marker at the mutex: one lock over the table, shard it by handle when
  a mutex profile taken without `-race` (T13.4 takes one beside the `-race` run, whose locking
  says nothing of production's), or a later one, shows contention. Prior art: knfsd's `rsc` cache, a hash
  table whose entries expire on lookup (from memory).
- **D5. The window is a 128-bit bitmap behind the highest sequence number seen.** RFC 2203
  §5.3.3.1's sliding window, checked and advanced under the context's mutex only after the header
  MIC verifies (R6, R7). Prior art: knfsd's `gss_check_seq_num` keeps the same bitmap (from
  memory). Lifted from `develop`'s `rpc/gss/sequence.go`, which keeps it too (rule 7), and checked
  against RFC 2203 by T13.4's property test, not by its own tests. The lift changes three things.
  `develop` drops sequence number 0 and reads `highest == 0` as "nothing seen"; here a context
  holds a seen flag, so 0 is an ordinary number, since RFC 2203 sets no lower bound. The first
  number seen is still the window's base, as on `develop`. The window has no mutex of its own: it
  is under the context's (D4). And a number at or above `MAXSEQ` is not discarded by the window, as
  `develop`'s comment has it: `check` answers it R9's `CTXPROBLEM` before the window is read, which
  on `develop` came from `framework.go`, not lifted. No marker.
- **D6. The table's clock is an input.** `protocol.New` takes a `Clock` (`Now() time.Time`) beside
  E3's budgets; `nfs.New` passes the node's clock, the host's in production and `nodetest`'s
  `Harness.Clock()` on the composed node (T13.8), and a test builds its adapter with its own clock
  per instance through `export_test.go`, so idle eviction and ticket ends are driven, never slept
  for. `core` judges the same ticket end once more per request (`pipeline.expired`, RFC 20 §4.4 step
  2) on its own clock, which only `core`'s tests can set, so the adapter's tests mint tickets whose
  end lies well past the host's time and advance only the table's clock past it: the stage then
  refuses at unwrap before `core` reads anything. In production both are the host's clock. Prior
  art: `internal/identity`'s and `internal/vfs`'s own `Clock` interfaces. No marker.
- **D7. The duplicate-request cache's key for a GSS call is this epic's.** E3 looks up and stores
  only `AUTH_NONE` and `AUTH_SYS` calls (its R46) and leaves the `RPCSEC_GSS` key here. T13.5 adds
  the GSS arm to E3's key: the context's handle, which fixes the principal, and the credential's
  service, beside E3's address, program, version and procedure, and the arguments as `Unwrap` left
  them, after the sequence number and checksum, so a retransmission, which a client sends under a
  new sequence number, still hits, while a call from another context with the same XID runs (R18).
  E3's T3.3 case where a GSS `Store` and `Lookup` find nothing becomes T13.5's two cases below.
  E3's address is the client's IP address with no port (its R24), so a retransmission after the
  client reconnects, which on TCP comes from a new port, still hits. The address stays in the key
  for a GSS call although the handle alone fixes the principal: RFC 21 §11.2's retry identity names
  it, and a client that reaches the node from a new address after a reconnect is one that a
  reconnect from a moved address already loses on `AUTH_SYS` too, so dropping it is a change to
  that row for every flavour rather than this epic's. The cache holds the reply as it was before
  the `Security` stage: `core` stores a clear copy before `Wrap` and answers a hit with a fresh copy
  of it, wrapped under the retransmission's own header and sequence number (RFC 20 §4.7's
  pipeline), so a `krb5p` reply, which `Wrap` seals in the buffer it reads (R23), is never cached
  sealed and never sealed twice. Prior
  art: knfsd looks up its DRC after the GSS layer has unwrapped the call (from memory). Only `RPCSEC_GSS_DATA`
  calls are looked up or stored: `INIT`, `CONTINUE_INIT` and `DESTROY` go through the control table
  (D2), never through the cache, so an `INIT` resent with its XID, as T13.5's pool case does, runs
  again and a refusal is never replayed to it. A
  `decision:` marker at the key.
- **D8. A context is charged before `SignIn`, and a pool that refuses refuses the `INIT` at once,
  before `SignIn` sees it.** An `INIT` token longer than 64 KiB is refused before
  anything is reserved, answered by an accepted `rpc_gss_init_res` carrying `GSS_S_DEFECTIVE_TOKEN` (#6774), which makes the mount fail rather than wait; without the check only the
  1 MiB record cap would bound the token, since the charge below is
  sized from it (a ticket with a large PAC fits, Windows' `MaxTokenSize` being at most 64 KiB, from
  memory). Each context reserves from `Budgets.Connection` its fixed size
  plus a bound on its evidence's name and SIDs computed from the `INIT` token's length, since both are
  decoded from the ticket inside it; once `SignIn` returns, the reservation is trimmed to the
  evidence's real size, and it is released when the context is deleted or the exchange fails. A
  refused reservation is answered `MSG_DENIED` `AUTH_ERROR` `AUTH_REJECTEDCRED` (RFC 5531 §9, #6774)
  before its AP-REQ reaches `SignIn`, evicting nothing, since no principal is known until `SignIn`
  decrypts the ticket, and the pool is shared with other connection state, so a starved pool must
  not cost another principal a context; R4's eviction at the cap runs in `insert`, after `SignIn`.
  Dropping it would not
  bring a retry of the same AP-REQ: over TCP, `rpc.gssd` sends the `INIT` from its own RPC client
  once and waits its RPC timeout, 5 s by default (`rpc_timeout` in nfs-utils' `gssd.c`), then
  answers the kernel's upcall with `-EACCES` (`do_error_downcall` in `gssd_proc.c`), and the
  kernel's next upcall builds a fresh AP-REQ with a new authenticator; the kernel holds the failed
  credential for a few seconds before it asks again (from memory). A drop therefore costs the user
  the same refusal plus the timeout, and a stalled mount, while an answer lets the kernel's next
  upcall succeed as soon as the pool frees. Refusing before `SignIn` still matters for the cost: a
  starved pool spends no ticket decryption or replay-cache entry on an `INIT` it cannot keep.
  Prior art: knfsd's legacy `rpc.svcgssd` path answers a failed accept with the GSS major status and a NULL verifier
  (`svcauth_gss_proc_init_verf`, net/sunrpc/auth_gss/svcauth_gss.c:1026-1039) rather than dropping
  it; for a resource failure it answers nothing, closing the connection (`SVC_CLOSE`, :1194-1197),
  which the answered `AUTH_REJECTEDCRED` here departs from. A `decision:` marker at the refusal,
  overturned if a supported client is shown to resend the same AP-REQ after a drop.
- **D9. The GSS `Identity` is built by `gss.Identity`.** `Route` calls RFC 20 §4.4's
  `gss.Identity`, T13.11's, with the context `Unwrap` attached to the header and sets
  `Protection` from the credential's service; `AUTH_SYS` never reaches it (E3's Q1 (a)). Prior art:
  RFC 20 §4.4. No marker: it is the RFC's text.
- **D10. An `INIT` or `CONTINUE_INIT` that fails in the exchange is answered by an accepted
  `rpc_gss_init_res` carrying a GSS major status, never `CREDPROBLEM`.** RFC 2203 §5.2.3.2 forbids
  `RPCSEC_GSS_CREDPROBLEM` and `RPCSEC_GSS_CTXPROBLEM` in responses to context creation requests,
  and §5.2.3.1 has a failed accept answered with a NULL handle and token and the major status. #6968
  put the rule in RFC 21 §10 and RFC 20 §4.4's failure row. The rule covers every
  failed `INIT` or `CONTINUE_INIT` whose token reached `gss.Exchanges`. The reply is accepted, its
  verifier `AUTH_NONE`, `gss_minor` 0, and no `GSS_S_CONTINUE_NEEDED` bit, which would make the
  client send a `CONTINUE_INIT`. The status names the cause, in RFC 2203's appendix values:

  | Cause | Status |
  | --- | --- |
  | `SignIn`'s `ErrLogonFailure` | `GSS_S_FAILURE` (`0x000d0000`) |
  | `SignIn`'s `ErrInvalid` | `GSS_S_DEFECTIVE_TOKEN` (`0x00090000`) |
  | `SignIn`'s `ErrUnavailable` | `GSS_S_FAILURE` (`0x000d0000`) |
  | a token the mechanism's own framing refuses: no `0x60` tag, a DER length that does not cover the bytes that follow, an empty token, a token ID other than AP-REQ | `GSS_S_DEFECTIVE_TOKEN` (`0x00090000`) |
  | a token naming a mechanism other than Kerberos | `GSS_S_BAD_MECH` (`0x00010000`) |
  | the mechanism's other refusals: a second token, a context key of a length no per-message token is built for (D11) | `GSS_S_FAILURE` (`0x000d0000`) |
  | a `CONTINUE_INIT`, since no exchange is ever pending | `GSS_S_NO_CONTEXT` (`0x00080000`) |

  A refused ticket and a store or keytab fault share `GSS_S_FAILURE` on purpose, so the reply does
  not tell the two apart. `GSS_S_DEFECTIVE_CREDENTIAL` is not used: RFC 2743 §2.2.2 keeps it for a
  failure of the acceptor's own credential, and a bad client ticket is not that. A failed
  `CONTINUE_INIT` leaves an established context its handle names as it was.

  For the major status, `gss.Kerberos.Step` keeps the cause of a failure, not its text alone: it
  wraps `SignIn`'s error with `%w`, so `SignIn`'s sentinel survives and the error stays
  `ErrLogonFailure`, and marks a token its own framing refuses `ErrInvalid` and one naming
  another mechanism with a wrong-mechanism sentinel of `gss`'s own. T13.5 makes this change to
  T13.9's mechanism. Every error of `Step` is `ErrLogonFailure` as well, so the control table
  matches the cause first, before `ErrLogonFailure`. SMB still answers `STATUS_LOGON_FAILURE` for every failure of
  `Step` (RFC 20 §4.4).

  Outside the rule: an `rpc_gss_init_arg` that does not decode is `GARBAGE_ARGS`, from `core`'s
  `ErrDecode` row (RFC 20 §4.7), and an `RPCSEC_GSS` credential whose body does not decode is
  rejected `AUTH_BADCRED` (R21). So is a credential whose `RPCSEC_GSS` version is not 1, on
  every call, context creation included, although RFC 2203 §5.1 and §5.2.3.2 name
  `AUTH_REJECTEDCRED` for a creation request: RFC 21 §10 records the departure and its reasons,
  and it is overturned if a client is found that retries with version 1 only on
  `AUTH_REJECTEDCRED`. A `decision:` marker at the stage's refusal. An oversize token answers
  `GSS_S_DEFECTIVE_TOKEN` in an accepted `rpc_gss_init_res`, and a pool-refused `INIT` answers
  `MSG_DENIED` `AUTH_ERROR` `AUTH_REJECTEDCRED` (D8). A data call keeps
  `CREDPROBLEM` and `CTXPROBLEM` (RFC 2203 §5.3.3). No failed `INIT` is retried by the client:
  libtirpc gives a GSS client no auth refresh (`clnt_vc.c` sets its refresh count to zero for
  one) and answers every failed context reply `FALSE` at once, `rpc.gssd` fails the upcall
  `-EACCES` and the kernel sends its next upcall as a fresh AP-REQ, as D8's drop-cost text says.
  The answers stand on RFC 2203's rule and shapes, not on any retry. Prior art: knfsd's legacy
  `rpc.svcgssd` path answers a failed accept with the major status in `rpc_gss_init_res`
  (`svcauth_gss_proc_init_verf`, net/sunrpc/auth_gss/svcauth_gss.c:1026-1039); its `gss-proxy`
  path answers nothing and closes the connection (`SVC_CLOSE`). A `decision:` marker at the control
  table's rows, overturned if a supported client is shown to need a different status to give up
  on a failed `INIT`.
- **D11. `develop`'s per-message code lifted, its crypto in place over the standard library, with
  `gokrb5` deriving the keys once per context, and neither RFC 4121 sequence check.** RFC 20
  Appendix B keeps `develop`'s `rpc/gss` per-message code, so T13.12 lifts `verifier.go` and
  `integrity.go` and T13.3 `privacy.go` into `gss`:
  the Wrap token's header, filler, header copy and rotation, the key usages and the
  acceptor-subkey flag. What it does not keep is their crypto. `gokrb5`'s per-message
  code copies the whole message on every call (read the code, v8.4.4): `rfc3962.EncryptMessage`
  builds the plaintext with `append(c, message...)` and derives the key on every call,
  `aescts.Encrypt` copies the plaintext again, and `MICToken`'s checksum and `common.GetHash` copy the
  payload twice; its `gssapi.WrapToken` cannot seal at all. RFC 20 §5.5 has both directions write into
  the buffer they read from (R23), so `gss` uses `gokrb5` only to derive the context's RFC 4121 keys
  (Kc, Ke, Ki for each direction's key usages), once, when the context is made, and writes AES-CTS
  (RFC 3962) and HMAC-SHA1-96 in place over `crypto/aes`, `crypto/cipher` and `crypto/hmac`: CBC over
  the message where it lies, ciphertext stealing over the last two blocks in a 32-byte scratch, the
  checksum fed the message and then the token header, never a copy of both. `Wrap` takes the
  message with the token header and confounder reserved before it and the trailer within capacity,
  as `ReplyLen` reserves them (R26), and returns the token in the same array; `Unwrap` decrypts in
  place and returns the plaintext as a slice of the token, handling a nonzero right rotation count
  on receipt. `MIC` and `VerifyMIC` are built on the in-place checksum from the start (T13.12),
  `VerifyMIC` lifted from `integrity.go`'s `UnwrapIntegrity`, the check of a client's MIC over
  `rpc_gss_integ_data`, and `MIC` from `verifier.go`. Received tokens' sequence numbers are not checked:
  `RPCSEC_GSS` keeps its own window (R6) and its clients ask for no GSS replay or sequence detection.
  Each context's sent tokens take their sequence number from an atomic counter, so workers wrap in
  parallel (R23). Workers share no HMAC state: each key usage keeps a `sync.Pool` of HMACs keyed
  once from the derived key, and a call takes one, `Reset`s it and puts it back, so the steady
  state allocates nothing. Every checksum is compared with `hmac.Equal`, in constant time. Only
  `aes128-cts-hmac-sha1-96` and `aes256-cts-hmac-sha1-96` (17, 18) are built, and nothing else
  reaches `gss`: the identity server's `SignIn` already refuses a ticket session key or an
  authenticator subkey of any other type, an RFC 8009 subkey (19, 20) included (its
  `verifyAPReq`). `vfs.Keys` carries no key type, so T13.9's mechanism checks only the context
  key's length, 16 or 32 bytes, and refuses another, a failed `INIT` that NFS answers
  `GSS_S_FAILURE` (D10). The direction is a parameter, so `gsstest`'s initiator uses the same code
  with the initiator's key usages. `VerifyMIC` is Q3's. Prior art: `develop`'s `rpc/gss/privacy.go`
  for the layout; MIT's
  `k5sealv3iov.c` and `k5unsealiov.c`, which encrypt and checksum IOVs in place (from memory). A
  `decision:` marker at `mic.go` and one at `wrap.go` that the lifted code keeps `develop`'s token layout but not its
  `gokrb5` crypto calls, which copy the message per call (R23), overturned if `gokrb5` gains
  in-place calls; one on the sequence check left out, overturned if a client is ever seen asking for GSS sequence
  detection; a `ponytail:` marker on the hand-written AES-CTS, replaced if `gokrb5` or the standard
  library gains an in-place one.
- **D12. `ErrExpired` and the session errors' rows.** **Decided** (Q1, its recommended option (b),
  by Lucian on 1 Dec 2026 under Marco's agreement to each epic's recommended option; batch two's
  RFC 21 pull request adds `ErrExpired`'s row to RFC 21 §11.5): written as Q1's option (b), `RPCSEC_GSS_CTXPROBLEM` in the NFSv3-family tables and
  `NFS4ERR_ACCESS` in NFSv4's, `ErrNotNegotiated`, `ErrNoSession` and `ErrNoTree` at the fault in the
  NFSv3-family tables. A `decision:` marker at each row.
- **D13. The captures commit the test realm's keytab.** knfsd's `RPCSEC_GSS` exchanges are recorded
  against the harness's KDC image (`dittofs-dt-kdc`) under a realm made for the capture, and its
  `nfs/` service keytab is committed beside the capture, so a test decrypts the ticket in an `INIT`
  to its session key and checks the Linux client's and knfsd's tokens against `gss`'s. The keys
  protect nothing but the capture. No prior art in the corpus: its `kerberos/` capture strips
  its encrypted parts and commits no keytab, so this is the first committed key, and the capture's
  `CAPTURE.md` says it protects only that realm. No marker.
- **D14. RFC 21 builds S6c, `gss`'s Kerberos side, here.** Agreed with Marco on 25 Nov in #5666's
  review: the RFC 22 implementation plan's epic 4, which was to build `gss`, is on the v1.1 roadmap
  and nobody builds it before this epic needs it, so this epic, the first in RFC 21's plan to need
  them, builds and prices what NFS needs: the package's first commit with `Mechanism` and `Context`,
  the Kerberos mechanism with `gsstest`'s initiator (T13.9), `Exchanges` (T13.10), `Identity`
  (T13.11) and RFC 4121's MIC token (T13.12), in the shape RFC 20 §4.4 gives both adapters, the same move #5666
  made for S0. NTLM, SPNEGO and their initiators stay in that epic, and so does what only they need:
  `Exchanges` holding an exchange across legs, since Kerberos completes in one (D2) and a second leg
  could only be tested here with a stub mechanism; `Identity`'s `Secret` arm and the anonymous and
  guest path. That epic keeps its figure until standup moves it, so the programme counts T13.9 to
  T13.12 twice until then. Prior art: `develop` already shares one Kerberos service between NFS and
  SMB (`internal/auth/kerberos`, RFC 20 Appendix B's §4.4 row). A `ponytail:` marker at
  `Exchanges.Step`'s one-leg refusal (T13.10); no other marker: the rest is ownership.

## 5. Target tree

```text
internal/adapter/gss/
  gss.go                  T13.9  Mechanism, Context (Evidence, Keys); T13.12 MIC, VerifyMIC; T13.3 Wrap, Unwrap
  krb5.go                 T13.9  Kerberos: RFC 2743 §3.1's framing lifted from develop's rpc/gss/framework.go, the AP-REQ to SignIn, the AP-REP from Keys; T13.5  each failure's cause kept (D10)
  krb5_test.go            T13.9  the exchange through memory.New, SignIn's errors, the capture's tokens; T13.5  each refusal's cause
  exchanges.go            T13.10 Exchanges over one leg
  identity.go             T13.11 Identity from a context
  mic.go                  T13.12 MIC, VerifyMIC (RFC 4121 §4.2.6.1), lifted from develop's verifier.go and integrity.go (Q3)
  wrap.go                 T13.3  Wrap, Unwrap (RFC 4121 §4.2.6.2), lifted from develop's privacy.go; the direction parameter
  cts.go                  T13.12 the keys derived once per context, HMAC-SHA1-96 in place; T13.3 AES-CTS in place (D11)
  mic_test.go             T13.12 vectors, capture tokens
  wrap_test.go            T13.3  vectors, capture tokens
  fuzz_test.go            T13.9  FuzzKrb5Token; T13.12 FuzzMICToken; T13.3 FuzzWrapToken
  gsstest/                T13.9  the Kerberos initiator; T13.12 its MIC, VerifyMIC; T13.3 its Wrap, Unwrap
pkg/vfs/vfstest/memory/
  memory.go               T13.9  a test realm's keytab for SignIn
internal/adapter/nfs/
  nfs.go                  T13.5  the clock to protocol.New
  export_test.go          T13.5  an adapter on a test clock
  nfs_gss_test.go         T13.5, T13.6, T13.7a, T13.7b  loopback rows
  wire/
    gss.go                T13.2  the credential and its encoder, rpc_gss_init_arg and _res, the integrity and privacy bodies, the auth_stat values, MAXSEQ
    fuzz_test.go          T13.2  FuzzGSSCred
    testdata/golden/      T13.1  rpcsec-gss-*.hex cut from the capture; T13.2
  protocol/
    gss.go                T13.4  the context table, the window lifted from develop's sequence.go; T13.5  the Security stage, the control table; T13.6  the protected bodies
    gss_test.go           T13.4, T13.5, T13.6
    stages.go             T13.5  checkAuth leaves RPCSEC_GSS to the stage; Route builds its Identity
    replay.go             T13.5  the key of a GSS call (D7)
    errors.go             T13.7a ErrExpired, ErrNotNegotiated, ErrNoSession, ErrNoTree
  ops/v4/errors.go        T13.7a ErrExpired
internal/adapter/adaptertest/
  nfsclient/gss.go        T13.5  INIT and calls at krb5; T13.6  krb5i, krb5p
  imports_test.go         T13.9  gss's clause: no protocol package, no identity component; NFS and SMB may import it
internal/node/
  nfs_gss_test.go         T13.8  RFC 18's rows on nodetest
test/pcap-corpus/
  nfs-record.sh           T13.1  the gss area (E2's script)
  nfs-gss/
    reference.pcap, reference.skel, CAPTURE.md, nfs.keytab  T13.1
```

## 6. Subtasks

### T13.1 knfsd's `RPCSEC_GSS` captures

**Subtask T13.1 estimate: 2 man-days.**

- **Track:** B. **Depends on:** S2.
- **Covers:** R33.
- **Deliverables:** `test/pcap-corpus/nfs-record.sh`'s `gss` area: the harness's KDC image under a realm made for
  the capture, knfsd exported `sec=krb5:krb5i:krb5p`, and the Linux client in a namespace of
  `netns.sh` mounting each flavour in turn, NFSv3 with MOUNT, then NFSv4.0 and NFSv4.1, each running
  `stat`, a small write and a read, then unmounting; `test/pcap-corpus/nfs-gss/` with
  `reference.pcap`, `reference.skel`, the `nfs/` keytab (D13) and `CAPTURE.md`; golden files cut by
  S0's cut script: an `INIT` call and its reply, a data call and reply at each service, a
  `DESTROY`. Consumed by T13.2 (credential and body vectors), T13.3 (token vectors) and T13.6 (the
  stage over captured calls), and by T13.9 (the initial token's framing) and T13.12 (MIC tokens).
- **Acceptance criteria:**
  - `CAPTURE.md` reproduces the capture from a clean host with the commands it lists.
  - Each golden file names its message and decodes with `tshark`'s RPCSEC_GSS dissector to the
    fields its name says.
  - The ticket in the captured `INIT` decrypts under the committed keytab, which T13.12's capture
    test does first: a keytab of another realm or version fails it there, so `wire` imports no
    Kerberos library to check it twice.
- **Tests:** `TestParseCaptured`, E2's, loads the new files (catches a file cut from another
  program). No test double.
- **Rules:** rule 8, the Linux client and knfsd against a real KDC; rule 7, knfsd, never
  `develop`'s adapter. The script runs by hand, as E2's does.

### T13.2 The `RPCSEC_GSS` codec in `wire`

**Subtask T13.2 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T13.1.
- **Covers:** R20, R31, R32, R33.
- **Deliverables:** `wire/gss.go`, decoded by hand beside `AUTH_SYS`, as RFC 21 §11 has the
  credential:
  ```go
  type GSSCred struct {
      Proc    uint32 // RPCSEC_GSS_DATA, _INIT, _CONTINUE_INIT, _DESTROY
      Seq     uint32
      Service uint32 // rpc_gss_svc_none, _integrity, _privacy
      Handle  []byte // into the record, at most 400 bytes with the rest of the body
  }
  func DecodeGSSCred(body []byte) (GSSCred, error)
  func AppendGSSCred(dst []byte, c GSSCred) []byte
  func DecodeGSSInitArg(args []byte) (token []byte, err error)
  func AppendGSSInitRes(dst, handle []byte, major, minor, window uint32, token []byte) []byte
  func GSSIntegBody(args []byte) (body, checksum []byte, err error) // rpc_gss_integ_data
  func GSSPrivBody(args []byte) (wrapped []byte, err error)         // rpc_gss_priv_data
  ```
  with the constants `GSSProcData` … `GSSProcDestroy`, `GSSSvcNone` … `GSSSvcPrivacy`,
  `AuthCredProblem` (13) and `AuthCtxProblem` (14) of RFC 5531's `auth_stat`, and `GSSMaxSeq` (`0x80000000`). `FuzzGSSCred` over
  the four decoders, against a second decoder written in the test from RFC 2203 §5, each decoded
  value re-encoded and decoded again to the same value. Consumed by T13.5's stage and control table,
  and by `nfsclient`'s GSS side, which encodes its credentials with `AppendGSSCred`.
- **Acceptance criteria:**
  - Each captured credential and body decodes to the fields `tshark` reads in it.
  - A credential of version other than 1, a handle running past its opaque, bytes left after the
    handle, and a body whose length runs past the arguments are refused before anything is
    allocated. The stage answers the credential's refusals `AUTH_BADCRED` (R21).
  - A `service` outside 1 to 3, and an `INIT` credential with a non-empty handle, are refused, which the stage answers `AUTH_BADCRED` (R21),
    so an out-of-range service never falls through to `rpc_gss_svc_none`.
- **Tests:** at the decoders T13.5 calls: the capture's golden files, and hand-written ones from
  RFC 2203 for `CONTINUE_INIT` and `DESTROY` if the capture lacks them (catch a field out of place,
  R33); the refusals above (catch a length read past the buffer, R31); `FuzzGSSCred` (catches a field
  the decoder drops or misreads that a re-encode exposes, R32). No test double.
- **Rules:** rule 2's target; rule 11, exported for `nfs/protocol` and `nfsclient`.

### T13.9 `gss`'s `Context` and the Kerberos mechanism, with `gsstest`'s initiator

**Subtask T13.9 estimate: 3.75 man-days.**

- **Track:** B. **Depends on:** T13.1.
- **Covers:** R31, R32, R33, R41, R43, R44, R45, R47.
- **Deliverables:** `internal/adapter/gss`'s first commit, RFC 20 §4.4's surface as far as a
  Kerberos context needs it (D14):
  ```go
  type Mechanism interface {
      Step(ctx context.Context, in []byte) (out []byte, done bool, err error)
      Context() *Context // once done
  }
  type Context struct {
      Evidence vfs.Evidence
      Keys     vfs.Keys // what SignIn returned; never in an Identity
      // MIC and VerifyMIC: T13.12; Wrap and Unwrap: T13.3
  }
  // Kerberos accepts one initial context token: the AP-REQ inside it goes to svc.SignIn
  // with step's Service, Transport and Client, and the AP-REP comes back framed.
  func Kerberos(svc vfs.Service, step vfs.SignInStep) Mechanism
  ```
  The token's framing (RFC 2743 §3.1's tag and length, Kerberos's OID, RFC 4121 §4.1's token ID)
  lifted from `develop`'s `rpc/gss/framework.go` (`extractAPReq`), not its `Krb5Verifier`;
  `gsstest`'s Kerberos initiator, which frames an AP-REQ the test mints with
  `identitytest.Realm` and checks the AP-REP under the keys it minted it with, exposing the
  initiator's `Context`; `memory.New` taking a test realm's keytab, so its `SignIn` accepts that
  realm's tickets; `FuzzKrb5Token` over the framing, against a parser written in the test from RFC
  2743 §3.1, each decoded token re-encoded to the same bytes; the import test's `gss` clause (no
  protocol package, no identity component; NFS and SMB may import it), with a seeded violation of
  each. Consumed by T13.10, T13.11, T13.12, T13.4 (the table holds `*gss.Context`), T13.5 (the
  control table) and `nfsclient`'s GSS side, and by the RFC 22 implementation plan's epic 4, whose
  SPNEGO carries this mechanism.
- **Acceptance criteria:**
  - An AP-REQ of `identitytest.Realm` for `nfs/`, framed by the initiator, completes in one `Step`
    through `memory.New`'s `SignIn`: `done`, an AP-REP the initiator accepts, and a `Context` whose
    `Evidence` names the ticket's principal and whose `Keys` are `SignIn`'s, `Keys.Session` the
    context key RFC 18 §3.1 names, once with an authenticator subkey and once without.
  - `SignIn`'s `ErrLogonFailure`, `ErrInvalid` and `ErrUnavailable`, a context key of a length
    other than AES-128's or AES-256's (D11), a token naming another
    mechanism's OID, and a token whose framing runs past its bytes are each an error, with no
    `Context` and no token out.
  - T13.1's captured `INIT` token unframes to the AP-REQ `tshark` shows, and the captured `INIT`
    replies carry an empty token: the Linux client asks for no mutual authentication, so knfsd
    sends no AP-REP and the capture cannot check one; the AP-REP is checked against `gsstest`'s
    initiator above.
  - The import test reports each seeded `gss` violation once, and passes NFS and SMB importing `gss`.
- **Tests:** at `Mechanism.Step` and `Context`, which T13.10 and T13.5 call: the exchange above
  through `memory.New` with the realm's keytab (catch a context key chosen otherwise than RFC 18
  §3.1 says, or an AP-REP the initiator refuses, R43, R44, R47); `SignIn`'s three errors through
  `vfstest.Faults` around `memory.New` (kind 3) and a principal with no record (catch an error that
  yields a context, R45); the capture's tokens (catch a framing Linux or knfsd does not use, R33);
  the truncated and foreign tokens (catch a length read past the buffer, R31); `FuzzKrb5Token`
  (R32); the import test's seeds (catch `gss` reaching a secret or a protocol, R41). No other test
  double: the tickets are the realm's, accepted by the real identity server.
- **Rules:** rule 7, the lifted framing; rule 8, the capture; rule 11, exported for `nfs/protocol`,
  `nfsclient` and SMB's sign-in.

### T13.10 `Exchanges` over one leg

**Subtask T13.10 estimate: 0.75 man-days.**

- **Track:** B. **Depends on:** T13.9.
- **Covers:** R42.
- **Deliverables:**
  ```go
  type Key string // the protocol's handle for an exchange: an RPCSEC_GSS context handle, an SMB session ID
  func NewExchanges() *Exchanges
  func (x *Exchanges) Step(ctx context.Context, key Key, newMech func() Mechanism, in []byte) (out []byte, done *Context, err error)
  var ErrNoExchange error // a continuation naming no exchange in progress
  ```
  A step with `newMech` starts an exchange and, once its mechanism is done, keeps nothing; one
  without names an exchange in progress, and with none is `ErrNoExchange`; a mechanism not done
  after its first leg is refused, with D14's `ponytail:` marker naming the upgrade (hold it under
  its key, bounded by the handshake deadline and the connection-state pool, when NTLM or SPNEGO
  takes a second leg). Consumed by T13.5's control table, and by the RFC 22 implementation plan's
  epic 4, which adds the second leg.
- **Acceptance criteria:**
  - An `INIT`'s token through `Step` with T13.9's mechanism returns its `Context`, and a later step
    under the same key without `newMech` is `ErrNoExchange` (D2).
  - A mechanism's error comes back as it is, and nothing is kept.
- **Tests:** at `Step`, which T13.5 calls, with T13.9's mechanism and `gsstest`'s initiator (catch
  an exchange kept once done, or a continuation that starts a new exchange, R42, D2). No test
  double.
- **Rules:** rule 9, D14's `ponytail:` marker; rule 11, exported for `nfs/protocol` and SMB.

### T13.11 `gss.Identity` from a context

**Subtask T13.11 estimate: 0.75 man-days.**

- **Track:** B. **Depends on:** T13.9.
- **Covers:** R44, R45, R46.
- **Deliverables:** RFC 20 §4.4's `gss.Identity`,
  `func Identity(c *Context, addr netip.Addr) (vfs.Identity, error)`, with no protocol argument, since
  a Kerberos context gives the same `Identity` to NFS and SMB, and no `SysCred`, since E3's Q1 (a)
  keeps `AUTH_SYS` in `nfs/protocol`: from a Kerberos context, `Proof` `Ticket`, the context's
  `Evidence`, no `Claims` and the client's address, `Protection` left for the protocol to set per request (D9); a nil
  context an error, never an anonymous `Identity`. Consumed by T13.5's `Route`, and by the RFC 22
  implementation plan's epic 4, which adds the `Secret` arm and the anonymous and guest path.
- **Acceptance criteria:**
  - The `Identity` of T13.9's context carries `Ticket`, the context's principal and `Expires`, no
    claims and the address given.
  - A nil context is an error.
  - No key reaches an `Identity`: `vfs.Identity` has no field for one, which the compiler holds.
- **Tests:** at `Identity`, which T13.5's `Route` calls, on a context from T13.9's exchange through
  `memory.New` (catch a principal or an expiry dropped, R46); a nil context (catches a missing
  context turned anonymous, R45). No test double.
- **Rules:** rule 13, a pure function of the context.

### T13.12 RFC 4121's `MIC` and `VerifyMIC` in `gss`

**Subtask T13.12 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T13.1, T13.9.
- **Covers:** R23, R28, R32, R33, R48.
- **Deliverables:** on `gss.Context`, set by T13.9's mechanism when a context is made:
  ```go
  MIC       func(msg []byte) ([]byte, error) // RFC 4121 §4.2.6.1, the checksum over msg where it lies (D11)
  VerifyMIC func(msg, tok []byte) error      // a peer's MIC token (Q3)
  ```
  over one implementation taking the direction (D11): the keys `gokrb5` derives once per context,
  HMAC-SHA1-96 written in place over the standard library, `MIC` lifted from `develop`'s
  `rpc/gss/verifier.go` and `VerifyMIC` from `integrity.go`'s `UnwrapIntegrity`, so `gsstest`'s
  Kerberos initiator gains its `MIC` and `VerifyMIC`; `VerifyMIC`, already in RFC 20 §4.4
  (Q3, #6239); `FuzzMICToken`, checking a parsed token against a parser written in the test from RFC 4121
  §4.2.6.1's layout and re-encoding its header and checksum to the same bytes. Consumed by T13.3
  (the keys and the direction), T13.5 (the header and reply verifiers), T13.6 (`krb5i`), and the
  RFC 22 implementation plan's epic 4 (SPNEGO's mechanism-list MIC over Kerberos).
- **Acceptance criteria:**
  - The Linux client's MIC tokens in T13.1's capture, its header verifiers and `krb5i` checksums,
    verify under the context key RFC 18 §3.1 names, taken from the capture: the authenticator's
    subkey, else the ticket's session key, since knfsd sends no AP-REP and so no acceptor subkey
    (T13.9);
    knfsd's verify at the initiator under the same key.
  - A token whose checksum, token ID, flags or filler is altered is refused, and so is a token of
    the acceptor's direction where the initiator's is expected.
  - `MIC` and `VerifyMIC` allocate the same bytes per call for a 4 KiB and a 1 MiB message.
- **Tests:** at `Context`, which T13.5 and T13.6 call: RFC 3962's vectors through the key
  derivation, and the published RFC 4121 MIC token vectors RFC 20 §4.4 names (catch a wrong key
  usage or a checksum over the wrong bytes, R28); the capture's tokens, the context key read from
  the capture's AP-REQ under T13.1's keytab by RFC 18 §3.1's choice (catch a token Linux
  sends that `gss` refuses, R33, a context key chosen otherwise, and a keytab of another realm or
  version committed with the capture); the altered tokens (catch a check skipped);
  the heap bytes per call over a fixed number of calls, `runtime.MemStats.TotalAlloc`'s growth
  divided by the count, for both at 4 KiB and 1 MiB, equal (catches a copy of the message, R23); `FuzzMICToken` (R32). No test double: the capture's tokens are a real peer's.
- **Rules:** rule 7, the lifted code; rule 9's `decision:` marker for D11 at `mic.go`; rule 4, the
  allocation check; rule 11, the two fields for `nfs/protocol` and SMB, after the RFC 20 change.

### T13.3 RFC 4121's `Wrap` and `Unwrap` in `gss`

**Subtask T13.3 estimate: 2.25 man-days.**

- **Track:** B. **Depends on:** T13.1, T13.12.
- **Covers:** R23, R27, R28, R32, R33.
- **Deliverables:** in `gss`, beside T13.12's `MIC`, on `gss.Context`:
  ```go
  Wrap      func(msg []byte) ([]byte, error)      // RFC 4121 §4.2.6.2, sealed in place: krb5p (D11)
  Unwrap    func(tok []byte) ([]byte, error)      // in place: the plaintext is a slice of tok
  ```
  and the constants `WrapHeadroom` and `WrapTailroom`, the bytes `Wrap` needs before the message
  and within its capacity after it, which T13.6's `ReplyLen` reserves (R26);
  over T13.12's direction and keys, lifted from `develop`'s `rpc/gss/privacy.go` for the token
  layout, with AES-CTS written in place over the standard library, so `gsstest`'s Kerberos
  initiator gains its `Wrap` and `Unwrap`; `FuzzWrapToken`, checking a parsed token against a
  parser written in the test from RFC 4121 §4.2.6.2's layout and re-encoding its header to the
  same bytes. Consumed by T13.6 (`krb5p`) and `nfsclient`'s GSS side through `gsstest`.
- **Acceptance criteria:**
  - The Linux client's Wrap tokens in T13.1's capture unwrap under T13.12's context key, and
    knfsd's unwrap at the initiator.
  - A token whose checksum, token ID, flags, filler or EC is altered is refused, the EC checked against
    the encrypted header copy (`develop`'s `privacy.go`); an unsealed token under `svc_privacy` is refused;
    one with a nonzero right rotation count unwraps.
  - For each type `SignIn` accepts, 17 and 18, a context minted under it round-trips `Wrap` and
    `Unwrap`, and `MIC` and `VerifyMIC` (D11).
  - `Wrap` then `Unwrap` in the other direction gives the message back; a token of the acceptor's
    direction is refused where the initiator's is expected.
  - `Wrap` and `Unwrap` allocate the same bytes per call for a 4 KiB and a 1 MiB message.
- **Tests:** at `Context`, which T13.6 calls: RFC 3962's AES-CTS vectors, one per length class,
  through the in-place cipher (catch a stolen block misplaced), and the published RFC 4121 Wrap
  token vectors (catch a wrong key usage, R28); the capture's tokens (catch a token Linux sends
  that `gss` refuses, R33); the altered tokens, an EC raised in the clear header and the Sealed flag cleared included (catch a
  check skipped, or `develop`'s two checks lost in the rewrite); the round trip per accepted type
  (catches a type `SignIn` and the mechanism accept that `gss` cannot protect); the heap bytes
  per call over a fixed number of calls for both at 4 KiB and 1 MiB, equal, as T13.12 counts them (catches a copy of the message, R23), skipped
  under `-race`, where `sync.Pool` drops its items and the count flakes, and run in
  `unit/adapter-allocs` instead, whose package list gains `./internal/adapter/gss/` (T13.12's
  allocation checks likewise, and T13.6's in `./internal/adapter/nfs/protocol/`, already on it);
  `FuzzWrapToken` (R32). No test double: the capture's tokens are a real peer's.
- **Rules:** rule 7, the lifted code; rule 9's `decision:` and `ponytail:` markers for D11; rule 4,
  the allocation check; rule 11, the two fields for `nfs/protocol`.

### T13.4 The context table

**Subtask T13.4 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T13.9.
- **Covers:** R1, R2, R3, R4, R5, R6, R9, R11.
- **Deliverables:** `protocol/gss.go`'s table, unexported, shared by every connection of the
  adapter, and the `Clock` it takes (D6), built here on a test clock; T13.5 has `protocol.New`
  build it and take the clock:
  ```go
  type gssContext struct { /* handle, *gss.Context, its principal, the window (D5), idle time */ }
  func newGSSTable(b *resources.Budget, c Clock, max int) *gssTable
  func (t *gssTable) reserve(tokenLen int) (*reservation, error)             // before SignIn: charges or refuses, evicts nothing (D8)
  func (t *gssTable) insert(r *reservation, g *gss.Context) (handle [16]byte) // after SignIn: evicts at the cap (R4), trims the charge (D3, D4, D8)
  func (t *gssTable) get(handle []byte) (*gssContext, bool)              // evicts the idle first
  func (t *gssTable) delete(handle []byte)
  func (c *gssContext) check(seq uint32, now time.Time) verdict          // after the header MIC: run, drop, or ctxProblem
  ```
  `max` is RFC 21 §10's 10 000, with its `ponytail:` marker beside the 8-hour idle time. Consumed by
  T13.5's stage and control table.
- **Acceptance criteria:**
  - A context is found by its handle from any connection, and from no other adapter instance.
  - The 10 001st context evicts the inserting principal's least recently used context, and the
    global least recently used only when that principal holds none; a reservation the budget
    refuses below the cap is refused, no context evicted (D8).
  - A context idle 8 hours on the clock is gone at the next `insert` or `get`; a `check` whose verdict
    is run alone moves its idle time and its place in either list; a dropped number and a `get`
    move neither; an `insert` or `get` evicts at most 16 idle contexts.
  - With the budget too small for one more context, `reserve` refuses and charges nothing; `insert` leaves charged only the lesser of the context's bound and its real size (D8).
  - In the window: a repeated or too-old number drops; one above advances it; one at or above
    `MAXSEQ`, or at or past the ticket's end, deletes the context.
  - Every deletion releases its reservation: the budget is back to zero once the table is empty.
  - A `check` that passes while another call deletes the context moves nothing: the deleted context
    is in no list, and the passing call's verdict is still run (D4).
- **Tests:** at the table T13.5 drives, on an injected clock (kind 1): a property test of random
  `insert`, `get`, `check` and clock steps against a model of RFC 21 §10's rules (catch an eviction
  of another principal's context, R4, a context served past 8 hours, R5, a window advanced by a
  drop, R6, a `get` that reorders a list, which leaves an idle context behind a fresher one at the
  tail, R5); `max` set to four, with two principals (catches eviction by insertion order, R4); the
  budget spent below the cap by one principal's contexts, then a `reserve`: refused, no context
  evicted (catches an innocent context evicted by a starved pool, or an eviction before `SignIn`
  has named the principal, D8); a budget below one context on an empty table (catches a context held
  uncharged, R3, D8); a reservation trimmed by `insert`, the budget read back (catches the bound kept
  as the charge, D8); a real `gss.Context` whose evidence past its reservation's bound — no real
  `SignIn` answers one, RFC 21 §10, so the test builds the context itself — `insert`ed, the
  reserved bytes read back equal the bound, the lesser of the two (catches a charge at the
  evidence's size, D8, RFC 24 §2.5); `MAXSEQ` and the ticket's end (R9); the budget's balance after
  every deletion (catches a leaked charge, R3). The race of D4, driven rather than hoped for: a
  pause hook set per instance from `export_test.go` holds one call between its window update and
  its move, another call's `check` takes the same context to `MAXSEQ` and deletes it, then the
  first is released; the first's verdict is run, both lists' lengths equal the map's, and the
  budget is zero (catches a deleted context linked back into a list, or its charge taken again,
  D4). A `-race` run of 64 goroutines over 1 000 contexts, some reaching `MAXSEQ`, ends with the
  lists' lengths equal to the map's and the budget zero once the table is emptied, and reports the
  mutex and block profiles (rule 4); the same run without `-race`, in `unit/adapter-allocs`, which already runs the table's
  package, `./internal/adapter/nfs/protocol/`, gives
  the profile D4's marker reads. No test double.
- **Rules:** rule 9's `ponytail:` markers of RFC 21 §10 and D4; rule 3, the
  `nfs_gss_contexts` producer, §1.2.

### T13.5 The `Security` stage and the control procedures at `krb5`

**Subtask T13.5 estimate: 5.25 man-days.**

- **Track:** B. **Depends on:** T13.2, T13.9, T13.10, T13.11, T13.12, T13.3, T13.4, T3.1, T3.2, T3.3, T3.4.
- **Covers:** R1, R2, R5, R6, R7, R8, R9, R10, R11, R12, R13, R14, R15, R16, R17, R18, R19, R20,
  R21, R22, R25, R34, R37, R39, R40.
- **Deliverables:**
  - `protocol/gss.go`: the stage implementing `core.Security`, set on every connection (D1). Its
    `Unwrap` decodes the credential, finds the context, checks the header MIC through `VerifyMIC`,
    then the window and ends through `check`, and attaches the context and service to the header,
    or refuses: `AUTH_BADCRED` for a body that does not decode or a version other than 1 (R21),
    `CREDPROBLEM` with no verifier for an unknown handle or a failed MIC, `CTXPROBLEM` for an ended
    context, a drop through a no-reply row of `Stages.Errors`; its `Wrap` writes the reply verifier,
    the `MIC` of the
    sequence number. T13.2's `ParseCall` passes a protected body whole, so for a `COMPOUND` at
    `krb5i` or `krb5p` the stage reads its minor version and tag from `Unwrap`'s output, through a
    `wire` helper, and sets them on the header before `Route`; without it such an NFSv4.1 call
    routes as minor version 0.
  - The control table (D2): `INIT` reserving its context's charge first (D8), then `INIT` and
    `CONTINUE_INIT` through T13.10's `gss.Exchanges.Step` with T13.9's
    Kerberos mechanism, whose `SignIn` names the NFS service, the NFS transport and the
    connection's address; on success a context in T13.4's table and RFC 2203's `rpc_gss_init_res`
    with the window 128 and the AP-REP, its verifier the `MIC` of the window; `DESTROY` deleting the
    verified context once its reply is wrapped; every failed `INIT` or `CONTINUE_INIT` whose token
    reached `gss.Exchanges` an accepted `rpc_gss_init_res` with the major status D10 maps it to; an
    oversize token `GSS_S_DEFECTIVE_TOKEN` in the same shape; D8's pool refusal `MSG_DENIED`
    `AUTH_ERROR` `AUTH_REJECTEDCRED`; an `rpc_gss_init_arg` that does not decode `GARBAGE_ARGS`.
  - `gss/krb5.go`: `Step` keeping each failure's cause as D10 has it, a change to T13.9's mechanism
    made here, inside this subtask's figure, since the control table is what reads the cause.
  - `stages.go`: `checkAuth` passing an `RPCSEC_GSS` credential to the stage, its `decision:`
    marker removed; `Route` building the `Identity` by `gss.Identity` (D9).
  - `replay.go`: D7's key.
  - `protocol.New` taking the clock (D6), `nfs.New` passing the host's, `export_test.go` building an
    adapter on a test clock.
  - `nfsclient/gss.go`, over `gsstest`'s initiator context:
    ```go
    type GSS struct{ /* the handle, the next sequence number, the initiator's context */ }
    func (c *Client) InitGSS(ctx context.Context, token []byte) (*GSS, Reply, error)
    func (c *Client) DoGSS(ctx context.Context, g *GSS, svc uint32, call Call) (Reply, error) // next sequence number; the reply's verifier checked
    func (g *GSS) Encode(call Call, proc, svc, seq uint32) []byte                            // one call's bytes, for a test to alter and Send
    ```
  - Consumed by T13.6, T13.7a, T13.7b, T13.8, E16's `e2e/kerberos` rows and E14's scripts under Kerberos.
- **Acceptance criteria:**
  - An `INIT` with a ticket of `identitytest.Realm` for `nfs/` answers a handle, the window 128 and
    an AP-REP the initiator accepts; a `GETATTR` at `krb5` then reaches its handler with `Ticket`,
    `None`, the ticket's principal, no claims and `127.0.0.1`.
  - A `cifs/` ticket, a replayed AP-REQ and a ticket under a key the service lacks are each
    `GSS_S_FAILURE`; an `INIT` token naming NTLM's or SPNEGO's OID (framed with the OID) is
    `GSS_S_BAD_MECH`; `SignIn` failing `ErrInvalid` is `GSS_S_DEFECTIVE_TOKEN` and failing
    `ErrUnavailable` is `GSS_S_FAILURE`. Each is an accepted `rpc_gss_init_res`, never
    `CREDPROBLEM`, with no context added and no guest call served.
  - `Step`'s error is `ErrLogonFailure` in every case and keeps its cause (D10): `SignIn`'s
    `ErrInvalid` or `ErrUnavailable` for `SignIn`'s two, `ErrInvalid` for a token the framing
    refuses, and the wrong-mechanism sentinel for another mechanism's OID; every other refusal
    matches none of the three.
  - An `rpc_gss_init_arg` that does not decode is `GARBAGE_ARGS`, and a credential of a version
    other than 1 is `AUTH_BADCRED` on an `INIT`, a `CONTINUE_INIT` and a data call.
  - A call whose XID, program, version, procedure or credential service is changed under an intact
    header MIC is `CREDPROBLEM`; a `CONTINUE_INIT` is `GSS_S_NO_CONTEXT` in an accepted
    `rpc_gss_init_res`, an established context it names left as it was.
  - An `INIT` as `host/<fqdn>@REALM` with no record sets up a context whose calls act as the
    share's anonymous principal on files (R40).
  - §13's context-table row holds over loopback (R34).
  - With the test clock at or past the ticket's end, the next call is `CTXPROBLEM` and the handle is
    then unknown, `CREDPROBLEM`.
  - A second adapter over the same `memory.New` answers a data call on the first's handle
    `CREDPROBLEM`, and no `INIT` adds a call to `vfstest.Mutations` other than its one `OpSignIn`.
  - An `AUTH_SYS` call on the same connection as `krb5` calls is served as before.
  - A protected NFSv4.1 `COMPOUND`'s header carries the minor version and tag read from its
    unwrapped body when it reaches `Route`, once T13.6 protects the body.
- **Tests:** over loopback through `core` on `memory.New`, with E3's scripted client and a test
  table whose one row records the `r.Call` its handler receives and makes one mutating call. Each
  `INIT` that reaches `SignIn`, failed ones included, records an `OpSignIn` in `vfstest.Mutations`
  (one D8 refuses at `reserve` records nothing), so every test below that counts its entries calls
  `Reset` after its `INIT`s:
  - the `Identity` on that `r.Call` (catches a principal or protection dropped between the stage and
    the handler, R16, R17, R39);
  - R34's `DESTROY`, window, `MAXSEQ`, count cap and reconnect steps, each asserting the reply and
    the table's state read back, the forged calls leaving `vfstest.Mutations` empty (catch an
    unauthenticated teardown, R10, a window moved by a forgery, R7, one principal evicting another,
    R4, a context keyed by connection, R2, a dropped or rejected call run, R8);
  - one call's bytes sent twice, then a fresh call: the only reply read is the fresh call's, and
    `vfstest.Mutations` holds one entry, and the context's idle time read back after the replay is
    the first send's (catches a replayed sequence number run or answered, R6, R8, or one that keeps
    a context alive, R5);
  - an `INIT` with the pool after built contexts: the connection-state `Budget` the adapter is
    handed built at the connection's fixed cost F (RFC 24 §4.4) plus one context's trimmed size T
    plus one `INIT`'s bound B (`resources.NewBudget`, RFC 24 §2.5; `SplitFor`'s 4 MiB floor does
    not apply to one a test builds, §2.4), one `INIT` built first so a wrongly-evicting refusal
    has something to lose; the next `INIT` held in `SignIn` by a fault-injection wrapper around
    the real one, a third `INIT` a `MSG_DENIED` `AUTH_ERROR` `AUTH_REJECTEDCRED` reply read on the
    connection with the reject_stat `AUTH_ERROR` asserted, nothing charged for it, and the built context still answering a call (catches a
    refusal that evicts a context, or one that loses the built one); the held `INIT` released and its context built,
    the `Budget` read back at F + 2T; the two contexts destroyed with valid `RPCSEC_GSS_DESTROY`s,
    the `Budget` at F; the same held `INIT`'s bytes sent again set up a context, so its
    authenticator never reached the replay cache (catches an `INIT` refused by timing rather
    than the pool, an `INIT` dropped unanswered, which leaves the client waiting its RPC timeout,
    a context held uncharged, or a charge taken after `SignIn`, D8); that context destroyed too,
    then a fresh `INIT` from the initiator, a new AP-REQ as `rpc.gssd`'s next upcall sends, sets
    up a context; an `INIT` token built past 64 KiB answered by an accepted `rpc_gss_init_res`
    whose major is `GSS_S_DEFECTIVE_TOKEN` with its context handle and token NULL and its
    verifier `AUTH_NONE` with no body (RFC 2203 §5.2.3.1), nothing
    charged and no `OpSignIn` recorded, so the refusal is answered before `SignIn` (#6774, D8),
    that reply asserted whole as in R34's failed cases;
  - the row's fifth case: five tokens built first, each `INIT` carrying its own authenticator so
    its own bound, the pool sized at the fixed cost F plus the four contexts' trimmed sizes plus
    the fifth token's own bound, T read back from one context built on a roomy `Budget` first, all
    five `INIT`s sent on one ticket so each context's trimmed size is the same, the count cap at
    its default (the case before it leaves the cap at four): all five built, the `Budget` read
    back at F plus five trimmed sizes (catches a charge never trimmed, R34);
  - two contexts sending one XID and the same arguments: two entries in `vfstest.Mutations`; one
    context retransmitting under a new sequence number: one; a `CREATE` whose connection is closed
    before its reply is read, retransmitted under a new sequence number on a new connection from
    another source port of the same address: one entry, and the retransmission answered the first
    reply (catch a cache key without the context, R18, or one that misses a retransmission, the
    port kept in it included, D7); these replace E3's T3.3 case where a GSS call is never cached;
  - the three refused tickets and a `SignIn` refusal from a principal with no record, each
    `GSS_S_FAILURE`, each reply asserted whole as in R34's failed cases (catch an error
    answered as a guest, R13, R39, or a ticket for another service, R12);
  - R34's failed cases, on a table holding one established context: `SignIn` failing
    `ErrLogonFailure`, `ErrInvalid`, then `ErrUnavailable`, through `vfstest.Faults` around
    `memory.New` (kind 3); an `INIT` whose token, framed with the OID, names NTLM's, then SPNEGO's
    OID; an `INIT` whose token lacks the `0x60` tag; and a `CONTINUE_INIT` naming the established
    context. In that order the majors are `GSS_S_FAILURE`, `GSS_S_DEFECTIVE_TOKEN`,
    `GSS_S_FAILURE`, `GSS_S_BAD_MECH` for both OIDs, `GSS_S_DEFECTIVE_TOKEN` and
    `GSS_S_NO_CONTEXT`. Each reply is asserted whole: accepted, its context handle and token NULL,
    its verifier `AUTH_NONE` with no body and its `gss_minor` 0. After each, no context is added,
    no guest call is served, the `Budget`'s reserved bytes read back at their value before the
    call, and a call on the established context is then served (catches a failure answered as a
    guest or as `CREDPROBLEM`, R13, a cause lost on the way to the status, a mechanism other than
    Kerberos accepted over NFS, D2, a charge kept by a failed exchange, D8, or a continuation that
    resets or replaces a context, D2);
  - an `rpc_gss_init_arg` that does not decode: `GARBAGE_ARGS`; a credential of version 2 on an
    `INIT`, a `CONTINUE_INIT` and a data call: `AUTH_BADCRED` (catches a decode failure or a
    version answered by an `rpc_gss_init_res`, R21);
  - at `Mechanism.Step`, which the control table calls: T13.9's refusal table in `krb5_test.go`,
    with a case for each framing refusal D10 lists. Its assertion that no failure also matches
    `ErrInvalid` or `ErrUnavailable` becomes a want per case: of those two and the wrong-mechanism
    sentinel, the error matches its cause and no other (catches a cause kept only as text, which
    would answer every failure `GSS_S_FAILURE`);
  - a valid call re-encoded with each of its XID, program, version, procedure, credential
    service, credential `seq_num`, `gss_proc` (`DATA` rewritten to `DESTROY`) and handle changed,
    the header MIC left intact: `CREDPROBLEM`, `vfstest.Mutations` empty and the
    window unchanged (catches a MIC over less than RFC 2203 §5.3.1's span, or a `krb5i` call
    downgraded to `krb5`, R22);
  - an `INIT` as `host/<fqdn>@REALM` with no record, then a `GETATTR` and a `CREATE`: the `r.Call`
    carries the machine principal, and the file is created as the share's anonymous owner (catches
    a machine name refused or mapped in the adapter, R40);
  - the ticket's end and `MAXSEQ` on the test clock (R9, R37 on `memory.New`);
  - the second adapter (catches a stored context, R1, R15);
  - the user's Kerberos name moved to another principal after `INIT`: the next call on the context
    still carries the first principal (catches a name mapped again, R14);
  - every `CREDPROBLEM` reply to a data call decoded as a denied reply, `AUTH_ERROR` with its
    `auth_stat`, which carries no verifier (RFC 5531 §9), and nothing after it (catches a refusal
    sent as an accepted reply or signed under a key nothing proved, R25); a failed `INIT` or
    `CONTINUE_INIT` whose token reached `gss.Exchanges` is the other shape, an accepted reply whose
    verifier is `AUTH_NONE`.
  - R12's clause that no adapter package reads a keytab is held by RFC 20's import test, which
    refuses `internal/identity` to every NFS package; R15's that no key reaches the core, by
    `Identity`, which has no key field.
  - `stages.go`'s refusal cases rewritten: a GSS credential that does not decode `AUTH_BADCRED`, a
    control procedure on a procedure other than `NULL` `AUTH_BADCRED` (R21, D2).
  - Each ends with `adaptertest.CheckLeaks`. No test double: tickets are the test realm's, accepted
    by the real identity server (§9, assumption 1).
- **Rules:** rule 9's `decision:` markers for D1, D2, D7, D8 and D10 (D10's two: the control
  table's rows and the version refusal), and `stages.go`'s removed;
  rule 11's exports above.

### T13.6 `krb5i` and `krb5p`

**Subtask T13.6 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T13.5.
- **Covers:** R16, R22, R23, R24, R26, R28.
- **Deliverables:** in the stage, `Unwrap` checking `rpc_gss_integ_data`'s checksum through
  `VerifyMIC`, or unwrapping `rpc_gss_priv_data` through `Unwrap` in place, checking that the body's
  sequence number is the credential's, and leaving `Args` the plain arguments; `Wrap` appending the
  checksum or sealing the results in place; `HeaderCodec.ReplyLen` growing by the service's overhead, at `krb5p` `gss.WrapHeadroom` and `WrapTailroom`;
  the refusal of a failed check as `GARBAGE_ARGS` with the request's sequence number signed and
  nothing sealed (R24). `nfsclient`'s `DoGSS` at both services. Consumed by T13.7a, T13.7b and E16.
- **Acceptance criteria:**
  - Calls at `krb5i` and `krb5p` reach the handler with `Integrity` and `Privacy`, and their replies
    verify and unseal at the client.
  - T13.1's captured `krb5i` and `krb5p` calls, replayed through the stage under their context's
    keys, give the arguments `tshark` decrypts.
  - A flipped byte in a protected body, or a body sequence number other than the credential's, is
    `GARBAGE_ARGS` with a verifier the client checks and no results.
  - A reply as large as `READ`'s at the transfer size fits the reservation `ReplyLen` made.
- **Tests:** the stage on golden and captured vectors with no socket: each message kind through
  `Unwrap` and `Wrap` and back (catch a transform missing for one kind, R28); the captured calls
  (catch a body framed otherwise than Linux frames it, R22); the flipped byte at each service
  (catches an unchecked body, R24); the stage's bytes per call at `krb5i` and `krb5p`, equal for a 4 KiB
  and a 1 MiB body, since `krb5i`'s checksum covers a whole `READ` reply (catches a copy, R23); over loopback, a `READ` of the largest size at `krb5p` (catches a
  reservation short of the wrapped reply, R26), and at each of `krb5`, `krb5i` and `krb5p` a MOUNT
  `MNT`, an NFSv3 `GETATTR` and `WRITE`, and an NFSv4.0 `COMPOUND` of `PUTFH`, `GETATTR` and
  `WRITE`, each reaching its handler with its `Identity` and its reply verified at the client
  (catch a program or a `COMPOUND` the stage leaves unwrapped, R16, R17, R22); a `krb5p` NFSv3
  `CREATE` whose connection closes before its reply is read, retransmitted under a new sequence
  number: the reply unseals at the client under the retransmission's sequence number to the first
  reply's results, and `vfstest.Mutations` holds one entry (catches a sealed reply cached and
  sealed again, or answered under the first send's sequence number, D7). The loopback tests end with
  `adaptertest.CheckLeaks`. No test double.
- **Rules:** rule 4, the allocation check and `CheckLeaks`; rule 8, the captured calls.

### T13.7a The rows a Kerberos caller meets: the error tables and NFSv3

**Subtask T13.7a estimate: 1.75 man-days.**

- **Track:** B. **Depends on:** T13.6, E4's T4.4 and T4.6, T11.1. Nothing of NFSv4's
  namespace or data path: T13.7b holds the rows that need it.
- **Covers:** R29 (its NFSv3 half), R30, R35.
- **Deliverables:**
  - `protocol.ErrorTable`'s rows for `ErrExpired`, `ErrNotNegotiated`, `ErrNoSession` and
    `ErrNoTree` in the NFSv3, MOUNT, NLM and NSM tables, and `ErrExpired` in `ops/v4/errors.go`, as
    D12 writes them (Q1), each with its golden reply; Q1's RFC 21 §11.5 text is in batch two's
    one RFC 21 pull request (§9).
  - Loopback rows in `nfs_gss_test.go`, on `memory.New` with users holding Kerberos names of
    `identitytest.Realm`: §13's §6.3 `sec=krb5` step, after E4's `AUTH_SYS` `MNT`; a `krb5` call on
    a share whose `MinProtection` is `Integrity` over NFSv3, and the same at `krb5i`; `AUTH_SYS`
    calls interleaved with `krb5` calls on one connection to a share requiring `Ticket` (D1).
  - Consumed by T13.7b, E16's totality test and `e2e/kerberos`.
- **Acceptance criteria:**
  - The `GETATTR` at `krb5` on the handle `MNT` returned over `AUTH_SYS` is served (R35).
  - `krb5` below `Integrity` is `AUTH_TOOWEAK` over NFSv3; `krb5i` is served (R29).
  - On a share requiring `Ticket`, each `AUTH_SYS` NFS call (`GETATTR`, `CREATE`) between `krb5`
    calls on one connection is `AUTH_TOOWEAK` and each `krb5` call is served; `NULL`, and MOUNT's
    `MNT` and `EXPORT` over `AUTH_SYS`, are still served (RFC 21 §6.3) (R29, D1).
  - Each new row maps its error, `core`'s unmapped-error counter staying 0.
- **Tests:** the loopback rows above, each against the reply a client decodes (catch a handle that
  skips the minimum or refuses Kerberos, R35, a protection mapped one level up, R29); the table
  cases per row, as E3's `TestEachTableMapsCoresRefusals` holds them (catch a row missing, R30).
  Each ends with `adaptertest.CheckLeaks`. No test double.
- **Rules:** rule 9's `decision:` markers for D12.

### T13.7b The rows a Kerberos caller meets: NFSv4.0

**Subtask T13.7b estimate: 1 man-days.**

- **Track:** B. **Depends on:** T13.7a, E5's T5.1, T5.4, T5.5 and T5.8, E7's T7.2.
- **Covers:** R19, R29 (its NFSv4.0 half), R36 (its `admin` steps).
- **Deliverables:** loopback rows in `nfs_gss_test.go`, on T13.7a's realm and shares: a `krb5`
  call on a share whose `MinProtection` is `Integrity` over NFSv4.0, and the same at `krb5i`;
  §8.1's `admin` steps over NFSv4.0, `tar xpf` replaced by a `SETATTR` of `owner` to another
  principal on a file the service made, the kernel's run being E16's and NFSv4's `CREATE` T5.6's;
  and an `INIT` to NFSv4.0 of `root@REALM` linked to nothing, which gets no context. The steps of a
  name linked to root are deferred (§1.2).
- **Acceptance criteria:**
  - `krb5` below `Integrity` is `NFS4ERR_WRONGSEC` over NFSv4.0; `krb5i` is served (R29).
  - As the `admin` principal, the `chown` and the read of the 0600 file succeed (R36).
  - As `root@REALM` linked to nothing, the context's `INIT` is refused (RFC 18 §4.2 step 4), so
    no call reaches the service (R19).
- **Tests:** the loopback rows above, each against the reply a client decodes (catch a protection
  mapped one level up over NFSv4, R29, an `admin` grant lost on the way to resolution, R36, and an
  unknown user name admitted, minted or mapped at sign-in, R19). Each ends with
  `adaptertest.CheckLeaks`. No test double.
- **Rules:** rule 14, `tar xpf` with a kernel client named for E16, and the steps of a name linked
  to root named in the plan's deferral ledger.

### T13.8 RFC 18's rows on the composed node

**Subtask T13.8 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T13.5, S5.
- **Covers:** R37, R38.
- **Deliverables:** `internal/node/nfs_gss_test.go`, on `nodetest` with the test realm's keytab as
  `identity.keytab` and the node's injected clock (§9, assumption 4), driving E3's scripted client
  through `InitGSS` and `DoGSS`: RFC 18 §10's "expiry" over `sec=krb5`, and "disable takes effect"'s
  NFS GSS half. No later subtask consumes it: it ends the epic.
- **Acceptance criteria:**
  - Past the ticket's `Expires`, the next request is `CTXPROBLEM`.
  - After bob is disabled, his next call is served until the identity `State` is applied, and every
    call after it is refused.
- **Tests:** the two rows (catch a context served past its ticket, R37, a cached caller outliving a
  disable, R38), each ending with `adaptertest.CheckLeaks`. No double: the node is real.
- **Rules:** rule 14: the SMB half of "disable takes effect" is the RFC 22 implementation plan's.

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 NFS test foundations in CI"]):::sync --> T13_1["T13.1 knfsd's RPCSEC_GSS captures"]
  T13_1 --> T13_2["T13.2 RPCSEC_GSS codec"]
  T13_1 --> T13_9["T13.9 gss Context, Kerberos mechanism, gsstest initiator"]
  T13_9 --> T13_10["T13.10 Exchanges over one leg"]
  T13_9 --> T13_11["T13.11 gss.Identity"]
  T13_1 & T13_9 --> T13_12["T13.12 MIC, VerifyMIC"]
  T13_1 & T13_12 --> T13_3["T13.3 Wrap, Unwrap"]
  T13_10 & T13_11 & T13_3 --> C0(["after T13.3: gss's Kerberos side for both adapters"]):::sync
  C0 --> R22E4(["RFC 22 plan E4: NTLM, SPNEGO"]):::sync
  T13_9 --> T13_4["T13.4 Context table"]
  T13_2 & T13_10 & T13_11 & T13_12 & T13_3 & T13_4 --> T13_5["T13.5 Security stage and control procedures at krb5"]
  E3(["E3: T3.1 to T3.4"]):::sync --> T13_5
  T13_5 --> C1(["after T13.5: krb5 contexts over loopback"]):::sync
  T13_5 --> T13_6["T13.6 krb5i and krb5p"]
  T13_6 --> T13_7a["T13.7a Rows a Kerberos caller meets: tables and NFSv3"]
  E11(["E11 T11.1 NLM and NSM tables"]):::sync --> T13_7a
  Eops(["E4: T4.4, T4.6"]):::sync --> T13_7a
  T13_7a --> T13_7b["T13.7b Rows a Kerberos caller meets: NFSv4.0"]
  E5ops(["E5: T5.1, T5.4, T5.5, T5.8; E7: T7.2"]):::sync --> T13_7b
  T13_5 --> T13_8["T13.8 RFC 18's rows on the composed node"]
  S5(["S5 composed in-process node"]):::sync --> T13_8
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T13.1 comes first: the capture is the riskiest piece, needing a KDC beside the kernel server and
client, and T13.2's, T13.9's, T13.12's and T13.3's vectors come from it. T13.2 follows on that
path. Then `gss`'s Kerberos side, S6c, built here (D14): T13.9, the package and the mechanism every
later subtask and the RFC 22 implementation plan's epic 4 build on, then T13.10 and T13.11, which
need only its `Context`, then T13.12 and T13.3, the per-message tokens. T13.4 needs only T13.9's
`Context` and can run beside T13.10 to T13.3. T13.5 joins them; T13.6 and T13.7a finish that branch before T13.8, which waits for S5. E3's,
E4's and E7's subtasks named in T13.5's and T13.7a's dependencies land on other tracks
before track B reaches them. T13.7b waits for E5's namespace and data path, track C's, so it
comes last, after T13.8.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T13.1, T13.2 | 3.5 | — | the reference capture and the codec its vectors anchor |
| 2 | T13.9, T13.10, T13.11 | 5.25 | PR 1 | `gss`'s first commit: the Kerberos mechanism and its initiator, `Exchanges` and `Identity`, reviewed by `gss`'s owners for both adapters |
| 3 | T13.12, T13.3 | 3.75 | PR 2 | RFC 4121's per-message tokens; RFC 20 §4.4's change is already in (#6239) |
| 4 | T13.4, T13.5 | 8.25 | PR 1, PR 3 | the table and the stage that drives it: Kerberos at `krb5` end to end |
| 5 | T13.6, T13.7a | 4.75 | PR 4 | integrity and privacy, and the rows that need them, with the RFC 21 §11.5 change |
| 6 | T13.8 | 1.5 | PR 4, S5 | RFC 18's rows on the composed node |
| 7 | T13.7b | 1 | PR 5, E5's T5.1, T5.4, T5.5, T5.8 | the NFSv4.0 rows, once E5 serves them |

A suggestion only: one pull request per subtask works as well; T13.4 can open beside PR 3 once PR 2
has merged, and PR 6 beside PR 5.

## 9. Open points

Questions pending the user's answer, but for Q1, decided by Lucian on 1 Dec 2026 under Marco's
agreement to each epic's recommended option, and Q3, settled. Each recommended option is written in
place above.

- **Q1. The rows of `ErrExpired`, `ErrNoSession`, `ErrNotNegotiated` and `ErrNoTree`** (D12, R30).
  **Decided** (Q1, its recommended option (b), by Lucian on 1 Dec 2026 under Marco's agreement to
  each epic's recommended option; batch two's RFC 21 pull request adds the row to RFC 21 §11.5).
  RFC 21 §11.5 leaves them "settled with the session and GSS tables", and E16's totality test pins
  them. The stage refuses an expired context before `Route` (R9), so `core`'s per-member check meets
  only a ticket that ends between unwrap and a member.
  In every option the NFSv3, MOUNT, NLM and NSM tables reject the RPC `RPCSEC_GSS_CTXPROBLEM`, as
  §10 answers an expired context: their call is one procedure, refused before it runs, and the
  client renews its context and resends. `ErrNotNegotiated`, `ErrNoSession` and `ErrNoTree` are
  never met in those tables, where every route resolves a credential and nothing negotiates, so
  they are the fault, as `ErrLogonFailure` is; NFSv4's three are E8's. The options differ in
  NFSv4's members' table, where a member cannot reject an RPC whose earlier members ran:
  - (a) `NFS4ERR_DELAY`, so the client's retry meets the expired context at unwrap and renews. It
    is not safe: the client resends the whole `COMPOUND`, and the members that ran before the
    refused one run again. Over NFSv4.0 nothing replays them (the owner's seqid already moved on a
    successful `OPEN`); over NFSv4.1 the retry takes a new sequence ID, so the slot's cached reply
    is not it. A `REMOVE` or `RENAME` then answers `NFS4ERR_NOENT`, and an exclusive `OPEN`
    `NFS4ERR_EXIST`, for work that was done.
  - (b) **Recommended:** `NFS4ERR_ACCESS`: the client does not resend, so nothing runs twice; the
    application sees `EACCES` once for that call, its earlier members' effects kept, and the next
    call meets the expired context at unwrap, `CTXPROBLEM`, and renews. The race is a ticket ending
    between unwrap and a member, so the wrong answer is rare and never a repeated change. Proposed
    for §11.5: "| `ErrExpired` — a ticket that ended after the call's header verified (§10) |
    `NFS4ERR_ACCESS` | the RPC is rejected `RPCSEC_GSS_CTXPROBLEM`; NLM likewise |".
  - (c) The fault everywhere, as never met: as (b) for what runs, the application seeing `EIO`
    rather than `EACCES`, and the race reported as a server fault, which it is not.
  Prior art: knfsd checks a context's expiry once, before dispatch (from memory), so it has no
  per-operation answer.
- **Q2. An expired context and RFC 18 §3.8's release calls** (R9). RFC 18 §3.1 and §3.8 let a
  context past `Expires` still run the calls that only release state; RFC 21 §10 deletes it and
  answers `CTXPROBLEM` at unwrap, so over NFS none runs.
  - (a) **Recommended:** RFC 21 §10 governs `RPCSEC_GSS`: the client releases what it holds under a
    new context, since NFS's state belongs to its client and owners, not to a context. RFC 18 §3.8
    gains: "Over `RPCSEC_GSS`, which has no re-authentication, RFC 21 §10 deletes an expired context
    at unwrap; the client releases its state under a new one."
  - (b) Keep the context past `Expires` for release calls only and answer the rest `CTXPROBLEM`:
    contradicts §10's deletion, keeps a dead key in memory, and needs the stage to know each
    operation's role before `Route`.
  Prior art: knfsd answers an expired context `RPCSEC_GSS_CTXPROBLEM` (from memory, not checked).
- **Q3. Checking a client's MIC token** (D11, T13.12). Settled (a): `VerifyMIC` is on `gss.Context`,
  beside `MIC`, `Wrap` and `Unwrap`, in the programme's RFC 20 §4.4 amendment. RFC 20 §4.4's `gss.Context` has `MIC`, which
  makes a token, and `Wrap` and `Unwrap`, but the header verifier and `krb5i`'s checksum are a
  client's MIC tokens to check (RFC 2203 §5.3), and RFC 20 names no field for it. `develop`'s
  `rpc/gss/integrity.go` already checks one (`UnwrapIntegrity`).
  - (a) **Recommended:** `VerifyMIC func(msg, tok []byte) error` beside `MIC`, lifted from
    `UnwrapIntegrity` with the rest of the per-message code in T13.12, in RFC 20 §4.4 (merged in #6239) with its comment "RFC 4121: a peer's MIC token, the `RPCSEC_GSS` verifier and `krb5i`";
    SPNEGO's check of the mechanism-list MIC over Kerberos, in the RFC 22 implementation plan's
    epic 4, can call it too.
  - (b) `Unwrap` checks MIC tokens too, telling them from Wrap tokens by the token ID: no new field,
    one field with two meanings.
- **Q4. The `require_kerberos` boot refusal** (§1.2). The RFC 20 implementation plan's deferral
  ledger gives it here: v1 refused to boot when a share required Kerberos, Kerberos was off and an
  NFS adapter was enabled. In v2 no setting switches Kerberos off, the keytab is a live secret set
  through the API (RFC 23 §3.5), and an adapter may not read it (RFC 20 §4.4).
  - (a) **Recommended:** not built; the ledger row closes by decision. On a node holding no key,
    every `INIT` is `GSS_S_FAILURE` in an accepted `rpc_gss_init_res` (`SignIn`'s `ErrUnavailable`) and every `AUTH_SYS` call on the share
    `AUTH_TOOWEAK`, which is v2's answer; a warning that a share requires Kerberos with no key held
    would be identity's health, the RFC 18 implementation plan's.
  - (b) A start check in `nfs.New` refusing to serve while a share requires `Ticket` and no key is
    held: needs a service call RFC 17 lacks, and keys can arrive after start, so it would refuse a
    node an operator is about to fix.

Assumptions on other plans, and what is settled with the other epics' documents:

1. Settled by D14: `identitymem` passes no secrets today, so `memory.New`'s `SignIn` answers
   `ErrUnavailable`; T13.9 gives `memory.New` a test realm's keytab, inside its figure.
2. Settled with E8's document: its T8.5 writes `ErrNotNegotiated`, `ErrNoSession` and `ErrNoTree`
   in NFSv4's members' table by its D6 (`NFS4ERR_OP_NOT_IN_SESSION` for `ErrNoSession`, the fault for
   the other two); E3's §1.2 gave all four to "E8 and E13", and this epic writes `ErrExpired` in
   every table and the three in the NFSv3, MOUNT, NLM and NSM tables (T13.7a).
3. Settled by D14: T13.9's Kerberos initiator in `gsstest` exposes the context it sets up, so
   T13.12 and T13.3 give it the initiator's `MIC`, `VerifyMIC`, `Wrap` and `Unwrap`.
4. S5's `nodetest` takes a keytab as `identity.keytab` and an injected clock that the identity
   server's `State` follows, as E7's T7.6 assumes it takes a directory; if not, T13.8's rows move to
   E16's T16.3, which accepts them with the composed node's other identity rows, and this figure
   falls by T13.8's.
5. Settled with E14's document: E14 writes no Kerberos script, since its scripts speak only
   `AUTH_SYS` (its §9, point 3); T13.5's `RPCSEC_GSS` side of `nfsclient` is the trigger its
   proposed ledger row names. E16's T16.3 drives the composed node's Kerberos rows through T13.5's
   calls.
6. Settled: E3's Q1 is answered (a), as it recommends: `gss.Identity` has no `AUTH_SYS` arm, no
   `SysCred` and no protocol argument (RFC 20 §4.4's amendment), and T13.9 is `gss`'s first commit.

Gaps, not questions:

- The figure is 28 man-days against the plan's 16: T13.1's capture with a KDC, T13.12's and
  T13.3's in-place crypto that `gokrb5` lacks (D11), less what lifting `develop`'s per-message code
  and window saves, T13.8's composed-node rows, and S6c's 6.5 man-days, T13.9 to T13.12 less what
  `MIC` takes off T13.3 (D14), were not separate items before. The plan's epic 13 lines carry the
  new figure; its programme and track totals are not recomputed here and reconcile when the
  breakdown pull requests merge.
- E3 caches no `RPCSEC_GSS` call and leaves its key here (its R46); T13.5 adds the GSS arm and
  replaces E3's T3.3 case that a GSS call is never cached (D7).
- Which pull request carries which RFC change: Q3's RFC 20 §4.4 `VerifyMIC` merged in #6239;
  `Wrap` and `Unwrap` on `gss.Context` are in RFC 20 already; PR 3 waits for no RFC change.
  Q1's RFC 21 §11.5 row is in batch two's one RFC 21 pull request, beside E10's and E12's §11.5
  rows; E11's NLM cells are in its own pull request. Q2's RFC 18 §3.8 sentence goes in batch
  two's one RFC 18 pull request on develop, if agreed. D1 reads RFC 20 §4.7's stage-table row "GSS where the
  flavour is `RPCSEC_GSS`, else nil" per call, since the flavour is a call's and the stages a
  connection's; the row's rewording, "GSS on every connection, passing a call of another flavour
  unchanged", is already RFC 20 §4.7's text.
