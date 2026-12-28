# Epic 11: Byte-range locks and change notification

**Sources:** RFC 22 [§7](../docs/internals/rfcs/rfc-22-smb.md) (byte-range locks), §8 (change notification), §3.3 (parked requests and the pending ceiling), §4.1 (re-authentication and expired sessions), §6.5 (lock sequences), §16.4 (the lock and watch rows), §16.5 (statuses, drain, chains, share removal), §17, §18, Appendix G (`LOCK`, `CHANGE_NOTIFY`, `CANCEL`). RFC 20 [§4.3](../docs/internals/rfcs/rfc-20-adapters.md), §4.7 (`Park`), §6.5. RFC 14 [§2.3](../docs/internals/rfcs/rfc-14-open-state.md), §2.5 (`Watch`), §2.10 (lock waiters). RFC 17 [§3.2](../docs/internals/rfcs/rfc-17-vfs.md) (`LockWaitOver`, `Notify`), §3.5. MS-SMB2 2.2.26, 3.3.1.3, 3.3.5.14, 3.3.5.19; MS-FSA 2.1.5.8, 2.1.5.9, 2.1.5.11, 2.1.5.20.
**Track:** C.

**Epic 11 estimate: 5 subtasks, 15 man-days.**

**Depends on:** E5 (sessions, for T11.5), E6 (a tree), E7 (`FileId`s and `CREATE`), E8 (name mapping), E9 (the callbacks value and the park path), sync points **S2, SMB test foundations in CI** and **S4**, and, for the signed `CANCEL` rows of T11.5, **S4b**.
**Blocks:** E16.

## 1. Goal

A client that locks a range of a file is told yes, no, or to wait, and a client that watches a directory is told what changed. Both kinds of waiting request hold no worker, have no timer, and are answered only when the lock is granted, a change arrives, the client cancels, or the thing they wait on goes away. The service decides every conflict and every change; this epic is the wire side and the lifetime of those requests.

### 1.1 In scope

* The wire structures of `LOCK` and `CHANGE_NOTIFY` and of the notification entries.
* `LOCK`, waiting locks and the replay of a lock sequence.
* `CHANGE_NOTIFY`, its watch, its buffer and its completion.
* `LockWaitOver` and `Notify` of `vfs.Callbacks`, and the `CANCEL` of a waiting lock and of a notification.
* The loopback rows of RFC 22 §18 for locks, waiting locks, notification and share removal, and the rows that end their pending requests.

### 1.2 Out of scope

| Out | Owner |
| --- | --- |
| Leases, oplocks, breaks, `Revoked` (but for its waiting locks, T11.3, and pending notifications, T11.4), the held-request machinery and `Hold` | E9 |
| The pending table, `Park`, the interim timer and the pending ceiling | RFC 20's epics |
| `FileId`s, `CREATE`, `CLOSE`, I/O and its `STATUS_FILE_LOCK_CONFLICT` | E7 |
| The name mapping itself (RFC 22 §12.3) | E8 |
| Sessions, `LOGOFF`, re-authentication, expiry | E5 |
| Durable and persistent handles, reconnect | E10 |
| `smbtorture` and WPTS runs | E16 |
| Resilient handles | not offered (RFC 22 §6.5) |

### 1.3 Names used here

* **E3**, **E5**, **E6**, **E7**, **E8**, **E9**, **E10**, **E11**, **E16**: the epics of RFC 22's SMB adapter: negotiation and the connection's stages (E3), sessions (E5), trees (E6), opens and files (E7), names and information (E8), leases and held requests (E9), durable handles and replay (E10), this one (E11), and the end-to-end epic over the composed node (E16).
* **E1**, **E2**: the epics of the shared request state (E1) and of the test foundations (E2), named by the rules below.
* **S1**: sync point shared SMB surface frozen. **S2**: sync point SMB test foundations in CI. **S4**: a guest session over loopback. **S4b**: a signed session over loopback. **S9**, in rule 8's text only: invariant 9 of RFC 22 §17, not a sync point.
* **Waiter**: a lock request the service has accepted and not yet granted, reported later through `LockWaitOver`. **Watch**: the service's record that a client wants the changes of a directory. **Parked**: a request answered `STATUS_PENDING` that keeps no request record and no worker (RFC 20 §4.7).

## 2. General rules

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
    functions. After S1 nothing E1 exports is renamed, removed or given another type, its fields and
    methods included; the epic that owns a type may only add fields and methods, and so may an
    epic that epic 1's document names for one. A symbol `core` lacks is added to RFC 20 §4.7
    first, by a pull request to the RFC.
12. **Each subtask creates only what it declares.** No empty package and no stub without a caller:
    no `ops/` row, `ioctl/` code, `dcerpc` interface, `translate` function or callbacks method
    before the subtask that fills it and calls it. A package, a stage or a test helper lands with
    its first consumer.
13. **Nothing deferred is lost.** A subtask that leaves out part of an RFC 22 obligation, or of a
    row of RFC 20's deferral ledger it took over, names it in its epic document with the owner that
    brings it back.


