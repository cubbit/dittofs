# Epic 9: Leases, breaks and held requests

**Sources:** RFC 22 [§4.4](../docs/internals/rfcs/rfc-22-smb.md) (break routing and the lease join), §6.2 (oplocks and leases), §6.3 (breaks), §16.4 (the grant rows), §16.5 (hold bounds by cause), §17, §18, Appendix D (`RqLs`), Appendix G (`OPLOCK_BREAK`). RFC 20 [§3.3](../docs/internals/rfcs/rfc-20-adapters.md) (callbacks), §3.6, §4.6, §4.7, §6.2. RFC 17 [§3.2](../docs/internals/rfcs/rfc-17-vfs.md) (callbacks), §5.9 (`WithHold`). RFC 14 [§2.4](../docs/internals/rfcs/rfc-14-open-state.md), §5.3, §11.3 (`Grants.Openers`). RFC 13 [Appendix B](../docs/internals/rfcs/rfc-13-configuration.md) (the SMB settings).
**Track:** A.

**Epic 9 estimate: 6 subtasks, 18 man-days.**

**Depends on:** E5 (a break goes to a session), E6 (a tree, for every loopback row), E7 (`CREATE`), E3 (`HoldCodec` and the error table), sync point **S2, SMB test foundations in CI**, and, for the directory row of T9.2, T2.5 after S2b. The loopback rows that hold a lease or oplock, or that check signing or encryption, also wait for **S4b**, since a guest gets no grant and has no key.
**Blocks:** E10, whose durable handles need a lease with handle caching or a batch oplock, and E11 in part (the callbacks value and the park path).

## 1. Goal

A client that asks for a lease or an oplock gets the grant open state gives, is told to give it back when another client needs the file, and a request that waits for that answer, or for any other transient cause, stays pending without holding a worker until the cause ends. This epic is the wire side of RFC 14's caching grants and SMB's half of the hold machinery: the adapter decides no grant and no conflict itself.

### 1.1 In scope

* The wire structures of the lease and oplock break notification and acknowledgement.
* The caching fields of `CREATE`: the lease context, the oplock level and the response's context.
* `RecallGrant` and `Revoked` of `vfs.Callbacks`.
* `OPLOCK_BREAK` acknowledgements.
* The `Hold` of every held row of RFC 22 §16.5, and the live settings they read.
* The loopback rows of RFC 22 §18 for leases, breaks and held requests.

### 1.2 Out of scope

| Out | Owner |
| --- | --- |
| Durable, resilient and persistent handles, reconnect and replay | E10 |
| Byte-range locks, waiting locks, `CHANGE_NOTIFY`, `LockWaitOver` and `Notify` | E11 |
| The hold machinery of `core` (the pending table, the interim timer, the ceiling) | RFC 20's epics |
| `HoldCodec` and the error rows without their `Hold` | E3 |
| `CREATE` apart from its caching fields, `CLOSE`, I/O | E7 |
| Directory leases | not offered (RFC 22 §6.2) |

### 1.3 Names used here

