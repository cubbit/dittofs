# Epic 4: SMB adapter v2 authentication mechanisms

**Sources:** [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.4 (the `gss` package, its
pieces table for SMB and its tests); [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §4.1 (signing
in, the mechanism list, the `CHALLENGE`, sessions in setup);
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §3.1, §3.3, §3.5 and §3.6 (their wire halves);
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.1 (`Principals`).
**Track:** B.
**Epic 4 estimate: 5 subtasks, 14.5 man-days.**
**Depends on:** sync point **S2, SMB test foundations in CI**, for the codec and vector tests;
sync point **S6a, local sign-in**, for every test in which an NTLM `SignIn` succeeds; sync point
**S6b, directory sign-in**, for Kerberos against a directory.
**Blocks:** E5, whose `SESSION_SETUP` drives these mechanisms; sync point **S4, a guest session over
loopback**.

---

## 1. Goal

Epic 4 gives the SMB adapter everything it needs to turn the security tokens of a
`SESSION_SETUP` into a security context: NTLM, SPNEGO, the SMB side of Kerberos, exchanges
that last more than one leg, and the `Identity` a context yields. It is pure wire work: every
secret and every directory stays behind `vfs.Service`'s `SignIn`. The `gss` package, its
Kerberos mechanism, `Context`, the RFC 4121 tokens and the Kerberos test initiator are already
on `develop`, built for the NFS adapter; this epic extends them. That is why the estimate is below
the 17.5 man-days of RFC 22's plan. That plan's T4.6, the test initiators, is delivered inside
T4.2 and T4.4, beside the code each one tests.

**At the end of the epic:**

- an NTLMv2 sign-in completes in process, inside SPNEGO and as a bare NTLMSSP message;
- a Kerberos sign-in completes inside SPNEGO, with the mechanism list protected;
- an exchange left unfinished is dropped, and a connection holds at most 64 of them;
- no failed sign-in ever yields a guest or anonymous session.

### 1.1 In scope

`Exchanges` across legs; the NTLM and SPNEGO mechanisms; the Kerberos mechanism as SMB drives
it; the `CHALLENGE`'s names, read through a new `ServerNames` call; `Identity` for an NTLM
context and for an anonymous one; the NTLM and SPNEGO test initiators.

### 1.2 Out of scope

- `SESSION_SETUP`, the session registry, re-authentication, binding, expiry and the status each
  refusal answers: E5.
- Signing, sealing and key derivation from `Keys.Session`: E3.
- Which shares a keyless session reaches: E6.
- Ticket and NTLM response verification, the PAC, pass-through: RFC 18's component, behind
  `SignIn`.
- RFC 4121 `Wrap` and `Unwrap`: used by NFS only.

### 1.3 Names used here

- **E1**, interfaces: the SMB adapter's public surface.
- **E3**, protocol core: negotiation, signing and encryption.
- **E5**, sessions: `SESSION_SETUP`, the session registry, re-authentication and binding.
- **E6**, tree connects: share connection and its confinement.
- **S1**, interfaces frozen: E1's exported surface no longer changes.
- **S2**, SMB test foundations in CI: the registered suites, harness and golden files run from
  every pull request.
- **S4**, a guest session over loopback: a client signs in to the adapter over TCP.
- **S6a**, local sign-in: `SignIn` succeeds for a local user.
- **S6b**, directory sign-in: `SignIn` succeeds for a directory's user and ticket.
- **RFC 22 S9**, an invariant of RFC 22: the adapter keeps no durable state of its own.

## 2. General rules for each epic

1. **Independent unit tests, under `-race`.** Each epic carries its own unit tests. It may use
   another epic's implementation once that has landed, `memory.New`, `vfstest.Faults` and
   `vfstest.Null`, the SMB handler harness and its golden files, `gsstest`'s initiators, and
   RFC 20's `testproto` and leak checks. A handler is tested as RFC 20 §7.2 says: on
   `memory.New`, each error an injected one through `vfstest.Faults`, the one-call rule read
   from `memory.New`'s record of mutating calls. A stage is tested without a socket, on
   specification vectors. A loopback row runs over real TCP through `core`. Test at the layer that
   consumes a value (`CLAUDE.md`, "Verifying a change"): a credit grant on the reply the client
   reads, a share flag on the `TREE_CONNECT` reply, a name on the listing that shows it.
2. **Fuzz tests where relevant.** Go native fuzzing on every decoder of bytes a peer sent: each
   command's request, the transform header, negotiate and create contexts (`DHnQ`, `DH2Q`, `DH2C`,
   `RqLs`, `AppInstanceId`), access and share masks, `LOCK` elements, security descriptors, the
   information classes and control-code inputs a client sends, NTLM, SPNEGO and Kerberos tokens, NDR,
   and the `Adapter`-bytes decoder fed truncated, corrupt, older and newer bytes (RFC 22 §16.6).
   The SMB2 header, `NextCommand` included, is RFC 20's plan's T6.1's codec and fuzz target.
   Seeded with golden vectors and reference captures. The property: accepted as a valid neutral
   request or refused, never a panic, never an allocation past the protocol's cap (RFC 20 §5.2, A8),
   never a misread value.
3. **Observability follows RFC 25 and RFC 20 §10.** Every metric, span and log key lives in `core`;
   SMB code records none and supplies names through its tables, so a request's span is
   `adapter.smb.<COMMAND>` (RFC 22 §16.7). RFC 22 §16.7's rows are RFC 20 §10.1's `adapter_` series
   with `protocol="smb"`, recorded by `core` as their producers land. RFC 22 §19's `smb_` series are
   recorded only as RFC 20 §10 or RFC 22 §19 comes to say; until one does, no subtask adds a recorder
   to SMB code. No label, span attribute or log line carries a path, a name, a SID, a principal or a
   client address (RFC 25 §5.4).
4. **Leaks, allocations and profiles.** Every test that runs the pipeline ends with RFC 20's leak
   check, `adaptertest.CheckLeaks` over `internal/prof` (RFC 20's plan, T2.4). RFC 20 §6.10's codec
   gates hold at 0 allocations for `READ`, `WRITE` and `QUERY_INFO` decode and encode, each
   registered in the per-change `unit/adapter-allocs` cell by the subtask that writes it; signing
   and encryption work in place. A change to the session registry or the `FileId` tables reports
   its mutex and block profiles (RFC 20 §6.9).
5. **Known failures shrink.** A test of `smbtorture`, `smbtorture/kerberos` or `wpts` that turns
   green leaves its suite's `known.yaml` in the same change: `dt` fails a run in which a listed test
   passes. Those suites stay off on `feat/storage-v2` until the cutover turns them on; `unit` and
   `e2e` keep no `known.yaml`, so a test there lands green with the subtask that makes it pass.
6. **v2 ignores v1.** v1 is today's `internal/adapter/smb` and `pkg/adapter/smb`, which RFC 20's
   first epic deletes. Nothing is copied from it but what RFC 20 Appendix B keeps: the Kerberos,
   SPNEGO and NTLM mechanism code, lifted from `develop`'s history into `gss`. Behaviour comes from
   RFC 22 and MS-SMB2, never from what v1 did, and RFC 20's import test fails any import of a path
   v1 used.
7. **Real dependencies for properties of those dependencies.** No fake stands in for what the real
   thing does: MS-SMB2's, MS-FSCC's and MS-DTYP's published examples and Samba captures for bytes,
   never vectors made by the codec under test (RFC 20 §5.4); real TCP over loopback for sockets; the
   composed node for a fault below the server; smbtorture, WPTS, fsfuzz, the Linux and macOS clients
   and Windows for what a client does. `memory.New` stands in only for the service behind a handler or
   `gss`, sign-in included, and `vfstest.Faults` only for an error it answers (RFC 20 §4.4, §7.2;
   RFC 18 §10's "Who stands in for what"). RFC 22 §18's "What must not stand in" holds: a single
   node fails no cross-node row, a client that never lets a break time out fails no break row, and a
   failover test that flushes first fails no durability row.
8. **Translate, never decide.** A handler makes at most one mutating service call, beside those
   RFC 20 §4.3 leaves outside that rule (amendments A2 and A5), and branches on no file attribute,
   mode or ACL to decide whether an operation is allowed (RFC 20 §4.3 and its invariant A5); a
   precondition its row carries is the pipeline's (A15). Every mapping of RFC 22 §16 is a pure
   function of the request and the record's `Adapter` bytes, total over its inputs, with a named
   refusal and never a default. SMB keeps nothing durable but those bytes (RFC 22 S9), and what only
   the service can decide is a missing service operation, raised against RFC 17, never a sequence in
   a handler.
9. **Code comment conventions** (`CLAUDE.md`, "Code comments"). A source comment describes the
   code's behaviour and references nothing outside it: no issue or pull request numbers, no CI,
   runner or OS names, no ids from planning documents (epics, subtasks, synchronisation points,
   decisions). A `ponytail:` marker records a knowingly simple implementation, naming its ceiling
   and the upgrade path. A `decision:` marker records deliberate behaviour, naming the rule, why it
   holds and the evidence that would overturn it. RFC 22's notes go at their code sites: its
   `decision:` notes, from old dialects refused (§3.1) to a drain's refusal answered by an interim
   (§16.5), and its `ponytail:` notes on one credit target and hold floor (§3.3), three RPC services
   (§5.2) and the break backoff (§6.3), each where the code that implements it is.
10. **A test must be able to fail.** Keep a test only if a plausible change would make it fail and
    nothing else would catch that change: not the compiler, not the diff, not a later epic's tests.
    A golden vector from a specification or a capture can fail where a round trip cannot (RFC 20
    §5.4); the import test's call-site and file-size rules prove they can by reporting their seeded
    violations. A review rule no test can check stays a review rule.
11. **A symbol is exported only if an interface uses it.** The public surface is RFC 20's:
    `pkg/adapter/smb.New` and `settings.SMB`. Inside, a symbol is exported only for the package that
    calls it: `smb/protocol`'s request state for `smb/ops`, `smb/wire`'s codecs for `smb/ops` and the
    scripted client, RFC 20 §4.4's `gss` surface, RFC 19 §5.1's and RFC 20 §4.9's `translate`
    functions. What E1 exports is frozen at S1. A symbol `core` lacks is added to RFC 20 §4.7 first,
    by a pull request to the RFC.
12. **Each subtask creates only what it declares.** No empty package and no stub without a caller:
    no `ops/` row, `ioctl/` code, `dcerpc` interface, `translate` function or callbacks method
    before the subtask that fills it and calls it. A package, a stage or a test helper lands with
    its first consumer.
13. **Nothing deferred is lost.** A subtask that leaves out part of an RFC 22 obligation, or of a
    row of RFC 20's deferral ledger it took over, names it in its epic document with the owner that
    brings it back.

### 2.1 How the rules apply

| Rule | Subtasks | How |
| --- | --- | --- |
| 1 Unit tests | all | every requirement below but R2 to R5 has a test that can fail, under `-race` |
| 2 Fuzz | T4.2, T4.4 | the NTLM messages and the SPNEGO tokens are decoders of peer bytes; Kerberos framing is fuzzed already |
| 3 Observability | none | `gss` records nothing; sign-in spans and logon events are identity's |
| 4 Leaks and allocations | T4.1 | the drop on close and on timeout leaves no goroutine or timer behind |
| 5 Known failures | none | no suite reaches these mechanisms until E5 sets a session up |
| 6 v2 ignores v1 | T4.2, T4.4 | the NTLM and SPNEGO code is lifted from `develop`'s history; behaviour comes from RFC 22 and the specifications |
| 7 Real dependencies | T4.2, T4.3, T4.4 | MS-NLMP's and RFC 4178's vectors and captured client exchanges, never bytes made by the code under test |
| 8 Translate, never decide | T4.5 | `gss` builds the `Identity` from what `SignIn` proved and maps no principal |
| 9 Comments | all | |
| 10 A test must fail | all | each test below names the bug it catches |
| 11 Exports | T4.1, T4.2, T4.4 | only what the SMB adapter and the test initiators call |
| 12 Only what is declared | all | |
| 13 Nothing deferred is lost | all | §1.2 and §9 name each owner |

## 3. Requirements and invariants

**Failures, identity and secrets**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Every `SignIn` error and every refused token is the logon failure, never a guest or anonymous session | MUST NOT | RFC 20 §4.4; RFC 18 §3.1, §3.6 | T4.1, T4.2, T4.4, T4.5 |
| R2 | The adapter maps no principal to numeric IDs or SIDs, applies no squashing and decides no privilege | MUST NOT | RFC 20 §4.4 | T4.5 |
| R3 | An `Identity` is built afresh for each request from the context it runs under, through `gss.Identity` | MUST | RFC 20 §4.4 | T4.5 |
| R4 | `gss` holds no secret, reads no keytab and opens no connection to a KDC, domain controller or directory | invariant | RFC 20 §4.4 | T4.2, T4.3, T4.4 |
| R5 | Session and signing keys stay in the gateway node's memory: never stored, never sent to another node | MUST NOT | RFC 22 §4.1 | T4.2, T4.3 |
| R6 | A null and a guest session are anonymous: proof `None` and no key | MUST | RFC 18 §3.6 | T4.5 |
| R23 | An `AUTHENTICATE` is null, guest or a sign-in by RFC 22 §4.1's test; an empty user name with any other response, and another name with an empty response, fail | MUST | RFC 22 §4.1 | T4.5 |
| R24 | With NTLM off, a null or guest sign-in makes no `SignIn` and is still set up | invariant | RFC 22 §4.1 | T4.5 |

**Exchanges**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R7 | Each SMB connection has its own `Exchanges`, keyed by session ID; a leg on another connection finds none | invariant | RFC 20 §4.4 | T4.1 |
| R8 | At most 64 exchanges in setup on a connection, re-authentication and binding outside the count | bound | RFC 22 §4.1 | T4.1 |
| R9 | An exchange whose next leg has not arrived within 60 s is removed, and so are all on a closed connection; a later leg finds none | bound | RFC 22 §4.1 | T4.1 |

**NTLM**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R10 | NTLMv1 and LM are refused | MUST | RFC 22 §4.1; RFC 18 §3.5 | T4.2 |
| R11 | `NEGOTIATE` and `CHALLENGE` are answered by the adapter and never reach `SignIn` | invariant | RFC 18 §3.1 | T4.2 |
| R12 | The three messages' bytes reach `SignIn` exactly as they crossed the wire, with no decoded MIC or `MsvAvFlags` beside them | invariant | RFC 22 §4.1; RFC 18 §3.1 | T4.2 |
| R13 | The `CHALLENGE`'s `MsvAvNbComputerName` is `identity.netbios_name` | MUST | RFC 18 §3.5 | T4.2 |
| R14 | The `CHALLENGE` carries the AV pairs and `TargetName` of RFC 22 §4.1's table, and `MsvAvTimestamp`, read through `ServerNames` for each one and kept by none | invariant | RFC 22 §4.1; RFC 17 §3.1 | T4.2 |

**Kerberos**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R15 | The AP-REQ reaches `SignIn` with the connection's address, the SMB transport and the `cifs` service, so a ticket's address list can be enforced | MUST | RFC 22 §4.1; RFC 18 §3.3 | T4.3 |
| R16 | The reply token is `SignIn`'s `Keys.APRep` unchanged, and `Keys.Session` is kept whole | invariant | RFC 18 §3.1 | T4.3 |

**SPNEGO**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R17 | A bare NTLMSSP message is taken as NTLM and answered bare | invariant | RFC 22 §4.1 | T4.4 |
| R18 | When the mechanism chosen is not the first offered, the first answer asks for `mechListMIC` and the sign-in fails without one that verifies | MUST | RFC 22 §4.1 | T4.4 |
| R19 | It is required too when a verified `AUTHENTICATE` marks a MIC in `MsvAvFlags` | invariant | RFC 22 §4.1 | T4.4 |
| R20 | A `mechListMIC` that is present verifies, required or not, over the list's DER as the client sent it, and the server answers with its own | MUST | RFC 22 §4.1 | T4.4 |
| R21 | An anonymous or guest sign-in exchanges no `mechListMIC` | invariant | RFC 22 §4.1 | T4.4 |
| R25 | Kerberos's two OIDs count as one mechanism | invariant | RFC 22 §4.1 | T4.4 |
| R26 | When Kerberos needs one more leg for the `mechListMIC`, the session stays in setup until it verifies | invariant | RFC 22 §4.1 | T4.4 |

**Tests the RFC asks for**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | The package carries each mechanism's initiator, used only by tests: Kerberos with no KDC, NTLM against the in-memory service, SPNEGO with fallback and the mechanism-list MIC | test row | RFC 20 §4.4 | T4.2, T4.4 |

R2 to R5 are review rules: no test of `gss` can fail on them.

## 4. Decisions this epic takes

- **D1, one `Exchanges` per SMB connection.** The connection owns it and closes it, so no lock
  or table is shared between connections. NFS holds no exchange: `NewExchanges()` and its
  one-leg `Step` with an empty key stay as they are, and SMB gets its own constructor with a
  count and a wait. A `ponytail:` marker names the ceiling, one timer per exchange in setup, at
  most 64 per connection; a single sweeper replaces it if a profile shows the timers.
- **D2, when `MsvAvFlags` is read.** SPNEGO reads it after `SignIn` has succeeded, from the
  `NTResponse` the proof has then authenticated, so no decision rests on unproven bytes.
- **D3, one seam for the names.** `ServerNames` is added to `identity.Authenticator` and to
  `vfs.Principals` with its four names and the joined flag, and replaces reading the computer
  name off the identity server.

## 5. Target tree

```text
internal/adapter/gss/
  exchanges.go      T4.1  exchanges across legs, bounds, close
  ntlm.go           T4.2  NTLM mechanism
  ntlmmsg.go        T4.2  NTLMSSP message codec and AV pairs
  krb5.go           T4.3  what SMB needs beyond the NFS use
  identity.go       T4.5  the NTLM and anonymous cases
  spnego.go         T4.4  negotiation, fallback, mechListMIC
  ntlmsign.go       T4.4  NTLMSSP signature
  gsstest/          T4.2  NTLM initiator, T4.4 SPNEGO initiator
pkg/identity/       T4.2  ServerNames
pkg/vfs/            T4.2  Principals.ServerNames
internal/vfs/       T4.2  delegation
internal/identity/  T4.2  ServerNames; identitymem with a key provider and a logon sink
```

## 6. Subtasks

### T4.1 Exchanges across legs

**Subtask T4.1 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** nothing.
- **Covers:** R1, R7, R8, R9.
- **Deliverables:** a constructor beside `NewExchanges()` taking the count, the wait and a clock;
  `Step` holding a
  mechanism that is not done under its `Key`; `Drop(Key)`; `Close()`; `ErrTooManyExchanges`,
  apart from the logon failure so the caller can answer insufficient resources; a way to step
  an exchange for an established session outside the count, at most one for a session. NFS's
  one-leg use is unchanged.
- **Acceptance criteria:**
  - A second leg continues the same mechanism; any mechanism error removes it.
  - Two legs on one key never step one mechanism at once.
  - After `Close`, every `Step` fails and nothing is held.
- **Tests:** a fake two-leg mechanism: the 65th new exchange is refused and a finished one frees
  its place (catches a count that never falls); a second leg at 59 s passes and at 61 s finds
  none, on an injected clock (catches the wrong bound or one measured from the first leg);
  a re-authentication and a binding step while 64 are
  held, and a second one for the same session is refused (catches them counted or unbounded);
  concurrent legs on one key under `-race`; NFS's existing sign-ins, run concurrently (catches
  them contending for the empty key); the leak check after `Close` (catches a timer left
  running).

### T4.2 NTLM mechanism and the server's names

**Subtask T4.2 estimate: 5 man-days.**

- **Track:** B. **Depends on:** S2; S6a for a sign-in that succeeds.
- **Covers:** R1, R4, R5, R10, R11, R12, R13, R14, R22.
- **Deliverables:** `NTLM(svc vfs.Service, step vfs.SignInStep, challenge source) Mechanism`; the
  NTLMSSP codec for `NEGOTIATE`, `CHALLENGE` and `AUTHENTICATE`, fuzzed; `ServerNames` on
  `identity.Authenticator`, `vfs.Principals`, `internal/vfs` and the identity server (D3), with
  its `vfs.Op` and name, the timing wrapper of `internal/vfs` and the three wrappers of
  `pkg/vfs/vfstest`; `identitymem` given a key provider, a logon sink and a user with an NT
  hash, so an NTLM `SignIn` can succeed in memory, unless RFC 18's plan's epic 4 or E3 has
  added them by then; `gsstest.NTLM(user, password, domain)`, able to corrupt the MIC, built on
  `identitytest`'s NTLMv2 response.
- **Acceptance criteria:**
  - An 8-byte challenge from a random source, never reused between exchanges.
  - A 24-byte `NtChallengeResponse` and an LM-only response are refused.
  - A field whose offset or length runs past the message is refused, never a panic.
  - `ServerNames` failing fails the exchange; no default name is made up.
- **Tests:** MS-NLMP 4.2's vectors and a captured Linux and Windows exchange decoded (catches a
  codec that agrees only with itself); the `CHALLENGE`'s AV pairs checked joined and not joined,
  and again after `identity.netbios_name` changes (catches a cached name); a wrong password and
  an unknown user, both the logon failure; the `NEGOTIATE` leg makes no `SignIn` (catches it handed on); an NTLMv1 response and an LM-only
  one, both refused
  (catches the old proofs accepted); the initiator against MS-NLMP's vectors (catches one that
  agrees only with the acceptor); a whole sign-in against the in-memory service; the decoder
  fuzz target.