### 2.1 How this epic applies them

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | T11.1 to T11.5 | Every subtask tests over `memory.New`, `vfstest.Faults` or vectors. |
| rule 2, Fuzzing | T11.1 | `LOCK` elements and the `CHANGE_NOTIFY` request get fuzz targets. |
| rule 3, Observability | T11.3, T11.4 | No `smb_` series is recorded; request spans are core's. No name or path in a log line. |
| rule 4, Leaks, allocations and profiles | T11.2 to T11.5 | Every pipeline test ends with `adaptertest.CheckLeaks`: a parked request and a watch are part of it. |
| rule 5, Known failures shrink | none | No suite runs here; `smb2.lock`, `smb2.notify` and `smb2.compound` are E16's. |
| rule 6, v2 ignores v1 | all | Nothing is copied from v1's lock or notify code. |
| rule 7, Real dependencies for properties of those dependencies | T11.1, T11.5 | Vectors from MS-SMB2 and MS-FSCC; loopback over real TCP. |
| rule 8, Translate, never decide | T11.2, T11.3, T11.4 | Conflicts, waiters, recalls and traverse rights are the service's; the adapter maps. |
| rule 9, Code comment conventions | all | Comments state what the code does and cite RFC sections. |
| rule 10, A test must be able to fail | all | Each test names the defect it catches. |
| rule 11, Export only what the interface uses | T11.1, T11.3, T11.4 | `wire` exports the structures its callers read; callback helpers stay unexported. |
| rule 12, Each subtask creates only what it declares | all | No `ops/` row or callback body before its subtask. |
| rule 13, Nothing deferred is lost | all | Each open point of §9 names where it goes. |

## 3. Requirements

### 3.1 Wire

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The codec decodes only the layout of `LOCK` elements; the handler, not the codec, checks every element's flags before its call | invariant | RFC 22 §7 | T11.1, T11.2 |
| R2 | A `LOCK`, a `CHANGE_NOTIFY` and a notification entry are generated wire structures, and their decoders are fuzzed: a value the protocol cannot express is refused, never a panic or an allocation past the cap | invariant | RFC 22 §18, RFC 20 §5.2 | T11.1 |

### 3.2 Byte-range locks

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R3 | A `LOCK` is one `Lock` or one `Unlock` call with every element's range in order, under the open: the lock owner is the open, stacking; ranges are 64-bit, shared or exclusive | invariant | RFC 22 §7, §16.4, RFC 20 §4.3 | T11.2 |
| R4 | A `LOCK`'s elements are all locks or all unlocks, as the first element's flags say; a list with no element, a mixed list, or a flag combination MS-SMB2 2.2.26.1 does not list, is `STATUS_INVALID_PARAMETER`, a lock list before any range is touched, an unlock list once the elements before the bad one are unlocked, by one `Unlock` that names no lock sequence | invariant | RFC 22 §7 | T11.2 |
| R5 | A lock list of more than one element in which any lacks `FAIL_IMMEDIATELY` is `STATUS_INVALID_PARAMETER` | invariant | RFC 22 §7 | T11.2 |
| R6 | A lock list is all or nothing: a conflict leaves none of its ranges held | invariant | RFC 22 §7, §16.4 | T11.2 |
| R7 | An unlock list is applied in order and stops at the first range not held, `STATUS_RANGE_NOT_LOCKED`; the ranges before stay unlocked | invariant | RFC 22 §7, §16.5 | T11.2 |
| R8 | A conflicting lock with `FAIL_IMMEDIATELY` is `STATUS_LOCK_NOT_GRANTED`; `LockReq.Wait` is a callback wait exactly when the flag is clear | invariant | RFC 22 §7, §16.4, §16.5 | T11.2, T11.3 |
| R9 | A zero-length lock is passed to the service as it is, which holds it | invariant | RFC 22 §7, RFC 14 §2.3 | T11.2 |
| R42 | A list in which any element, lock or unlock, has a length other than zero and passes the last byte (offset + length - 1 wraps 64 bits) is `STATUS_INVALID_LOCK_RANGE`, a lock list before any range is touched, an unlock list once the elements before it are unlocked: the lock table would end the range at the last byte and grant it | MUST | RFC 22 §7, §16.5; MS-FSA 2.1.5.8, 2.1.5.9 | T11.2 |
| R43 | A `LOCK`, an unlock included, through an open granted neither read data nor write data is `STATUS_ACCESS_DENIED`, which the service decides | invariant | RFC 22 §7 | T11.3 |
| R10 | A `LOCK` behind a recall of another client's caching grant waits pending, by the recall's hold, and by a waiter when the lock is a callback wait | invariant | RFC 22 §7, RFC 14 §2.10 | T11.3, T11.5 |
| R11 | A `LOCK` whose elements unlock is a release: it runs under a drain and on an expired session | invariant | RFC 22 §4.1, §16.5 | T11.2, T11.5 |
| R12 | A `LOCK` replay whose index already holds its sequence number succeeds without applying again, on 3.x for durable v2 and persistent opens | invariant | RFC 22 §6.5, RFC 14 §8.1 | T11.2, T11.5 |

