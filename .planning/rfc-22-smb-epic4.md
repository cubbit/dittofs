# Epic 4: SMB adapter v2 authentication mechanisms

**Sources:** [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.4 (the `gss` package, its
pieces table for SMB and its tests); [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §4.1 (signing
in, the mechanism list, the `CHALLENGE`, sessions in setup);
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §3.1, §3.3, §3.5 and §3.6 (their wire halves);
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.1 (`Principals`);
[RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §4.4 (the pool charge of a sign-in waiting
for its next leg).
**Track:** B.
**Epic 4 estimate: 5 subtasks, 14.5 man-days.**
**Depends on:** sync point **S2, SMB test foundations in CI**, for the codec and vector tests;
sync point **S6a, local sign-in**, for every test in which an NTLM `SignIn` succeeds; sync point
**S6b, directory sign-in**, for Kerberos against a directory; E6's T6.4, before T4.3.
**Blocks:** E5, whose `SESSION_SETUP` drives these mechanisms; sync point **S4, a guest session over
loopback**.

---

## 1. Goal

Epic 4 gives the SMB adapter everything it needs to turn the security tokens of a
`SESSION_SETUP` into a security context: NTLM, SPNEGO, the SMB side of Kerberos, exchanges
that last more than one leg, and the `Identity` a context yields. It is pure wire work: every
secret and every directory stays behind `vfs.Service`'s `SignIn`. The `gss` package, its
Kerberos mechanism, `Context`, the RFC 4121 tokens and the Kerberos test initiator are already
on `develop`, built for the NFS adapter; this epic extends them, so the estimate counts only what
is left. The NTLM and SPNEGO test initiators are built in T4.2 and T4.4, beside the code each one
tests.

**At the end of the epic:**

- an NTLMv2 sign-in completes in process, inside SPNEGO and as a bare NTLMSSP message;
- a Kerberos sign-in completes inside SPNEGO, with the mechanism list protected;
- an exchange left unfinished is dropped, and a connection holds at most 64 sessions in setup;
- no failed sign-in ever yields a guest or anonymous session.

### 1.1 In scope

`Exchanges` across legs; the NTLM and SPNEGO mechanisms; the Kerberos mechanism as SMB drives
it; the `CHALLENGE`'s names, read through a new `ServerNames` call; `Identity` for an NTLM
context and for an anonymous one; the NTLM and SPNEGO test initiators.

### 1.2 Out of scope

- `SESSION_SETUP`, the session registry, re-authentication, binding, expiry and the status each
  refusal answers: E5.
- Signing, sealing and key derivation from `Keys.Session`: E3, which also holds the derived keys
  and the preauthentication hash in the node's memory only.
- Building the `Identity` afresh for each request, in the SMB `Router` stage (RFC 20 §4.4): E5.
- The handshake deadline that also bounds a connection until its first session is set up, null
  and guest included: RFC 20's core, which E5 lifts with `Established`.
- Which shares a keyless session reaches: E6.
- Ticket and NTLM response verification, the PAC, pass-through: RFC 18's component, behind
  `SignIn`.
- RFC 4121 `Wrap` and `Unwrap`: used by NFS only.

### 1.3 Names used here

- **E3**, protocol core: negotiation, signing and encryption.
- **E5**, sessions: `SESSION_SETUP`, the session registry, re-authentication and binding.
- **E6**, tree connects: share connection and its confinement.
- **S2**, SMB test foundations in CI: the registered suites, harness and golden files run from
  every pull request.
- **S4**, a guest session over loopback: a client signs in to the adapter over TCP.
- **S6a**, local sign-in: `SignIn` succeeds for a local user.
- **S6b**, directory sign-in: `SignIn` succeeds for a directory's user and ticket.

## 2. How the general rules apply

The rules are [the plan's general rules for each epic](rfc-22-smb-plan.md#15-general-rules-for-each-epic).

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, **Independent unit tests, under `-race`** | all | every requirement below but the review rules named under §3 has a test that can fail ([Writing tests](../CLAUDE.md#writing-tests)) |
| rule 2, **Fuzz tests where relevant** | T4.2, T4.4 | the NTLM messages and the SPNEGO tokens are decoders of peer bytes; Kerberos framing is fuzzed already |
| rule 3, **Observability follows RFC 25 and RFC 20 §10** | none | `gss` records nothing; sign-in spans and logon events are identity's |
| rule 4, **Leaks, allocations and profiles** | T4.1 | the drop on close and on timeout leaves no goroutine or timer behind |
| rule 5, **Known failures shrink** | none | no suite reaches these mechanisms until E5 sets a session up |
| rule 6, **v2 ignores v1** | T4.2, T4.4 | the NTLM and SPNEGO code is lifted from `develop`'s history; behaviour comes from RFC 22 and the specifications |
| rule 7, **Real dependencies for properties of those dependencies** | T4.2, T4.3, T4.4 | MS-NLMP's and RFC 4178's vectors and captured client exchanges, never bytes made by the code under test |
| rule 8, **Translate, never decide** | T4.5 | `gss` builds the `Identity` from what `SignIn` proved and maps no principal |
| rule 9, **Code comment conventions** | all | [Code comments](../CLAUDE.md#code-comments) |
| rule 10, **A test must be able to fail** | all | each test below names the bug it catches ([Verifying a change](../CLAUDE.md#verifying-a-change)) |
| rule 11, **A symbol is exported only if an interface uses it** | T4.1, T4.2, T4.4, T4.5 | only what the SMB adapter and the test initiators call |
| rule 12, **Each subtask creates only what it declares** | all | |
| rule 13, **Nothing deferred is lost** | all | §1.2 and §9 name each owner |

## 3. Requirements and invariants

**Failures, identity and secrets**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Every `SignIn` error and every refused token is the logon failure, never a guest or anonymous session | MUST NOT | RFC 20 §4.4; RFC 18 §3.1, §3.6 | T4.1, T4.2, T4.4, T4.5 |
| R2 | The adapter maps no principal to numeric IDs or SIDs, applies no squashing and decides no privilege | MUST NOT | RFC 20 §4.4 | T4.5 |
| R3 | `gss.Identity` builds a neutral `Identity` from a context and keeps nothing between calls, so one can be built afresh for each request | MUST | RFC 20 §4.4 | T4.5 |
| R4 | `gss` holds no secret, reads no keytab and opens no connection to a KDC, domain controller or directory | invariant | RFC 20 §4.4 | T4.2, T4.3, T4.4 |
| R5 | The session, signing, encryption and decryption keys and the preauthentication hash stay in the gateway node's memory: never stored, never sent to another node | MUST NOT | RFC 22 §4.1 | T4.2, T4.3 |
| R6 | A null and a guest session are anonymous: proof `None` and no key | MUST | RFC 18 §3.6 | T4.5 |
| R7 | An `AUTHENTICATE` is null, guest or a sign-in by RFC 22 §4.1's test; an empty user name with any other response fails in the adapter; another name with an empty response goes to `SignIn`, which refuses it | MUST | RFC 22 §4.1 | T4.5 |
| R8 | With NTLM off, a null or guest sign-in makes no `SignIn` and is still set up | invariant | RFC 22 §4.1 | T4.5 |
| R31 | The adapter's own refusal of an empty user name sent with a response is reported through `Keyless`; identity counts it, emits its folded logon event, and the throttle never sees it. A null and a guest session are E5's to report, since only `SESSION_SETUP` knows whether one was set up, and whether a re-authentication would change its session's kind | MUST | RFC 18 §3.6; RFC 22 §4.1 | T4.5 |

**Exchanges**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | Each SMB connection has its own `Exchanges`, keyed by session ID; a leg on another connection finds none | invariant | RFC 20 §4.4 | T4.1 |
| R10 | At most 64 exchanges in setup on a connection; an unfinished re-authentication or binding is outside the count, at most one a session on each connection; what each waiting one keeps is charged to the connection-state pool, and one the pool refuses is not held | bound | RFC 22 §4.1; RFC 24 §4.4 | T4.1 |
| R11 | An exchange whose next leg has not arrived within 60 s is removed, and so are all on a closed connection; a later leg finds none | bound | RFC 22 §4.1 | T4.1 |

**NTLM**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R12 | NTLMv1 and LM are refused | MUST | RFC 22 §4.1; RFC 18 §3.5 | T4.2 |
| R13 | `NEGOTIATE` and `CHALLENGE` are answered by the adapter and never reach `SignIn` | invariant | RFC 18 §3.1 | T4.2 |
| R14 | The three messages' bytes reach `SignIn` exactly as they crossed the wire, with no decoded MIC or `MsvAvFlags` beside them | invariant | RFC 22 §4.1; RFC 18 §3.1 | T4.2 |
| R15 | The `CHALLENGE`'s `MsvAvNbComputerName` is `identity.netbios_name` | MUST | RFC 18 §3.5 | T4.2 |
| R16 | The `CHALLENGE` carries `MsvAvTimestamp` and the AV pairs and `TargetName` of RFC 22 §4.1's table, whose names are read through `ServerNames` for each `CHALLENGE` and kept by none | invariant | RFC 22 §4.1; RFC 17 §3.1 | T4.2 |

**Kerberos**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R17 | The AP-REQ reaches `SignIn` with the connection's address, the SMB transport and the `cifs` service, so a ticket's address list can be enforced | MUST | RFC 22 §4.1; RFC 18 §3.1, §3.3 | T4.3 |
| R18 | The reply token carries `SignIn`'s `Keys.APRep` bytes unchanged inside the mechanism's framing, there is none when `APRep` is empty, and `Keys.Session` is kept whole | invariant | RFC 18 §3.1 | T4.3 |

**SPNEGO**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R19 | A bare NTLMSSP message is taken as NTLM and answered bare | invariant | RFC 22 §4.1 | T4.4 |
| R20 | When the mechanism chosen is not the first offered, the first answer asks for `mechListMIC` and the sign-in fails without one that verifies | MUST | RFC 22 §4.1 | T4.4 |
| R21 | It is required too when a verified `AUTHENTICATE` marks a MIC in `MsvAvFlags` | invariant | RFC 22 §4.1 | T4.4 |
| R22 | A `mechListMIC` that is present verifies, required or not, over the list's DER as the client sent it, and the server answers with its own | MUST | RFC 22 §4.1 | T4.4 |
| R23 | An anonymous or guest sign-in exchanges no `mechListMIC` | invariant | RFC 22 §4.1 | T4.4 |
| R24 | Kerberos's two OIDs count as one mechanism | invariant | RFC 22 §4.1 | T4.4 |
| R32 | Every `NEGOTIATE` response names the server's mechanisms: Kerberos, under both OIDs and first, only while a key is held for a `cifs` name, and NTLM always; which is read through `ServerNames` for each one | MUST | RFC 22 §4.1 | T4.4 |
| R25 | When Kerberos needs one more leg for the `mechListMIC`, the session stays in setup until it verifies | invariant | RFC 22 §4.1 | T4.4 |

**Tests the RFC asks for**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R26 | The package carries each mechanism's initiator, used only by tests: Kerberos with no KDC, NTLM against the in-memory service, SPNEGO with fallback and the mechanism-list MIC | test row | RFC 20 §4.4 | T4.2, T4.4 |
| R27 | Sessions in setup: the 65th first leg is refused, a leg past 60 s finds none, a closed connection holds none, an abandoned re-authentication or binding times out too | test row | RFC 22 §16.6 | T4.1 |
| R28 | Mechanism list: a MIC intact, altered and removed, a Kerberos-first fallback and a rewritten list, a bare NTLMSSP exchange | test row | RFC 22 §16.6 | T4.4 |
| R29 | `CHALLENGE` names, joined and not joined, and after `identity.netbios_name` changes | test row | RFC 22 §16.6 | T4.2 |
| R30 | Keyless sessions: which `AUTHENTICATE` is null, guest or a logon failure | test row | RFC 22 §16.6 | T4.5 |

The wire statuses of R27 to R30 are E5's to assert, and what a keyless session reaches is E6's.
R2, R3 and R5 are review rules: no test of `gss` can fail on them. Of R4, the import test's `gss`
clause (`internal/adapter/adaptertest/imports_test.go`) refuses any identity component outside
test files, and the rest is a review rule.

## 4. Decisions this epic takes

- **D1, one `Exchanges` per SMB connection.** The connection owns it and closes it, so no lock
  or table is shared between connections. NFS holds no exchange: `NewExchanges()` and its
  one-leg `Step` with an empty key stay as they are, and SMB gets its own constructor with a
  count, a wait and the pool's budget. A `ponytail:` marker names the ceiling, one timer per
  unfinished exchange: at most 64 in setup per connection, and one more for each session re-authenticating or binding; a
  single sweeper replaces it if a profile shows the timers. Prior art in
  the repository: the `gss` package's one-leg `Exchanges`, which NFS uses.
- **D2, when `MsvAvFlags` is read.** SPNEGO reads it after `SignIn` has succeeded, from the
  `NTResponse` the proof has then authenticated, so no decision rests on unproven bytes. A
  `decision:` marker goes where `MsvAvFlags` is read. Prior art: none found.
- **D3, one seam for the names.** `ServerNames` is added to `identity.Authenticator` and to
  `vfs.Principals` with its four names and the joined flag, and replaces reading the computer
  name off the identity server. A `decision:` marker goes on `ServerNames`: the names are read
  for each `CHALLENGE` and never kept. Prior art in the repository: `Server.ComputerName`, the
  read-only answer it replaces.
- **D4, when NTLM takes Kerberos's place.** A server with no key for a `cifs` name does not have
  Kerberos, which `ServerNames` tells before the first answer: it chooses NTLM if the client offered
  it, with the list's MIC required. No answer of `SignIn` is followed by another mechanism. RFC 22
  §4.1 states it, and a `decision:` marker goes on `SPNEGO`. Prior art: Samba's
  acceptor goes on to the client's next mechanism when one has no domain information to work with
  ([`auth/gensec/spnego.c`](https://github.com/samba-team/samba/blob/master/auth/gensec/spnego.c),
  `gensec_spnego_server_negTokenInit_step`).
- **D5, what `NEGOTIATE` names.** The mechanisms the server has at that moment, which
  `ServerNames` tells: it gains `Kerberos`, true while identity holds a key for a `cifs` name, so
  one read serves the `CHALLENGE` and the list and no call is added to the service. A `decision:`
  marker goes on `negotiateReply`. Prior art: Samba names Kerberos only with a keytab, and with
  one its list is this one byte for byte
  (`internal/adapter/smb/wire/testdata/golden/samba-session-negotiate210-reply.hex`).

## 5. Target tree

```text
internal/adapter/gss/
  exchanges.go      T4.1  exchanges across legs, bounds, close
  ntlm.go           T4.2  NTLM mechanism
  ntlmssp.go        T4.2  NTLMSSP message codec and AV pairs
  gss.go            T4.2  Context.Proof; T4.5 Context.Guest
  krb5.go           T4.2  Proof of a Kerberos context; T4.3 what SMB needs beyond the NFS use
  identity.go       T4.2  answers the context's proof; T4.5 the anonymous cases
  spnego.go         T4.4  the server's list, negotiation, fallback, mechListMIC
  ntlmsign.go       T4.4  NTLMSSP signature
  gsstest/          T4.2  NTLM initiator, T4.4 SPNEGO initiator
internal/adapter/smb/ops/  T4.4  the list in NEGOTIATE's reply
pkg/identity/       T4.2  ServerNames; T4.4 ServerNames.Kerberos
pkg/vfs/            T4.2  Principals.ServerNames
pkg/vfs/vfstest/    T4.2  ServerNames in the three wrappers
internal/vfs/       T4.2  delegation
internal/identity/  T4.2  ServerNames; identitymem with a key provider and a logon sink
internal/node/      T4.2  tests moved off Server.ComputerName
test/integration/ad-dc/  T4.2  tests moved off Server.ComputerName
```

## 6. Subtasks

### T4.1 Exchanges across legs

**Subtask T4.1 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** none.
- **Covers:** R1, R9, R10, R11, R27.
- **Deliverables:** a constructor beside `NewExchanges()` taking the count, the wait and
  the connection-state pool's budget; `Step` holding a
  mechanism that is not done under its `Key` and charging what it keeps, a number the mechanism
  reports after each leg; `Drop(Key)`; `Close()`;
  `ErrTooManyExchanges`, for a full count or a refused charge,
  apart from the logon failure so the caller can answer insufficient resources; a way to step
  an exchange for an established session outside the count, at most one for a session on a connection. NFS's
  one-leg use is unchanged.
- **Acceptance criteria:**
  - A second leg continues the same mechanism; any mechanism error removes it.
  - Two legs on one key never step one mechanism at once.
  - After `Close`, every `Step` fails and nothing is held.
  - An exchange is not timed out while one of its legs runs, and its place is freed once.
- **Tests:** a fake two-leg mechanism: the 65th new exchange is refused and a finished one frees
  its place (catches a count that never falls); a second leg at 59 s passes and at 61 s finds
  none, on the host clock in a `testing/synctest` bubble (catches the wrong bound or one measured from the first leg);
  a re-authentication and a binding step while 64 are
  held, and a second step under the same key continues that exchange and holds no second one
  (catches them counted or unbounded);
  one of those left past 60 s is gone, its next leg finds none and another one can start (catches
  an exchange outside the count that is never timed out);
  a second leg sent to another connection's `Exchanges` under the same key finds none (catches a
  table shared between connections); concurrent legs on one key under `-race` (catches an
  unguarded context); NFS's existing sign-ins, run concurrently (catches
  them contending for the empty key); the leak check after `Close` (catches a timer left
  running); a mechanism held inside a leg while the bubble's clock passes 60 s, under `-race`:
  the leg finishes and the count is right (catches a context returned for a removed exchange, or
  a place freed twice); a budget too small for one exchange refuses its first leg and holds
  nothing, and after a finished, a timed-out and a closed exchange the budget holds no byte
  (catches an exchange held uncharged, or a charge never released).

### T4.2 NTLM mechanism and the server's names

**Subtask T4.2 estimate: 5 man-days.**

- **Track:** B. **Depends on:** S2; S6a for a sign-in that succeeds.
- **Covers:** R1, R4, R5, R12, R13, R14, R15, R16, R26, R29.
- **Deliverables:** `NTLM(svc vfs.Service, step vfs.SignInStep, challenge source) Mechanism`; the
  NTLMSSP codec for `NEGOTIATE`, `CHALLENGE` and `AUTHENTICATE`, fuzzed; `ServerNames` on
  `identity.Authenticator`, `vfs.Principals`, `internal/vfs` and the identity server (D3), with
  its `vfs.Op` and name, the timing wrapper of `internal/vfs` and the three wrappers of
  `pkg/vfs/vfstest`; `Server.ComputerName` removed, its callers moved to `ServerNames`;
  `identitymem` given a key provider, a logon sink and a user with an NT
  hash, so an NTLM `SignIn` can succeed in memory, unless RFC 18's plan's epic 4 or RFC 18's
  plan's E3 has added them by then; `Context.Proof`, set to `Ticket` by the Kerberos mechanism
  and `Secret` by NTLM and answered by `gss.Identity`; `gsstest.NTLM(user, password, domain)`,
  able to corrupt the MIC, which computes its NTLMv2 response with its own code and imports no
  identity package.
- **Acceptance criteria:**
  - An 8-byte challenge from a cryptographically random source (`crypto/rand` outside tests),
    never reused between exchanges; a source that fails fails the exchange.
  - A 24-byte `NtChallengeResponse` reaches `SignIn`, which refuses it; an LM-only response is
    refused as R7 says.
  - A field whose offset or length runs past the message is refused, never a panic.
  - A token longer than 65,535 bytes is refused before it is decoded, since
    `SecurityBufferLength` is two bytes (MS-SMB2 2.2.5), and the fuzz target asserts that no allocation passes that bound.
  - `ServerNames` failing fails the exchange; no default name is made up.
- **Tests:** MS-NLMP 4.2's vectors and a captured Linux and Windows exchange decoded (catches a
  codec that agrees only with itself); the `CHALLENGE`'s AV pairs checked joined and not joined,
  and again after `identity.netbios_name` changes (catches a cached name); a wrong password and
  an unknown user, both the logon failure (catches the two told apart); the `NEGOTIATE` leg makes no `SignIn` (catches it handed on); an NTLMv1 response and an LM-only
  one, both refused
  (catches the old proofs accepted); the initiator against MS-NLMP's vectors (catches one that
  agrees only with the acceptor); a whole sign-in against the in-memory service (catches an acceptor the service cannot
  verify); two exchanges
  carry different challenges, and a failing source yields no `CHALLENGE` (catches a repeated or
  zero challenge); a MIC-flagged sign-in succeeds and the step `SignIn` receives holds the three
  messages equal to the bytes on the wire (catches a re-encoded message); with the flag set, the
  MIC corrupted, zeroed and removed, each the logon failure (catches a MIC that never reaches the
  proof); an NTLM context's `Identity` answers `Secret` and a Kerberos one `Ticket` (catches NTLM
  reported as a ticket); a token of 65,536 bytes is refused (catches a bound never checked); the
  decoder fuzz target (catches a panic or an over-allocation).

### T4.3 Kerberos inside SMB's exchange

**Subtask T4.3 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** S2; S6b for a ticket from a directory; E6's T6.4, since the
  first mount needs no Kerberos.
- **Covers:** R4, R5, R17, R18.
- **Deliverables:** the existing `Kerberos` mechanism driven with `Transport` SMB and `Service`
  cifs; whatever a captured `smbclient --use-kerberos` AP-REQ needs that the NFS captures did not.
- **Acceptance criteria:**
  - The capture is accepted unchanged.
  - `Keys.Session` of an AES-256 context is 32 bytes.
- **Tests:** the captured exchange as the vector, since the test initiator cannot disagree with
  the mechanism (catches a framing only our initiator produces); tickets from a test keytab
  through the in-memory `SignIn`, with and without an authenticator subkey (catches the wrong
  context key); the step `SignIn` receives carries the address, transport and service (catches a
  dropped address list check); a `SignIn` answer with an empty `APRep` yields no reply token
  (catches an empty token framed and sent).

### T4.5 Identity from an NTLM context, and keyless sessions

**Subtask T4.5 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T4.2.
- **Covers:** R1, R2, R3, R6, R7, R8, R30, R31.
- **Deliverables:** `Identity` with the evidence's expiry; the anonymous context an empty
  `AUTHENTICATE` yields, proof `None`, no key, no `SignIn`; the null and guest classification of
  RFC 22 §4.1, made before any `SignIn`; `Context.Guest`, a guest's user name as
  presented, which tells a guest context from a null one, for E5 to keep on the session and report;
  `Keyless` on `identity.Authenticator` and `vfs.Principals`, and identity's folding of its logon
  events (RFC 18 §3.6), which the mechanism calls for its own refusal and E5 for its sessions.
- **Acceptance criteria:**
  - An anonymous context has a nil key in every field of `Keys`.
  - A nil context stays the logon failure, never an anonymous `Identity`.
- **Tests:** the proof of each mechanism's context (catches an NTLM session passing a share that
  asks for a ticket); an `AUTHENTICATE` with a user name and a wrong response yields no context
  (catches a failure turned anonymous); the empty message, `guest` with the empty password's
  response, `guest` with a wrong password, another name with an empty response and an empty name
  with a response, only the first two keyless (catches a mistyped password turned guest), and another name with an empty
  response reaches `SignIn` (catches a refusal the adapter makes itself, neither logged nor throttled); the
  first two make no call of the service, so turning NTLM off can't change either; `GUEST` with an
  empty response under another domain is a guest, and `gueſt` (with the long s) with the empty
  password's response goes to `SignIn` (catches a Unicode case fold); a null and a guest context differ in `Guest` (catches a guest given a null
  session's reach, or the reverse); `SignIn` answering `ErrUnavailable` and `ErrInvalid` through
  `vfstest.Faults` yields no context (catches an outage turned into a guest session); the
  adapter's own refusal reported once and nothing else reported (catches a refusal left unrecorded,
  or a session told before it is set up); RFC 18 §10's keyless setups recorded, on the test clock
  (catches a loop of them that pushes real sign-ins out of the record).

### T4.4 SPNEGO and the mechanism list

**Subtask T4.4 estimate: 5 man-days.**

- **Track:** B. **Depends on:** T4.1, T4.2, T4.5.
- **Covers:** R1, R4, R19, R20, R21, R22, R23, R24, R25, R26, R28, R32.
- **Deliverables:** `SPNEGO(...) Mechanism`, offering Kerberos first and NTLM as fallback,
  accepting a bare NTLMSSP token; the `NegTokenInit` and `NegTokenResp` codec, fuzzed;
  `mechListMIC` verified and produced, over Kerberos with `Context.VerifyMIC` and `MIC`, over
  NTLM with the NTLMSSP signature of MS-NLMP 3.4.4 keyed from `Keys.Session`, the client's
  checked under the client-to-server keys and the server's made under the server-to-client ones;
  Microsoft's Kerberos OID answered with the OID the client offered; `gsstest.SPNEGO(...)`, able
  to corrupt the `mechListMIC` and the mechanism list; `Mechanisms(kerberos bool) []byte`, the
  `NegTokenInit2` SMB's `NEGOTIATE` answers in its security buffer, and `ServerNames.Kerberos`,
  which says whether it names Kerberos.
- **Acceptance criteria:**
  - A token longer than 65,535 bytes is refused before it is decoded (MS-SMB2 2.2.5). The decoder
    copies nothing: every field is a slice of the token, which the fuzz target holds together to
    the token's length.
  - An exchange that waits for the client's MIC is charged its context too.
  - A Kerberos exchange that needs one more leg for the MIC is not done until it verifies.
  - The NTLM signature's key state is left as MS-SPNG 3.2.5.1 says.
- **Tests:** a token of 65,536 bytes is refused (catches a bound never checked);
  MS-NLMP's signature vectors (catches a wrong signing key or sequence number); with a MIC flagged, `mechListMIC` intact, altered and
  removed, only the first succeeds; a Kerberos-first client falling back with no `mechListMIC`,
  and a Kerberos-first list rewritten to NTLM alone with a MIC flagged, both refused (catches a downgrade); a bare
  NTLMSSP exchange succeeds (catches refusing the Linux client); a mechanism not first gets
  `request-mic` (catches a MIC never asked for); a MIC present and not required is verified and
  answered (catches one skipped); an anonymous and a guest sign-in succeed with none, and with a wrong one (catches a
  keyless sign-in refused); Kerberos under Microsoft's OID offered first asks for none
  (catches it read as not first); a Kerberos sign-in with a MIC is not done before the leg that
  verifies it (catches success sent early); Kerberos with no KDC
  and fallback to NTLM, end to end (catches two halves that drifted apart), the ticket in the
  client's first token and in none yet; a ticket `SignIn` answers `ErrUnavailable` ends the sign-in
  (catches a second mechanism after a ticket); the token fuzz
  target (catches a panic or an over-allocation). Over Kerberos, an altered
  `mechListMIC` and a list rewritten under a genuine one are both refused (catches a MIC accepted
  unverified). The server's own list equals Samba's captured one, with a keytab and with none
  (catches a mechanism left out or out of order); `ServerNames` says Kerberos with an imported and
  with a derived `cifs` key, and not with an `nfs` one, a machine account with no `cifs` name or
  one whose password is not held (catches Kerberos named with nothing to check a ticket with); a
  `NEGOTIATE` while `ServerNames` fails is served and names NTLM, and the next names Kerberos
  (catches a client refused for it, and a list kept).

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 SMB test foundations"]):::sync --> T4_2["T4.2 NTLM and names"]
  S2 --> T4_3["T4.3 Kerberos for SMB"]
  S6a(["S6a local sign-in"]):::sync -.-> T4_2
  S6b(["S6b directory sign-in"]):::sync -.-> T4_3
  T6_4(["E6 T6.4"]):::sync -.-> T4_3
  T4_1["T4.1 Exchanges"] --> T4_4["T4.4 SPNEGO"]
  T4_2 --> T4_4
  T4_2 --> T4_5["T4.5 Identity"]
  T4_5 --> T4_4
  T4_4 --> C1(["E5 can drive a sign-in"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T4.1, T4.2 | 6.5 | S2; S6a for a sign-in that succeeds | legs and the first mechanism that needs them |
| 2 | T4.5, T4.4 | 6.5 | PR 1; S6a | keyless sign-ins, then negotiation over both mechanisms |
| 3 | T4.3 | 1.5 | S2; S6b; E6's T6.4 | Kerberos as SMB drives it, after the first mount's work |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **Linux guest mounts.** `mount -o guest` sends no user name, so it is a null session and
  reaches no guest share; `username=guest,password=` does. What Windows sends for a guest
  request has not been captured.
- **An anonymous session's key.** RFC 22 §4.1 and RFC 18 §3.6 give it none; clients and
  smbtorture's anonymous encryption tests derive one from NTLM's all-zero base key. This epic
  follows the RFCs.
- **What a mechanism keeps.** `Mechanism` (RFC 20 §4.4) has no way to report what it keeps. T4.1
  adds it, and the sketch gains it by a pull request to the RFC.
- **The test initiators' subtask.** The plan's T4.6 is not a subtask here: the NTLM initiator is
  T4.2's and the SPNEGO one T4.4's. The Kerberos one is already on `develop`.