### T4.3 Kerberos inside SMB's exchange

**Subtask T4.3 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** S2; S6b for a ticket from a directory.
- **Covers:** R4, R5, R15, R16.
- **Deliverables:** the existing `Kerberos` mechanism driven with `Transport` SMB and `Service`
  cifs; whatever a captured `smbclient --use-kerberos` AP-REQ needs that the NFS captures did not.
- **Acceptance criteria:**
  - The capture is accepted unchanged.
  - `Keys.Session` of an AES-256 context is 32 bytes.
- **Tests:** the captured exchange as the vector, since the test initiator cannot disagree with
  the mechanism (catches a framing only our initiator produces); tickets from a test keytab
  through the in-memory `SignIn`, with and without an authenticator subkey (catches the wrong
  context key); the step `SignIn` receives carries the address, transport and service (catches a
  dropped address list check).

### T4.4 SPNEGO and the mechanism list

**Subtask T4.4 estimate: 5 man-days.**

- **Track:** B. **Depends on:** T4.1, T4.2, T4.3, T4.5.
- **Covers:** R1, R4, R17, R18, R19, R20, R21, R22, R25, R26.
- **Deliverables:** `SPNEGO(...) Mechanism`, offering Kerberos first and NTLM as fallback,
  accepting a bare NTLMSSP token; the `NegTokenInit` and `NegTokenResp` codec, fuzzed;
  `mechListMIC` verified and produced, over Kerberos with `Context.VerifyMIC` and `MIC`, over
  NTLM with the NTLMSSP signature of MS-NLMP 3.4.4 keyed from `Keys.Session`, the client's
  checked under the client-to-server keys and the server's made under the server-to-client ones;
  Microsoft's Kerberos OID answered with the OID the client offered; `gsstest.SPNEGO(...)`, able
  to corrupt the `mechListMIC` and the mechanism list.