* **E1**, **E3**, **E5**, **E6**, **E7**, **E9**, **E10**, **E11**: the epics of RFC 22's SMB adapter: the shared request state (E1), negotiation and the connection's stages (E3), sessions (E5), trees (E6), opens and files (E7), this one (E9), durable handles and replay (E10), locks and change notification (E11); **E16** is the end-to-end epic over the composed node, whose subtasks take the halves left out here.
* **S1**: sync point shared SMB surface frozen. **S9**, in rule 8's text only: invariant 9 of RFC 22 §17, not a sync point. **S2**: sync point SMB test foundations in CI. **S2b**: the RFC changes that precede T2.5. **S4b**: a signed session over loopback.
* **Grant**: a `CachingGrant` of RFC 14: the permission to cache a file, which the service recalls when another caller needs it.
* **Break**: SMB's name for a recall. **Held request**: a request answered `STATUS_PENDING` and completed later, holding no worker.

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
| rule 1, Independent unit tests, under `-race` | T9.1 to T9.6 | Every subtask tests over `memory.New` or vectors, with no other epic's test code. |
| rule 2, Fuzzing | T9.1, T9.4 | The break structures and the acknowledgement decoder get fuzz targets; `RqLs`'s decoder and its fuzz are T7.1's. |
| rule 3, Observability | T9.3, T9.5 | No `smb_` series is recorded until the RFC says who records it; the request spans are core's. |
| rule 4, Leaks, allocations and profiles | T9.3, T9.5, T9.6 | Pipeline tests end with `adaptertest.CheckLeaks`; a held request's goroutine and buffer are part of it. |
| rule 5, Known failures shrink | none | No suite runs here; `smb2.lease` and `smb2.oplock` are T16.3's. |
| rule 6, v2 ignores v1 | all | Nothing is copied from v1's lease manager. |
| rule 7, Real dependencies for properties of those dependencies | T9.6 | Loopback over real TCP. |
| rule 8, Translate, never decide | T9.2, T9.4, T9.5 | Grants, joins, the principal check, the deny modes and the cause of a wait are the service's; the adapter maps. |
| rule 9, Code comment conventions | all | Comments state what the code does and cite RFC sections. |
| rule 10, A test must be able to fail | all | Each test names the defect it catches. |
| rule 11, Export only what the interface uses | T9.1, T9.2, T9.3 | `wire` exports the structures its callers read; callback helpers stay unexported. |
| rule 12, Each subtask creates only what it declares | all | No row or callback body before its subtask. |
| rule 13, Nothing deferred is lost | all | Each open point of §9 names where it goes. |

## 3. Requirements

### 3.1 Caching grants on `CREATE`

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | The client record of a machine is keyed by `ClientGuid` alone and holds no principal | MUST | RFC 22 §4.4 | T5.4 (E5); T9.2 relies on it |
| R2 | A connection with an all-zero `ClientGuid` is served; each of its authenticated sessions joins a record of its own and gets no lease, oplock, durable or persistent handle | MUST | RFC 22 §4.4 | T9.2 |
| R3 | A `CREATE` of a null or guest session succeeds with `OPLOCK_LEVEL_NONE` and no lease context | invariant | RFC 22 §4.4 | T9.2 |
| R4 | A lease is joined only by its opener principal or a connection that carries an opener's session, told to the service in `OpenRequest.Conn`; any other caller succeeds with no grant | invariant | RFC 22 §4.4, RFC 14 §2.4 | T9.2 |
| R5 | Oplocks are grants: level II is read caching, exclusive is read and write, batch adds handle caching; a lease asks any of R, RW, RH, RWH | invariant | RFC 22 §6.2, §16.4 | T9.2 |
| R6 | An oplock grant belongs to its open (`GrantBelongsToOpen` set from `SMBCaps` on every `CREATE`) | invariant | RFC 22 §6.2 | T9.2 |
| R7 | A lease carries its key, parent key and, for a v2 lease, its epoch; a v1 lease and an oplock send no epoch, and the version is fixed when the grant is created; a v2 lease's epoch rises with every change of caching sent to the client, which carries the new value | invariant | RFC 22 §6.2, RFC 14 §2.4 | T9.2 |
| R8 | A lease key already bound to another file for an opener is `STATUS_INVALID_PARAMETER`, and anyone else's is uncached | invariant | RFC 22 §6.2 | T9.2 |
| R9 | No grant is asked for a directory, and directory leasing is not advertised | invariant | RFC 22 §6.2, RFC 14 §2.4 | T9.2 |
| R10 | The response's lease context carries exactly the grant open state gave | invariant | RFC 22 §16.4 | T9.2 |

