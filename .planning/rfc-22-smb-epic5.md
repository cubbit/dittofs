# Epic 5: SMB adapter v2 sessions

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §4.1 to §4.4, §16.1, §16.4 (client and session rows), §16.5 (sessions), §18, §19, Appendices F and G; [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §3.2, §3.4, §4.3, §4.4, §4.7, §8.2; [RFC 14](../docs/internals/rfcs/rfc-14-open-state.md) §2.1; [RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §3.6, §3.8; [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0, §3.1.

**Track:** A.

**Epic 5 estimate: 8 subtasks, 15 man-days.**

**Depends on:** epic 3 (SMB 3.1.1 core: NEGOTIATE, key derivation, signing, encryption, preauthentication hashes), epic 4 but T4.3 (`Exchanges`, the NTLM and SPNEGO mechanisms, `gss.Identity`, the `gsstest` initiators); for a sign-in with a credential, `SignIn` from the local directory (S6a); for the Kerberos rows, T4.3 and a domain directory (S6b); for the loopback rows, SMB running on `core` (S3). **Blocks:** S4 and S4b, and through them epic 6 (trees), epic 11 (byte-range locks and change notification), epic 9 (caching), epic 10 (durable handles) and part of epic 14.

## 1. Goal

A user signs in on a connection, the session lives across the channels of one node, and it ends at logoff, at its last channel or when a later setup replaces it. The service learns of the machine behind the sessions through one client record.

At the end of the epic:

- an SMB 3.1.1 client signs in with NTLMv2 or Kerberos over loopback and receives a signed final response;
- a null or guest session is set up without a key and is marked as such;
- the node is listed in the client record at its first authenticated session and removed at its last;
- a session can be re-authenticated, expire, bind more channels and be replaced by `PreviousSessionId`;
- a scripted client that signs, seals and authenticates exists for every later epic.

### 1.1 In scope

- `SESSION_SETUP` and `LOGOFF`: structs, handlers, golden vectors.
- The session registry and its channels.
- The client record: `Connect` and `Disconnect` as the registry needs them.
- Re-authentication, expiry, multichannel binding, `PreviousSessionId`.
- `QUERY_NETWORK_INTERFACE_INFO`.
- The scripted client (RFC 20 §8.2).

### 1.2 Out of scope

| Item | Owner |
| --- | --- |
| Negotiation, `SMB2_NEGOTIATE_SIGNING_REQUIRED`, refusing an unsigned or badly signed request, encryption mechanics, preauthentication hash, credits, replay window | epic 3 |
| The client address list of a Kerberos ticket | epic 4 |
| NTLM, SPNEGO and Kerberos mechanisms, `Exchanges`, `gss.Identity` | epic 4 |
| `TREE_CONNECT` and the keyless confinement it enforces, `IPC$` | epic 6 |
| Sending lease and oplock breaks, `RecallGrant`, `SignedInAs` | epic 9 |
| Durable and persistent handle reconnect | epic 10 |
| Byte-range locks, waiting locks, `CHANGE_NOTIFY` completion | epic 11 |
| `smbtorture` and WPTS runs | epic 15 (turned on), epic 16 (green) |
| Multichannel across nodes | never (RFC 22 §4.2) |

### 1.3 Names used here

- **S1:** the surface E1 exports, frozen.
- **RFC 22 S9:** RFC 22's requirement that SMB keeps nothing durable but the record's `Adapter` bytes.
- **E1:** skeleton of the SMB adapter (protocol state, handler table, callbacks type).
- **E3:** SMB 3.1.1 core.
- **E4:** authentication mechanisms.
- **E5:** this epic.
- **E6:** trees, `IPC$` and the RPC services.
- **E9:** caching and breaks.
- **E10:** durable and persistent handles.
- **E11:** byte-range locks and change notification.
- **E14:** wire tests against Samba.
- **E15:** integration with the node, the SMB suites turned on.
- **E16:** in-process rows, SMB suites, end to end and system rows.
- **S2:** E2's harness and captures in place.
- **S3:** an SMB connection running on the shared core, so loopback rows can run.
- **S4:** the first session over loopback, a guest's or an anonymous one.
- **S4b:** the first signed session over loopback.
- **S6a:** sign-in against the local directory.
- **S6b:** sign-in against a domain directory.
- **Session in setup:** a new session whose `SESSION_SETUP` was answered `STATUS_MORE_PROCESSING_REQUIRED`.
- **Counted session:** a session the node counts for its client record, from the step that decides its `Connect` or skips it.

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

### 2.1 How each rule applies here

| Rule | Subtasks | How |
| --- | --- | --- |
| 1. Independent unit tests | all | Handlers on `memory.New` with `vfstest.Faults`; the registry without a socket; loopback only in T5.6 and T5.8. |
| 2. Fuzz tests | T5.1 | A fuzz target for the `SESSION_SETUP` and `LOGOFF` requests; token decoders are epic 4's. |
| 3. Observability | T5.2, T5.6 | No recorder in SMB code. `smb_sessions`, `smb_channels` and `smb_bind_refused_total` (RFC 22 §19) wait until RFC 20 §10 or RFC 22 §19 says how they are recorded. |
| 4. Leaks and profiles | T5.2, T5.6, T5.8 | Every pipeline test ends with the leak check; each change to the registry reports its mutex and block profiles. |
| 5. Known failures | all | No suite runs here; epic 15 turns them on and epic 16 burns them down. |
| 6. v2 ignores v1 | all | Nothing is taken from the v1 adapter. |
| 7. Real dependencies | T5.1, T5.6, T5.8 | Vectors from MS-SMB2's examples and Samba captures; loopback over real TCP; `memory.New` only behind handlers and `gss`. |
| 8. Translate, never decide | T5.3 to T5.7 | At most one mutating service call per handler beside the session setup calls RFC 20 §4.3 leaves outside the rule. |
| 9. Comment conventions | all | The `decision:` notes of §4 sit at their code sites. |
| 10. A test must be able to fail | all | Each test below names the bug it catches. |
| 11. Exports | T5.2, T5.8 | The registry is exported only to `smb/ops`; the client only to tests. A method `core` lacks goes to RFC 20 §4.7 first (§9, point 3). |
| 12. Only what is declared | all | No row or file before its handler. |
| 13. Nothing deferred is lost | all | §9. |

## 3. Requirements

### 3.1 Signing in

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `SESSION_SETUP` carries SPNEGO with Kerberos or NTLMv2; NTLMv1 and LM are refused. | MUST | RFC 22 §4.1 | T5.3 |
| R2 | The session key, signing key, encryption and decryption keys and preauthentication hash stay in the gateway node's memory. | MUST NOT | RFC 22 §4.1 | T5.2, T5.3 |
| R3 | The `NEGOTIATE`, `CHALLENGE` and `AUTHENTICATE` bytes are kept exactly as they crossed the wire and passed in `SignInStep`. | MUST | RFC 22 §4.1 | T5.3 |
| R4 | A session setup whose credential fails fails; it is never made anonymous or guest. A refused credential is `STATUS_LOGON_FAILURE`. | invariant | RFC 22 §4.1, §16.5 | T5.3 |
| R5 | A null or guest session is set up as anonymous, holds no key and is exempt from the signing requirement. | MUST | RFC 22 §4.1, §16.1 | T5.3 |
| R6 | The session's identity has the `Proof` and `Protection` of RFC 22 §16.1's table, carries the source address and no claims. | MUST | RFC 22 §16.1 | T5.3 |
| R7 | The session key comes back from `SignIn` beside the `Identity`, never in it. | invariant | RFC 22 §16.1 | T5.3 |
| R8 | Every request's `Call` carries `SMBCaps`: `OpenFilesKeepNames`, `WantOpenID`, `GrantBelongsToOpen`, `ClientIsMachine` set; `PrivilegeOnEveryCall`, `SpellsReservedNames`, `ListsEveryEntry` unset. | MUST | RFC 22 §16.1 | T5.3 |
| R9 | The connection is marked established at its first authenticated session; a null or guest session does not mark it (§9, point 1). | MUST | RFC 20 §4.7 | T5.3 |
| R10 | Every request but `NEGOTIATE`, `SESSION_SETUP`, `ECHO` and `CANCEL` names a session this connection set up; 0 or unknown is `STATUS_USER_SESSION_DELETED`. A signed `ECHO`, an unencrypted `ECHO` with a `SessionId` other than 0, and a signed `CANCEL` are held to the same rule. | MUST | RFC 22 §4.1 | T5.2, T5.3 |
| R11 | A new session still in setup serves only `LOGOFF`, `CLOSE` and `LOCK`; anything else, a related member of the same chain included, is `STATUS_USER_SESSION_DELETED`. A session being re-authenticated keeps its state until a leg succeeds. | MUST | RFC 22 §4.1, §16.5 | T5.2, T5.3, T5.5 |
| R12 | A connection holds at most 64 sessions in setup; a first `SESSION_SETUP` beyond that is `STATUS_INSUFFICIENT_RESOURCES`. | bound | RFC 22 §4.1 | T5.3 |
| R13 | A session in setup whose next leg does not arrive within 60 s of the last is removed, as is every one on a closed connection; a later leg is `STATUS_USER_SESSION_DELETED`. | bound | RFC 22 §4.1 | T5.3 |
| R14 | Row: a session in setup followed by a related `TREE_CONNECT` or `CLOSE` is refused and changes nothing. | test row | RFC 22 §18 (§16.5) | T5.3, epic 6 |
| R15 | Row: a request with `SessionId` 0 or never issued is refused; an unsigned `CANCEL` with `SessionId` 0 is dropped; once a session is set up, an unsigned `ECHO` with `SessionId` 0 is answered `STATUS_SUCCESS` and one with a `SessionId` never issued is refused. | test row | RFC 22 §18 (§4.1) | T5.8, epic 6 |
| R16 | Row: 65 first legs on one connection, then expiry on the injected clock. | test row | RFC 22 §18 (§4.1) | T5.3 |

### 3.2 The registry, channels and teardown

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R17 | A session is named by gateway node, the node epoch it was created under and the session ID; IDs count from 1 in each process. | MUST | RFC 22 §4.3 | T5.2 |
| R18 | The adapter calls `Disconnect` for a session only when its last channel ends. | MUST | RFC 22 §4.3, RFC 20 §3.2 | T5.2, T5.6 |
| R19 | A closed connection's in-progress requests are cancelled, and `Disconnect` runs within `OnClose`'s bound; one still failing then is retried through `Deps.Retry`, which holds one per client record per adapter; `ErrStaleClient` counts as success, and after the adapter stops a newer `Gen` ends the repeats. | MUST | RFC 20 §3.2 | T5.4 |
| R20 | A session's cleanup is complete before a reconnect of that session is served, and it blocks no other session. A reconnect does not wait for a `Disconnect` handed to `Deps.Retry`. | invariant | RFC 20 §3.2 | T5.2, T5.4 |
| R21 | All channels of a session are on one gateway node. | MUST | RFC 22 §4.2 | T5.6 |
| R22 | A bind for a session this node does not hold is `STATUS_USER_SESSION_DELETED`. | MUST | RFC 22 §4.2 | T5.6 |
| R23 | A binding adds the channel to the session only on success; until then every related member of its chain, `LOGOFF` included, is `STATUS_USER_SESSION_DELETED`. | MUST | RFC 22 §16.5 | T5.6 |
| R24 | A 3.1.1 channel signing key is derived from the session key and the preauthentication hash of the binding connection. | MUST | MS-SMB2 3.3.5.5.3 | T5.6 |
| R25 | `QUERY_NETWORK_INTERFACE_INFO` lists only the addresses the answering node holds now. | MUST | RFC 22 §4.2, Appendix F | T5.6 |
| R26 | Channels of one session share its encryption nonce counter, which re-authentication does not restart. | invariant | RFC 22 §3.2 | T5.5, T5.6 |
| R27 | Row: a channel bound over loopback on one node; a bind on another node is `STATUS_USER_SESSION_DELETED`. | test row | RFC 22 §18 (§4.2) | T5.6 (bind); the other node with multinode runs |
| R28 | Row: two channels and a re-authentication keep one unbroken nonce run. | test row | RFC 22 §18 (§3.2) | T5.5, T5.6 |
| R50 | A bind is refused, leaving the session as it was, with the status of the first that holds: `STATUS_REQUEST_NOT_ACCEPTED` on dialect 2.1 or without server multichannel; `STATUS_USER_SESSION_DELETED` for a session not held; `STATUS_INVALID_PARAMETER` for another dialect, then unsigned; `STATUS_USER_SESSION_DELETED` for another `ClientGuid`; `STATUS_REQUEST_NOT_ACCEPTED` in setup or expired and re-authenticating; `STATUS_NETWORK_SESSION_EXPIRED` expired; `STATUS_NOT_SUPPORTED` null or guest; `STATUS_REQUEST_NOT_ACCEPTED` already on this connection; `STATUS_ACCESS_DENIED` bad signature; `STATUS_NOT_SUPPORTED` another principal (§9, point 10). | MUST | RFC 22 §4.2 | T5.6 |
| R51 | Row: each bind refusal answers its status and a valid session still serves its first channel. | test row | RFC 22 §18 (§4.2) | T5.6 |

### 3.3 The client record

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R29 | The client record is keyed by `ClientGuid` alone and holds no principal; `Connect` sets `ClientIsMachine` and `Recovery` reconnect, with `Boot` zero and no adapter bytes. | MUST | RFC 22 §4.4, §16.4 | T5.4 |
| R30 | `Connect` is sent at the first authenticated session of a `ClientGuid` on the node, again after the node's entry was removed, at each new node epoch, or when the `Connect` a session skipped behind failed; it is never refused for the principal. | MUST | RFC 22 §4.4, Appendix G | T5.4 |
| R31 | A null or guest session never joins a client. | MUST NOT | RFC 22 §4.4 | T5.4 |
| R32 | A session counts from the step that decides or skips its `Connect`, is counted once and ends once; the per-client step is never held across a call. | invariant | RFC 14 §2.1 | T5.4 |
| R33 | A setup that skipped its `Connect` answers only once a `Connect` has listed the node. | MUST | RFC 14 §2.1 | T5.4 |
| R34 | After any `Connect` returns a `Gen` and the node holds no session of the client, the adapter sends `Disconnect` with `Last` and that `Gen`; a newer `Gen` returned by `Disconnect` is stored and the decision retaken. | MUST | RFC 14 §2.1, RFC 20 §3.2 | T5.4 |
| R35 | A node holding a session of the client is listed again at each new node epoch. | MUST | RFC 14 §2.1 | T5.4 (§9, point 2) |
| R36 | `LOGOFF` calls `Disconnect` with `Logoff`, and `Last` at the node's last session of the client; it closes only that session's opens. | MUST | RFC 22 §4.4, Appendix G | T5.4 |
| R37 | The setup's client-record calls and a `Disconnect` repeated at a newer `Gen` are the only mutating calls outside the one-call rule. | invariant | RFC 20 §4.3 | T5.4, T5.7 |
| R38 | Row: two users on one `ClientGuid` share one record. | test row | RFC 22 §18 (§4.4) | T5.4; the durable reconnect with epic 10 |
| R39 | Row: one logoff leaves the node listed, the last unlists it; a setup raced against the last logoff is listed exactly when it holds a session. | test row | RFC 14 §12 (L52) | T5.4; the opens with epic 7 |
| R52 | A connection negotiated with an all-zero `ClientGuid` is served and none of its sessions joins a client record; its opens get no lease, oplock, durable or persistent handle (§9, point 10). | MUST | RFC 22 §4.4 | T5.4; the handles epics 9, 10 |
| R53 | Row: two machines sending a zero `ClientGuid` both sign in and no `Connect` is sent. | test row | RFC 22 §18 (§4.4) | T5.4; the lease and handle half T10.5 |

### 3.4 Re-authentication, expiry and `PreviousSessionId`

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R40 | A `SESSION_SETUP` naming an existing session without the binding flag re-authenticates it, passing the current evidence in `SignInStep`; success keeps trees, opens and keys and replaces the identity in one step, whoever it names. | MUST | RFC 22 §4.1, RFC 18 §3.8 | T5.5 |
| R41 | A failed re-authentication ends the session: opens close, pending notifications complete `STATUS_NOTIFY_CLEANUP`, trees are removed, one `Disconnect` with `Logoff`. | MUST | RFC 22 §4.1 | T5.5, T5.4; notifications epic 11 |
| R42 | An expired session refuses `STATUS_NETWORK_SESSION_EXPIRED` everything but `SESSION_SETUP`, `LOGOFF`, `CLOSE`, an unlocking `LOCK` and a break acknowledgement. | MUST | RFC 22 §4.1, RFC 18 §3.8 | T5.5 |
| R43 | A `PreviousSessionId` the node holds is torn down before the setup completes, only once `SignIn` succeeded and bound the same `PrincipalID`. | MUST | RFC 22 §4.3 | T5.7 |
| R44 | A failed, anonymous or other-principal setup leaves the previous session untouched, and the answer is the same as without the field. | invariant | RFC 22 §4.3 | T5.7 |
| R45 | A previous session this node does not hold is ignored. | MUST | RFC 22 §4.3 | T5.7 |
| R46 | Row: a wrong password tears the session down; a new ticket sets a new expiry; another user's new opens are decided for that user. | test row | RFC 22 §18 (§4.1) | T5.5; opens T11.5, T16.3 |
| R47 | Row: an expired session's `READ` is refused while `CLOSE`, unlocking `LOCK`, lease acknowledgement and `LOGOFF` succeed. | test row | RFC 22 §18 (§4.1) | T5.5; the rest T11.5, T16.3 |
| R48 | Row: `PreviousSessionId` with a wrong password, a null session, another user (untouched) and the same user (torn down). | test row | RFC 22 §18 (§4.3) | T5.7; the open files' half T10.5 |
| R49 | No session metric label or span attribute carries a principal, a SID or a client address. | MUST NOT | RFC 22 §19, RFC 20 §10 | T5.2, T5.3 |

## 4. Decisions

| # | Decision | Why | Prior art | Marker |
| --- | --- | --- | --- | --- |
| D1 | The registry is one table per server with a per-connection view of the sessions that connection set up or bound. | A bind looks a session up across connections; every other request looks only at its own connection. | none verified | `decision:` |
| D2 | A session's state is immutable and republished whole on re-authentication. | A request reads one identity for its whole run. | none found | `decision:` |
| D3 | Each client record has one mutex around the count and the `Gen`, never held across a service call. | RFC 14 §2.1's per-client step. | none found | `decision:` |
| D4 | Sessions in setup are capped at 64 per connection and timed out at 60 s on `Deps.Clock`. | Each holds sign-in state a client can start and never finish (RFC 22 §4.1). | none found | `decision:` |
| D5 | A successful re-authentication keeps the keys and the handles' access. | RFC 22 §4.1's decision. | MS-SMB2 3.3.5.5. | `decision:` |
| D6 | No multichannel across nodes: a bind for a session held elsewhere is refused. | A session's keys, credits and open table live on one node (RFC 22 §4.2). | none found | `decision:` |

## 5. Target tree

```
internal/adapter/smb/
  callbacks.go              the client ID Connect returns (E1 type)
  protocol/
    sessions.go             T5.2 the registry, T5.5 expiry, T5.6 channels
  ops/
    session_setup.go        T5.1 structs, T5.3, T5.5, T5.6, T5.7
    logoff.go               T5.1 structs, T5.4
    client.go               T5.4 Connect, Disconnect and the count
    ioctl/
      network_interface.go  T5.6
internal/adapter/adaptertest/
  smbclient/                T5.8
```

## 6. Subtasks

### T5.1 `SESSION_SETUP` and `LOGOFF` structs

**Subtask T5.1 estimate: 1 man-days.**

- **Track:** A. **Depends on:** E1's table, the SMB2 codec generator.

**Covers:** the wire half of R1.

**Deliverables:** the tagged request and reply structs of both commands, their generated codec, their rows added by T5.3 and T5.4.

**Acceptance criteria:** every published MS-SMB2 example of the two commands decodes and re-encodes to the same bytes; a security buffer offset or length past the message is refused.

**Tests:** golden vectors from MS-SMB2 and a Samba capture (a field at a wrong offset); a fuzz target over both requests (a panic or an allocation past the message size).

Rules: 2, 7, 12.

### T5.2 The session registry

**Subtask T5.2 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** E1's `protocol.Session`, E3's key source interface.

**Covers:** R2, R10, R11, R17, R18, R20, R49.

**Deliverables:** `protocol/sessions.go`: the node ID and the node epoch read once per new session (§9, point 2), add, look up by connection and by ID, channels, the key source E3 declares, teardown once at the last channel, and a gate that holds a reconnect of a session until its cleanup ends or its `Disconnect` is handed to `Deps.Retry`; the end of a session is fired once here, and T5.4 decides `Last`, `Gen` and the retries; `ConnInfo.Session` set as §9, point 3 settles.

**Acceptance criteria:** session IDs start at 1 and are never reused in a process; losing one of two channels calls nothing; losing the last calls `Disconnect` once; a slow cleanup of one session delays no other; the registry passes E3's key source conformance suite.

**Tests:** table tests of lookups (a request served on a session another connection set up); two channels closed in both orders and at once under `-race` (a double or missing `Disconnect`); a blocked `Disconnect` with a second session served meanwhile (cleanup blocking every session); leak check.

Rules: 3, 4, 8, 11.

### T5.3 `SESSION_SETUP`: sign-in

**Subtask T5.3 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T5.1, T5.2, E3 (key derivation, signing, preauthentication hashes), E4 but T4.3 (`Exchanges`, `gss.Identity`); S6a for the rows that call `SignIn`; T4.3 and S6b for the Kerberos rows.

**Covers:** R1 to R14, R16, R49.

**Deliverables:** the handler and its row: SPNEGO through `Exchanges` keyed by session ID, `SignIn`, keys derived, the final response signed, the identity and `Call` of RFC 22 §16.1, keyless sessions, sessions in setup with their cap and timer, `Established`.

**Acceptance criteria:** on `memory.New`, NTLMv2 and Kerberos sessions reach a signed success (Kerberos with T4.3 and S6b); a wrong password is `STATUS_LOGON_FAILURE` and leaves no session; the 65th first leg is refused; after 60 s on the injected clock a later leg is refused; a null and a guest session hold no key and accept an unsigned request; an SMB request's `Call` has `OpenFilesKeepNames` and not `PrivilegeOnEveryCall`.

**Tests:** the 65-leg and 60 s row, at 64 and 65 and at just before and after 60 s (an off-by-one cap or a timer from the first leg); each mechanism with a wrong password, and a `SignIn` error injected (a failure turned into a guest); the captured token bytes handed to `SignInStep` (bytes re-encoded and the MIC failing); a `Call` assertion (a capability lost); a table of `Proof`, `Protection`, source address and no claims for each kind of session (an identity that says more was proven than was); a connection with only a guest session closed at `handshake_timeout`, one with an authenticated session still open (the deadline ended by the wrong session, or never).

Rules: 3, 7, 8, 9.

### T5.4 The client record and `LOGOFF`

**Subtask T5.4 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T5.2, T5.3.

**Covers:** R19, R20, R29 to R39, R41, R52, R53.

**Deliverables:** the per-client count and `Gen`, `Connect` with its `ClientInfo` and callbacks, `Disconnect` from `LOGOFF` and from a closed connection, retries through `Deps.Retry`, the `LOGOFF` handler and row.

**Acceptance criteria:** two sessions under one `ClientGuid` send one `Connect`; the first `LOGOFF` sends `Disconnect` without `Last`, the second with it; a null or guest session, and one of an all-zero `ClientGuid`, sends neither `Connect` nor a client ID; a failing `Disconnect` is repeated until it succeeds or answers `ErrStaleClient`.

**Tests:** on `memory.New` and `vfstest.Faults`, with the interleavings forced by gates: a setup raced against the last `LOGOFF` (a node unlisted while holding a session); a second setup skipping a `Connect` that then fails (a session served unlisted); a connection dropped during `Connect` (a count that never ends); a `Disconnect` answering a newer `Gen` (the decision not retaken); two users on one `ClientGuid` (a record keyed by principal); two connections of an all-zero `ClientGuid` (unrelated machines merged into one record); a `Disconnect` failing past 30 s with a reconnect served meanwhile (a client locked out while the primary does not answer); a newer `Gen` after the adapter stopped (repeats that never end).

Rules: 8, 10.

### T5.5 Re-authentication and expiry

**Subtask T5.5 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T5.3, T5.4; T4.3 and S6b for the rows that need a ticket.

**Covers:** R11, R26, R28, R40 to R42, R46, R47.

**Deliverables:** re-authentication in the handler, the teardown on failure, and the expiry refusal where the request's `Identity` is built.

**Acceptance criteria:** success keeps keys, trees and opens and changes the identity; re-authenticating as another user or as null keeps the keys; any failure ends the session as `LOGOFF` does; past expiry only the listed commands run, and a new ticket lifts the refusal; requests in flight during a re-authentication keep the identity they started with.

**Tests:** a re-authentication leg answered `STATUS_MORE_PROCESSING_REQUIRED` followed by a related `TREE_CONNECT`, on a valid session, where it runs as the identity the session holds, and on an expired one, where it is `STATUS_NETWORK_SESSION_EXPIRED` (a member refused mid re-authentication, or let through past expiry; needs epic 6's `TREE_CONNECT`, so it runs there if that lands later); a wrong password on a live session (old evidence outliving a failed proof); a table of every command against an expired session on the injected clock (a data command let through or a release refused); re-authentication under concurrent requests with `-race`; the nonce counter after re-authentication (a restarted counter).

Rules: 8, 9.

### T5.6 Multichannel

**Subtask T5.6 estimate: 2 man-days.**

- **Track:** A. **Depends on:** T5.2, T5.3, T5.5 (the expired and re-authenticating states a bind is refused in), T5.8 (the client the loopback bind runs on), E3 (binding preauthentication hash).

**Covers:** R18, R21 to R28, R50, R51.

**Deliverables:** binding in the handler, per-channel signing keys, the `QUERY_NETWORK_INTERFACE_INFO` `ioctl/` file.

**Acceptance criteria:** a bound channel signs with its own key; each refusal of R50 answers its status; a failed bind leaves the session as it was; a related member after an unfinished bind is refused; the query lists the node's listen addresses and no other; over loopback, a channel binds and each refusal reaches the client.

**Tests:** a table with one bind per refusal of R50, two faults at once where the order decides the status (a check out of order or missing); the 3.1.1 channel key checked against a vector with the binding connection's hash (a key derived from the first channel's hash); a failed bind followed by a request on the first channel (a session damaged by a stranger's bind); the query on a server with two listeners (a stale or foreign address); nonce uniqueness across two channels; the §18 binding row and the refusals over loopback (a bind that passes on vectors and fails on the wire).

Rules: 4, 7, 8.

### T5.7 `PreviousSessionId`

**Subtask T5.7 estimate: 1 man-days.**

- **Track:** A. **Depends on:** T5.4.

**Covers:** R43 to R45, R48, R37.

**Deliverables:** the check after `SignIn` and the previous session's teardown, as a lost connection's: `Disconnect` without `Logoff`.

**Acceptance criteria:** only the same `PrincipalID` tears the previous session down, and before the new setup is answered; every other case changes neither the previous session nor the reply.

**Tests:** the §18 row with a wrong password, a null session, another user and the same user (an attacker ending a session by guessing its ID); a previous session ID the node never issued; a setup whose previous session is logging off at once (two teardowns).

Rules: 8.

### T5.8 The scripted client

**Subtask T5.8 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T5.3, E3 (stages' signing and sealing functions), E4 but T4.3 (`gsstest`); T4.3 and S6b for the Kerberos row.

**Covers:** R15, and RFC 20 §4.4's SMB handshake end to end.

**Deliverables:** `adaptertest/smbclient`: sends what a test gives it, signs and seals through the stages' functions, signs in through `gsstest`, holds a fixed number of requests in flight.

**Acceptance criteria:** over loopback, a guest session, an NTLMv2 session and, with T4.3 and S6b, a Kerberos session complete and their replies verify; a request with `SessionId` 0 is refused; after a sign-in, an unsigned `ECHO` with `SessionId` 0 succeeds, one with a `SessionId` never issued is `STATUS_USER_SESSION_DELETED`, and an unsigned `CANCEL` with `SessionId` 0 gets no reply.

**Tests:** the handshake at each dialect the server negotiates, signed and encrypted (keys that agree in unit vectors and not on the wire); the no-session row of R15 (a command that reaches a share without a sign-in, or an `ECHO` let through on a session the connection does not hold); a tampered request refused.

Rules: 1, 4, 7, 11.

## 7. Order

```mermaid
graph LR
  E3(["epic 3: core"]) --> T52["T5.2 registry"]
  E4(["epic 4 but T4.3: mechanisms"]) --> T53["T5.3 sign-in"]
  T51["T5.1 structs"] --> T53
  T52 --> T53
  S6a(["S6a: local sign-in"]) -.-> T53
  S6b(["S6b: domain sign-in, with T4.3"]) -.-> T53
  T53 --> T54["T5.4 client record"]
  T54 --> T55["T5.5 re-authentication"]
  T53 --> T56["T5.6 multichannel"]
  T55 --> T56
  T58 --> T56
  T54 --> T57["T5.7 previous session"]
  T53 --> T58["T5.8 scripted client"]
  S3(["S3: SMB on core"]) -.-> T58
  classDef sync stroke:#555,stroke-width:2px,fill:none
  class E3,E4,S3,S6a,S6b sync
```

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T5.1, T5.2 | 3.5 | epic 3 | The wire and the table, with no sign-in yet. |
| 2 | T5.3, T5.8 | 4.5 | PR 1, epic 4 but T4.3, S6a | A sign-in and the client that drives it over loopback. |
| 3 | T5.4, T5.7 | 3.5 | PR 2 | Every path that ends a session. |
| 4 | T5.5, T5.6 | 3.5 | PR 3 | The two ways a live session changes. |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

1. **What ends the handshake deadline.** RFC 20 §4.7 says SMB calls `Established` at its first authenticated session, and this document follows it. A guest or null session is not `authenticated` (RFC 22 §16.1), so a connection carrying only those is closed at `handshake_timeout`. If such a connection is meant to stay, RFC 20 has to say so first. [#8665](https://github.com/cubbit/dittofs/pull/8665) changes these sections and, as of this writing, still says authenticated.
2. **The node epoch.** RFC 22 §4.3 names a session by node, node epoch and session ID, and `Deps` as merged gives the adapter the node ID only. This document follows a `Deps.NodeEpoch` function added to RFC 20 §3.4, pending in [#8701](https://github.com/cubbit/dittofs/pull/8701). On one node the epoch is fixed for the life of the process. In a cluster it can rise under live sessions (RFC 14 §2.1), and nothing tells an adapter when: the trigger of the re-list R35 asks for is left to the cluster stage.
3. **`ConnInfo.Session`.** RFC 20 §3.4 names a `Conn` call that no document defines. This document follows `Conn.SetSession` added to RFC 20 §4.7, pending in [#8701](https://github.com/cubbit/dittofs/pull/8701).
4. **`SessionRef.Node`.** On `develop` it is a `uint64`, while a node ID is 16 bytes, and open state lists a node under zero. A single node keeps it zero; widening it is the cluster stage's.
5. **The session metrics.** RFC 22 §19 names `smb_sessions`, `smb_channels` and `smb_bind_refused_total`, and SMB code records no metric (RFC 22 §16.7). No subtask records them until RFC 20 §10 or RFC 22 §19 says how.
6. **What a session log may carry.** This document's rule 3 keeps principals and client addresses out of log lines, while RFC 25 §5.4 lets logs carry principal IDs, client addresses and client IDs. R49 follows RFC 20 §10 and restricts metric labels and span attributes only.
7. **Adapter record counters.** `adapter_record_decode_failures_total` and `adapter_record_replays_total` come with the client record only where it carries `Adapter` bytes. SMB's client record carries none, so T5.4 records neither; `translate` brings them in epics 7, 8 and 12.
8. **What else #8665 changes.** It also touches sign-in: exchanges held per connection, a bound on an unfinished re-authentication or bind outside the 64, a bare NTLMSSP message, how a null or a guest session is asked for, the `mechListMIC` rules, a `ServerNames` operation and the sessions-in-setup test row. T5.3, T5.5 and T5.6 are re-read when it merges.
9. **The anonymous session key.** RFC 22 §4.1 makes a null session keyless, while the NTLM exchange still derives a key from an all-zero base key that a client may use to seal. This document follows RFC 22; `smbtorture`'s anonymous encryption case shows whether that holds, in epic 16.
10. **Bind refusals and a zero `ClientGuid`.** RFC 22 on `develop` states only the unknown session refusal and no rule for an all-zero `ClientGuid`. R50 to R53 follow the text pending in [#8702](https://github.com/cubbit/dittofs/pull/8702).
