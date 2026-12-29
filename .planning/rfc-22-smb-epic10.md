# Epic 10: SMB adapter v2 durable and persistent handles, and replay

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §4.3, §4.4, §6.4, §6.5, §9.4, §16.2, §16.4 (open rows), §16.5, §16.7, §17 (S4, S14, S25, S29), §18, §19, Appendix D; [RFC 14](../docs/internals/rfcs/rfc-14-open-state.md) §2.2, §8.1, §9.4, §11.3; [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0, §3.1, §4.3; [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.6, §4.7, §6.4; [RFC 16](../docs/internals/rfcs/rfc-16-metadata-store.md) §4.1, §6.1; [RFC 7](../docs/internals/rfcs/rfc-7-namespace-metadata.md) (`Namespace.Rename`). External: MS-SMB2 3.3.5.9.6, 3.3.5.9.7, 3.3.5.9.10, 3.3.5.9.12, 3.3.5.9.13.

**Track:** A.

**Epic 10 estimate: 7 subtasks, 22 man-days.**

The SMB plan gives 13. Five service changes are added to it: the service does not yet apply the channel sequence to the requests that name an open (T10.3), an open under no lease that reconnects from another client moves to that client (T10.2b), the write-through mode of an open is kept in open state and changed through `SetAttr` (T10.2a), a rename writes a persistent open's record in its own transaction and learns the outcome of one that answers an error, for which the store marks a commit of unknown outcome, and a store conflict is answered as a delay on every protocol (T10.6), and an open that is not persistent and asked durability without handle caching is no longer held as durable (T10.1). The lookup that finds a replayed create before it is judged is already on `develop` (#8819) and is not counted.

**Depends on:** epic 9 (caching requests on `CREATE`, the returned grant), epic 7 (`CREATE`, `FileId`s, create context decoding), epic 5 (sessions, the client record, `PreviousSessionId`, the scripted client), a signed session over loopback (S4b), and epic 2's T2.5, the service change that gives a directory no durability (merged, #8852).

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
- Reconnect, including the service changes it needs: the name match of a lease reconnect, the current write-through mode of an open, the refusal of another principal, the move of an open to another client and a durable open kept only under handle caching.
- The rename of a file with persistent opens: their records written in its transaction, its outcome after an error, and the store's mark for a commit of unknown outcome.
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
| An open reconnected after a loss failing its next flush (RFC 22 §9.4) | epic 7 (T7.7) and epic 16 (T16.2) |
| `smbtorture` and WPTS runs | epic 15 (turned on), epic 16 (green) |
| The §18 rows "durable across primary loss" and "stable on persistent", a restart or failover under load | epic 16 |
| The steps of the §18 row "§6.4 client and name" that send `LOCK`, or `SET_INFO` and `QUERY_INFO` of the mode: they need epics 8 and 11 too | epic 16 (T16.2) |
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
- **S4:** a durable or persistent reconnect succeeds only for the open's principal, share, `CreateGuid` and lease key, and, for an open under a lease, its `ClientGuid` and, unless it is delete on close or its name was cleared, its file name (RFC 22 §17, as §9 points 1 and 3 change it).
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
| rule 4, Leaks, allocations and profiles | T10.6, T10.2a, T10.2b, T10.3, T10.5 | Every pipeline test ends with the leak check; a change to the `FileId` tables reports its mutex and block profiles, and T10.3 the mutex profile of the channel check. |
| rule 5, Known failures shrink | all | No suite runs here; epic 15 turns them on and epic 16 burns them down. |
| rule 6, v2 ignores v1 | all | Nothing is taken from the v1 adapter. |
| rule 7, Real dependencies for properties of those dependencies | T10.1, T10.6, T10.2a, T10.3, T10.4, T10.5 | Context vectors from MS-SMB2's examples and Samba captures; loopback over real TCP; a failover row never flushes first. |
| rule 8, Translate, never decide | all | One `Open` per `CREATE`; matching, takeover and the version comparison are the service's. |
| rule 9, Code comment conventions | all | The `decision:` notes of §4 sit at their code sites. |
| rule 10, A test must be able to fail | all | Each test below names the bug it catches. |
| rule 11, A symbol is exported only if an interface uses it | T10.1 to T10.4, T10.6 | The context structs stay in `smb/wire` for `smb/ops` and the scripted client; the new fields and error of `pkg/vfs` and `pkg/openstate` are used across packages. |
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
| R4 | A session of a connection whose `NEGOTIATE` carried an all-zero `ClientGuid` is granted no durable or persistent handle, and the `CREATE` passes no app instance. A session that is null or guest is granted no durable or persistent handle and passes no app instance either (§9, point 10). | rule | RFC 22 §4.4, §6.4 | T10.1, T10.4 |
| R5 | A `CREATE` asking a durable or persistent handle on a directory is granted a volatile open, with no durable context in the response. | MUST | RFC 22 §6.4; RFC 14 §8.1 | T10.1 |
| R6 | A durable or persistent request states a timeout and `WantOpenID`, or the service refuses it. | rule | RFC 14 §8.1 | T10.1 |
| R7 | The open's current write-through mode, set at `CREATE` or by `FileModeInformation`, holds after a reconnect and a replayed `CREATE`, whatever the request asks: while it is set, each later write on the open is stable. On a continuously available share the adapter asks it for every open of a file or directory on a connection given `SMB2_GLOBAL_CAP_PERSISTENT_HANDLES`, and a persistent open always reports it. | MUST | RFC 14 §8.1; RFC 22 §9.4 | T10.2a |
| R8 | Each write on a persistent open, or on any open of a continuously available share, is stable before it is acknowledged; the service makes it so. | MUST | RFC 22 §6.4; RFC 14 §8.1 | T10.5 |
| R30 | An open that asks durable, not persistent, and is granted no handle caching is recorded as not durable in the step that makes it. The response's durable context states the durability and timeout `OpenResult` answers, on a replay too, and is left out when it answers none, on a reconnect, and on the replay D1 names. | rule | RFC 14 §8.1; RFC 22 §6.4 | T10.1, T10.2a, T10.3 |

### 3.2 Reconnect

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | A reconnect (`DHnC`, `DH2C`) is routed by the `FileId`'s persistent half to the open's shard, never by the path. | MUST | RFC 22 §6.4; invariant S14 | T10.2a |
| R10 | It succeeds only for a durable or persistent open whose timeout has not run out. | rule | RFC 22 §6.4 | T10.2a |
| R11 | It succeeds only for the open's principal and share. | invariant | RFC 22 §6.4, §17 | T10.2a |
| R12 | For an open under a lease it succeeds only from the open's `ClientGuid`, v1 or v2. A v2 reconnect succeeds only with the open's `CreateGuid`. A v1 reconnect states none, so one of an open made with a non-zero `CreateGuid` is refused. | invariant | RFC 22 §6.4, §17; MS-SMB2 3.3.5.9.7, 3.3.5.9.12 (D5) | T10.2a, T10.2b |
| R13 | The lease key presented is the open's, and none for an open with none. | invariant | RFC 22 §6.4, §17 | T10.2a |
| R14 | It succeeds only for an open attached to no live session. | rule | RFC 22 §6.4 | T10.2a |
| R15 | Every mismatch of R10 to R14 is `STATUS_OBJECT_NAME_NOT_FOUND`, but another principal, with nothing else refusing the reconnect, is `STATUS_ACCESS_DENIED` and leaves the open as it was (§9 point 2). The name of R16 is one of those other refusals, so another principal naming another file gets R16's status. | rule | RFC 22 §6.4 | T10.2a |
| R16 | For an open under a lease and without delete on close, the create names the open's file, compared under the share's case rule; another name, an empty one included, is `STATUS_INVALID_PARAMETER` and leaves the open as it was. An open whose name an unlink or a rename over it cleared is not compared, and a rename that spells the old name in another case still moves the open's name on a case-insensitive share. | rule | RFC 22 §6.4; RFC 14 §8.1, §9.4 (D2, D7) | T10.2a, T10.6 |
| R17 | A successful reconnect attaches the open to the reconnecting session and tree in the step that reconnects it. | MUST | RFC 22 §6.4; invariant S29 | T10.2a |
| R18 | After the primary is lost, a reconnect of a durable open is `STATUS_OBJECT_NAME_NOT_FOUND` and is not accepted as a reclaim; a persistent open reconnects with its lease. | MUST NOT | RFC 22 §6.4 | T10.2a, T10.5 |
| R19 | A connection is kept from the idle timeout while one of its sessions holds a durable open. | rule | RFC 20 §4.7, §6.4 | T10.2a |
| R20 | An open under no lease that reconnects from another non-zero `ClientGuid` moves to that client in the step that reconnects it, with its oplock, locks, state references and charges, and is committed under it before the answer. A connection with an all-zero `ClientGuid`, a session with a record of its own, or a client that already holds an open of the same non-zero `CreateGuid`, is refused. | rule | RFC 22 §6.4; RFC 14 §8.1 (D5) | T10.2b |
| R31 | After a rename's transaction answers an error, the names move only as `Moved` answers, and it answers "not moved" only for an error raised before the commit that does not wrap `kv.ErrInDoubt`, or from a transaction that committed a write of the old entry, unchanged. Until it answers, no record of the file's opens is written or deleted, no reconnect matches them, no change is admitted through `CheckChange`, and the close of a persistent open is refused and leaves it open. | MUST, MUST NOT | RFC 14 §9.4 (D7) | T10.6 |
| R32 | Once a store has sent a commit whose outcome it does not know, every error `Update` returns wraps `kv.ErrInDoubt` beside its own cause. | MUST | RFC 16 §4.1 | T10.6 |

### 3.3 Replay

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R21 | A `CREATE` flagged as a replay whose `CreateGuid` names an existing open of the same client and principal returns that open, whatever its disposition, and changes nothing: it is not refused for the name it finds, judged against the first open's deny modes, truncated, extended or undone. | rule | RFC 22 §6.5; RFC 14 §8.1 | T10.3 |
| R22 | A `CREATE` naming a `CreateGuid` another open of the client holds, flagged as a replay, is `STATUS_ACCESS_DENIED` when it comes from another principal, names another lease key for an open under one, or names a lease key for an open under none that holds an oplock, judged before the session, and leaves the open as it was. On the open's session and share, one naming no lease key for an open under one, or naming any key for an open under none that holds no oplock, is answered with the open and the grant held. Not flagged, replaying a disconnected open, or coming on another session or for another share, it is `STATUS_DUPLICATE_OBJECTID`. | rule | RFC 22 §6.5, §16.5; RFC 14 §8.1 | T10.3 |
| R23 | On 3.x, each request naming a `FileId` carries its channel sequence and replay flag to the primary, which applies MS-SMB2 3.3.5.2.10 and refuses a stale `WRITE`, `SET_INFO` or `IOCTL` with `STATUS_FILE_NOT_AVAILABLE`. No other call is checked, an NFSv4 one included. | rule | RFC 22 §6.5, §16.2 | T10.3 |
| R24 | No replay is recognised by message ID, and the gateway node keeps no replay state of its own. | invariant | RFC 22 §6.5; invariant S25 | T10.3 |
| R25 | A replayed `WRITE`, `SET_INFO` or `IOCTL` is refused while a call under an earlier sequence is still in flight, and any other request runs. A request held between two attempts is not in flight: its replay under a newer sequence runs, and its own next attempt is then stale. | invariant | RFC 22 §6.5; invariant S25 | T10.3 |
| R26 | A request that raises a persistent open's channel sequence has the new value committed before it runs, a `READ` included. | rule | RFC 14 §8.1; RFC 22 §6.5 | T10.3 |

### 3.4 App instance takeover

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R27 | `AppInstanceId` and its version are passed as the open's app instance, and the client is the call's (`Call.Client`), not passed beside them. | rule | RFC 22 §6.4; RFC 14 §8.1 | T10.4 |
| R28 | When the matching open belongs to another client and carries a version, a create whose version is not higher, a create with none included, is refused `STATUS_FILE_FORCED_CLOSED`. | rule | RFC 22 §6.4; MS-SMB2 3.3.5.9.13 (D4) | T10.4 |
| R29 | The earlier open is closed only for another client and a caller whose maximal access includes read; otherwise the create proceeds as if none matched, but for the version. | MUST | RFC 22 §6.4 | T10.4 |

## 4. Decisions

- **D1.** `decision:` the adapter asks durability only when the request may have it (R1 to R3), and builds the durable response context only from the durability and timeout that `vfs.OpenResult` reports, on a create and on its replay. A reconnect's response carries none. For an open under no lease key, a replay is answered the lower of the oplock level it asks and the level held, and when it asks less than a batch oplock and the open is not persistent, the response carries no durable context; the open itself is unchanged (RFC 22 §6.4). A replay naming no lease key, for an open under one, is answered the grant the open holds, not the oplock asked (RFC 22 §6.5). The service grants durability to an open that is not persistent only under handle caching, judged at the create, as #8812, while it is open, settles gap 22 of the SMB plan (§9, point 11). The check at the disconnect stays for one case: an open whose handle caching a break took after the create is closed there. The rejected alternative is to judge durability only at the disconnect, as `pkg/openstate` does today. A second open under the same lease key could then add handle caching after the create, and the first open, whose client was told it is not durable, would be kept for its whole timeout with its locks and deny mode. The service reports what the open holds as it answers: none for an open made without handle caching, and none for one that is not persistent and whose handle caching a break has taken since. The adapter cannot work it out from the grant of a replay, which is the grant as it is now, nor from the replayed request, whose timeout may differ from the one stored. An open refused durability keeps its `CreateGuid`, by which a replay finds it. Overturned if a client is shown to rely on an open becoming durable after its create.
- **D2.** `decision:` the service matches a lease reconnect's name, in the same step as the rest of the match, and answers `ErrInvalid`. The adapter cannot: a reconnect comes after its `FileId` table is gone, and `OpenResult` carries no name. The reconnect carries the share's fold rule, which open state does not otherwise know, and both names are folded with it. Only the last component is compared, so a reconnect after the file's directory was renamed still succeeds. An unlink clears the open's name, and such an open is not compared. `Opens.Renamed` matches the old name byte for byte today, and follows the share's fold rule instead, so an open is not left with a stale name. The comments on `OpenRequest` in `pkg/vfs` and on `Reconnect` in `pkg/openstate` that give the comparison to the adapter are corrected. Judging the name before the principal (R15) lets another user who holds the rest of the match tell a right name from a wrong one by the status. That is accepted, since the rest of the match takes the `FileId`, the lease key, the `ClientGuid` and, for a v2 open, the `CreateGuid`. Accepted too, with no crash at all: the owner of a disconnected persistent open whose file another client renamed knows only the old name, and is refused. Overturned if a client is shown to depend on the full path being compared.
- **D3.** `decision:` write-through is a mark on the open in the open-state table at the primary, set from the create (always on a continuously available share, on a connection given `SMB2_GLOBAL_CAP_PERSISTENT_HANDLES`, R7) and changed by a `SET_INFO` of `FileModeInformation` through one `SetAttr` on the open, so a reconnect finds the current mode. The service makes each write on such an open stable, and `OpenResult` answers the mark, from which the adapter answers a query of the mode. The `CheckIO` that judges a write, which answers only an error today, also answers that the open is write-through, and the service reads that beside the share's flag, which alone decides today. A persistent open needs no mark, and always answers write-through, after a `SET_INFO` that clears it too: it is offered only on a share whose flag already makes its writes stable. Nothing is added to the stored record: a persistent open's writes are stable anyway, and a durable open lives only in the primary's memory. Overturned if a durable open ever survives its primary's restart.
- **D4.** `decision:` the service answers a refused app instance version with its own error, which still matches the share violation, and SMB answers it `STATUS_FILE_FORCED_CLOSED`. Without it the adapter cannot tell it from a deny conflict. Overturned if no client treats the two differently.
- **D5.** `decision:` an open under no lease reconnects from any `ClientGuid` of the same principal, as MS-SMB2 has it and as the `reopen1a` cases of `smbtorture` expect, and it moves to the new client. The `ClientGuid` travels in clear, so matching it on an oplock reconnect guards nothing the principal does not. Dropping the check without the move would leave the open refused to its new session, since every later request is judged against the open's client. A move is not refused for budget, as an installed open is not. Overturned if a client is shown to reconnect an open under no lease from a `ClientGuid` it should be refused for, and then `smbtorture`'s `reopen1a` cases are listed as expected failures.
- **D6.** `decision:` an all-zero `CreateGuid` in `DH2Q` names no create. The request is judged for durability as any other, no replay finds its open, and a second create with it is a new create, as `pkg/openstate` already reads a zero `Durable.Create`. Overturned if a Windows server is shown to refuse such a request.
- **D7.** `decision:` a lease reconnect's name is compared with the name the open holds, no second name is stored, and a persistent open's record takes its new name in the rename's own transaction. A crash or failover then leaves the entry and the record under one name, so no rightful reconnect is refused for the rename and no write cached under the lease is lost for it. Open state runs that transaction under the renamed file's step, so no other write of the open's record lands between reading it and the open taking its new name, where it would be undone by the rename's record or would put the old name back. A transaction that commits nothing leaves the entry, the record and the open under the old name; one that answers an error may still have committed, so open state asks whether the old entry still names the file before it moves the names or keeps them, and until that is answered it writes no record of the file's opens and refuses a change to the file (RFC 14 §9.4). The rejected alternative writes the record after the rename commits, as RFC 14 §9.4 has it on `develop`: a crash or failover between the two refuses the client's reconnect with `STATUS_INVALID_PARAMETER`, loses the writes it cached, and keeps the open's deny mode and locks until its timeout. The cost accepted is that the other requests on that file wait for the rename's commit. An unlink, or a rename over the open's file, stays as it is: the name is cleared in a step after the commit, so a crash between the two leaves the record naming the removed entry. The reconnect then succeeds for the client that opened the file by that name, and is refused for one whose file another client renamed between its open and the unlink, which gives the older name. That is accepted: the entry is gone and the window is one record write. Overturned if that wait is measured to matter; the cleared record is written in the unlink's transaction too if a client is found that loses work to that refusal.

## 5. Target tree

```text
internal/adapter/smb/wire/     durable and app instance create contexts, request and response
internal/adapter/smb/ops/
    create.go                  durability, reconnect, replay flag, write-through and app instance on OpenRequest
internal/adapter/smb/            the open rows of RFC 22 §16.4 and the statuses of §16.5 named here
pkg/metadata/                  the renamed file's open records written in the rename's transaction
pkg/metadata/kv/               ErrInDoubt, returned by both stores, its conformance cases and the faults that raise it
pkg/openstate/                 name match, the record in the rename's transaction, write-through mark, another principal's refusal, the move to another client,
                               durability under handle caching, the replay refusals
pkg/vfs/, internal/vfs/        WriteThrough on OpenRequest, AttrChange and OpenResult, stable writes, the channel check,
                               Replayed on OpenResult, the version and stale sequence errors, a store conflict as DelayConflict
```

A file that epic 7 or epic 9 already created gains code here; none is renamed.

## 6. Subtasks

### T10.1 Durability on `CREATE`

**Subtask T10.1 estimate: 3 man-days.**

- **Track:** A. **Depends on:** epic 7's `CREATE`, epic 9's caching requests, epic 2's T2.5 (merged, #8852), the RFC change of §9 point 11 (#8812).

**Covers:** R1 to R6, R30 (a create).

**Deliverables:** the `DHnQ` and `DH2Q` request and response contexts; `Durability` and `Timeout` on the `OpenRequest`; the durability the open holds and its timeout on `vfs.OpenResult`, which drops them today, judged in open state's own step; durability dropped at the create as D1 says; the response context per D1.

**Acceptance criteria:**

- Each row of R1 to R3 grants or declines as written, and the response carries the granted timeout.
- A directory, a session with a record of its own, a guest session and a request without the caching R1 needs get no durable context. The adapter asks no durability for a guest, whose create would otherwise fail.
- The adapter's durable requests state a timeout and `WantOpenID`, and the service refuses one without either.
- An open that is not persistent and asked durability without handle caching is closed at its disconnect, even when a later open under its lease key added handle caching.

**Tests:**

- Table over request context, caching granted and share kind, asserting the response context (catches: durable granted without handle caching, persistent granted on a share that is not continuously available, a timeout over 300 s or zero passed through).
- Directory, all-zero `ClientGuid` and guest cases, then a disconnect and a reconnect through the service refused (catches: a durability the response hid but the service kept, a persistent handle given to a guest).
- Translation vectors for the RFC 22 §16.4 rows the durable request fills, `Open.Durability`, `Durable.Timeout` and `Durable.Create` (catches: a context field mapped to the wrong field or unit).
- A lease open asking a durable, not persistent, handle without handle caching, a second open under its lease key that adds it, then a disconnect (catches: an open kept that its client was never told was durable).
- A durable request through the service with no timeout, then with no `WantOpenID` (catches: an open kept with no end, or one no reconnect can name).
- Two `DH2Q` creates with an all-zero `CreateGuid`, then a replay with it (catches: zero taken for an ID, so the second create is refused or answered the first).
- Fuzz target over both request contexts (catches: a panic or an allocation past the message size).

**Rules:** 1, 2, 7, 8, 11, 12.

### T10.6 Rename and the open's record

**Subtask T10.6 estimate: 4.5 man-days.**

- **Track:** A. **Depends on:** the RFC changes of §9 points 3 and 14 (#8898). It needs nothing of T10.1 and can run beside it.

**Covers:** R16 (the open's name after a rename, and the share's case rule in `Renamed`), R31, R32.

**Deliverables:** `kv.ErrInDoubt` in `pkg/metadata/kv`, wrapped by every error `Update` returns once a commit of unknown outcome was sent, in `fdbkv` (a retry's error, and a deadline that ends a commit) and in `badgerkv` (a commit's write or sync error), with its cases in the `kvtest` suite; in `kvtest.FaultKV`, a commit that lands and answers an error, and one held back until the test lets it go, within the store's age limit and not run again after a conflict; `Namespace.Rename` in `pkg/metadata` writing the renamed file's persistent open records, under their new name and `Via`, in its own transaction, beside those of a file it replaces; `openstate.RenameTx`, and `Opens.Renamed` taking it and the share's fold rule, building the records, running `Write` within the file's step and asking `Moved` after an error; while `Moved` fails, the refusals of RFC 14 §9.4, the timer that asks again and the deferred unlink held until the answer; `internal/vfs` making the rename through it, with `Moved` rewriting an entry that is still there in a transaction of its own under a short deadline; `storeErr` answering a store conflict `DelayConflict`, but not one that wraps `kv.ErrInDoubt` (§9 point 16), and `wouldAdmit` in `internal/vfs` taking only a `DelayFrozen` as a paused share, where today it takes every `ErrDelay` as one; the two `decision:` comments on `Renamed`, on the record (D7) and on the byte for byte match (D2), and the comments in `internal/vfs/names.go` after `fs.opens.Renamed` in the rename and in `entryGone`, rewritten.

**Acceptance criteria:**

- After a rename commits, a crash at any later point leaves the entry and the record of each persistent open made through it under the new name.
- After a rename that answers an error, the entry, the record and the open agree on one name, the old one or the new one, once `Moved` has answered.
- While the outcome is unknown, no record of the file's opens is written or deleted, by a call or by the timer, no deferred unlink runs, and a reconnect, an unlink, a rename and the close of a persistent open are each answered `Moved`'s error and change nothing.
- A store conflict still met at the call's deadline is `DelayConflict` on every call, and an error that wraps `kv.ErrInDoubt` never is: it is `ErrUnavailable`, whatever else it wraps.
- A rename refused for want of free space leaves the file removable, and so does one whose outcome is asked for on a store that is full.
- What a rename keeps past its call, its names and handles, is its own copy.
- A pending delete follows a rename in its record as in memory.
- After an ask of `Moved` that failed, no new one starts for a second, however many calls and files wait.

**Tests:** the steps of RFC 14 L75, read from the record after a restart. T10.2a repeats the crash with a reconnect.

- On a real filesystem under the embedded store, every store write after the rename's transaction failed through `kvtest.FaultKV`, then `nodetest`'s `Crash`: the record holds the new name (catches: the record written after the commit).
- A rename held inside its transaction, and again once its transaction has committed but before the call returns, while another request raises the same open's channel sequence, then a restart: the record holds the new name and the raised sequence (catches: the step released during the transaction, so the rename's record undoes the other write, or the other write puts the old name back).
- A rename whose transaction commits nothing: the entry, the record and the open keep the old name (catches: the open moved before the commit).
- A rename that commits and answers an error because the request's context ended, then a lock through the open and a restart: the record holds the new name (catches: the error taken for a refusal, so the lock's write puts the old name back; `Moved` run under the request's ended context).
- The same with `Moved` failing too, one row each for a lock, a reconnect of a disconnected persistent open, an unlink, a second rename, the close of a persistent open, and a disconnected persistent open whose timeout runs out: each call is refused, the record is unchanged and the open is still there until `Moved` answers, then each succeeds or the timeout closes the open (catches: a record written or deleted under a name that is not known, or one of these paths left without the check).
- A commit held back until `Moved` has answered that nothing moved, then let go: it aborts, and the entry and the record keep the old name (catches: `Moved` answered from a read alone).
- A rename refused for want of free space, then an unlink of the file, which succeeds (catches: a refusal before the commit taken as an unknown outcome, so a full store cannot be emptied).
- The last close of a file marked delete on close, its open volatile, while `Moved` fails, with no other call on the file after it: once `Moved` answers the timer, the file is gone under its current name (catches: the unlink run on the old name and dropped, a file no timer asks for).
- On a share that folds case, `Report.txt` opened delete on close, renamed as `REPORT.TXT` to `new.txt` and closed: `new.txt` is gone (catches: `Renamed` comparing byte for byte).
- A rename whose reply is lost, then the caller's bytes overwritten before `Moved` is asked again: the delete on close removes the file under its new name (catches: the names kept as slices of a request's buffer).
- A file marked for deletion by another client's close as its rename begins: the mark's record has the new name, when `Moved` answered late and when the record's write failed at first too (catches: the mark moved in memory alone).
- Calls one after another on two files whose renames are unknown: after an ask of `Moved` that failed, none is made for a second (catches: each call waiting for the store in turn).
- A rename whose conflict outlasts the deadline answers `DelayConflict`, and one whose commit has an unknown outcome does not (catches: a rename that may have committed held and run again).
- A listing of the shares whose read of one share meets a conflict until the deadline answers `DelayConflict` and lists nothing (catches: the conflict taken for a paused share, so a share never read is listed or the call panics).
- The `kvtest` suite: an error after a commit of unknown outcome wraps `kv.ErrInDoubt`, one raised by `fn` before any commit does not (catches: a retry's own error returned without the mark).

**Rules:** 1, 4, 7, 8, 9, 10, 11.

### T10.2a Reconnect

**Subtask T10.2a estimate: 4 man-days.**

- **Track:** A. **Depends on:** T10.1, T10.6 (without it the name match added here refuses a rightful client after a crash), the RFC changes of §9 points 2 and 3 (#8812), the RFC change of §9 point 3 (#8898).

**Covers:** R7, R9 to R19, R30 (a reconnect's response).

**Deliverables:** the `DHnC` and `DH2C` contexts; the routing by `FileId`; the attach to session and tree; the name match of D2, the write-through mark of D3 and `ErrAccess` for another principal in `pkg/openstate`, `pkg/vfs` and `internal/vfs`; the `CheckIO` answer of D3; `create.go` setting `OpenRequest.WriteThrough` (R7); `WriteThrough` on `AttrChange`, `OpenUpdate` and `OpenResult`, and T8.4's `SET_INFO` `Mode` calling it, or T8.4 calling it itself when it lands later; the `decision:` comment on the stable-write rule in `internal/vfs` that D3 makes false, corrected; `Conn.Keep` for a session holding a durable open and its release; the comments on `Reconnect` in `pkg/openstate` and on `OpenRequest` in `pkg/vfs` that leave the name to the adapter, corrected as D2 has them.

**Acceptance criteria:**

- A reconnect by the open's principal, share, `ClientGuid`, `CreateGuid` and lease key succeeds, and the reopened `FileId` reads and writes.
- Changing the principal alone is `STATUS_ACCESS_DENIED`; changing any other one alone is `STATUS_OBJECT_NAME_NOT_FOUND`. T10.2b then lifts the `ClientGuid` match for an open under no lease.
- A lease reconnect naming another file is `STATUS_INVALID_PARAMETER`, and the right reconnect still succeeds after it.
- A write on a reconnected open is stable when the open was write-through before the reconnect, set by its create or through `SetAttr`, and `OpenResult` answers the current mark.
- A second disconnect after a reconnect starts the timeout again.
- The response of a reconnect carries no durable context.
- An open granted durable whose handle caching a break then took is closed at its disconnect.

**Tests:**

- Another principal with a wrong `CreateGuid` too is `STATUS_OBJECT_NAME_NOT_FOUND`, and with another name too is `STATUS_INVALID_PARAMETER` (catches: the principal checked first). One row per mismatch with its status, an expired timeout, a volatile open and an open still on a live session included, each followed where it can succeed by the right reconnect (catches: a check dropped, or a refused reconnect that destroys the open).
- A name differing only in case on a case-insensitive share and on a case-sensitive one, and a delete on close open reconnected under another name (catches: a byte comparison, a comparison always folded, the delete on close exception lost).
- A persistent open's reconnect after an unlink by another client, and after a rename that spells the old name in another case on a case-insensitive share, naming the new name (catches: a rightful client refused on every retry).
- A durable open under a batch oplock that a second opener breaks, then a disconnect (catches: the disconnect check replaced by the create's, leaving a kept open no client can use).
- A persistent open's reconnect after another client renamed the file: the old name is refused and the new one accepted (catches: an open left with a stale name). The same rename against an open that is only durable and disconnected: its reconnect is `STATUS_OBJECT_NAME_NOT_FOUND` (catches: a disconnected open with no persistence kept through another client's rename).
- A reconnect of an open whose file was released, and of one on a share being removed, is `STATUS_OBJECT_NAME_NOT_FOUND` (RFC 22 §16.5) (catches: the stale file or share answered another status).
- On a real filesystem under the embedded store, a rename of a persistent open's file with every store write after the rename's transaction failed through `kvtest.FaultKV`, then `nodetest`'s `Crash`: the reconnect naming the new name succeeds (catches: the record written after the commit).
- Reconnect after a rename of the file's directory naming the old path (catches: routing or name match by full path).
- On a share that is not continuously available, a write-through open, a reconnect and a write, with `contenttest.Faults` recording that the write commits before it answers; the same without the mark does not (catches: the mark lost with the connection). The same with the mark set through `SetAttr` before the reconnect, and with it cleared on an open made with it (catches: the create's value restored).
- A `SetAttr` naming `WriteThrough` alone, by a caller who may not write attributes: accepted, no grant recalled, `ctime` unchanged (catches: the change treated as one of the file).
- A replayed create asking write-through, after `SetAttr` cleared it, answers it clear, and a persistent open answers it set after the same `SetAttr` (catches: the replay's flag applied, a persistent open answered unmarked).
- With T8.4 landed, a `SET_INFO` `Mode` that changes write-through makes one `SetAttr` naming it, and one that does not makes none (catches: the mode kept only in the adapter).
- Translation vectors for the RFC 22 §16.4 rows `OpenRequest.WriteThrough` and `ReconnectMatch.Name` and `Fold`, the first also with no flag from the client on a continuously available share, for a file and a directory, and on a connection not given `SMB2_GLOBAL_CAP_PERSISTENT_HANDLES` (catches: a flag or field not carried, or the share's rule applied to the wrong open).
- The response of a v1 and of a v2 reconnect (catches: a durable context sent on a reconnect, which `smbtorture`'s `durable-v2-open` refuses).
- Two disconnects with a reconnect between, then the timeout (catches: an open still naming the lost session).
- A v1 reconnect of an open made with a `CreateGuid`, and a lease reconnect with an empty name (catches: a zero `CreateGuid` taken as a match of any, an empty name read as no check).
- Names that differ by a trailing dot or space, by a private use code point, by the case of a non-ASCII letter, and an unlink spelled in another case, each compared after `internal/vfs` has spelled the name (catches: the name of the request compared instead of the stored spelling).
- Fuzz target over both reconnect contexts (catches: a panic or an allocation past the message size).
- Idle timeout with and without a durable open (catches: a kept channel never released, or a durable session cut as idle).
- Each channel of a session with two is kept, and both are released when its last durable open is closed, taken over by an app instance, revoked, or left not durable by a break (catches: a channel kept for good).

**Rules:** 1, 2, 4, 7, 8, 9, 11.

### T10.2b Move of an open to another client

**Subtask T10.2b estimate: 2.5 man-days.**

- **Track:** A. **Depends on:** T10.2a, the RFC change of §9 point 1 (#8812).

**Covers:** R12 (an open under no lease), R20.

**Deliverables:** in `pkg/openstate`, the reconnect of an open under no lease from another client: the open, its oplock, lock owners, state references, charges, recovery accounting and its entry by client and `CreateGuid` (`Table.creates`) move in one step; the new client's shard mark, and a persistent open's record, are committed before the answer; the old record is released when nothing is left under it. The check that the reconnecting session has not ended and the change of client are one step under the table's index lock, which `Reconnect` drops after the check today, with no store call under that lock. The adapter says on the reconnect whether its client may receive a moved open, never for an all-zero `ClientGuid` or a session with a record of its own. The comments that keep the client match on every reconnect are corrected (`pkg/openstate` `reconnects` and `Reconnect`, `pkg/vfs` `OpenRequest`).

**Acceptance criteria:**

- A batch oplock open reconnects under a new `ClientGuid`, then locks, is broken, acknowledges, disconnects and reconnects again.
- A lease open under a new `ClientGuid` is still `STATUS_OBJECT_NAME_NOT_FOUND`, and the right reconnect succeeds after it.
- The end of the old client leaves the moved open open.
- A persistent open moved and reconnected after a restart is found under the new client.
- A move that races the end of the new session either completes before it or is refused.

**Tests:**

- The sequence of the first criterion on the open-state conformance suite (catches: a lock, grant or state reference left under the old client).
- Budget of both clients before and after the move and after the close (catches: a charge left behind or counted twice).
- Translation vector for the RFC 22 §16.4 row `ReconnectMatch.Adopt` (catches: true for an all-zero `ClientGuid`).
- A commit made to fail during the move, then the old reconnect (catches: an open half moved).
- A move to an all-zero `ClientGuid` session and to a client holding the same `CreateGuid` (catches: a second open under one `CreateGuid`). Two v1 opens of one client, both with a zero `CreateGuid`, move one after the other (catches: the zero value taken for a duplicate).
- A move, then a replay of the create from the new client; a close, then a create under the same `CreateGuid` from the old client; the index empty once both are closed (catches: an entry left under the old client, so the old client is refused its `CreateGuid` and the new one makes a second open).
- A `Disconnect` of the new client's session racing the move: the open never stays attached to the ended session (catches: a session ended between the check and the move).

**Rules:** 1, 4, 8, 11.

### T10.3 Replay

**Subtask T10.3 estimate: 3.5 man-days.**

- **Track:** A. **Depends on:** T10.1, the replay rules of §9 point 12 (#8812), the RFC changes of §9 point 3 (#8898).

**Covers:** R21 to R26, R30 (a replay).

**Deliverables:** the adapter setting `OpenRequest.CreateID` from `DH2Q`'s `CreateGuid` and `OpenRequest.Replay` from the header flag, two fields `pkg/vfs` already has; `Replayed` on `vfs.OpenResult`, so `core` can count `adapter_record_replays_total` for a replayed `CREATE`; `ErrState` (`CreateInUse`) as `STATUS_DUPLICATE_OBJECTID`; in `pkg/openstate`, a replay by another principal, naming another lease key for an open under one, or naming a key for an open under none that holds an oplock is `ErrAccess`, judged before the session, where `sameCreate` today judges the session first, answers `ErrNotYours` and accepts a replay naming a key for an open under none that holds an oplock; every other replay is answered as today, so `TestCreateReplayUnderAnotherLeaseKey`, whose keyless open holds no oplock, stays as it is; the oplock level and the durable context of a replay's response per D1; the open, the channel sequence and the replay flag of every request naming a `FileId`, and `Refuse` for a `WRITE`, `SET_INFO` or `IOCTL`, carried in `Call.Channel` on 3.x on each service call the request makes, or on one `DeletePending` where it makes none (RFC 22 §6.5); in `internal/vfs`, the channel check of the open-state table on each call whose `Call.Channel` names an open, released when the call returns, and its stale error in `pkg/vfs` with the `STATUS_FILE_NOT_AVAILABLE` status. Each call is judged by itself (RFC 17 §3.0): a request answered `ErrDelay` to be run again is no longer counted, and its next attempt is judged again, so it is refused once its replay has raised the sequence, after a failover too on a persistent open. Only a call from an SMB 3.x connection is checked, and a zero `Channel.Open` says a call is not, since today's `Channel` has no value for none; a parallel benchmark in `pkg/openstate` for the channel check. The lookup by client and `CreateGuid` (`Table.creates`), the answer given before the name is looked up (`Opens.Replay`) and the replayed answer left as its first run made it are on `develop` since #8819, and T10.3 adds none of them.

**Acceptance criteria:**

- A replayed `CREATE` returns the same `FileId`, creates no second open and leaves the file's data as it is, `FILE_CREATE` and overwrite dispositions included, and after the file was renamed.
- The response of a replayed `CREATE` carries the durability and timeout the open holds, not those of the replayed request, but for the replay of D1 that asks less than a batch oplock.
- Each refusal of R22 answers the status R22 names.
- A stale `WRITE` is `STATUS_FILE_NOT_AVAILABLE` and is not applied, and a stale `READ` is served.
- A `WRITE` replayed under a newer sequence while a call of the original is inside the service is refused, and applies when sent again after that call returns. Replayed while the original is held between two attempts, it runs, and the original's next attempt is `STATUS_FILE_NOT_AVAILABLE`.
- Two different requests under one message ID on two channels are both applied.

**Tests:**

- A replayed create during grace is answered its open (RFC 14 §8.1) (catches: a replay refused as a new open would be).
- Through the handler, an overwrite create, a write through it, a rename of its file, then the replay of the create (catches: the handler dropping the replay flag or the `CreateGuid`, so the replay truncates the file or makes a second one). The service's own cases are in `internal/vfs/replay_test.go` already.
- The durable context of a replay, on a lease open made without handle caching that a later open's grant added, on one whose handle caching a break took, and with another timeout in the replay (catches: a context derived from the current grant or from the request; the first two carry none, the third the stored timeout).
- Replay of a create, flagged and not flagged, a not flagged `FILE_CREATE` among them, on the same and on another session, and for another share (catches: a second open made, or an open handed to another session or share).
- A replay under another lease key for an open under one, one naming a lease key for an open under none that holds an oplock, and one by another principal, each on the open's session and on another, are `STATUS_ACCESS_DENIED` and leave the open (catches: the lease key not compared, or the session judged first).
- A replay naming no lease key, for an open under one, asking another oplock, is answered the open and the grant held (catches: refused as another key is, or the oplock asked answered).
- A replay naming a lease key for an open under none that holds no oplock: a create refused its key, for a directory and for a key another file uses, naming that key, another and none, and one whose oplock a break has since taken, each answered the open (catches: the key the create asked kept or judged, so a create that succeeded is reported failed).
- A replay that asks no oplock for an open under a batch one is answered no oplock and no durable context, and the open keeps both: a disconnect and a reconnect then succeed. The same on a persistent open carries the context (catches: the level held answered, as `smbtorture`'s `replay-dhv2-oplock2` refuses, or the open downgraded).
- Translation vector for the RFC 22 §16.4 row `Call.Channel` (catches: the sequence read from the wrong header field).
- Channel sequence table: equal, newer, older, wrapped past 0xFFFF, on a `WRITE`, a `SET_INFO`, an `IOCTL` and a `READ` (catches: a plain integer comparison, a `READ` refused, a `SET_INFO` or `IOCTL` let through).
- A `SET_INFO` of the position and an `IOCTL` the adapter answers itself, each under an older sequence, are `STATUS_FILE_NOT_AVAILABLE` (catches: a request with no service call left unchecked).
- An NFSv4 `WRITE` and an SMB 2.1 `WRITE` served on a file whose SMB 3.x open has a raised sequence (catches: the check applied to a call that carries no sequence).
- On a persistent open, a `READ` under a newer sequence, then a `WRITE` under the old one refused, and the stored sequence already raised when the `READ` runs (catches: the check made only on `WRITE`, `SET_INFO` and `IOCTL`).
- A `WRITE` held inside the service by a delaying wrapper, replayed on a second channel (catches: a replay run beside its original, or a request never uncounted).
- A `WRITE` the service answers `ErrDelay` for a freeze, replayed under a newer sequence between its runs once the freeze ends, followed by a later `WRITE` on the same range, then run again: the replay and the later `WRITE` are applied, the first is `STATUS_FILE_NOT_AVAILABLE`, and the later bytes stay. The same on a persistent open whose primary restarts before the replay (catches: a held request counted between runs, or its next attempt not judged again).
- A `WRITE` answered `ErrDelay` whose connection closes before its next attempt, then a replay on a new connection (catches: a count never released, so every replay of the reconnected open is refused).
- The two channel message ID row (catches: a replay table keyed by message ID).

**Rules:** 1, 4, 7, 8, 9, 11. A checked request takes the table's index lock three times, twice in `withOpen` and once in `leaveChannel`, and runs two steps on its file. The mutex profile is reported, and the benchmark runs 64 goroutines on 64 files with and without the check, once more with channels disconnecting and clients being released, which scans every reference under that lock (`heldBy`, `holdsAny`). It passes when the run with the check reaches 0.8 × cores times the operations per second of one goroutine, the target RFC 14 §13.3 sets for locks on 64 files. If it misses while the run without the check passes, the index is split by the reference's token and by the open's ID (#9201), as the `ponytail:` comment on `mintUnder` names.

### T10.4 App instance takeover

**Subtask T10.4 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T10.1, the RFC change of §9 point 3 (#8812).

**Covers:** R4, R27 to R29.

**Deliverables:** the two app instance contexts; the app instance on the `OpenRequest`; the version error of D4 in `pkg/vfs` and its status.

**Acceptance criteria:**

- A second client with a higher version, and read access, closes the first open.
- From a second client, against an open with a version, an equal, lower or missing version is `STATUS_FILE_FORCED_CLOSED` and the first open stays.
- An open with no version is replaced, whatever version the create carries.
- The same client, or a caller without read, closes nothing.

**Tests:**

- Table over client, version and access and whether the first open has a version (catches: a takeover of one's own open, an unversioned open never replaced, a client refused over its own open, a version refusal answered as a sharing violation, a takeover without read).
- All-zero `ClientGuid` session, and a guest session (catches: two machines closing each other's opens, a guest taking over an open).
- Translation vector for the RFC 22 §16.4 row `Durable.Instance` (catches: the ID and the version swapped or dropped).
- Fuzz target over both contexts (catches: a panic on a short context).

**Rules:** 1, 2, 7, 8, 11.

### T10.5 Loopback rows

**Subtask T10.5 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T10.2a, T10.2b, T10.3, T10.4, the scripted client of epic 5.

**Covers:** R8, R18, and R1 to R30 end to end (R31 and R32 are T10.6's).

**Deliverables:** the rows of RFC 22 §18 named "§4.3, §6.4 reconnect" (the scripted client's half), "§4.4 client record" (its durable handle half), "§4.4 zero `ClientGuid`" (its lease and durable handle half), "§4.4 guest session" (its `CREATE` half), "§6.4 matching", "§6.4 client and name" (added by #8812; its byte-range lock step and its `SET_INFO` and `QUERY_INFO` steps run in T16.2, which follows epics 8 and 11), "§6.4 durable context" (added by #8812), "§6.4 directory", "§6.4 routing", "§6.4 app instance", "§6.5 replay" (create GUID and channel sequence), "§4.3 session after a restart", "§4.3 per-session disconnect" and "§4.3 `PreviousSessionId`".

**Acceptance criteria:**

- Each named row passes over real TCP on one node, a rename by another client made through the service.
- The row "§4.3 session after a restart" passes on a persistent open: a session set up after the restart does not start its timeout when its connection drops, and the client's reconnect succeeds.
- After the same restart, a reconnect of a durable open is `STATUS_OBJECT_NAME_NOT_FOUND` (R18). No data is read back, since the in-memory content does not survive a restart. The row "§6.4 durable across primary loss" stays with epic 16.
- A write on a persistent open commits before it answers, and so does a write without write-through on an open of a continuously available share that is not persistent.

**Tests:** the rows themselves, each catching the bug RFC 22 §18 names for it; the two writes of the last criterion, recorded by `contenttest.Faults` (catches: only persistent opens made stable); the matching row, which names none, catches a check of user, share or `CreateGuid` removed.

**Rules:** 1, 4, 7, 10, 13.

## 7. Order

```mermaid
graph LR
  E7(["epic 7: CREATE and FileIds"]) --> T101["T10.1 durability"]
  E9(["epic 9: caching requests"]) --> T101
  SVC(["epic 2: T2.5, merged"]) -.-> T101
  R2 --> T106["T10.6 rename and the record"]
  T101 --> T102["T10.2a reconnect"]
  T106 --> T102
  T102 --> T102b["T10.2b move of an open"]
  T101 --> T103["T10.3 replay"]
  T101 --> T104["T10.4 app instance"]
  T102b --> T105["T10.5 loopback rows"]
  T103 --> T105
  T104 --> T105
  E5(["epic 5: sessions, scripted client, S4b"]) -.-> T105
  R1(["RFC change #8812"]) --> T101
  R1 --> T102
  R1 --> T102b
  R1 --> T103
  R1 --> T104
  R2(["RFC change #8898"]) --> T102
  R2 --> T103
  classDef sync stroke:#555,stroke-width:2px,fill:none
  class E5,E7,E9,SVC,R1,R2 sync
```

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T10.1, T10.3 | 6.5 | epic 7, epic 9, T2.5 (merged), #8812, #8898 | What a create asks and what a repeated create answers. |
| 2 | T10.6 | 4.5 | #8898 | The rename's transaction, on its own because it touches the store and no SMB code. |
| 3 | T10.2a, T10.2b | 6.5 | PR 1, PR 2, #8812, #8898 | Reconnect and the service changes it needs. |
| 4 | T10.4, T10.5 | 4.5 | PR 3, #8812 | Takeover, then every row over loopback. |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

1. **`ClientGuid` on an oplock reconnect.** RFC 22 §6.4 and §17, and RFC 14 §8.1, match the `ClientGuid` on every reconnect. MS-SMB2 3.3.5.9.7 and 3.3.5.9.12 match it only for an open under a lease, and the `reopen1a` cases of `smbtorture`'s `durable-open` and `durable-v2-open`, which RFC 22 §18 asks to pass, reconnect a batch oplock under a new `ClientGuid` and expect success. This document follows MS-SMB2 (R12, R20, D5). The RFC sentences and RFC 14's rule L15 need the change before T10.2b starts, and #8812 makes it. T10.2b corrects the decision comment at the match in `pkg/openstate`.
2. **Another user's reconnect.** On `develop`, RFC 22 §6.4 answers `STATUS_OBJECT_NAME_NOT_FOUND`; MS-SMB2 3.3.5.9.7 and 3.3.5.9.12 and `smbtorture`'s `durable-open.reopen6` expect `STATUS_ACCESS_DENIED`. This document follows MS-SMB2 (R15). #8812 changes RFC 22 §6.4 and §18 and RFC 14 §8.1, and T10.2a starts after it merges. `reopen6` skips itself without a second user; epic 15 passes the harness's `{user2}` to it.
3. **Name match and version error.** R16 and R28 name statuses that RFC 22 §6.4 and §16.5 do not yet state, and D2 and D3 change what RFC 14 and RFC 17 say a request and an open carry. They need an RFC change: the name match and the write-through mark, with its rule on a continuously available share (R7), before T10.2a, the version error before T10.4, and #8812 makes them. Not in #8812, and made by #8898, stacked on it: `CheckIO` answering the mark (D3) before T10.2a, and `Renamed` following the share's fold rule (R16), before T10.6, both in RFC 14 §11.3; the `Call` field that says a request is checked for its channel sequence and `Replayed` on `OpenResult`, both in RFC 17 §3.0, and the stale channel sequence error, in RFC 17 §4.3 and as an RFC 22 §16.5 row answering `STATUS_FILE_NOT_AVAILABLE`, before T10.3. The lookup of an open by client and `CreateGuid`, in RFC 14 §11.3, landed with #8819. Epic 8's R29 and T8.4b say `FileModeInformation` makes no service call and is held with the open, which D3 replaces: `SET_INFO` `Mode` makes one `SetAttr` naming write-through when it changes it. #8812 changes RFC 22 Appendix G and the SMB plan's T8.4 row to say so, and this point records the amendment of epic 8, whose text is not edited. T10.2a owns it: it changes T8.4's handler if it has landed, and T8.4b takes the call if it is built later. The `WriteThrough` field epic 1 gives the adapter's open table then only answers queries of the mode.
4. **Reconnect checks MS-SMB2 has and RFC 22 does not list.** The persistent flag of `DH2C` against the open's durability, the version of the lease context, and finding a persistent open by `CreateGuid` when its `FileId` is not found. This document follows the RFC's list. A reconnect that carries another durable context is answered as RFC 22 Appendix D says: `DHnQ` beside `DHnC` is ignored, and `DH2Q` beside `DHnQ`, `DHnC` or `DH2C`, or `DH2C` beside `DHnQ` or `DHnC`, is `STATUS_INVALID_PARAMETER`.
5. **App instance version and dialect.** MS-SMB2 compares versions only on 3.1.1; RFC 22 and the open-state table compare them on every dialect. This document follows RFC 22.
6. **A reconnect after the ACL narrowed.** Whether it keeps the stored grant or is decided again is open in RFC 19 §10. Open state keeps the stored grant and computes the maximal access anew; this document does not change it.
7. **A replayed create's answer.** `vfs.OpenResult` does not say that a create was answered from the record, nor which durability and timeout the open has. T10.3 adds the first, for `adapter_record_replays_total` (RFC 22 §16.7), and T10.1 the other two (D1). The replay of a `LOCK` is epic 11's.
8. **The connection of a durable session.** RFC 20 §4.7 names durable opens. A persistent open is taken to count as one.
9. **The reconnect metric.** RFC 22 §19 names `smb_reconnects_total`, and SMB code records no metric (RFC 22 §16.7). No subtask records it until RFC 20 §10 or RFC 22 §19 says how.
10. **Guest sessions.** A guest session gets a client record of its own and no lease, oplock, durable or persistent handle, and the adapter passes no app instance for its opens (RFC 22 §4.4, #8791). Open state refuses durability to a record that never recovers with `ErrInvalid`, which would fail the create, so the adapter asks none. T10.1 and T10.4 take the rule, T10.2b moves no open to a guest's client, and T10.5 runs the `CREATE` half of the RFC 22 §18 row "§4.4 guest session".
11. **Durability without handle caching.** RFC 14 §8.1 judges handle caching only when the session disconnects. D1 judges it at the create too, as #8812, while it is open, settles gap 22 of the SMB plan. RFC 14 §8.1, RFC 17 §3.0 and RFC 22 §6.4 need the change before T10.1, and #8812 makes it.
12. **A replayed create's refusals and oplock level.** On `develop`, RFC 14 §8.1 names no refusal for a replay by another principal or under another lease key, and RFC 22 §6.4 does not say what a replay asking a lower oplock is answered. MS-SMB2 3.3.5.9 and `smbtorture`'s `replay-dhv2-lease3` and `replay-dhv2-oplock-lease` expect `STATUS_ACCESS_DENIED`, and `replay-dhv2-oplock2` expects the lower level and no durable context. This document follows them (R22, D1). A replay naming no lease key, for an open under one, is answered with the open, and one naming a key for an open under none is refused only while that open holds an oplock: MS-SMB2 does not say the first, and RFC 22 §6.5 in #8812 records both decisions. #8812 makes the change, before T10.3.
13. **The request ID vectors.** The SMB plan's §7 names T10.3 for the translation vectors of RFC 22 §16.2, while the request ID minted for a forwarded call belongs to the cluster stage (§1.2). This document leaves those vectors there, and #8812 moves them in the plan's row. #8812 also gives T16.2 the steps of the row "§6.4 client and name" that §1.2 leaves out.
14. **A record written in the rename's transaction.** On `develop`, RFC 14 §9.4 writes a persistent open's record in `Renamed`'s step, after the rename commits, and RFC 14 §11.3, RFC 17's walkthrough and call table and gap 21 of the SMB plan follow it. #8898 changes all of them to D7, before T10.6, with RFC 7's `Namespace.Rename` taking the records.
15. **A refused lease key.** A create that named a key and was refused it, a directory's among them, leaves an open under no key, so its replay is answered whatever key it names while the open holds no oplock (R22). Nothing is kept on the open, so a restart changes nothing: a persistent open answers that replay once it is reconnected, and while disconnected it is `STATUS_DUPLICATE_OBJECTID`, as any open is. Only a client that changes the request it replays meets the case, and refusing it would report a create that succeeded as failed, leaving its open and deny mode behind. No Windows server was tested.
16. **A rename whose transaction fails.** How open state learns whether such a rename committed is settled by #8898 (RFC 14 §9.4, RFC 16 §4.1) and built by T10.6. One status is still open. A store conflict is `DelayConflict` in RFC 17 §4.3, held pending and at last `STATUS_FILE_NOT_AVAILABLE` (RFC 22 §16.5), while `storeErr` in `internal/vfs` answers it `ErrUnavailable` on `develop`; T10.6 maps it, but not an error that wraps `kv.ErrInDoubt`, since holding that one would run again a rename that may have committed. A full store device is `ErrNoSpace`, `STATUS_DISK_FULL`. A store failure with no error of its own, the one a file with an unknown outcome is answered included, is `ErrUnavailable` from `internal/vfs`, to which RFC 22 §16.5 gives a status for a read, query or control request only. Owner: T10.6, an RFC 22 §16.5 change before it is merged.
17. **A rename run at another primary (cluster).** In one node the rename's transaction writes the record whatever shard the file is in. On a cluster the renamed file's opens can be at another primary than the one that commits (RFC 11 §8.1), whose prepare answers with no open records, and no RFC says how they reach that commit. Owner: the cluster stage; settled before a rename across primaries is built.