### 3.2 Breaks

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R11 | A break goes to the session the service names, one holding an open the grant covers; with every open disconnected and none persistent it goes nowhere | invariant | RFC 22 §4.4, RFC 17 §3.2 | T9.3 |
| R12 | With every open disconnected and one persistent, the break goes on a session of the client signed in as an opener, or on none | invariant | RFC 17 §3.2 | T9.3 |
| R13 | A break is sent in the clear on every session: not signed, and not encrypted | invariant | RFC 22 §6.3, MS-SMB2 3.3.4.1.4, 3.3.4.6, 3.3.4.7 | T9.3 |
| R14 | A callback returns once the message is queued and within its context's deadline; a named session that is gone, or has no live channel, is an error; no session signed in as an opener on this node is `false` with no error | MUST | RFC 17 §3.2, RFC 20 §3.3 | T9.3 |
| R15 | A break that takes write or handle caching asks for an acknowledgement; a break from read caching to none does not | invariant | RFC 22 §6.3 | T9.1, T9.3 |
| R16 | A break that needs an acknowledgement is queued before the reply of the request that caused it | invariant | RFC 20 §6.2 | T9.3 |
| R17 | A break deadline is 35 s; a break not acknowledged in time cuts the grant to none and leaves its opens, except disconnected durable opens that are not persistent, which close; the client is offered no grant for 90 s at that primary | invariant | RFC 22 §6.3, RFC 14 §5.3 | T9.6; the composed node's fence, T16.1 |
| R18 | A `CREATE` that conflicts with another client's caching breaks it first; a lock request's recall to none is E11's (T11.5) | invariant | RFC 22 §6.3 | T9.6 |
| R19 | An open that would fail a deny mode against a holder with handle caching does not fail at once: handle caching is broken first, then the deny modes are checked | MUST NOT | RFC 22 §6.3 | T9.6 |
| R20 | An NFS open against an SMB grant breaks it in the same way | invariant | RFC 22 §6.3 | T16.6 (E16), once both adapters serve |
| R21 | `Revoked` answers every request the adapter holds on the revoked state. For `RevokedShare`, a tree of the share ends: its held requests and waiting locks are `STATUS_NETWORK_NAME_DELETED` and its `CHANGE_NOTIFY` `STATUS_NOTIFY_CLEANUP`; a moved continuously available share's connections close unanswered. A connection on the move's named address is closed by the node's reconfigure, not by the callback | invariant | RFC 22 §6.3, RFC 20 §3.3, RFC 17 §3.2 | T9.3 |
| R22 | At the grant budget no new grant is offered and none held is broken | invariant | RFC 22 §6.3 | T9.2 |

### 3.3 Acknowledgements

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R23 | An `OPLOCK_BREAK` acknowledgement is `AckRecall` with the `Call` of the session the break was sent to when it arrives on that session's connection | invariant | RFC 22 §4.4, Appendix G | T9.1, T9.4 |
| R24 | The service accepts an acknowledgement only from an opener's principal; the refusal is answered `STATUS_FILE_CLOSED` | invariant | RFC 17 §3.2, RFC 22 §16.5 | T9.4 |
| R25 | An acknowledgement with no break in flight is `STATUS_UNSUCCESSFUL` for a lease and `STATUS_INVALID_DEVICE_STATE` for an oplock | invariant | RFC 22 §6.2 | T9.4 |
| R26 | An acknowledgement of a wrong level is `STATUS_REQUEST_NOT_ACCEPTED` for a lease, whose break stays in flight, and `STATUS_INVALID_OPLOCK_PROTOCOL` for an oplock, whose break ends at none | invariant | RFC 22 §6.2, RFC 14 §2.4 | T9.4 |
| R27 | An acknowledgement is a release: it runs while the server drains, and under an expired session | invariant | RFC 22 §4.1, §16.5 | T9.4 |

