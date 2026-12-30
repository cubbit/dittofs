# Epic 5: SMB adapter v2 sessions

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §4.1 to §4.4, §16.1, §16.4 (client and session rows), §16.5 (sessions), §16.6 (session rows), §16.7 (labels and spans), §18, §19, Appendices F and G; [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §3.2, §3.4, §4.3, §4.4, §4.7, §8.2; [RFC 14](../docs/internals/rfcs/rfc-14-open-state.md) §2.1, §11.1, §12; [RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §3.6, §3.8; [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0, §3.1.

**Track:** A.

**Epic 5 estimate: 8 subtasks, 16 man-days.**

One man-day above the SMB plan's 15: the plan's T5.4 already names the release of the client records a stopped node left (R54), but its estimate was not raised for it.

**Depends on:** epic 3 (SMB 3.1.1 core: NEGOTIATE, key derivation, signing, encryption, preauthentication hashes), epic 4 but T4.3 (`Exchanges`, the NTLM and SPNEGO mechanisms, `gss.Identity`, the `gsstest` initiators); for a sign-in with a credential, `SignIn` from the local directory (S6a); for the Kerberos rows, T4.3 and a domain directory (S6b); for the loopback rows, SMB running on `core` (S3); for T5.5's tests of a related `TREE_CONNECT`, epic 6's T6.1. **Blocks:** S4 and S4b, and through them epic 6 (trees), epic 11 (byte-range locks and change notification), epic 9 (caching), epic 10 (durable handles) and part of epic 14.

## 1. Goal

A user signs in on a connection, the session lives across the channels of one node, and it ends at logoff, at its last channel or when a later setup replaces it. The service learns of the machine behind the sessions through one client record; an authenticated session of an all-zero `ClientGuid` has a record of its own.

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
| A share's `MinProof` at tree connect | epic 6 |
| SIDs and names through `Spell` and `Find` | epics 6 and 12 |
| A new file's group, backup intent | epic 7 |
| `SecD` on a create | epic 12 |
| Sending lease and oplock breaks, `RecallGrant`, `SignedInAs` | epic 9 |
| Durable and persistent handle reconnect | epic 10 |
| Byte-range locks, waiting locks, `CHANGE_NOTIFY` completion | epic 11 |
| `smbtorture` and WPTS runs | epic 15 (turned on), epic 16 (green) |
| Multichannel across nodes | never (RFC 22 §4.2) |

### 1.3 Names used here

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

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | all | Handlers on `memory.New` with `vfstest.Faults`; the registry without a socket; loopback only in T5.6 and T5.8 ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | T5.1 | A fuzz target for the `SESSION_SETUP` and `LOGOFF` requests; token decoders are epic 4's. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T5.2, T5.3, T5.6 | No recorder in SMB code. `smb_sessions`, `smb_channels` and `smb_bind_refused_total` (RFC 22 §19) wait until RFC 20 §10 or RFC 22 §19 says how they are recorded. |
| rule 4, Leaks, allocations and profiles | T5.2, T5.6, T5.8 | Every pipeline test ends with the leak check; each change to the registry reports its mutex and block profiles. |
| rule 5, Known failures shrink | all | No suite runs here; epic 15 turns them on and epic 16 burns them down. |
| rule 6, v2 ignores v1 | all | Nothing is taken from the v1 adapter. |
| rule 7, Real dependencies for properties of those dependencies | T5.1, T5.3, T5.4, T5.6, T5.8 | Vectors from MS-SMB2's examples and Samba captures; loopback over real TCP; `memory.New` only behind handlers and `gss`. |
| rule 8, Translate, never decide | T5.2 to T5.7 | At most one mutating service call per handler beside the session setup calls RFC 20 §4.3 leaves outside the rule. |
| rule 9, Code comment conventions | all | The `decision:` notes of §4 sit at their code sites ([Code comments](../CLAUDE.md#code-comments)). |
| rule 10, A test must be able to fail | all | Each test below names the bug it catches ([Verifying a change](../CLAUDE.md#verifying-a-change)). |
| rule 11, A symbol is exported only if an interface uses it | T5.2, T5.8 | The registry is exported to `smb/ops` and to package `smb`, whose callbacks value holds it (RFC 20 §3.3); the client only to tests. A method `core` lacks goes to RFC 20 §4.7 first (§9, point 3). |
| rule 12, Each subtask creates only what it declares | all | No row or file before its handler. |
| rule 13, Nothing deferred is lost | all | §9. |

## 3. Requirements

### 3.1 Signing in

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `SESSION_SETUP` carries SPNEGO with Kerberos or NTLMv2, or a bare NTLMSSP message answered bare; NTLMv1 and LM are refused. | MUST | RFC 22 §4.1 | T5.1, T5.3 |
| R2 | The session key, signing key, encryption and decryption keys and preauthentication hash stay in the gateway node's memory. | MUST NOT | RFC 22 §4.1 | T5.2, T5.3 |
| R3 | The `NEGOTIATE`, `CHALLENGE` and `AUTHENTICATE` bytes are kept exactly as they crossed the wire and passed in `SignInStep`. | MUST | RFC 22 §4.1 | T5.3 |
| R4 | A session setup whose credential fails fails; it is never made anonymous or guest. A refused credential is `STATUS_LOGON_FAILURE`. | invariant | RFC 22 §4.1, §16.5 | T5.3 |
| R5 | A null or guest session is set up as anonymous, holds no key and is exempt from the signing requirement. | MUST | RFC 22 §4.1, §16.1 | T5.3 |
| R60 | A null and a guest session, once set up, are each reported once through `Keyless`, with the client's address and a guest's name from `Context.Guest`; so is a re-authentication as one of them, as `invalid` when it would change the session's kind (R40). A setup or a re-authentication refused after `SignIn` accepted its user is reported as `refused`, naming that user. | MUST | RFC 18 §3.6 | T5.3, T5.4, T5.5 |
| R6 | The session's identity has the `Proof` and `Protection` of RFC 22 §16.1's table, carries the source address and no claims. | MUST | RFC 22 §16.1 | T5.3 |
| R7 | The session key comes back from `SignIn` beside the `Identity`, never in it. | invariant | RFC 22 §16.1 | T5.3 |
| R8 | Every request's `Call` carries `SMBCaps`: `OpenFilesKeepNames`, `WantOpenID`, `GrantBelongsToOpen`, `ClientIsMachine` set; `PrivilegeOnEveryCall`, `SpellsReservedNames`, `ListsEveryEntry` unset; the `Call` also carries the session's `Session` and `Client`. | MUST | RFC 22 §16.1, RFC 20 §4.4 | T5.3 |
| R9 | The connection is marked established at its first session set up, null and guest included. | MUST | RFC 20 §4.7 | T5.3, T5.8 |
| R10 | Every request but `NEGOTIATE`, `SESSION_SETUP`, `ECHO` and `CANCEL` names a session this connection set up; 0 or unknown is `STATUS_USER_SESSION_DELETED`. A signed `ECHO`, an unencrypted `ECHO` with a `SessionId` other than 0, and a signed `CANCEL` are held to the same rule. | MUST | RFC 22 §4.1 | T5.2, T5.3 |
| R11 | A new session still in setup serves only `LOGOFF`, `CLOSE` and `LOCK`; anything else, a related member of the same chain included, is `STATUS_USER_SESSION_DELETED`. A session being re-authenticated keeps its state until a leg succeeds. | MUST | RFC 22 §4.1, §16.5 | T5.2, T5.3, T5.5 |
| R12 | A connection holds at most 64 sessions in setup; a first `SESSION_SETUP` beyond that, or a sign-in the connection-state pool refuses, is `STATUS_INSUFFICIENT_RESOURCES`. An unfinished re-authentication or binding is outside the 64, at most one a session on each connection. | bound | RFC 22 §4.1, RFC 24 §4.4 | T5.3, T5.5, T5.6 |
| R13 | A session in setup whose next leg does not arrive within 60 s of the last is removed, as is every one on a closed connection; a later leg is `STATUS_USER_SESSION_DELETED`. An unfinished re-authentication or binding times out the same way and leaves the established session as it was; a later leg of it is a failed one. | bound | RFC 22 §4.1 | T5.3, T5.5, T5.6 |
| R14 | Row: a session in setup followed by a related `TREE_CONNECT` or `CLOSE` is refused and changes nothing. | test row | RFC 22 §16.6 (§16.5) | T5.3, epic 6 |
| R15 | Row: a request with `SessionId` 0 or never issued is refused; an unsigned `CANCEL` with `SessionId` 0 is dropped; once a session is set up, an unsigned `ECHO` with `SessionId` 0 is answered `STATUS_SUCCESS` and one with a `SessionId` never issued is refused. | test row | RFC 22 §16.6 (§4.1) | T5.8, epic 6 |
| R16 | Row: 65 first legs on one connection, then expiry past 60 s, after which a new first leg is accepted and a closed connection holds no session in setup; a re-authentication and a binding abandoned past 60 s leave the session serving, and a later leg of that re-authentication tears it down. Run in a `testing/synctest` bubble. | test row | RFC 22 §16.6 (§4.1) | T5.3, T5.5, T5.6 |
| R55 | One golden file for the session translations of §16.1 asserts SMB request, neutral call and SMB reply byte for byte, and a property test gives every value of each decoded field a neutral value or a named refusal. | test row | RFC 22 §16.6 | T5.3 |
| R56 | The adapter maps no principal to numeric IDs or SIDs, applies no squashing and decides no principal is privileged. | MUST NOT | RFC 20 §4.4 | T5.3 |
| R57 | The `Identity` is built afresh for each request from the security context the request runs under. | MUST | RFC 20 §4.4 | T5.3 |
| R63 | Row "§16.5 setting up without an interim": a `SESSION_SETUP` whose sign-in takes 2 s, and a `TREE_CONNECT` whose root does, are each answered once, in the sync form, with no `STATUS_PENDING`, and the tree's ID serves the next request. | test row | RFC 22 §18, §16.5 | T5.8 |

### 3.2 The registry, channels and teardown

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R17 | A session is named by gateway node, the node epoch it was created under and the session ID; IDs count from 1 in each process. | MUST | RFC 22 §4.3 | T5.2 |
| R18 | The adapter calls `Disconnect` for a session only when its last channel ends. | MUST | RFC 22 §4.3, RFC 20 §3.2 | T5.2, T5.6 |
| R19 | A closed connection's in-progress requests are cancelled, and `Disconnect` runs within `OnClose`'s bound; one still failing then is retried through `Deps.Retry`, which holds one call per client record per adapter, sending each session's end in order; `ErrStaleClient` counts as success, and after the adapter stops a newer `Gen` ends the repeats. | MUST | RFC 20 §3.2 | T5.4 |
| R20 | A session's cleanup is complete before a reconnect of that session is served, and it blocks no other session. A reconnect does not wait for a `Disconnect` handed to `Deps.Retry`. | invariant | RFC 20 §3.2 | T5.2, T5.4 |
| R61 | A session is charged a fixed session cost, 4 KiB until M2 settles it, to the connection-state pool from its start until its cleanup is done; one the pool refuses is not started. From the last leg of its sign-in it is charged the user's name and SIDs too, and a leg the pool refuses those leaves no session. | bound | RFC 24 §4.5 | T5.2, T5.3 |
| R62 | What the sessions of one client address hold, those being set up included, is at most a quarter of the connection-state pool. A session counts for the address of the connection it was started on, and an unfinished sign-in for that of the connection that carries it; past the quarter either is refused as where the pool is full. | bound | RFC 24 §4.5 | T5.2, T5.3, T5.4 |
| R21 | All channels of a session are on one gateway node. | MUST | RFC 22 §4.2 | T5.6 |
| R22 | A bind for a session this node does not hold is `STATUS_USER_SESSION_DELETED`. | MUST | RFC 22 §4.2 | T5.6 |
| R23 | A binding adds the channel to the session only on success; until then every related member of its chain, `LOGOFF` included, is `STATUS_USER_SESSION_DELETED`. | MUST | RFC 22 §16.5 | T5.6 |
| R24 | A 3.1.1 channel signing key is derived from the session key and the preauthentication hash of the binding connection. | MUST | MS-SMB2 3.3.5.5.3 | T5.6 |
| R25 | `QUERY_NETWORK_INTERFACE_INFO` lists only the addresses the answering node holds now. | MUST | RFC 22 §4.2, Appendix F | T5.6 |
| R26 | Channels of one session share its encryption nonce counter, which re-authentication does not restart. | invariant | RFC 22 §3.2 | T5.5, T5.6 |
| R27 | Row: a channel bound over loopback on one node; a bind on another node is `STATUS_USER_SESSION_DELETED`. | test row | RFC 22 §18 (§4.2) | T5.6 (bind); the other node with multinode runs |
| R28 | Row: two channels and a re-authentication keep one unbroken nonce run. | test row | RFC 22 §18 (§3.2) | T5.5, T5.6 |
| R50 | A bind is refused, leaving the session as it was, with the status of the first that holds: `STATUS_REQUEST_NOT_ACCEPTED` on dialect 2.1 or without server multichannel; `STATUS_USER_SESSION_DELETED` for a session not held; `STATUS_INVALID_PARAMETER` for another dialect, then unsigned; `STATUS_USER_SESSION_DELETED` for another `ClientGuid`; `STATUS_REQUEST_NOT_ACCEPTED` in setup or expired and re-authenticating; `STATUS_NETWORK_SESSION_EXPIRED` expired; `STATUS_NOT_SUPPORTED` null or guest; `STATUS_REQUEST_NOT_ACCEPTED` already on this connection; `STATUS_ACCESS_DENIED` bad signature; `STATUS_NOT_SUPPORTED` another principal (§9, point 10). | MUST | RFC 22 §4.2 | T5.6 |
| R51 | Row: each bind refusal answers its status; a `TREE_CONNECT` naming the session on that connection is then `STATUS_USER_SESSION_DELETED`, except where the connection already carried it; a valid session still serves its first channel. | test row | RFC 22 §18 (§4.2) | T5.6 |

### 3.3 The client record

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R29 | The client record of a machine is keyed by `ClientGuid` alone and holds no principal (§9, point 10); `Connect` sets `ClientIsMachine` and `Recovery` reconnect, with `Boot` zero and no adapter bytes. | MUST | RFC 22 §4.4, §16.4 | T5.4 |
| R30 | `Connect` is sent at the first authenticated session of a client on the node, again after the node's entry was removed, at each new node epoch, or when the `Connect` a session skipped behind failed; it is never refused for the principal. | MUST | RFC 22 §4.4, Appendix G | T5.4 |
| R31 | A null session joins no client, and since a re-authentication keeps its kind (R40), it never joins one; a guest session joins only its own record (R58). | MUST | RFC 22 §4.4 | T5.4, T5.5 |
| R32 | A session counts from the step that decides or skips its `Connect`, is counted once and ends once; the per-client step is never held across a call. | invariant | RFC 14 §2.1 | T5.4 |
| R33 | A setup that skipped its `Connect` answers only once a `Connect` has listed the node. | MUST | RFC 14 §2.1 | T5.4 |
| R34 | After any `Connect` returns a `Gen` and the node holds no session of the client, the adapter sends `Disconnect` with `Last` and that `Gen`; a newer `Gen` returned by `Disconnect` is stored and the decision retaken. | MUST | RFC 14 §2.1, RFC 20 §3.2 | T5.4 |
| R35 | A node holding a session of the client is listed again at each new node epoch. | MUST | RFC 14 §2.1 | T5.4 (§9, point 2) |
| R36 | `LOGOFF` calls `Disconnect` with `Logoff`, and `Last` at the node's last session of the client; it closes only that session's opens. | MUST | RFC 22 §4.4, Appendix G | T5.4 |
| R37 | `SignIn`, the setup's client-record calls and a `Disconnect` repeated at a newer `Gen` are the only mutating calls of a session setup or a `LOGOFF` outside the one-call rule. | invariant | RFC 20 §4.3 | T5.3 to T5.7 |
| R38 | Row: two users on one `ClientGuid` share one record. | test row | RFC 22 §18 (§4.4) | T5.4; the durable reconnect with epic 10 |
| R39 | Row: one logoff leaves the node listed, the last unlists it; a setup raced against the last logoff is listed exactly when it holds a session. | test row | RFC 14 §12 (L52) | T5.4; the opens with epic 7 |
| R52 | A connection negotiated with an all-zero `ClientGuid` is served and none of its sessions joins a machine's record. Each session of it that authenticates, neither null nor guest, joins a record of its own, shared with no other and named by gateway node, node epoch and session ID. Its opens get no lease, oplock, durable or persistent handle, and the adapter passes no app instance for them (§9, point 10). | MUST | RFC 22 §4.4 | T5.4; the opens epics 9, 10 |
| R53 | Row: two machines sending a zero `ClientGuid` sign in as users and each session sends `Connect` under a name of its own; a `LOGOFF` of one closes its opens alone; a null session sends no `Connect`, and re-authenticating it as a user is refused and still sends none. | test row | RFC 22 §18 (§4.4) | T5.4, T5.5; the opens with epic 7, the lease and handle half T10.5 |
| R54 | A record whose `Recovery` is reconnect or never, that no live node lists and that holds nothing, is released without waiting for its client, once that is safe to tell: the process that made each of its entries has ended, and every shard the record marks is served with its durable opens restored, holding none of its state. A `Connect` that lands first keeps it (§9, point 12). The check against a batch move, and an entry of an older epoch whose process is alive, are the cluster stage's. | MUST | RFC 14 §2.1 | T5.4 |
| R58 | A guest session joins, at its setup, a record of its own, shared with no other, whose `Recovery` is never and whose name is its gateway node, node epoch and session ID, whatever `ClientGuid` the client sent. Its opens get no lease, oplock, durable or persistent handle, and the adapter passes no app instance for them (§9, point 11). | MUST | RFC 22 §4.4; RFC 14 §2.1 | T5.4; the opens epics 9, 10 |
| R59 | Row: two guest sessions sending one non-zero `ClientGuid` each send `Connect` under a name of its own; a `LOGOFF` of one and a dropped connection of the other each close that session's opens alone and release its record; re-authenticating one as a user is refused, sends no second `Connect`, and ends the session and its record with it. | test row | RFC 22 §18 (§4.4) | T5.4, T5.5; the opens with epic 7, the lease and handle half T10.5 |

### 3.4 Re-authentication, expiry and `PreviousSessionId`

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R40 | A `SESSION_SETUP` naming an existing session without the binding flag re-authenticates it, passing the current evidence in `SignInStep`; it must prove the session's own principal and kind (user, guest or null). A success keeps trees, opens and keys and replaces the groups and the evidence in one step; another principal or kind is `STATUS_ACCESS_DENIED` and is a failed one (R41). | MUST | RFC 22 §4.1, RFC 18 §3.8 | T5.5 |
| R41 | A failed re-authentication ends the session: opens close, pending notifications complete `STATUS_NOTIFY_CLEANUP`, trees are removed, one `Disconnect` with `Logoff`. | MUST | RFC 22 §4.1 | T5.5, T5.4; notifications epic 11 |
| R42 | An expired session refuses `STATUS_NETWORK_SESSION_EXPIRED` everything but `SESSION_SETUP`, `LOGOFF`, `CLOSE`, an unlocking `LOCK` and a break acknowledgement. | MUST | RFC 22 §4.1, RFC 18 §3.8 | T5.5 |
| R43 | A `PreviousSessionId` the node holds is torn down before the setup completes, only once `SignIn` succeeded and bound the same `PrincipalID`. | MUST | RFC 22 §4.3 | T5.7 |
| R44 | A failed, anonymous or other-principal setup leaves the previous session untouched, and the answer is the same as without the field. | invariant | RFC 22 §4.3 | T5.7 |
| R45 | A previous session this node does not hold is ignored. | MUST | RFC 22 §4.3 | T5.7 |
| R46 | Row: a wrong password tears the session down; a new ticket sets a new expiry and the tree and the open still work; another user, or anonymous, is `STATUS_ACCESS_DENIED` and tears the session down. | test row | RFC 22 §18 (§4.1) | T5.5; opens T11.5, T16.3 |
| R47 | Row: an expired session's `READ` is refused while `CLOSE`, unlocking `LOCK`, lease acknowledgement and `LOGOFF` succeed. | test row | RFC 22 §18 (§4.1) | T5.5; the rest T11.5, T16.3 |
| R48 | Row: `PreviousSessionId` with a wrong password, a null session, another user (untouched) and the same user (torn down). | test row | RFC 22 §18 (§4.3) | T5.7; the open files' half T10.5 |
| R49 | No session metric carries a share, client, session, file or principal label, and no span attribute a path, a name, a SID, a principal or a client address. | MUST NOT | RFC 22 §16.7, §19, RFC 20 §10 | T5.2, T5.3 |

## 4. Decisions

| # | Decision | Why | Prior art | Marker |
| --- | --- | --- | --- | --- |
| D1 | The registry is one table per server with a per-connection view of the sessions that connection set up or bound. | A bind looks a session up across connections; every other request looks only at its own connection. | none verified | `decision:` |
| D2 | A session's state is immutable and republished whole on re-authentication. | A request reads one security context for its whole run, and its `Identity` is built from it each time (R57). | none found | `decision:` |
| D3 | Each client record has one mutex around the count and the `Gen`, never held across a service call. | RFC 14 §2.1's per-client step. | none found | `decision:` |
| D4 | Sessions in setup are capped at 64 per connection and timed out at 60 s on the host's clock. | Each holds sign-in state a client can start and never finish (RFC 22 §4.1). An adapter's timers run on the host's clock whatever `Deps.Clock` is (RFC 20 §3.4). | none found | `decision:` |
| D5 | A re-authentication renews a proof and never changes the principal or the kind. | RFC 22 §4.1's decision: an open admits only its opener. | MS-SMB2 3.3.5.5.3. | `decision:` |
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
pkg/metadata/               T5.4 the call that lists client records
pkg/openstate/              T5.4 the release of records a stopped node left
```

## 6. Subtasks

### T5.1 `SESSION_SETUP` and `LOGOFF` structs

**Subtask T5.1 estimate: 1 man-days.**

- **Track:** A. **Depends on:** E1's table, the SMB2 codec generator.

**Covers:** R1, its wire half.

**Deliverables:** the tagged request and reply structs of both commands, their generated codec, their rows added by T5.3 and T5.4.

**Acceptance criteria:** every published MS-SMB2 example of the two commands decodes and re-encodes to the same bytes; a security buffer offset or length past the message is refused.

**Tests:** golden vectors from MS-SMB2 and a Samba capture (a field at a wrong offset); a fuzz target over both requests (a panic or an allocation past the message size).

Rules: 2, 7, 12.

### T5.2 The session registry

**Subtask T5.2 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** E1's `protocol.Session`, E3's key source interface.

**Covers:** R2, R10, R11, R17, R18, R20, R49, R61, R62.

**Deliverables:** `protocol/sessions.go`: the node epoch read once per new session (§9, points 2 and 4), add, look up by connection and by ID, channels, a new session's `Trees` (epic 6, D3), carried by the `Session` a re-authentication publishes and ended with `RemoveAll` at teardown, the key source E3 declares, teardown once at the last channel, and a gate that holds a reconnect of a session until its cleanup ends or its `Disconnect` is handed to `Deps.Retry`; the end of a session is fired once here, and T5.4 decides `Last`, `Gen` and the retries; `ConnInfo.Session` set as §9, point 3 settles.

**Acceptance criteria:** session IDs start at 1 and are never reused in a process; losing one of two channels calls nothing; losing the last calls `Disconnect` once; a slow cleanup of one session delays no other; the registry passes E3's key source conformance suite.

**Tests:** table tests of lookups (a request served on a session another connection set up); two channels closed in both orders and at once under `-race` (a double or missing `Disconnect`); a blocked `Disconnect` with a second session served meanwhile (cleanup blocking every session); a pool with room for two sessions, one of them in setup (a session charged only once set up, or a charge given back early or never); two connections of one address at its quarter, and a third of another (a limit for each connection, or one address that keeps every other out); leak check.

Rules: 3, 4, 8, 11.

### T5.3 `SESSION_SETUP`: sign-in

**Subtask T5.3 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T5.1, T5.2, E3 (key derivation, signing, preauthentication hashes), E4 but T4.3 (`Exchanges`, `gss.Identity`); S6a for the rows that call `SignIn`; T4.3 and S6b for the Kerberos rows.

**Covers:** R1 to R14, R16, R37, R49, R55 to R57, R60 to R62.

**Deliverables:** the handler and its row, `Unannounced` (RFC 22 §16.5): SPNEGO through one `Exchanges` per connection, keyed by session ID, `SignIn`, keys derived, the final response signed, the identity and `Call` of RFC 22 §16.1, keyless sessions, sessions in setup with their cap and timer, `Established`.

**Acceptance criteria:** on `memory.New`, NTLMv2 and Kerberos sessions reach a signed success (Kerberos with T4.3 and S6b); a wrong password is `STATUS_LOGON_FAILURE` and leaves no session; the 65th first leg is refused; after 60 s, in a `testing/synctest` bubble, a later leg is refused; a null and a guest session hold no key and accept an unsigned request; a request on a session in setup other than those R11 names, and one naming a session the connection does not hold, an unsigned `ECHO` included, are `STATUS_USER_SESSION_DELETED`; an SMB request's `Call` has `OpenFilesKeepNames` and not `PrivilegeOnEveryCall`; a setup refused after `SignIn` accepted its credential, as one whose `mechListMIC` is missing or wrong, is on the logon record as refused, beside `SignIn`'s own event.

**Tests:** the 65-leg and 60 s row, at 64 and 65 and at just before and after 60 s in a `testing/synctest` bubble (an off-by-one cap or a timer from the first leg); after the 60 s, a new first leg answered `STATUS_MORE_PROCESSING_REQUIRED`, then the connection closed and no session in setup left (a slot never given back); each mechanism with a wrong password, and a `SignIn` error injected (a failure turned into a guest); the captured token bytes handed to `SignInStep` (bytes re-encoded and the MIC failing); a `Call` assertion (a capability, the session or the client lost); a table of `Proof`, `Protection`, source address and no claims for each kind of session (an identity that says more was proven than was); the golden file and the property test of R55 (a reply byte or a call field that drifted); two requests of one session, its security context replaced by the test between them (an `Identity` kept from the first); a sign-in whose `Identity` is compared with what `SignIn` returned (an ID or SID the adapter added); a null and a guest setup each reported once through `Keyless`, and a guest one whose exchange ends first not at all (an anonymous session left unrecorded, or one recorded that never was).

Rules: 3, 7, 8, 9.

### T5.4 The client record and `LOGOFF`

**Subtask T5.4 estimate: 3.5 man-days.**

- **Track:** A. **Depends on:** T5.2, T5.3.

**Covers:** R19, R20, R29 to R39, R41, R52 to R54, R58 to R60, R62.

**Deliverables:** the per-client count and `Gen`, `Connect` with its `ClientInfo` and callbacks, `Disconnect` from `LOGOFF` and from a closed connection, retries through `Deps.Retry`, the `LOGOFF` handler and row, the record of its own for a guest session and for an all-zero `ClientGuid`, and the release of R54 in open state, with the store call that lists client records.

**Acceptance criteria:** two sessions under one `ClientGuid` send one `Connect`; the first `LOGOFF` sends `Disconnect` without `Last`, the second with it; a null session sends neither `Connect` nor a client ID; a guest session sends one `Connect`, with `Recovery` never and a name made of its node, node epoch and session ID; two authenticated sessions of an all-zero `ClientGuid` send two `Connect`s under two names; after a restart, a record that no live node lists and that holds nothing is gone once every shard it marks is served, and not before, and one holding a persistent open stays; a failing `Disconnect` is repeated until it succeeds or answers `ErrStaleClient`.

**Tests:** on `memory.New` and `vfstest.Faults`, with the interleavings forced by gates: a setup raced against the last `LOGOFF` (a node unlisted while holding a session); a second setup skipping a `Connect` that then fails (a session served unlisted); a connection dropped during `Connect` (a count that never ends); a `Disconnect` answering a newer `Gen` (the decision not retaken); two users on one `ClientGuid` (a record keyed by principal); two connections of an all-zero `ClientGuid` (unrelated machines merged into one record, or an authenticated session left with no client); two guest sessions sending one non-zero `ClientGuid`, one logged off and one dropped (a guest joined to a machine's record or to another guest's, or a record left listed); a restart over the same store with a record left behind (a record kept for ever, or one holding state released); a `Connect` landing between the check and the delete (a connected client's record deleted); a marked shard not served yet (a record released before its durable opens are back); a `Disconnect` failing past 30 s with a reconnect served meanwhile (a client locked out while the primary does not answer); a newer `Gen` after the adapter stopped (repeats that never end); a case in `metadatatest` for the listing call, on every backend (a record missed or listed twice).

Rules: 7, 8, 10.

### T5.5 Re-authentication and expiry

**Subtask T5.5 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T5.3, T5.4; T4.3 and S6b for the rows that need a ticket; epic 6's T6.1 for the tests of a related `TREE_CONNECT`, which run there if it lands later.

**Covers:** R11, R12, R13, R16, R26, R28, R31, R37, R40 to R42, R46, R47, R53, R59, R60.

**Deliverables:** re-authentication in the handler, the teardown on failure, and `Expired` set on the `SESSION_SETUP` row: `core` already refuses every other request on an expired credential, releases such as `LOGOFF` excepted. On success, the request's own `State.Session` is pointed at the new session, so the `Call` of a related member after it carries the new groups and evidence.

**Acceptance criteria:** success keeps keys, trees and opens and replaces the groups and the evidence; re-authenticating as another user, or changing between user, guest and null, is `STATUS_ACCESS_DENIED` and sends no `Connect`; any failure ends the session as `LOGOFF` does; past expiry only the listed commands run, and a new ticket lifts the refusal; requests in flight during a re-authentication keep the identity they started with.

**Tests:** a re-authentication leg answered `STATUS_MORE_PROCESSING_REQUIRED` followed by a related `TREE_CONNECT`, on a valid session, where it runs as the identity the session holds, and on an expired one, where it is `STATUS_NETWORK_SESSION_EXPIRED` (a member refused mid re-authentication, or let through past expiry; needs epic 6's `TREE_CONNECT`, so it runs there if that lands later); a wrong password on a live session (old evidence outliving a failed proof); a table of every command that has a row by then against an expired session on the injected clock, the rest in T11.5 and T16.3 (a data command let through or a release refused); re-authentication under concurrent requests with `-race`; the nonce counter after re-authentication (a restarted counter); a null and a guest session each re-authenticated as a user (a `Connect` sent for a change that must be refused, or the guest's record left behind); a user session re-authenticated as another user, as guest and as null (a session that changes principal, one refused but left alive with its record listed, or a change of kind reported as a session); a re-authentication abandoned past 60 s in a `testing/synctest` bubble, the session still serving, then its later leg tearing it down (an abandoned attempt ending a working session, or a late leg accepted); a re-authentication of an expired session that succeeds, followed by a related `TREE_CONNECT`, which runs (a member judged by the expired session; needs epic 6's `TREE_CONNECT` too).

Rules: 8, 9.

### T5.8 The scripted client

**Subtask T5.8 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T5.3, E3 (stages' signing and sealing functions), E4 but T4.3 (`gsstest`); S3 for the loopback rows; S6a for the rows with an authenticated session; T4.3 and S6b for the Kerberos row.

**Covers:** R9, R15, R63, and RFC 20 §4.4's SMB handshake end to end.

**Deliverables:** `adaptertest/smbclient`: sends the bytes a test gives it, or requests whose header fields the test chooses, alone or chained; signs and seals through the stages' own functions, from the client's end (`Signer.Client`, `Sealer.Client`); signs in through an initiator its caller gives it, `gsstest`'s in tests, which no file of the client imports; and returns each record as it arrives, interims, breaks and the server's close included. Sending and reading are separate calls, so how many requests are in flight is its caller's choice.

**Acceptance criteria:** over loopback, a guest session, an NTLMv2 session and, with T4.3 and S6b, a Kerberos session complete and their replies verify; a request with `SessionId` 0 is refused; after a sign-in, an unsigned `ECHO` with `SessionId` 0 succeeds, one with a `SessionId` never issued is `STATUS_USER_SESSION_DELETED`, and an unsigned `CANCEL` with `SessionId` 0 gets no reply.

**Tests:** the handshake at each dialect the server negotiates, signed and encrypted (keys that agree in unit vectors and not on the wire); the no-session row of R15 (a command that reaches a share without a sign-in, or an `ECHO` let through on a session the connection does not hold); a tampered request refused; a connection with only a guest session still open past `handshake_timeout`, one with no session set up closed at it (the deadline not ended by a guest session, or ended with no session); R63's row, `TestASlowSetupIsAnsweredOnce`, the wait measured by another client's `ECHO` put off meanwhile (an interim where a client expects none, or a tree whose ID its client never learns).

Rules: 1, 4, 7, 11.

### T5.6 Multichannel

**Subtask T5.6 estimate: 2 man-days.**

- **Track:** A. **Depends on:** T5.2, T5.3, T5.5 (the expired and re-authenticating states a bind is refused in), T5.8 (the client the loopback bind runs on), E3 (binding preauthentication hash).

**Covers:** R12, R13, R16, R18, R21 to R28, R37, R50, R51.

**Deliverables:** binding in the handler, per-channel signing keys, the `QUERY_NETWORK_INTERFACE_INFO` `ioctl/` file.

**Acceptance criteria:** a bound channel signs with its own key; each refusal of R50 answers its status; a failed bind leaves the session as it was; a related member after an unfinished bind is refused; the query lists the addresses the answering node holds now and no other; over loopback, a channel binds and each refusal reaches the client.

**Tests:** a table with one bind per refusal of R50, two faults at once where the order decides the status (a check out of order or missing); the 3.1.1 channel key checked against a vector with the binding connection's hash (a key derived from the first channel's hash); a failed bind followed by a request on the first channel (a session damaged by a stranger's bind) and by a `TREE_CONNECT` naming the session on the refused connection (a channel added that the table refuses); a bind answered `STATUS_MORE_PROCESSING_REQUIRED` with a related `LOGOFF` behind it, refused with `STATUS_USER_SESSION_DELETED` while the session still serves its first connection (an unfinished bind that ends someone's session); the query on a server with two listeners (a stale or foreign address); nonce uniqueness across two channels; the §18 binding row and the refusals over loopback (a bind that passes on vectors and fails on the wire); a bind abandoned past 60 s in a `testing/synctest` bubble, the session still serving its first connection (an abandoned bind ending the session).

Rules: 3, 4, 7, 8.

### T5.7 `PreviousSessionId`

**Subtask T5.7 estimate: 1 man-days.**

- **Track:** A. **Depends on:** T5.4.

**Covers:** R43 to R45, R48, R37.

**Deliverables:** the check after `SignIn` and the previous session's teardown, as a lost connection's: `Disconnect` without `Logoff`.

**Acceptance criteria:** only the same `PrincipalID` tears the previous session down, and before the new setup is answered; every other case changes neither the previous session nor the reply.

**Tests:** the §18 row with a wrong password, a null session, another user and the same user (an attacker ending a session by guessing its ID); a previous session ID the node never issued; a setup whose previous session is logging off at once (two teardowns).

Rules: 8.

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
  E6(["epic 6: T6.1"]) -. "related TREE_CONNECT tests" .-> T55
  T53 --> T56["T5.6 multichannel"]
  T55 --> T56
  T58 --> T56
  T54 --> T57["T5.7 previous session"]
  T53 --> T58["T5.8 scripted client"]
  S3(["S3: SMB on core"]) -.-> T58
  S6a -.-> T58
  classDef sync stroke:#555,stroke-width:2px,fill:none
  class E3,E4,E6,S3,S6a,S6b sync
```

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T5.1, T5.2 | 3.5 | epic 3 | The wire and the table, with no sign-in yet. |
| 2 | T5.3, T5.8 | 4.5 | PR 1, epic 4 but T4.3, S3, S6a | A sign-in and the client that drives it over loopback. |
| 3 | T5.4, T5.7 | 4.5 | PR 2 | Every path that ends a session. |
| 4 | T5.5, T5.6 | 3.5 | PR 3 | The two ways a live session changes. |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

1. **What ends the handshake deadline.** Settled by RFC 20 §4.7: SMB calls `Established` at its first session set up, null and guest included. R9 and the T5.8 test follow it.
2. **The node epoch.** RFC 22 §4.3 names a session by node, node epoch and session ID, and `Deps` as merged gives the adapter the node ID only. This document follows a `Deps.NodeEpoch` function added to RFC 20 §3.4, pending in [#8701](https://github.com/cubbit/dittofs/pull/8701). On one node the epoch is fixed for the life of the process. In a cluster it can rise under live sessions (RFC 14 §2.1), and nothing tells an adapter when: the trigger of the re-list R35 asks for is left to the cluster stage.
3. **`ConnInfo.Session`.** RFC 20 §3.4 names a `Conn` call that no document defines. This document follows `Conn.SetSession` added to RFC 20 §4.7, pending in [#8701](https://github.com/cubbit/dittofs/pull/8701).
4. **`SessionRef.Node`.** On `develop` it is a `uint64`, while a node ID is 16 bytes, and open state lists a node under zero. A single node keeps it zero; widening it is the cluster stage's.
5. **The session metrics.** RFC 22 §19 names `smb_sessions`, `smb_channels` and `smb_bind_refused_total`, and SMB code records no metric (RFC 22 §16.7). No subtask records them until RFC 20 §10 or RFC 22 §19 says how.
6. **What a session log may carry.** Rule 3 keeps principals and client addresses out of log lines, while RFC 25 §5.4 lets logs carry principal IDs, client addresses and client IDs. R49 follows RFC 20 §10 and restricts metric labels and span attributes only.
7. **Adapter record counters.** `adapter_record_decode_failures_total` comes with the client record only where it carries `Adapter` bytes. SMB's client record carries none, so T5.4 records neither it nor `adapter_record_replays_total`. `translate` brings the decode failures in epics 7, 8 and 12. `adapter_record_replays_total` counts `CREATE` and `LOCK` replays answered from the record (RFC 22 §16.7), so it comes with the replay work of epics 10 and 11.
8. **The `mechListMIC`, the null and guest request and `ServerNames`.** RFC 22 §4.1 and RFC 18 §3.1 now state them. T5.3, T5.5 and T5.6 take them from there.
9. **The anonymous session key.** RFC 22 §4.1 makes a null session keyless, while the NTLM exchange still derives a key from an all-zero base key that a client may use to seal. This document follows RFC 22; `smbtorture`'s anonymous encryption case shows whether that holds, in epic 16.
10. **Bind refusals, the zero `ClientGuid` and the client record.** R29, R30 and R50 to R54 follow RFC 22 §4.2 and §4.4 and RFC 14 §2.1 as [#8702](https://github.com/cubbit/dittofs/pull/8702) changed them.
11. **A guest's client record.** A guest session's `CREATE` needs a client, as `pkg/openstate` refuses an open whose client it does not know with `ErrStaleClient`. RFC 22 §4.4 therefore gives each guest session a record of its own, with `Recovery` never, which `vfs.Service`'s `Connect` accepts without proof (R58, R59). A null session opens no file and needs none.
12. **Listing client records.** R54 needs a store call that finds a record with no shard mark, which `Get`, `ByName` and `ByShard` do not. It is `All`, which RFC 14 §11.1 declares.
13. **The clock of the 60 s row.** Settled by RFC 20 §3.4: an adapter's timers run on the host's whatever `Deps.Clock` is, so RFC 22 §16.6's row runs in a `testing/synctest` bubble, as R16 and D4 do.
14. **A new session's ID in its chain.** `Unwrap` takes the `SessionId` a related member inherits from the header before it (RFC 20 §4.7), and the handler makes a new session's ID after that header was read. No RFC says how the ID gets there, for a related member behind the `SESSION_SETUP` that made the session (R11, R14). Settled in T5.3, inside `smb/protocol`: the handler writes the ID on the header `Unwrap` returned for its request. The reply's `SessionId`, its signature and the next member's `Unwrap` read it from there. A chain's members run one after another, so it is there by then.