- **Acceptance criteria:**
  - A Kerberos exchange that needs one more leg for the MIC is not done until it verifies.
  - The NTLM signature's key state is left as MS-SPNG 3.2.5.1 says.
- **Tests:** MS-NLMP's signature vectors; with a MIC flagged, `mechListMIC` intact, altered and
  removed, only the first succeeds; a Kerberos-first client falling back with no `mechListMIC`,
  and a Kerberos-first list rewritten to NTLM alone with a MIC flagged, both refused (catches a downgrade); a bare
  NTLMSSP exchange succeeds (catches refusing the Linux client); a mechanism not first gets
  `request-mic` (catches a MIC never asked for); a MIC present and not required is verified and
  answered; an anonymous and a guest sign-in succeed with none, and with a wrong one (catches a
  keyless sign-in refused); Kerberos under Microsoft's OID offered first asks for none; a
  Kerberos sign-in with a MIC is not done before the leg that verifies it; Kerberos with no KDC
  and fallback to NTLM, end to end (catches two halves that drifted apart); the token fuzz
  target. Over Kerberos, an altered
  `mechListMIC` and a list rewritten under a genuine one are both refused (catches a MIC accepted
  unverified).

### T4.5 Identity from an NTLM context, and keyless sessions

**Subtask T4.5 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T4.2.
- **Covers:** R1, R2, R3, R6, R23, R24.
- **Deliverables:** `Identity` answering proof `Secret` for an NTLM context and `Ticket` for a
  Kerberos one, with the evidence's expiry; the anonymous context an empty `AUTHENTICATE` yields,
  proof `None`, no key, no `SignIn`; the null and guest classification of RFC 22 §4.1, made before
  any `SignIn`.