### 3.4 Held requests

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R28 | No worker waits on a client: a request behind a break or another transient cause is answered `STATUS_PENDING` with an async id and re-run until the cause ends or its bound passes | invariant | RFC 22 §6.3, §17, RFC 17 §3.2 | T9.5 |
| R29 | `CANCEL` of a held request answers `STATUS_CANCELLED`; one that arrives during a re-run lets it finish, and ends the hold only if it is held again | invariant | RFC 22 §6.3 | T9.5 |
| R30 | A request behind a recall or clone is held until `recall_timeout` (60 s) from its arrival, each re-run with its own 30 s attempt deadline; the setting exceeds the 35 s break deadline; at the bound a recall is `STATUS_FILE_NOT_AVAILABLE` and a clone `STATUS_FILE_LOCK_CONFLICT`, but a clone itself held up by `DelayCommit`, `DelayCapacity` or `ErrUnavailable` is held and answered as that cause's row says | MUST | RFC 22 §6.3, RFC 13 Appendix B | T9.5 |
| R31 | A request refused for a grace period is held until grace ends plus 35 s, then `STATUS_FILE_NOT_AVAILABLE` | invariant | RFC 22 §6.3, §16.5 | T9.5 |
| R32 | A request refused for a share frozen for a move (`Until` set) is held until the freeze ends plus 35 s, never more than `migration.freeze_timeout` plus 35 s; with `Until` zero it is held up to `pending_timeout`; at either bound it is `STATUS_FILE_NOT_AVAILABLE`. A moved `DelayFrozen` is not held: the share's trees end | invariant | RFC 22 §6.3, §16.5 | T9.5 |
| R33 | A transient capacity refusal, a store stall (`DelayCommit`), `DelayJournal`, `DelayConflict` and `ErrUnavailable` are held up to `pending_timeout`; only there they are `STATUS_DISK_FULL` for capacity, `STATUS_FILE_NOT_AVAILABLE` for `DelayConflict` and `STATUS_IO_DEVICE_ERROR` for the others. A `READ` whose verified bytes reach `MinimumCount` is answered at once, short. The row is chosen from the cause, never from the operation | invariant | RFC 22 §16.5 | T9.5 |
| R34 | A permanent cause, a logical quota and `DelayResources` are answered at once; a waiting lock's `ErrBlocked` has no deadline; `DelayResources` is `STATUS_INSUFFICIENT_RESOURCES`, any quota or other permanent cause `STATUS_DISK_FULL` | invariant | RFC 22 §16.5 | T9.5 |
| R35 | A request whose hold the hold pool refuses is `STATUS_INSUFFICIENT_RESOURCES` | invariant | RFC 22 §16.5, RFC 24 §4.3 | T9.5 |
| R36 | Before the last member of a chain only a `CREATE` held on a break goes pending; a member still in the service at the interim timer always does; any other held error there is `STATUS_INTERNAL_ERROR`, never a hold row's cap status | invariant | RFC 22 §16.5 | T9.5 |
| R37 | Every call of a held request carries `vfs.WithHold` with the remaining hold, and the clone-wait row is what `core` passes it | invariant | RFC 20 §4.6, RFC 17 §5.9 | T9.5 |
| R38 | Every `Hold` reads the live settings when the hold starts or re-runs, not a copy from start-up | invariant | RFC 20 §3.6, RFC 13 Appendix B | T9.5 |
| R39 | A `WRITE` through an open under a break is a flush, so a drain lets it run | invariant | RFC 22 §16.5 | T9.5 |
| R40 | A held request's credits are granted in its interim response, and its final response grants none, save the ceiling and floor cases | invariant | RFC 22 §3.3, §17 | T9.6 |

## 4. Decisions