### 3.3 Waiting locks

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R13 | A waiting lock goes async: `Lock` first, then the request is parked, holding no worker and no request record, not counted against the floor, keeping at most a small-class reply; its completion copies what it needs first and never points into the released record | invariant | RFC 22 §3.3, §7, RFC 20 §4.7 | T11.3 |
| R14 | A connection puts at most 511 requests pending, held and parked together; past it a new one is `STATUS_INSUFFICIENT_RESOURCES`, and a refused park takes back the waiter its own call registered | invariant | RFC 22 §3.3, RFC 20 §4.3 | T11.3 |
| R15 | A waiting lock has no deadline: the adapter **MUST NOT** answer it on a timer | MUST NOT | RFC 22 §7, §17, RFC 14 §2.10 | T11.3 |
| R16 | A waiting lock completes on grant, `CANCEL` (`STATUS_CANCELLED`), open close, connection end, the open's next `LOCK` or a `LockWaitOver` with `granted` false (R19, R37), its client's state released (R41), and `STATUS_NETWORK_NAME_DELETED` when its share is removed or moved; a moved continuously available share is the exception: the connection is closed and nothing is answered | invariant | RFC 22 §6.3, §7, §16.5 | T11.3, T11.5 |
| R17 | Before any answer but the grant `LockWaitOver` reports, the adapter **MUST** call `CancelLock` and answer only once it returns; a lock it reports granted first is answered success, even on `CANCEL`. The exceptions are a removed or moved share (R16) and a client whose state is released (R41), whose waiter the service has already dropped | MUST | RFC 22 §7, §16.5, §17, RFC 14 §2.10 | T11.3, T11.5 |
| R18 | A callback that arrives before the request is parked is kept and answers it | invariant | RFC 20 §4.7 | T11.3 |
| R19 | A `LockWaitOver` may be an earlier request's. One that finds no request waiting on the open, or one waiting on another range, answers nothing. Otherwise, whatever `granted` says, the adapter **MUST** call `CancelLock` for the waiting request's range, and answers it success if that reports the lock granted and `STATUS_LOCK_NOT_GRANTED` if not. It returns `refused` false and no error each time | MUST | RFC 14 §2.10, RFC 22 §7 (§9, point 1) | T11.3 |
| R20 | A parked lock ended by a drain gets no final response, with `CancelLock` called first, and one it reports granted is answered success | invariant | RFC 22 §16.5 | T11.3 |
| R21 | A request refused for a grace period is held pending and re-run when grace ends; only at grace's end plus 35 s is it answered `STATUS_FILE_NOT_AVAILABLE` | invariant | RFC 22 §17, §16.5 | T11.3 |
| R34 | A `LOCK` that would wait before the last member of a chain is `STATUS_INTERNAL_ERROR`, its waiter withdrawn through `CancelLock` first, or success if that reports it granted, and the members after it run | invariant | RFC 22 §16.5, RFC 20 §4.7 | T11.3, T11.5 |
| R37 | A `LOCK` that takes a lock, its flags checked, on an open whose earlier `LOCK` still waits, the same range and type and `FAIL_IMMEDIATELY` included, ends that wait first; an unlock leaves it waiting. The order is `CancelLock`, then the earlier request answered success if granted and `STATUS_LOCK_NOT_GRANTED` if not, then `Lock` for the new one. These steps, from each call of `Lock`, a re-run's included, to its answer, its hold or its `Park`, and those of a `CANCEL`, a close, a connection's end, a `Revoked` and a `LockWaitOver`, run one at a time per open, a `LOCK` after the close began answered as on a closed open. A replay of a `LOCK` that still waits is a new request under this rule | MUST | RFC 14 §2.10, RFC 22 §7 (§9, point 1) | T11.3, T11.5 |
| R38 | A waiting `LOCK` whose open closes, by `CLOSE`, `TREE_DISCONNECT`, `LOGOFF` or a failed re-authentication, is `STATUS_RANGE_NOT_LOCKED` once `CancelLock` returns, or success if granted first; one whose connection ended is not answered | invariant | RFC 22 §7 (§9, point 1) | T11.3, T11.5 |