- **Acceptance criteria:**
  - An anonymous context has a nil key in every field of `Keys`.
  - A nil context stays the logon failure, never an anonymous `Identity`.
- **Tests:** the proof of each mechanism's context (catches an NTLM session passing a share that
  asks for a ticket); an `AUTHENTICATE` with a user name and a wrong response yields no context
  (catches a failure turned anonymous); the empty message, `guest` with the empty password's
  response, `guest` with a wrong password, another name with an empty response and an empty name
  with a response, only the first two keyless (catches a mistyped password turned guest); the
  first two again with NTLM off; `SignIn` answering `ErrUnavailable` and `ErrInvalid` through
  `vfstest.Faults` yields no context (catches an outage turned into a guest session).

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 SMB test foundations"]):::sync --> T4_2["T4.2 NTLM and names"]
  S2 --> T4_3["T4.3 Kerberos for SMB"]
  S6a(["S6a local sign-in"]):::sync -.-> T4_2
  S6b(["S6b directory sign-in"]):::sync -.-> T4_3
  T4_1["T4.1 Exchanges"] --> T4_4["T4.4 SPNEGO"]
  T4_2 --> T4_4
  T4_3 --> T4_4
  T4_2 --> T4_5["T4.5 Identity"]
  T4_5 --> T4_4
  T4_4 --> C1(["E5 can drive a sign-in"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T4.1, T4.2 | 6.5 | S2 | legs and the first mechanism that needs them |
| 2 | T4.3, T4.4, T4.5 | 8 | PR 1 | negotiation over both mechanisms, proven end to end |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **Linux guest mounts.** `mount -o guest` sends no user name, so it is a null session and
  reaches no guest share; `username=guest,password=` does. What Windows sends for a guest
  request has not been captured.
- **An anonymous session's key.** RFC 22 §4.1 and RFC 18 §3.6 give it none; clients and
  smbtorture's anonymous encryption tests derive one from NTLM's all-zero base key. This epic
  follows the RFCs.
- **Pending text.** `ServerNames`, the `CHALLENGE`'s table, bare NTLMSSP, the `mechListMIC`
  rules, the guest classification and one `Exchanges` per connection are cited here as the RFC pull request that carries
  them writes them, pending #8665.
- **The connection's fixed charge.** RFC 24 §4.4 proposes 64 KiB, a handshake in progress
  included. 64 sessions in setup, each keeping the client's first message, can hold more, and no
  RFC caps that message. RFC 24's measurement settles it.