* **decision: the lease, oplock and break structures are generated like every other wire structure** (`wire`'s tagged structs), not written by hand. Overturned if a form cannot be tagged.
* **decision: one `smbCallbacks` value for the adapter**, finding sessions through the registry by what each callback names. A break goes to the session the service named and to no other; when it names none, to one session signed in as an opener, or to none.
* **decision: `OpenRequest.Conn` is added to `pkg/vfs`** and passed to open state, which already has it (RFC 17 §3.0).
* **decision: `NoRecall` and `ErrInvalid` of an acknowledgement are answered by the `OPLOCK_BREAK` handler**, as RFC 22 §16.5 says.
* **ponytail: a held request is re-run on a backoff** (10 ms doubling to 1 s), as `core` does, until the service signals the end of a cause.
* **decision: a break's order before its cause's reply is kept only for breaks that need an acknowledgement**, which is the case where the request is held. The other case is §9, point 1.

## 5. Target tree

```text
internal/adapter/smb/wire/       T9.1  lease and oplock break notification and acknowledgement structs
internal/adapter/smb/ops/        T9.2  CREATE caching fields; T9.4 OPLOCK_BREAK; T9.5 the Hold of each row
internal/adapter/smb/callbacks.go T9.3  RecallGrant and Revoked
pkg/vfs/                         T9.2  OpenRequest.Conn, passed to open state
internal/adapter/smb/            T9.5, T9.6 tests over memory.New and loopback
```

## 6. Subtasks

### T9.1 Break and acknowledgement structures

**Subtask T9.1 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** S2.
- **Covers:** R15, R23.
- **Deliverables:** the tagged structs of the lease break and oplock break notifications and of the lease and oplock acknowledgements and their responses, in `wire`, with the break flags and states.
- **Acceptance criteria:**
  - The two forms of one command code are told apart by their structure size.
  - A lease break carries its current and new state, the epoch and the acknowledgement-required flag; an oplock break carries the level and the `FileId`.
- **Tests:** vectors from MS-SMB2 layouts (catches a field at the wrong offset); fuzz of the acknowledgement decoder (catches a panic on a short message).
- **Rules:** 1, 2, 10, 11.

### T9.2 Caching requests on `CREATE`

**Subtask T9.2 estimate: 3.5 man-days.**

- **Track:** A. **Depends on:** T9.1, E5, E7; the directory row also T2.5.
- **Covers:** R1 to R10, R22.
- **Deliverables:** the lease context and the oplock level read into `OpenRequest.Want`, `Lease`, `Parent` and `Epoch`; `GrantBelongsToOpen` from `SMBCaps`; `OpenRequest.Conn` added to `pkg/vfs` and passed down; `OpenResult.Grant` encoded in the response, a lease's with `SMB2_LEASE_FLAG_BREAK_IN_PROGRESS` while the grant carries a `Recall`; no grant for a guest, null or own-record session.
- **Acceptance criteria:**
  - Each lease state and oplock level maps to its grant kind and back.
  - A second user on the connection of the holder's session joins the lease; a user of another connection gets no grant.
  - A null or guest session, and a session of an all-zero `ClientGuid`, get no grant and no lease context.
  - A lease key bound to another file of the same opener is `STATUS_INVALID_PARAMETER`.
  - A lease asked on a directory opens with none.
  - A `CREATE` under the key of a lease with a break in flight is answered the lease's current state with `SMB2_LEASE_FLAG_BREAK_IN_PROGRESS`, not the wider caching it asks (MS-SMB2 3.3.5.9.8, 3.3.5.9.11).
  - A later `CREATE` under a v2 lease's key that is granted more caching is answered the wider state with the epoch raised by one (RFC 14 §2.4, MS-SMB2 3.3.5.9.11).
- **Tests:** translation vectors of §16.4 (catches a state mapped to the wrong kind); over `memory.New`, the §18 rows for the zero `ClientGuid`, the lease join and the grant budget's lease context; a key bound to another file, a directory, and a v1 against a v2 lease (catches a grant offered to a record that may not hold one); a `CREATE` during a break and an upgrade (catches the asked state, or the request's epoch, encoded instead of the grant's).
- **Rules:** 1, 8, 10, 11, 12.

### T9.3 `RecallGrant` and `Revoked`

**Subtask T9.3 estimate: 4 man-days.**

- **Track:** A. **Depends on:** T9.1, E5, E6, T7.2; the order test also T9.2 and S4b, the header test also S4b.
- **Covers:** R11 to R16, R21.
- **Deliverables:** `RecallGrant` sending on the named session or one signed in as an opener, the lease and the oplock form, in the clear, with the acknowledgement rule and the order before the cause's reply; `Revoked` by reason, ending a moved or removed share's trees, each dropped from the `FileId` table with its opens (T7.2), and closing a moved continuously available share's connections.
- **Acceptance criteria:**
  - A break reaches exactly the session named, and one opener session when the session is zero; a gone session is an error.
  - The callback returns within its context's deadline on a connection that does not drain.
  - A break needing an acknowledgement is on the wire before the reply of the request that caused it.
  - A lease break's header carries session ID 0 and an oplock break's the open's session ID; both carry tree ID 0 (MS-SMB2 3.3.4.6, 3.3.4.7). Neither is signed or encrypted, on an encrypting session too.
  - `RevokedShare` does what R21 says, and gives back the cost of each tree it ends (RFC 24 §4.5); `RevokedLeaseExpired`, `RevokedByAdmin`, `RevokedGrant` and `RevokedShardState` each leave no pending request on the state they end.
  - A v2 lease's break carries the raised epoch; a v1 lease's carries zero.
- **Tests:** over loopback with a silent client and a full writer (catches a callback blocked past its deadline); each revoke reason (catches a tree left open or a connection kept on a moved continuously available share, or closed for a removed one); order test with a write or handle lease (catches a reply ahead of its break); each form's header against MS-SMB2's layouts, on a signed and on an encrypting session (catches a lease break sent under the session's ID, an oplock break sent under 0, or a break signed or encrypted, which costs the client its connection).
- **Rules:** 1, 3, 4, 9, 10, 11.

### T9.4 `OPLOCK_BREAK` acknowledgements

**Subtask T9.4 estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T9.1, T9.3.
- **Covers:** R23 to R27.
- **Deliverables:** the handler calling `vfs.Service`'s `AckRecall` with the `Call` of the session the break was sent to, the status of each refusal for a lease and for an oplock, and its drain and expired-session roles.
- **Acceptance criteria:**
  - A good acknowledgement ends the break, and the conflicting call, made again, succeeds.
  - An acknowledgement carried by another session of the break's connection is made as the break's session and ends the break; one on another connection from a principal that is no opener is `STATUS_FILE_CLOSED` and the break stays in flight.
  - Each of no break in flight and wrong level answers the status of its form, and the grant ends as R26 says.
  - The acknowledgement is accepted while draining and on an expired session.
- **Tests:** over `memory.New` (catches a lease status answered to an oplock and the reverse); two users on one connection (catches the acknowledgement made as the wrong session); drain and expiry rows (catches an acknowledgement refused).
- **Rules:** 1, 2, 8, 10.

### T9.5 Holds by cause

**Subtask T9.5 estimate: 4 man-days.**

- **Track:** A. **Depends on:** E3, T9.3.
- **Covers:** R28 to R39.
- **Deliverables:** the `Hold` of every held row of §16.5 in the error table, as closures over the live `settings.SMB`, the clone-wait row passed as `WithHold`, the flush role of a `WRITE` under a break, the rows of each delay cause, and `core`'s `adapter_pending_requests` with its limit, which RFC 20 §10.1 has due with the first SMB command that is held or parks, unless an earlier one brought them.
- **Acceptance criteria:**
  - Each cause is held to its bound and then answered the status of the table, on an injected clock.
  - Changing `pending_timeout` or `recall_timeout` while serving changes the next hold.
  - A hold the pool refuses is `STATUS_INSUFFICIENT_RESOURCES`.
  - No goroutine waits for a client while a request is held.
  - `CANCEL` ends a hold with `STATUS_CANCELLED`; one that arrives during a re-run lets it finish.
  - Before a chain's last member only a `CREATE` held on a break pends.
  - Every call of a held request carries the remaining hold.
  - A `WRITE` through an open under a break runs while draining, and any other `WRITE` is refused.
- **Tests:** the §18 rows for delay causes, freeze, grace, full journal and remote outage on `memory.New` with an injected clock (catches a wrong bound or status); settings reload (catches a value copied at start); a `CANCEL` during a re-run (catches a finished call thrown away); a chain held before its last member (catches a member pending that may not); the hold seen by the service on each re-run (catches a stale bound); a drain with a `WRITE` under a break and another without (catches the wrong one refused).
- **Left out:** the composed node's halves of the full-journal, freeze, grace and delay-cause rows (T16.1), a moved share's lock and notify (T11.5), copychunk from an incomplete source (T13.5), and the remote outage on the composed node (parked).
- **Rules:** 1, 3, 4, 8, 10.

### T9.6 Lease and break rows over loopback

**Subtask T9.6 estimate: 3.5 man-days.**

- **Track:** A. **Depends on:** T9.2, T9.4, T9.5, E6; S4b for the rows that hold a lease or oplock.
- **Covers:** R17 to R19, R40.
- **Deliverables:** the §18 rows: a holder that never acknowledges, handle caching broken before a sharing violation, for SMB openers (the NFS halves are T16.6's), credits under a hold, the multi-session host through a freeze, and a related `CREATE`, `QUERY_INFO` and `CLOSE` under a break.
- **Acceptance criteria:**
  - A waiting `CREATE` completes after the 35 s break deadline and before `recall_timeout`; the holder's lease is then none, its next write through the same open succeeds, and only its disconnected durable opens that are not persistent close.
  - A good acknowledgement completes the held request.
  - A second opener is not refused until the holder's handle caching is broken.
  - Every interim grants the request's credits and its final response grants none, except a call still in the service past the pending ceiling, or past its floor with the hold pool full: its interim grants only what keeps the client's balance at one, and its final response grants the rest.
  - With 40 sessions on one connection writing through a 20 s freeze and a 30 s store stall, every held write succeeds and none is `STATUS_INSUFFICIENT_RESOURCES` (RFC 22 §18).
  - In a related `CREATE`, `QUERY_INFO` and `CLOSE` under a break, only the `CREATE` pends, and the members after it run on its `FileId` once the break ends (RFC 22 §16.5, RFC 20 §4.7).
- **Tests:** the rows above over loopback (each catches the failure §18 names).
- **Left out:** the 90 s fence and the grant budget on the composed node, and the composed node's halves of credits under a hold and the multi-session host, all T16.1's.
- **Rules:** 1, 4, 7, 10.

## 7. Order of work

```mermaid
flowchart LR
  s2(["S2 foundations"]) --> t91["T9.1 structs"]
  t91 --> t92["T9.2 CREATE caching"]
  t91 --> t93["T9.3 callbacks"]
  t93 --> t94["T9.4 acknowledgements"]
  t93 --> t95["T9.5 holds"]
  t92 --> t96["T9.6 loopback rows"]
  t94 --> t96
  t95 --> t96
  s4b(["S4b signed session"]) --> t96
  s4b -. "order and header tests" .-> t93
  t92 -. "order test" .-> t93
  classDef sync stroke:#888,stroke-width:2px
  class s2,s4b sync
```

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| Pull request | Subtasks | Man-days | Deliverable |
| --- | --- | --- | --- |
| Caching grants | T9.1, T9.2 | 5 | a client gets the grant open state gives |
| Breaks | T9.3, T9.4 | 5.5 | a break is delivered and acknowledged |
| Holds and rows | T9.5, T9.6 | 7.5 | requests pend by cause, with the loopback rows |

## 9. Open points

1. **A break before its cause's reply, when the break needs no acknowledgement.** MS-SMB2 3.3.4.7 sets no order for it, and a break queued once the reply is being written lands behind it (RFC 20 §6.2). `RecallGrant` names no causing request, so the adapter passes `Send`'s `before` as 0 and the order is promised only for a break that needs an acknowledgement. RFC 20 §6.2 states the order for any callback that answering a request causes, so this epic does not promise it for a break needing no acknowledgement until RFC 17 §3.2 or RFC 14 §11.1 settles it. The cost of a late read break is a brief stale read from the client's cache. If a client or `smbtorture` shows the need, a same-node break delivered before the call returns is the change to raise, in RFC 14 §11.1. This is the plan's gap 4, which the plan gives to T9.3.
2. **Where the SMB series are recorded.** RFC 22 §19 names them and no section says who records them, so this epic records none.
3. **A `CREATE` under a lease's key while its break is in flight.** Settled by T9.2 as MS-SMB2 3.3.5.9.8 and 3.3.5.9.11 have it: it is answered the lease as it stands, with `SMB2_LEASE_FLAG_BREAK_IN_PROGRESS`, and the lease is not widened (RFC 22 §16.4, RFC 14 §2.4).
4. **A break that overtakes the `CREATE` reply that granted its lease.** Another client's request may break a grant before the reply that names it is queued. A client ignores a break of a lease it does not know (MS-SMB2 3.2.5.19.2), so it keeps caching what it lost until the 35 s deadline. T9.2 sends no break of a lease to a session that has no `FileId` for an open under it, as T9.3 does for an oplock, and the service asks again (RFC 22 §6.3). What is left is the moment between the `FileId` and its reply's place in the connection's queue. If a client is seen to lose a break there, have the pipeline queue a notification behind the replies being written.