### 3.4 Change notification

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | The first `CHANGE_NOTIFY` on an open registers a watch and later ones reuse it; its completion filter is the watch's mask and its `WATCH_TREE` the recursion; later requests' values are ignored. `Watch`, until its request is recorded as outstanding, a close's `Unwatch` and a `Revoked` run one at a time per open, and a `Notify` for a `WatchID` not known yet is kept until that `Watch` returns | invariant | RFC 22 §8, MS-SMB2 3.3.1.3 | T11.4 |
| R23 | An open that is not of a directory is `STATUS_INVALID_PARAMETER`, and one not granted `FILE_LIST_DIRECTORY` is `STATUS_ACCESS_DENIED`; an `OutputBufferLength` over `MaxTransactSize` is `STATUS_INVALID_PARAMETER`; each on every request and before any call | invariant | RFC 22 §8; MS-SMB2 3.3.5.19 (§9, point 1) | T11.4 |
| R24 | A request goes async and completes with the changes `Notify` delivered, the pending requests of one open in the order they came | invariant | RFC 22 §8, MS-SMB2 3.3.1.3 | T11.4 |
| R25 | A change delivered with no request outstanding is buffered per open; a completing request, the oldest outstanding, whose `OutputBufferLength`, or that of the request that registered the watch if smaller, cannot hold every buffered change is `STATUS_NOTIFY_ENUM_DIR`, a `CHANGE_NOTIFY` response with `OutputBufferLength` zero and not an error response, and the buffer is emptied | invariant | RFC 22 §8, §16.5 (§9, point 1) | T11.4 |
| R26 | All buffered notifications of the node share one cap, 5% of the process memory limit, with no share per client under it; a change that would pass it empties its open's buffer, and that open's next request is `STATUS_NOTIFY_ENUM_DIR` | invariant | RFC 22 §8, RFC 24 §2.2 (§9, point 1) | T11.4 |
| R27 | A parked notification whose changes do not fit its small-class reply is `STATUS_NOTIFY_ENUM_DIR` | invariant | RFC 22 §3.3 | T11.4 |
| R28 | Closing the open, or the share's removal or move, ends the watch, and a request then outstanding is `STATUS_NOTIFY_CLEANUP`; a session ended by `LOGOFF` or a failed re-authentication completes its pending notifications the same way. The adapter calls `Unwatch` when the open closes or its session ends, but for a watch a delete mark or a removal (R39) or a client's released state (R41) ended, since a watch outlives its open in the service. A moved continuously available share's connection is closed and nothing is answered | invariant | RFC 22 §4.1, §6.3, §8, §16.5, RFC 14 §2.5 | T11.4, T11.5 |
| R29 | A `CANCEL` ends its request `STATUS_CANCELLED` and leaves the watch and its buffered changes; a request whose park is refused calls `Unwatch` only if it registered the watch | invariant | RFC 22 §8, Appendix G (§9, point 1) | T11.4 |
| R30 | Every name in a notification entry **MUST** pass through RFC 22 §12.3: a reserved character in its private-use spelling, a hidden name not reported, a rename between a hidden and a shown name reported as the shown name's removal or addition | MUST | RFC 22 §8 | T11.4 |
| R31 | A change in a shard below a recursive watch completes the request `STATUS_NOTIFY_ENUM_DIR` rather than with the change (cluster): the answer is R35's, and the case itself needs a second node | invariant | RFC 22 §8, RFC 14 §2.5 | T11.4 (the answer), the cluster stage (the row) |
| R32 | A change made over another protocol is reported, except a regular file's attributes or data through no open made by name | invariant | RFC 22 §8 | T11.4, E16 |
| R33 | Before the last member of a chain a `CHANGE_NOTIFY` is `STATUS_INTERNAL_ERROR` and the members after it run; as the last member it goes pending | invariant | RFC 22 §16.5, §18 | T11.4, T11.5 |
| R35 | A `ChangeEnumerate` from the service, which has dropped changes, completes the oldest request outstanding `STATUS_NOTIFY_ENUM_DIR` whatever its filter, and the open's next one when none is outstanding | invariant | RFC 14 §2.5, RFC 22 §8 | T11.4 |
| R36 | A parked notification ended by a drain gets no final response | invariant | RFC 22 §16.5 | T11.4 |
| R39 | A directory that becomes delete pending, by a set-disposition or by the close of an open with `Delete.OnClose`, or that is removed with no mark, by a delete with POSIX semantics, an NFS `RMDIR` or a rename over it, ends every watch held on it in the step that marks it or that follows the removal's commit, and each is told `ChangeDeletePending` once, whatever its filter and with no traverse check; one above it stays. The adapter empties the open's buffer and completes every request outstanding, or else the open's next one, `STATUS_DELETE_PENDING`; the request after that registers a new watch, by its own filter, `WATCH_TREE` and `OutputBufferLength`, refused `STATUS_DELETE_PENDING` while the mark stands and always once the directory is removed. The adapter calls no `Unwatch` for a watch ended so, and one that raced the mark or the removal and finds no watch counts as done | invariant | RFC 14 §2.5, §9.4, L74, RFC 22 §8 (§9, point 1) | T11.4, T11.5, E16 |
| R40 | An `Unwatch` only gives state back, so it **MUST** succeed for a disabled or deleted account's client, as its `CancelLock` and `Close` do; refused, the close leaves a watch behind | MUST | RFC 18 §3.7, RFC 19 §3.1 | T11.4 |
| R41 | A `Revoked` for `RevokedLeaseExpired` or `RevokedByAdmin`, which ends all the client holds, answers its waiting `LOCK`s `STATUS_RANGE_NOT_LOCKED`, never success, and its pending `CHANGE_NOTIFY` requests `STATUS_NOTIFY_CLEANUP`, with no `CancelLock` or `Unwatch`: the service has already dropped both | invariant | RFC 14 §4.3, RFC 22 §7, §8 (§9, point 1) | T11.3, T11.4, T11.5 |

## 4. Decisions

