# Epic 10: SMB adapter v2 durable and persistent handles, and replay

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §4.3, §4.4, §6.4, §6.5, §9.4, §16.2, §16.4 (open rows), §16.5, §17 (S4, S14, S25, S29), §18, Appendix D; [RFC 14](../docs/internals/rfcs/rfc-14-open-state.md) §2.2, §8.1; [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0, §3.1; [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.7, §6.4. External: MS-SMB2 3.3.5.9.6, 3.3.5.9.7, 3.3.5.9.10, 3.3.5.9.12, 3.3.5.9.13.

**Track:** A.

**Epic 10 estimate: 6 subtasks, 17.5 man-days.**

The SMB plan gives 13. Three service changes are added to it: the service does not yet apply the channel sequence to the requests that name an open, and judges a replayed create as a new one before open state sees it (T10.3), and an open under no lease that reconnects from another client moves to that client (T10.2b).

**Depends on:** epic 9 (caching requests on `CREATE`, the returned grant), epic 7 (`CREATE`, `FileId`s, create context decoding), epic 5 (sessions, the client record, `PreviousSessionId`, the scripted client), a signed session over loopback (S4b), and epic 2's T2.5, the service change that gives a directory no durability.

**Blocks:** E16.

## 1. Goal

An open made with a durable or persistent handle outlives the connection it was made on. A client that comes back finds it by its `FileId`, under the matching rules, and a request it sends again is answered without being applied twice.

At the end of the epic:

- a `CREATE` that asks a durable or persistent handle, and may have one, is answered with the durable response context;
- a reconnect attaches the open to the new session and tree, or is refused and leaves the open as it was;
- a replayed `CREATE` returns the open the first one made, and a stale channel sequence is refused;
- an app instance replaces its predecessor.

### 1.1 In scope

- The `DHnQ`, `DH2Q`, `DHnC`, `DH2C`, `AppInstanceId` and `AppInstanceVersion` create contexts: decoding, and the response contexts.
- Durability, its timeout and its grant rule on `CREATE`.
- Reconnect, including the service changes it needs: the name match of a lease reconnect, the write-through mark of an open, the refusal of another principal and the move of an open to another client.
- Replay of `CREATE` by create GUID, and the channel sequence of a request on 3.x, with the service changes they need.
- App instance takeover, including the service error that tells a refused version apart.
- The loopback rows of RFC 22 §18 for the above.

### 1.2 Out of scope

| Item | Owner |
| --- | --- |
| `CREATE` itself: disposition, access, share mode, names | epic 7 |
| `FileId` encoding and its persistent half | epic 7 |
| Caching requests on `CREATE`, breaks and their acknowledgements | epic 9 |
| `PreviousSessionId` teardown and the per-session `Disconnect` | epic 5 |
| The client record and the record of a session with an all-zero `ClientGuid` | epic 5 |
| Lock sequences and the replay of `LOCK` | epic 11 |
| `smbtorture` and WPTS runs | epic 15 (turned on), epic 16 (green) |
| The §18 rows "durable across primary loss" and "stable on persistent", a restart or failover under load | epic 16 |
| A lost gateway node, a replay through another node, the request ID vectors of §16.2 | the cluster stage |
| A durable handle on a named stream, asked persistent or not: the service refuses an open that names one | deferred until the store lists and creates streams |
| Resilient handles (`FSCTL_LMR_REQUEST_RESILIENCY`) | never (RFC 22 §6.5) |

### 1.3 Names used here

- **E2:** the service changes SMB needs before its file operations.
- **E5:** sessions, the client record and the scripted client.
- **E7:** files: `CREATE`, `CLOSE`, `FileId`s and data.
- **E9:** caching, breaks and held requests.
- **E10:** this epic.
- **E11:** byte-range locks and change notification.
- **E15:** integration with the node, the SMB suites turned on.
- **E16:** in-process rows, SMB suites, end to end and system rows.
- **S4b:** a signed session over loopback, needed because only an authenticated session is granted a lease or a durable handle.
- **S4:** a durable or persistent reconnect succeeds only for the open's principal, share, `CreateGuid` and lease key, and under a lease its `ClientGuid` (RFC 22 §17, as §9 point 1 changes it).
- **S14:** a durable reconnect is routed by the `FileId`'s persistent half, and a previous session held on the node is torn down before the new one completes (RFC 22 §17).
- **S25:** replay, one of the invariants of RFC 22 §17, its create and channel sequence half.
- **S29:** a successful reconnect attaches the open to the reconnecting session (RFC 22 §17).

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | all | Handlers on `memory.New` with `vfstest.Faults`; the service changes on the open-state table and the metadata conformance suites; loopback only in T10.5. |
| rule 2, Fuzz tests where relevant | T10.1, T10.2a, T10.4 | A fuzz target over the durable request and reconnect contexts and the app instance contexts. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | all | No recorder in SMB code; `smb_reconnects_total` (RFC 22 §19) waits until RFC 20 §10 or RFC 22 §19 says how it is recorded (§9, point 9). |
| rule 4, Leaks, allocations and profiles | T10.2a, T10.2b, T10.5 | Every pipeline test ends with the leak check; a change to the `FileId` tables reports its mutex and block profiles. |
| rule 5, Known failures shrink | all | No suite runs here; epic 15 turns them on and epic 16 burns them down. |
| rule 6, v2 ignores v1 | all | Nothing is taken from the v1 adapter. |
| rule 7, Real dependencies for properties of those dependencies | T10.1, T10.4, T10.5 | Context vectors from MS-SMB2's examples and Samba captures; loopback over real TCP; a failover row never flushes first. |
| rule 8, Translate, never decide | all | One `Open` per `CREATE`; matching, takeover and the version comparison are the service's. |
| rule 9, Code comment conventions | all | The `decision:` notes of §4 sit at their code sites. |
| rule 10, A test must be able to fail | all | Each test below names the bug it catches. |
| rule 11, A symbol is exported only if an interface uses it | T10.1 to T10.4 | The context structs stay in `smb/wire` for `smb/ops` and the scripted client; the new fields and error of `pkg/vfs` and `pkg/openstate` are used across packages. |
| rule 12, Each subtask creates only what it declares | all | No context codec before the handler branch that reads it. |
| rule 13, Nothing deferred is lost | all | §9. |

## 3. Requirements

Kind: MUST and MUST NOT are RFC 22's or RFC 14's own words; invariant is a row of RFC 22 §17; bound is a limit; rule is a statement of the RFC with no key word.

### 3.1 Asking for durability

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Durable v1 (`DHnQ`) is granted only with a batch oplock or a lease with handle caching, with a timeout of 60 s. | rule | RFC 22 §6.4 | T10.1 |
| R2 | Durable v2 (`DH2Q`) without the persistent flag is granted as v1, with the client's timeout, 60 s if zero, at most 300 s. | bound | RFC 22 §6.4 | T10.1 |
| R3 | Durable v2 with the persistent flag is granted persistent on a continuously available share, with the same timeout bound, whatever caching it holds. | rule | RFC 22 §6.4 | T10.1 |
| R4 | A session of a connection whose `NEGOTIATE` carried an all-zero `ClientGuid` is granted no durable or persistent handle, and the `CREATE` passes no app instance. | rule | RFC 22 §4.4, §6.4 | T10.1, T10.4 |
| R5 | A `CREATE` asking a durable or persistent handle on a directory is granted a volatile open, with no durable context in the response. | MUST | RFC 22 §6.4; RFC 14 §8.1 | T10.1 |
| R6 | A durable or persistent request states a timeout and `WantOpenID`, or the service refuses it. | rule | RFC 14 §8.1 | T10.1 |
| R7 | The open's `FILE_WRITE_THROUGH` holds after a reconnect: each later write on it is stable. | rule | RFC 22 §9.4 | T10.2a |
| R8 | Each write on a persistent open, or on any open of a continuously available share, is stable before it is acknowledged; the service makes it so. | MUST | RFC 22 §6.4; RFC 14 §8.1 | T10.5 |

### 3.2 Reconnect

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | A reconnect (`DHnC`, `DH2C`) is routed by the `FileId`'s persistent half to the open's shard, never by the path. | MUST | RFC 22 §6.4; invariant S14 | T10.2a |
| R10 | It succeeds only for a durable or persistent open whose timeout has not run out. | rule | RFC 22 §6.4 | T10.2a |
| R11 | It succeeds only for the open's principal and share. | invariant | RFC 22 §6.4, §17 | T10.2a |
| R12 | For an open under a lease it succeeds only from the open's `ClientGuid`, v1 or v2. A v2 reconnect succeeds only with the open's `CreateGuid`. | invariant | RFC 22 §6.4, §17; MS-SMB2 3.3.5.9.7, 3.3.5.9.12 (D5) | T10.2a, T10.2b |
| R13 | The lease key presented is the open's, and none for an open with none. | invariant | RFC 22 §6.4, §17 | T10.2a |
| R14 | It succeeds only for an open attached to no live session. | rule | RFC 22 §6.4 | T10.2a |
| R15 | Every mismatch of R10 to R14 is `STATUS_OBJECT_NAME_NOT_FOUND`, but another principal, with nothing else refusing the reconnect, is `STATUS_ACCESS_DENIED` and leaves the open as it was (§9 point 2). | rule | RFC 22 §6.4 | T10.2a |
| R16 | For an open under a lease and without delete on close, the create names the open's file, compared under the share's case rule; another name is `STATUS_INVALID_PARAMETER` and leaves the open as it was. | rule | MS-SMB2 3.3.5.9.7; SMB plan §3, gap 21 (D2) | T10.2a |
| R17 | A successful reconnect attaches the open to the reconnecting session and tree in the step that reconnects it. | MUST | RFC 22 §6.4; invariant S29 | T10.2a |
| R18 | After the primary is lost, a reconnect of a durable open is `STATUS_OBJECT_NAME_NOT_FOUND` and is not accepted as a reclaim; a persistent open reconnects with its lease. | MUST NOT | RFC 22 §6.4 | T10.2a, T10.5 |
| R19 | A connection is kept from the idle timeout while one of its sessions holds a durable open. | rule | RFC 20 §4.7, §6.4 | T10.2a |
| R20 | An open under no lease that reconnects from another non-zero `ClientGuid` moves to that client in the step that reconnects it, with its oplock, locks, state references and charges, and is committed under it before the answer. A connection with an all-zero `ClientGuid`, a session with a record of its own, or a client that already holds an open of the same non-zero `CreateGuid`, is refused. | rule | MS-SMB2 3.3.5.9.7; §9 point 1 (D5) | T10.2b |

### 3.3 Replay

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R21 | A `CREATE` flagged as a replay whose `CreateGuid` names an existing open of the same client returns that open, whatever its disposition, and changes nothing: it is not refused for the name it finds, judged against the first open's deny modes, truncated, extended or undone. | rule | RFC 22 §6.5; RFC 14 §8.1 | T10.3 |
| R22 | A `CREATE` naming a `CreateGuid` another open of the client holds, not flagged as a replay, or replaying a disconnected open or an open of another session, is `STATUS_DUPLICATE_OBJECTID`. | rule | RFC 22 §16.5; RFC 14 §8.1 | T10.3 |
| R23 | On 3.x, each request naming a `FileId` carries its channel sequence and replay flag to the primary, which applies MS-SMB2 3.3.5.2.10 and refuses a stale `WRITE`, `SET_INFO` or `IOCTL` with `STATUS_FILE_NOT_AVAILABLE`. | rule | RFC 22 §6.5, §16.2 | T10.3 |
| R24 | No replay is recognised by message ID, and the gateway node keeps no replay state of its own. | invariant | RFC 22 §6.5; invariant S25 | T10.3 |
| R25 | A replay never runs beside the request it repeats: a `WRITE`, `SET_INFO` or `IOCTL` is refused while a request under an earlier sequence is still in flight, and any other request runs. | invariant | RFC 22 §6.5; invariant S25 | T10.3 |
| R26 | A request that raises a persistent open's channel sequence has the new value committed before it runs, a `READ` included. | rule | RFC 14 §8.1; RFC 22 §6.5 | T10.3 |

### 3.4 App instance takeover

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R27 | `AppInstanceId` and its version are passed as the open's app instance, and the client's `ClientGuid` comes with the call. | rule | RFC 22 §6.4; RFC 14 §8.1 | T10.4 |
| R28 | When the matching open belongs to another client and carries a version, a create whose version is not higher, a create with none included, is refused `STATUS_FILE_FORCED_CLOSED`. | rule | RFC 22 §6.4; MS-SMB2 3.3.5.9.13 (D4) | T10.4 |
| R29 | The earlier open is closed only for another client and a caller whose maximal access includes read; otherwise the create proceeds as if none matched, but for the version. | MUST | RFC 22 §6.4 | T10.4 |

## 4. Decisions

- **D1.** `decision:` the adapter asks durability only when the request may have it (R1 to R3), and sends the durable response context only when the returned grant holds handle caching or the open is persistent. An open the service holds as durable without handle caching is closed at its disconnect (RFC 14 §8.1), so a client that was told nothing loses nothing. No field is added to `OpenResult`, although the SMB plan's §6 proposes, at its gap 22, that the service tie durability to the grant and report it: the adapter's condition already hides from the client every durability it must not be told. Overturned if a case is found where the grant and the service's durability disagree for an open the client was told about.
- **D2.** `decision:` the service matches a lease reconnect's name, in the same step as the rest of the match, and answers `ErrInvalid`. The adapter cannot: a reconnect comes after its `FileId` table is gone, and `OpenResult` carries no name. The reconnect carries the share's fold rule, which open state does not otherwise know, and both names are folded with it. Only the last component is compared, so a reconnect after the file's directory was renamed still succeeds. The comments on `OpenRequest` in `pkg/vfs` and on `Reconnect` in `pkg/openstate` that give the comparison to the adapter are corrected. Overturned if a client is shown to depend on the full path being compared.
- **D3.** `decision:` write-through is a mark on the open in the open-state table at the primary, set from the create, and the service makes each write on such an open stable, as it does for a persistent open. Nothing is added to the stored record: a persistent open's writes are stable anyway, and a durable open lives only in the primary's memory. Overturned if a durable open ever survives its primary's restart.
- **D4.** `decision:` the service answers a refused app instance version with its own error, which still matches the share violation, and SMB answers it `STATUS_FILE_FORCED_CLOSED`. Without it the adapter cannot tell it from a deny conflict. Overturned if no client treats the two differently.
- **D5.** `decision:` an open under no lease reconnects from any `ClientGuid` of the same principal, as MS-SMB2 has it and as the `reopen1a` cases of `smbtorture` expect, and it moves to the new client. The `ClientGuid` travels in clear, so matching it on an oplock reconnect guards nothing the principal does not. Dropping the check without the move would leave the open refused to its new session, since every later request is judged against the open's client. A move is not refused for budget, as an installed open is not. Overturned if RFC 22 §6.4 keeps the match on every reconnect, and then `smbtorture`'s `reopen1a` cases are listed as expected failures.

## 5. Target tree

```text
internal/adapter/smb/wire/     durable and app instance create contexts, request and response
internal/adapter/smb/ops/
    create.go                  durability, reconnect, replay flag and app instance on OpenRequest
internal/adapter/smb/            the open rows of RFC 22 §16.4 and the statuses of §16.5 named here
pkg/openstate/                 name match, write-through mark, another principal's refusal, the move to another client
pkg/vfs/, internal/vfs/        WriteThrough on OpenRequest, stable writes, the channel check,
                               the replayed create's answer, the version and stale sequence errors
```

A file that epic 7 or epic 9 already created gains code here; none is renamed.

## 6. Subtasks

### T10.1 Durability on `CREATE`

**Subtask T10.1 estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** epic 7's `CREATE`, epic 9's caching requests, epic 2's T2.5.

**Covers:** R1 to R6.

**Deliverables:** the `DHnQ` and `DH2Q` request and response contexts; `Durability` and `Timeout` on the `OpenRequest`; the response context per D1.

**Acceptance criteria:**

- Each row of R1 to R3 grants or declines as written, and the response carries the granted timeout.
- A directory, a session with a record of its own and a request without the caching R1 needs get no durable context.

**Tests:**

- Table over request context, caching granted and share kind, asserting the response context (catches: durable granted without handle caching, persistent granted on a share that is not continuously available, a timeout over 300 s or zero passed through).
- Directory and all-zero `ClientGuid` cases, then a disconnect and a reconnect through the service refused (catches: a durability the response hid but the service kept).
- Fuzz target over both request contexts (catches: a panic or an allocation past the message size).

**Rules:** 1, 2, 7, 8, 11, 12.

### T10.2a Reconnect

**Subtask T10.2a estimate: 4 man-days.**

- **Track:** A. **Depends on:** T10.1.

**Covers:** R7, R9 to R19.

**Deliverables:** the `DHnC` and `DH2C` contexts; the routing by `FileId`; the attach to session and tree; the name match of D2, the write-through mark of D3 and `ErrAccess` for another principal in `pkg/openstate`, `pkg/vfs` and `internal/vfs`; `Conn.Keep` for a session holding a durable open and its release.

**Acceptance criteria:**

- A reconnect by the open's principal, share, `ClientGuid`, `CreateGuid` and lease key succeeds, and the reopened `FileId` reads and writes.
- Changing the principal alone is `STATUS_ACCESS_DENIED`; changing any other one alone is `STATUS_OBJECT_NAME_NOT_FOUND`. T10.2b then lifts the `ClientGuid` match for an open under no lease.
- A lease reconnect naming another file is `STATUS_INVALID_PARAMETER`, and the right reconnect still succeeds after it.
- A write on a reconnected write-through open is stable.
- A second disconnect after a reconnect starts the timeout again.

**Tests:**

- Another principal with a wrong `CreateGuid` too is `STATUS_OBJECT_NAME_NOT_FOUND` (catches: the principal checked first). One row per mismatch with its status, an expired timeout, a volatile open and an open still on a live session included, each followed where it can succeed by the right reconnect (catches: a check dropped, or a refused reconnect that destroys the open).
- A name differing only in case on a case-insensitive share and on a case-sensitive one, and a delete on close open reconnected under another name (catches: a byte comparison, a comparison always folded, the delete on close exception lost).
- Reconnect after a rename of the file's directory naming the old path (catches: routing or name match by full path).
- On a share that is not continuously available, a write-through open, a reconnect and a write, with `contenttest.Faults` recording that the write commits before it answers; the same without the mark does not (catches: the mark lost with the connection).
- Two disconnects with a reconnect between, then the timeout (catches: an open still naming the lost session).
- Fuzz target over both reconnect contexts (catches: a panic or an allocation past the message size).
- Idle timeout with and without a durable open (catches: a kept channel never released, or a durable session cut as idle).

**Rules:** 1, 2, 4, 7, 8, 9, 11.

### T10.2b Move of an open to another client

**Subtask T10.2b estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T10.2a, the RFC change of §9 point 1.

**Covers:** R12 (an open under no lease), R20.

**Deliverables:** in `pkg/openstate`, the reconnect of an open under no lease from another client: the open, its oplock, lock owners, state references, charges and recovery accounting move in one step; the new client's shard mark, and a persistent open's record, are committed before the answer; the old record is released when nothing is left under it. The adapter says on the reconnect whether its client may receive a moved open, never for an all-zero `ClientGuid` or a session with a record of its own. The comments that keep the client match on every reconnect are corrected (`pkg/openstate` `reconnects` and `Reconnect`, `pkg/vfs` `OpenRequest`).

**Acceptance criteria:**

- A batch oplock open reconnects under a new `ClientGuid`, then locks, is broken, acknowledges, disconnects and reconnects again.
- A lease open under a new `ClientGuid` is still `STATUS_OBJECT_NAME_NOT_FOUND`, and the right reconnect succeeds after it.
- The end of the old client leaves the moved open open.
- A persistent open moved and reconnected after a restart is found under the new client.

**Tests:**

- The sequence of the first criterion on the open-state conformance suite (catches: a lock, grant or state reference left under the old client).
- Budget of both clients before and after the move and after the close (catches: a charge left behind or counted twice).
- A commit made to fail during the move, then the old reconnect (catches: an open half moved).
- A move to an all-zero `ClientGuid` session and to a client holding the same `CreateGuid` (catches: a second open under one `CreateGuid`). Two v1 opens of one client, both with a zero `CreateGuid`, move one after the other (catches: the zero value taken for a duplicate).

**Rules:** 1, 4, 8, 11.

### T10.3 Replay

**Subtask T10.3 estimate: 4 man-days.**

- **Track:** A. **Depends on:** T10.1.

**Covers:** R21 to R26.

**Deliverables:** the replay flag and `CreateGuid` on the `OpenRequest`; in `internal/vfs`, a create carrying a `CreateGuid` an open of the client already holds, marked as a replay or not, finds that open before the disposition, the rights and the deny modes judge it, and a replayed answer is never truncated, extended or abandoned (today the answer's `Replayed` is not read); `ErrState` (`CreateInUse`) as `STATUS_DUPLICATE_OBJECTID`; the channel sequence and replay flag of every request naming a `FileId` carried to the service on 3.x; in `internal/vfs`, the channel check of the open-state table around each request that names an open, released when the request leaves, and its stale error in `pkg/vfs` with the `STATUS_FILE_NOT_AVAILABLE` status.

**Acceptance criteria:**

- A replayed `CREATE` returns the same `FileId`, creates no second open and leaves the file's data as it is, `FILE_CREATE` and overwrite dispositions included.
- The refusals of R22 answer `STATUS_DUPLICATE_OBJECTID`.
- A stale `WRITE` is `STATUS_FILE_NOT_AVAILABLE` and is not applied, and a stale `READ` is served.
- A `WRITE` replayed under a newer sequence while the original is held is refused, and applies once when sent again after the original ends.
- Two different requests under one message ID on two channels are both applied.

**Tests:**

- A create with an overwrite disposition, a write through it, then its replay; a replayed `FILE_CREATE`; a replay of an overwrite whose first open denies writes (catches: a replay that truncates what was written after the first create, or is refused by the open it replays).
- Replay of a create, flagged and not flagged, a not flagged `FILE_CREATE` among them, on the same and on another session (catches: a second open made, or an open handed to another session).
- Channel sequence table: equal, newer, older, wrapped past 0xFFFF, on a `WRITE` and on a `READ` (catches: a plain integer comparison, a `READ` refused).
- On a persistent open, a `READ` under a newer sequence, then a `WRITE` under the old one refused, and the stored sequence already raised when the `READ` runs (catches: the check made only on `WRITE`, `SET_INFO` and `IOCTL`).
- A `WRITE` held by a delaying wrapper, replayed on a second channel (catches: a replay run beside its original, or a request never uncounted).
- The two channel message ID row (catches: a replay table keyed by message ID).

**Rules:** 1, 7, 8, 9, 11.

### T10.4 App instance takeover

**Subtask T10.4 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T10.1.

**Covers:** R4, R27 to R29.

**Deliverables:** the two app instance contexts; the app instance on the `OpenRequest`; the version error of D4 in `pkg/vfs` and its status.

**Acceptance criteria:**

- A second client with a higher version, and read access, closes the first open.
- From a second client, against an open with a version, an equal, lower or missing version is `STATUS_FILE_FORCED_CLOSED` and the first open stays.
- An open with no version is replaced, whatever version the create carries.
- The same client, or a caller without read, closes nothing.

**Tests:**

- Table over client, version and access and whether the first open has a version (catches: a takeover of one's own open, an unversioned open never replaced, a client refused over its own open, a version refusal answered as a sharing violation, a takeover without read).
- All-zero `ClientGuid` session (catches: two machines closing each other's opens).
- Fuzz target over both contexts (catches: a panic on a short context).

**Rules:** 1, 2, 8, 11.

### T10.5 Loopback rows

**Subtask T10.5 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T10.2a, T10.2b, T10.3, T10.4, the scripted client of epic 5.

**Covers:** R8, R18, and R1 to R29 end to end.

**Deliverables:** the rows of RFC 22 §18 named "§4.3, §6.4 reconnect" (the scripted client's half), "§4.4 client record" and "§4.4 zero `ClientGuid`" (their durable handle halves), "§6.4 matching", "§6.4 directory", "§6.4 routing", "§6.4 app instance", "§6.5 replay" (create GUID and channel sequence), "§4.3 session after a restart", "§4.3 per-session disconnect" and "§4.3 `PreviousSessionId`".

**Acceptance criteria:**

- Each named row passes over real TCP on one node.
- After a restart, a durable reconnect is `STATUS_OBJECT_NAME_NOT_FOUND` and a persistent one succeeds; no data is read back, since the in-memory content does not survive a restart.
- A write on a persistent open commits before it answers.

**Tests:** the rows themselves, each catching the bug RFC 22 §18 names for it; the matching row, which names none, catches a check of user, share or `CreateGuid` removed.

**Rules:** 1, 4, 7, 10, 13.

## 7. Order

```mermaid
graph LR
  E7(["epic 7: CREATE and FileIds"]) --> T101["T10.1 durability"]
  E9(["epic 9: caching requests"]) --> T101
  SVC(["epic 2: T2.5"]) -.-> T101
  T101 --> T102["T10.2a reconnect"]
  T102 --> T102b["T10.2b move of an open"]
  T101 --> T103["T10.3 replay"]
  T101 --> T104["T10.4 app instance"]
  T102b --> T105["T10.5 loopback rows"]
  T103 --> T105
  T104 --> T105
  E5(["epic 5: sessions, scripted client, S4b"]) -.-> T105
  classDef sync stroke:#555,stroke-width:2px,fill:none
  class E5,E7,E9,SVC sync
```

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T10.1, T10.3 | 6.5 | epic 7, epic 9 | What a create asks and what a repeated create answers. |
| 2 | T10.2a, T10.2b | 6.5 | PR 1 | Reconnect and the service changes it needs. |
| 3 | T10.4, T10.5 | 4.5 | PR 2 | Takeover, then every row over loopback. |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

1. **`ClientGuid` on an oplock reconnect.** RFC 22 §6.4 and §17, and RFC 14 §8.1, match the `ClientGuid` on every reconnect. MS-SMB2 3.3.5.9.7 and 3.3.5.9.12 match it only for an open under a lease, and the `reopen1a` cases of `smbtorture`'s `durable-open` and `durable-v2-open`, which RFC 22 §18 asks to pass, reconnect a batch oplock under a new `ClientGuid` and expect success. This document follows MS-SMB2 (R12, R20, D5). The RFC sentences, the decision comment at the match in `pkg/openstate` and RFC 14's rule L15 need the change before T10.2b starts.
2. **Another user's reconnect.** RFC 22 §6.4 answers `STATUS_OBJECT_NAME_NOT_FOUND`; MS-SMB2 3.3.5.9.7 and 3.3.5.9.12 and `smbtorture`'s `durable-open.reopen6` expect `STATUS_ACCESS_DENIED`. This document follows MS-SMB2 (R15). PR 8812 changes RFC 22 §6.4 and §18 and RFC 14 §8.1, and T10.2a starts after it merges. `reopen6` skips itself without a second user; epic 15 passes the harness's `{user2}` to it.
3. **Name match and version error.** R16 and R28 name statuses that RFC 22 §6.4 and §16.5 do not yet state, and D2 and D3 change what RFC 14 and RFC 17 say a request and an open carry. They need an RFC change: the name match and the write-through mark before T10.2a, the version error before T10.4. The `WriteThrough` field epic 1 gives the adapter's open table is then unused.
4. **Reconnect checks MS-SMB2 has and RFC 22 does not list.** The persistent flag of `DH2C` against the open's durability, the version of the lease context, and finding a persistent open by `CreateGuid` when its `FileId` is not found. This document follows the RFC's list.
5. **App instance version and dialect.** MS-SMB2 compares versions only on 3.1.1; RFC 22 and the open-state table compare them on every dialect. This document follows RFC 22.
6. **A reconnect after the ACL narrowed.** Whether it keeps the stored grant or is decided again is open in RFC 19 §10. Open state keeps the stored grant and computes the maximal access anew; this document does not change it.
7. **A replayed create's answer.** `vfs.OpenResult` does not say that a create was answered from the record, nor which durability and timeout the open has. The adapter derives both from the replayed request, and `adapter_record_replays_total` (RFC 22 §16.7) has no producer in SMB code.
8. **The connection of a durable session.** RFC 20 §4.7 names durable opens. A persistent open is taken to count as one.
9. **The reconnect metric.** RFC 22 §19 names `smb_reconnects_total`, and SMB code records no metric (RFC 22 §16.7). No subtask records it until RFC 20 §10 or RFC 22 §19 says how.
10. **Guest sessions.** Pending #8791: a guest session gets a client record of its own and no lease, oplock, durable or persistent handle, the adapter passes no app instance for its opens, and the `CREATE` half of the RFC 22 §18 row "§4.4 guest session" goes to T10.5. Once it merges, T10.1, T10.2b, T10.4 and T10.5 take that rule and row: no open moves to a guest session's client.