* **decision: the structures are generated like every other wire structure** (`wire`'s tagged structs). Overturned if a form cannot be tagged.
* **decision: every `LOCK` flag check happens in the handler**, before the service call, so that a mixed lock list is refused whole and an unlock list's call ends before its first bad element.
* **decision: more than 256 elements are refused by the service** (RFC 14 §2.3, `ErrInvalid`), which the handler passes through, so the adapter keeps no bound of its own.
* **decision: an open keeps one waiting `LOCK`**, as RFC 14 §2.10 has one waiter per owner, and the adapter ends the earlier wait itself with `CancelLock` before the next `Lock` (R37), a repeat of the same range and type included. An unlock ends no wait, as `smb2.lock.cancel` requires. Left to the service, a repeat shares the first one's waiter, and a cancel of either drops both. The repeat loses its place in the queue. Windows queues both. Overturned by a client shown to keep two overlapped lock calls on one handle.
* **decision: one `callbacks` value per client** (E9's) gains `LockWaitOver` and `Notify`, which answer `errNoDelivery` until then. Each finds its parked request by the waiter or watch it names, and a callback for a request not yet parked is kept until it is. Both return no error once the callback is delivered or kept: an error tells the service a grant was not answered, and it sends the grant again (RFC 14 §2.10).
* **decision: the filter maps to the neutral mask by union**: file and directory name to `AddEntry`, `Remove` and `Rename`; attributes and EA to `Attrs`; size to `Size`; last write, last access and creation to `Times`; security to `Security`; stream name, size and write to `Streams`. Attributes with EA, and the three times, over-report, and the client re-reads what it was told. A `SetAttr` sets `Attrs` whatever it changed, so an attributes filter also hears size and time changes.
* **decision: an added entry is `FILE_ACTION_ADDED`, a removed one `REMOVED`, a rename `RENAMED_OLD_NAME` then `RENAMED_NEW_NAME`, any other change `MODIFIED`; `ChangeEnumerate` is no entry but R35's status.** With only one of the two name bits in the filter, an added, removed or renamed entry of the other kind is dropped and the request stays pending. Stream actions are not reported separately.
* **ponytail: the buffered changes of an open are held in a slice measured by their encoded size**, with the node cap checked on append.

## 5. Target tree

```text
internal/adapter/smb/wire/        T11.1  LOCK, CHANGE_NOTIFY and notification entry structs
internal/adapter/smb/ops/         T11.2  LOCK; T11.3 park and cancel of LOCK; T11.4 CHANGE_NOTIFY
internal/adapter/smb/callbacks.go T11.3  LockWaitOver, Revoked's waiting locks; T11.4 Notify, Revoked's pending notifications
pkg/openstate/state/              T11.4  Change says whether its entry is a directory; ChangeDeletePending (§9, point 1)
pkg/openstate/                    T11.4  a directory's delete mark or removal ends its watches
pkg/vfs/                          T11.4  the `ChangeDeletePending` alias
internal/vfs/                     T11.4  the calls that report a change set that field; an ended watch dropped; `Unwatch` a release
internal/adapter/smb/             T11.5  tests over memory.New and loopback
```

## 6. Subtasks

### T11.1 Lock and notification structures

**Subtask T11.1 estimate: 2 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R1, R2.
- **Deliverables:** `LOCK` request and response, `CHANGE_NOTIFY` request and response and `FILE_NOTIFY_INFORMATION` as tagged `wire` structs; decode fuzz targets.
- **Acceptance criteria:**
  - A `LOCK` element decodes with any flag bits and any offset and length: validity is the handler's.
  - A notification entry encodes its chain offsets and name length, and a reply that would pass the buffer is refused by the encoder.
- **Tests:** MS-SMB2 vectors and a Samba capture for both commands (catches an offset or alignment a round trip would accept); fuzz on both decoders (catches a panic or an allocation past the cap).
- **Left out:** flag validity, in T11.2.
- **Rules:** 1, 2, 6, 7, 9, 10, 11, 12, 13.

### T11.2 `LOCK`

**Subtask T11.2 estimate: 3 man-days.**

- **Track:** C. **Depends on:** T11.1, E6, E7.
- **Covers:** R1, R3 to R9, R11, R12, R42.
- **Deliverables:** the `LOCK` row: flag and range checks over every element, one `Lock` or `Unlock` call under the open as stacking owner, the status rows of RFC 22 §16.5 for locks, the lock sequence of a durable v2 or persistent open passed to the service, and the unlock as a release.
- **Acceptance criteria:**
  - A list with no element, one mixing locks and unlocks, or one with an unlisted flag combination, is refused, with no call made but for an unlock list's elements before the bad one.
  - A range past the last byte is `STATUS_INVALID_LOCK_RANGE`, with no call made for a lock list and the elements before it unlocked for an unlock list; a range that ends at the last byte is taken.
  - Three elements whose third conflicts leave none held; three unlocks whose second is not held leave the first unlocked and the third held.
  - A replayed lock sequence succeeds and holds one lock, and a replayed unlock succeeds, not `STATUS_RANGE_NOT_LOCKED`.
  - Two elements, one without `FAIL_IMMEDIATELY`, are refused with no call made; a zero-length lock reaches the service with length zero.
  - An unlock runs under a drain, where a lock is refused.
- **Tests:** over `memory.New` with `vfstest.Faults` for each error (catches a wrong status row); the one-call rule read from the mutation record (catches a call per element); the lock sequence through a persistent open made by the service (catches a sequence kept only in the adapter); an unlock sent twice under one lock sequence on that open (catches a sequence passed to `Lock` alone); the same lock sequence sent twice for two ranges on an open neither durable nor persistent, both held (catches a sequence passed for every open, a lock answered success and not taken); the golden vectors of RFC 22 §16.4's lock rows (catches a flag or range mapped wrong); a list of two with one flag clear (catches a list that waits); a zero-length lock (catches one dropped or widened by the adapter); an unlock and a lock under a drain (catches an unlock refused, which leaves the range locked); an empty list (catches an unlock of nothing answered success); offset 2^64-1 with length 1, taken, and with length 2 and 2^64-1, refused, on a lock and an unlock, and as the second of two unlocks, the first range unlocked (catches a range cut at the last byte and granted, or an unlock list refused whole); on that persistent open, an unlock of a held range and then a bad element, then a lock under the same lock sequence, which is held (catches a sequence stored by a request that failed).
- **Left out:** every wait, a caching grant's recall included, in T11.3; an unlock on an expired session, in T11.5, since the refusal is epic 5's.
- **Rules:** 1, 4, 6, 8, 9, 10, 12, 13.

### T11.3 Waiting locks

**Subtask T11.3 estimate: 3 man-days.**

- **Track:** C. **Depends on:** T11.2, E9.
- **Covers:** R8, R10, R13 to R21, R34, R37, R38, R41, R43.
- **Deliverables:** `Lock` then `Park` on `ErrBlocked`; `LockWaitOver`, granted or not, answered by what `CancelLock` reports; `CANCEL`, close, connection end and drain calling `CancelLock` before answering; a removed share and a client's released state answered without it; a chain member's refused wait; the parked request's withdrawal on a refused park; the `CancelLock` that ends an open's earlier wait before its next `Lock`, not before an `Unlock`, one at a time per open; in a `TREE_DISCONNECT`, each `CancelLock` on its one context (RFC 20 §4.3); `adaptertest`'s one-call check exempting the `CancelLock` RFC 20 §4.3 names.
- **Acceptance criteria:**
  - A granted waiter's request completes success, and no timer ends a wait.
  - `CANCEL`, close and a drain call `CancelLock` first, and a lock granted in between is answered success; a connection's end calls it and answers nothing; a removed share's waiter is answered `STATUS_NETWORK_NAME_DELETED` with no `CancelLock`.
  - A `LOCK` over another client's lease waits until the lease is broken.
  - A waiting `LOCK` before the last member of a chain is `STATUS_INTERNAL_ERROR` and leaves no waiter.
  - A callback before the park returns answers the request.
  - `LockWaitOver`, granted or not, answers what `CancelLock` for the waiting request's range reports, and leaves no waiter; with no request waiting on that range it answers nothing.
  - An open's second lock request ends the first one's wait and is judged on its own, an unlock leaves the wait, and each grant answers one request.
  - A close with a `LOCK` waiting answers it `STATUS_RANGE_NOT_LOCKED`.
  - A client whose state is released has its waiting `LOCK` answered `STATUS_RANGE_NOT_LOCKED`, with no `CancelLock`.
  - A refused park leaves no waiter.
- **Tests:** `CANCEL` against unlock, 10^3 times under `-race`, each request either cancelled with no lock or success with the lock (catches an orphan lock); a second `LOCK` on the open, with the same range and type, another type and another range, racing the holder's unlock, 10^3 times under `-race`, one unlock per success leaving no lock (catches a grant that answers the wrong request); the first request's `LockWaitOver` of a grant held back until the second is parked (catches the same, without the race's luck); the same held-back grant delivered while another client holds the range, the second request not answered success (catches a success with no lock); a replay of a `LOCK` that still waits (catches two requests on one waiter); a `CANCEL` of the first racing the second (catches a cancel that drops the other's wait); an unlock on an open with a waiter, answered `STATUS_RANGE_NOT_LOCKED` (catches a wait ended by an unlock); a grant refused at the client's limit of ranges (catches a request never answered); its `LockWaitOver` held back until the open's next `LOCK` waits on the same range (catches a waiter left with no request); a `LOCK` racing the close of its open (catches a request never answered); a close with a waiter (catches `STATUS_CANCELLED`); the client revoked with a waiter, by an administrator and by its lease's end on the injected clock, and again with the grant's `LockWaitOver` held back until after the `Revoked`, answered `STATUS_RANGE_NOT_LOCKED`, never success (catches a request never answered, or a success with no lock); the client revoked and its `Revoked` held back, then a `CANCEL`, answered `STATUS_CANCELLED`, and in another run the grant's `LockWaitOver`, answered `STATUS_LOCK_NOT_GRANTED` (§9, point 5; catches a success whose lock is gone, or no answer); a `CANCEL` and a close racing the re-run at grace's end, 10^3 times under `-race`, no lock or waiter left (catches a re-run outside the per-open order); park refused at the pending ceiling (catches a waiter left behind); a callback raised before `Park` returns (catches a request never answered); the injected clock moved past every hold deadline with the lock still held, then the lock released (catches a wait ended by a timer); a drain with a waiter parked, and with a grant racing it (catches a final response sent, or a granted lock lost); a lock refused for grace, then grace ended (catches a failure at once); the same with grace still refusing 35 s after its end, answered `STATUS_FILE_NOT_AVAILABLE` then and not before (catches a request held for ever); a lease held by a second client (catches a lock granted over a cached write); a grant answered once and its `LockWaitOver` returning no error (catches a grant sent again).
- **Left out:** the loopback rows, in T11.5.
- **Rules:** 1, 3, 4, 6, 8, 9, 10, 11, 12, 13.

### T11.4 `CHANGE_NOTIFY`

**Subtask T11.4 estimate: 4 man-days.**

- **Track:** C. **Depends on:** T11.1, E6, E7, E8, E9.
- **Covers:** R22 to R33, R35, R36, R39 to R41.
- **Deliverables:** the `CHANGE_NOTIFY` row with its directory and access checks, one watch per open, the buffer and the node cap, `Notify`, the entry encoding through §12.3, completion on close, share removal, a client's released state, session end and `CANCEL`, with `Unwatch` on close and session end, in a `TREE_DISCONNECT` on its one context (RFC 20 §4.3), which `adaptertest`'s one-call check exempts as RFC 20 §4.3 names it; a `Change` that says whether its entry is a directory, so a filter of file names or directory names only holds; in open state, `ChangeDeletePending`, the end of a directory's watches in the step that marks it or in the `Renamed` that follows its removal, and the refusal of a new one, by the service for a removed directory, with the service dropping its own entry for a watch so ended; `Unwatch` among the calls a disabled account's client may still make.
- **Acceptance criteria:**
  - A second request reuses the watch, keeps the first filter, and gets the changes that arrived between the two.
  - An `OutputBufferLength` of `MaxTransactSize` is accepted, and one more is refused with no watch registered.
  - A buffer too small for what is waiting, or changes the service dropped, answer `STATUS_NOTIFY_ENUM_DIR` with no entries, and so does a later request, whatever its size, when the changes pass the first request's.
  - A `CANCEL` answers only its request, and a change after it reaches the next one.
  - A file-name filter reports no directory change, and the reverse.
  - A hidden name is absent, a rename between a hidden and a shown name is the shown name's removal or addition, and a reserved character is in its private-use spelling.
  - A client whose state is released has its pending request answered `STATUS_NOTIFY_CLEANUP`, with no `Unwatch`.
  - Marking a watched directory for deletion, or removing it over either protocol, completes the request `STATUS_DELETE_PENDING` while the watcher's own open stays.
- **Tests:** a change between two requests (catches a watch ended by the first reply); `CANCEL` then a change then a request (catches a cancel that unwatches); a `Notify`, `ChangeDeletePending` included, raised before `Watch` returns (catches a change lost at registration); a close and a second first request racing a `Watch` (catches a watch left over); a marked directory whose watcher may list and not traverse it (catches the last notice held by the traverse check); file-only and directory-only filters (catches a mask that cannot tell them apart); over `memory.New`, a name with a reserved character (catches a raw name on the wire); a hidden name created and removed, and a rename from a hidden name to a shown one and back (catches a name the listing hides, or both names reported in place of one addition or removal); one golden vector per row of RFC 22 §8's filter and action tables, and RFC 22 §16.4's watch row (catches a bit mapped to another mask, or the two rename actions swapped); a change made through `vfs.Service` by a second client with no SMB open (catches an adapter that reports only its own changes); a `CLOSE`, a `TREE_DISCONNECT` and a `LOGOFF` with a request pending, each `STATUS_NOTIFY_CLEANUP`, and the client revoked by an administrator, or its lease ended on the injected clock, with one pending, and again between its `Watch` and its record, the same (catches a request never answered); a close after the user is disabled, its watch gone (catches an `Unwatch` refused); buffer and cap overflow (catches unbounded growth); more than 64 changes between two sweeps under each filter (catches a `ChangeEnumerate` dropped by the filter, a change lost with no word); a regular file, an open without `FILE_LIST_DIRECTORY`, and an `OutputBufferLength` one over `MaxTransactSize`, on a first and a later request (catches a check made only at registration); two requests pending on one open (catches answers out of order); changes that fit the client's buffer and not the small-class reply (catches a truncated list); more than 1,024 rounds of open, watch and close (catches a watch left behind, which ends in refusals); a drain with a request parked (catches a final response sent); RFC 14's L74 on the table, by both ways to mark, with a filter nothing matches (catches a mark reported only at the unlink, which the watcher's own open delays, or lost to the filter); a mark with no request pending, then two requests (catches a new watch on a marked directory); an empty watched directory held open and removed by a delete with POSIX semantics, made through `vfs.Service`, by an NFS `RMDIR` and by a rename over it, each with a request pending and then a second request (catches a request left pending on a directory that can no longer change); a watched directory renamed, whose watch stays (catches a watch ended by any rename); a close after `ChangeDeletePending`, with no `Unwatch` made, and a close racing the mark, each a success (catches a close failed by a watch already gone); a first request whose park is refused at the pending ceiling, then, with room again, one with another filter, which holds (catches a watch left behind); a later request whose park is refused, then one that gets the changes buffered before it (catches a reused watch dropped with its changes).
- **Left out:** the half of RFC 22 §18's §8 row on a subtree in another shard, (cluster), which waits for the cluster stage.
- **Rules:** 1, 3, 4, 6, 8, 9, 10, 11, 12, 13.

### T11.5 Lock and notification rows

**Subtask T11.5 estimate: 3 man-days.**

- **Track:** C. **Depends on:** T11.3, T11.4, E5, S4, S4b.
- **Covers:** R10 to R12, R16, R17, R28, R33, R34, R37 to R39, R41.
- **Deliverables:** the RFC 22 §18 rows of §7 locks, waiting locks and §8 notification on `memory.New` and loopback; the §4.1 re-authentication and expired session rows; the `CANCEL` steps of the signing and encryption rows; the §16.5 chains and share removal rows; a moved share's waiting lock and outstanding notification on `Revoked`, and those of a client an administrator revokes; the §6.5 lock sequence replay.
- **Acceptance criteria:**
  - Each listed row passes, with no `smbtorture` run.
  - On an expired session an unlock runs and a lock is refused `STATUS_NETWORK_SESSION_EXPIRED`.
  - A tree on another share of the connection is unaffected by the removal or move of one.
- **Tests:** the rows themselves; each catches the defect its RFC row names, for example a `DropShare` that never reaches the SMB answer, or a signed `CANCEL` refused with a signature that reuses a nonce. Beside them, an unlock and a lock on an expired session, the range then free (catches an unlock refused, which leaves the range locked); a `TREE_DISCONNECT`, a `LOGOFF` and a failed re-authentication with a `LOCK` waiting, each `STATUS_RANGE_NOT_LOCKED` (catches a wait only `CLOSE` ends); a `TREE_DISCONNECT` of a tree with two files open, a `LOCK` waiting on each, and two directories open, a notification pending on each, all four answered (catches a withdrawal made for one open only); the same with the service delayed past 30 s, the disconnect answered then (catches a new context per call); and a continuously available share moved with a lock and a notification waiting, the connection closed with neither answered (catches an answer the client would take as final).
- **Left out:** `smbtorture` and WPTS, and the NFS steps of the §7 locks and §8 notify rows, E16's; the (cluster) steps, which wait for the cluster stage.
- **Rules:** 1, 4, 6, 7, 9, 10, 12, 13.

## 7. Order of work

```mermaid
flowchart LR
  s2(["S2 foundations"]) --> t111["T11.1 structs"]
  t111 --> t112["T11.2 LOCK"]
  t111 --> t114["T11.4 CHANGE_NOTIFY"]
  t112 --> t113["T11.3 waiting locks"]
  t113 --> t115["T11.5 rows"]
  t114 --> t115
  s4b(["S4b signed session"]) --> t115
  classDef sync stroke:#888,stroke-width:2px
  class s2,s4b sync
```

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| Pull request | Subtasks | Man-days | Deliverable |
| --- | --- | --- | --- |
| Locks | T11.1, T11.2, T11.3 | 8 | a client locks, waits and cancels |
| Notification and rows | T11.4, T11.5 | 7 | a client watches a directory, with the loopback rows |

## 9. Open points

1. **Cases the RFCs left open or stated two ways, settled by one RFC change (#8833, merged).** This epic follows that change, and T11.4 builds its two changes to RFC 14 §2.5, `Dir` in `Change` and `ChangeDeletePending`; the second is open-state code, hence one man-day more than the plan's 14. What it settles:
   - a `CANCEL` of a notification leaves the watch, where RFC 22 Appendix G had it call `Unwatch` and §8 reused the watch (R29);
   - an open's second `LOCK` while its first waits, and the answer to a `LockWaitOver`, which may be an earlier request's, and which a refused grant, a committed release or a lost session raises with `granted` false (R19, R37), with RFC 20 §4.3's one-call rule exempting the `CancelLock` sent first, and the `Unwatch` before a close;
   - a waiting `LOCK` whose open closes: MS-SMB2 3.3.4.17 and 3.3.5.16 read as `STATUS_CANCELLED`, Samba's server and smbtorture's `smb2.lock.cancel`, which RFC 22 §18 runs, have `STATUS_RANGE_NOT_LOCKED`, which it takes (R38);
   - a waiting `LOCK` and a pending `CHANGE_NOTIFY` whose client an administrator revokes or whose lease expires, for which RFC 22 named no status (R41);
   - the map from the completion filter to the neutral mask, and from a `Change` to its action (§4);
   - the requests whose `OutputBufferLength` bounds the buffer, and the node's cap (R25, R26);
   - a regular file and an open without `FILE_LIST_DIRECTORY`, checked on the open before any call (R23);
   - a directory marked for deletion, whose pending notifications MS-FSA 2.1.5.15.3 completes `STATUS_DELETE_PENDING` and smbtorture's `smb2.notify.rmdir1` to `rmdir4` require, where no RFC said how a watch learns of the mark, and one removed with no mark, for which MS-FSA 2.1.5.15.4 covers the delete with POSIX semantics alone (R39);
   - two phrases of the implementation plan: T11.1's flag check at decode, which is the handler's, and T11.4's cancel that unwatches.
2. **A waiter has no name of its own.** RFC 14's `LockWaiter` and `CancelLock` carry an owner and a range, not a request. A `LockWaitOver`, granted or not, still on its way when the open's next `LOCK` parks on the same range can answer that one `STATUS_LOCK_NOT_GRANTED`, its waiter dropped (R19): no lock is orphaned, but a wait ends early. It needs a wait the service ended itself in the same moment. A request id on the waiter closes it, and is a change to RFC 14 §2.10 that this epic does not make.
3. **Changes the service does not report.** It raises no change for a stream or for a read's last access, and only the rename for a file replaced by one, so a stream filter hears nothing. It goes to RFC 14 §2.5 and the service that raises the changes.
4. **A replayed `LOCK` is not counted.** RFC 22 §16.7 counts `CREATE` and `LOCK` replays answered from the record in `adapter_record_replays_total`, which epic 5 leaves to epics 10 and 11. `vfs.Service.Lock` returns only a `StateRef` and an error, so the adapter cannot tell a replay from a lock taken now, and the counter has no producer here. Either `Lock` says so or the service counts it: a change to RFC 17 that this epic does not make.
5. **A `CancelLock` after the client's state is released.** Between the release and its `Revoked`, a `CANCEL` or a `LockWaitOver` can call `CancelLock`, which finds neither the waiter nor its lock, as both went with the client. No RFC said what the request is answered, and RFC 22 §7 says it with T11.3: a `LockWaitOver` answers `STATUS_LOCK_NOT_GRANTED`, as R19 does for every wait that left no lock, and a `CANCEL` `STATUS_CANCELLED`, as RFC 20 §4.7 answers every parked request its client cancelled.
6. **`Unwatch` is not named among the calls that only give state back.** RFC 18 §3.7 and RFC 19 §3.1 state the rule for every such call and then list some, `CancelLock` among them and `Unwatch` not. R40 reads the rule as covering it. Naming it in both lists is a one-word change that #8833 does not make.
7. **Three refusals RFC 22 did not name, settled.** An empty `LOCK` list (R4), a range past the last byte (R42) and an `OutputBufferLength` over `MaxTransactSize` (R23) are in RFC 22 §7, §8 and §16.5 now, answered as this epic took them.
8. **smbtorture tests that expected another answer, settled.** RFC 22 changed its rules to what `smb2.lock.valid-request`, `smb2.lock.multiple-unlock` and `smb2.notify.valid-req` expect: an unlock list with a bad element unlocks the ones before it (R4, R42), as MS-SMB2 3.3.5.14.1 has it, and the request that registered the watch bounds every later one's changes (R25).
