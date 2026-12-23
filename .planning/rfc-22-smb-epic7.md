# Epic 7: SMB adapter v2 opens and the data path

**Sources:** RFC 22 [§6.1](../docs/internals/rfcs/rfc-22-smb.md#6.1%20Opening%20a%20file),
§9.4, §3.3's transfer sizes, §9.3's allocation size, §17's rows this epic owns, §12.1's stream paths at `CREATE`, §16.3's
rights and open by ID, §16.4's open rows and
`Adapter` bytes, §16.5's read-only narrowing paragraph, Appendix D's decoding, and Appendix G's
`CREATE`, `CLOSE`, `READ`, `WRITE` and `FLUSH`;
[RFC 17 §3.4](../docs/internals/rfcs/rfc-17-vfs.md#3.4%20IDs%20and%20their%20encodings)'s `FileId`
codec, §3.1's create arguments and §5.2's short read; [RFC 14 §5.3](../docs/internals/rfcs/rfc-14-open-state.md)'s revoked open;
[RFC 19 §2.4, §3.2 and §3.4](../docs/internals/rfcs/rfc-19-authorization.md); and
RFC 20 §2.2's wire IDs and
[RFC 20 §5.3 and §6.10](../docs/internals/rfcs/rfc-20-adapters.md#5.3%20No%20copies%20on%20the%20data%20path);
and MS-SMB2 2.2.13 and 3.3.5.
The epic is [E7 of the SMB plan](rfc-22-smb-plan.md#epic-7---opens-and-the-data-path).

**Track:** C.

**Epic 7 estimate: 9 subtasks, 25 man-days.**

The SMB plan sizes the epic at 8 subtasks and 21 man-days. T7.2 is split into the table (T7.2)
and the ways a request reaches it (T7.2b), and the response contexts, the data-path gates and
the initial extended attributes add the rest.

**Depends on:** synchronisation point S2 (E2 except T2.4 and T2.5); S2b and T2.5 for the stream
and directory rows. E1's state types and open table, and E3's error table, are used where they
have landed.

**Blocks:** E8; partly E6, E9, E11, E12 and E13.

## 1. Goal

An SMB client can open a file, read and write it, flush it and close it, on the v2 core. A
`CREATE` is one `Open` call that carries every option and context of Appendix D that is not a
lease's or a durable handle's. The `FileId` it returns names the open on every later request, its
persistent half readable by any node. `READ` and `WRITE` copy no payload, and a write the client
asked to be stable is on stable storage when its reply leaves.

### 1.1 In scope

- The wire structs of `CREATE` and `CLOSE`, every create context of Appendix D decoded or
  answered, the response contexts, and the create options as constants of `smb/wire`.
- The open table: both halves of the `FileId`, the current open of a related chain, and the
  answer for a `FileId` of another tree or of a revoked open.
- Path resolution for `CREATE` and for rename targets, and the one parser of a stream suffix.
- Access, share access and create-option translation in `internal/adapter/translate`.
- The `CREATE`, `CLOSE`, `READ`, `WRITE` and `FLUSH` rows, and their dispatch to a file or to a
  pipe on `IPC$`.
- The versioned, empty SMB `Adapter` bytes.

### 1.2 Out of scope

- Lease and oplock requests (`RqLs`) and their breaks: E9.
- Durable, persistent and replay contexts, and app instance takeover: E10.
- The security descriptor of `SecD` and its translation: E12. This epic decodes the context's
  bytes.
- `QUERY_INFO`, `SET_INFO`, directory listing, rename, link, the name mapping, named stream
  listing and reparse points, `STATUS_STOPPED_ON_SYMLINK` on `CREATE` included: E8.
- Pipe endpoints and the RPC interfaces: E6.
- Byte-range locks and change notification: E11.
- The snapshot views behind `TWrp`: E13's T13.4, parked.
- The status of each `vfs` error and the hold of a held request: E3's T3.7 and T3.8, and the held
  rows' `Hold` of E9's T9.5.

### 1.3 Names used here

- **E1, E2, E3:** the SMB plan's foundations, test foundations and negotiation epics.
- **E5:** sessions and tree connects.
- **E6:** named pipes and RPC.
- **E7:** opens and the data path, the epic of this document.
- **E8:** file information, directories and names.
- **E9:** oplocks and leases.
- **E10:** durable and persistent handles, and replay.
- **E11:** byte-range locks and change notification.
- **E12:** security descriptors.
- **E13:** control codes and Previous Versions.
- **E16:** interoperability and performance.
- **S2:** the SMB test foundations run in CI.
- **S2b:** the service's stream and directory additions of E2's T2.4 and T2.5 have merged.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
|------|----------|-----|
| rule 1, Independent unit tests, under `-race` | all | handlers run on `vfstest/memory`, with `vfstest.Faults` for failures |
| rule 2, Fuzz tests where relevant | T7.1, T7.3, T7.4, T7.6, T7.8 | create contexts, path and stream parsing, access masks and `Adapter` bytes |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T7.5, T7.6, T7.7 | the pipeline's per-request metrics and traces; no second set in handlers |
| rule 4, Leaks, allocations and profiles | T7.2, T7.6 | 0-allocation gates on `READ` and `WRITE` decode and encode; lock profiles of the `FileId` table; no goroutine of this epic |
| rule 5, Known failures shrink | T7.5, T7.6, T7.7 | remove the entries these rows turn green |
| rule 6, v2 ignores v1 | all | behaviour from RFC 22 and MS-SMB2 |
| rule 7, Real dependencies for properties of those dependencies | T7.6, T7.7 | the journal's and the store's part of stability, a crash beneath the service included, is tested on the composed node in E16; this epic tests the adapter's part |
| rule 8, Translate, never decide | T7.3, T7.4, T7.5 | rights, deny modes and refusals are the service's |
| rule 9, Code comment conventions | all | |
| rule 10, A test must be able to fail | all | |
| rule 11, A symbol is exported only if an interface uses it | all | |
| rule 12, Each subtask creates only what it declares | all | |
| rule 13, Nothing deferred is lost | T7.5 | named streams stay a row of the SMB plan's §6.5 ledger |

## 3. Requirements and invariants

### 3.1 `CREATE`

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A `CREATE` is one `Open`: disposition, desired access, share access as the deny mode, directory, name and options in one atomic step. | invariant | RFC 22 §6.1 | T7.5 |
| R2 | Each create option and context maps to one service concept, is accepted as a hint, is ignored or is refused, as Appendix D lists (pending #8787). | invariant | RFC 22 §6.1, Appendix D | T7.1, T7.5 |
| R3 | `FILE_OPEN_BY_FILE_ID` and `SVHDX_OPEN_DEVICE_CONTEXT` are answered `STATUS_NOT_SUPPORTED`. | invariant | RFC 22 §16.3, Appendix D | T7.5 |
| R4 | `GENERIC_READ`, `GENERIC_WRITE`, `GENERIC_EXECUTE` and `GENERIC_ALL` in `DesiredAccess` are mapped by the `CREATE` handler before `Open`, never by the codec. No generic bit reaches the service. | MUST | RFC 22 §6.1 | T7.4 |
| R5 | `MAXIMUM_ALLOWED` is passed as `vfs.MaximumAllowed` and resolved by the service, which refuses it when the granted set is empty or a right also named is outside it. | MUST | RFC 19 §3.4 | T7.4, T7.5 |
| R6 | The deny mode is the complement of `ShareAccess` over read, write and delete. | invariant | RFC 22 §16.4 | T7.4 |
| R7 | `FILE_OPEN_FOR_BACKUP_INTENT` sets `OpenRequest.Backup`; privilege applies only when the session's principal is privileged, to that open and every request through it, never to another handle or to `MaximalAccess`. | invariant | RFC 22 Appendix D, §17 | T7.4 |
| R8 | A read-only share grants a `MAXIMUM_ALLOWED` open, or one asking only read rights, of an existing file, with every other right stripped from the grant and from `MaximalAccess`. | invariant | RFC 22 §16.5, RFC 19 §3.2 | T7.5 |
| R9 | On a read-only share, a `CREATE` asking a right outside the read row, or a disposition that creates, overwrites or supersedes, is `ErrReadOnly`, answered `STATUS_MEDIA_WRITE_PROTECTED`. | invariant | RFC 22 §16.5 | T7.5 |
| R10 | The read-only attribute refuses `FILE_WRITE_DATA`, `FILE_APPEND_DATA`, overwrite and supersede of a file with `STATUS_ACCESS_DENIED`, and delete on close of a file or directory with `STATUS_CANNOT_DELETE`; `MaximalAccess` omits both write rights. | invariant | RFC 22 §16.3 | T7.5 |
| R11 | `DELETE` asked at open is granted when the file's rights grant it or the parent grants delete child, and `FILE_READ_ATTRIBUTES` when the file grants it or the directory grants listing, so the handler passes the directory and the name. | MUST | RFC 22 §6.1 | T7.3, T7.5 |
| R12 | The reply carries the service's `MaximalAccess` for `MxAc`, and for `QFid` the file's 64-bit `Number` and the share's volume serial, derived from the `ShareID`. The adapter computes no access and no file number. | invariant | RFC 22 §6.1, §9.1, Appendix D, MS-SMB2 2.2.14.2.9 | T7.5 |
| R13 | A path is split into stream and type at its colons: `name:stream` and `name:stream:$DATA` name a stream, `name::$DATA` and `name` the file; any other type is `STATUS_OBJECT_NAME_INVALID`; `$DATA` is matched without case. The split is at the wire's `:`, before private-use characters are mapped back; a component ending in `:`, and a stream or type on an inner component, are refused (pending #8787). | invariant | RFC 22 §12.1 | T7.3 |
| R14 | `FILE_DELETE_ON_CLOSE` on a stream `CREATE` that asks `DELETE` is `STATUS_NOT_SUPPORTED`, decided from the request before any open state changes. | invariant | RFC 22 §12.1 | T7.5 |
| R15 | A missing last component is `STATUS_OBJECT_NAME_NOT_FOUND` and a missing earlier one `STATUS_OBJECT_PATH_NOT_FOUND`. | invariant | RFC 22 §16.5 | T7.3 |
| R16 | An allocation size above the end of file succeeds, reserves nothing and changes neither the end of file nor the reported allocation; an `AlSi` never truncates (pending #8787). | invariant | RFC 22 §9.3 | T7.5 |
| R33 | `ExtA` is `CreateArgs.Xattrs`: set on a file the `Open` creates, in its transaction, with no right asked on the new file. A refused name, value or count creates nothing, and an existing file keeps its attributes. `FILE_NO_EA_KNOWLEDGE` beside `ExtA` is `STATUS_ACCESS_DENIED` (pending #8787). | invariant | RFC 17 §3.1, RFC 22 Appendix D | T7.5 |
| R34 | An unknown create context is ignored. `DHnQ` beside `DHnC` is ignored; `DH2Q` beside `DHnQ`, `DHnC` or `DH2C`, `DH2C` beside `DHnQ` or `DHnC`, and a listed context carried twice are `STATUS_INVALID_PARAMETER` (pending #8787). | invariant | RFC 22 Appendix D, §16 | T7.1, T7.5 |

### 3.2 `FileId` and the open table

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R17 | The persistent half is derived from the open's `OpenID`, unique across the installation, and names the open's shard. Every `CREATE` states `SMBCaps`, so every SMB open has one. | MUST | RFC 22 §6.1, §17, RFC 17 §3.4 | T7.2 |
| R18 | The volatile half names an entry of the gateway node's table, is never all ones, is never reissued in its session and is invalid on any other node. Outside a reconnect (E10), a persistent half other than that entry's, or a volatile half naming no entry, is `STATUS_FILE_CLOSED` (pending #8787). | invariant | RFC 22 §6.1 | T7.2 |
| R19 | An ID encoding held in a table is reversible from that table, or refused. | MUST | RFC 20 §2.2 | T7.2 |
| R20 | A volatile half is never reissued while a held request names it. | invariant | RFC 20 §2.2 | T7.2 |
| R21 | A request acts only on an open of its own tree; another tree's `FileId` is `STATUS_FILE_CLOSED`. The source of a copy or clone is the one exception. | invariant | SMB plan T7.2 | T7.2, T7.2b |
| R22 | A `FileId` whose open was revoked is answered `STATUS_FILE_CLOSED`, then freed with `FreeState`. | invariant | RFC 22 §16.5, RFC 14 §5.3 | T7.2b |

### 3.3 The data path

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R23 | A `WRITE` is unstable unless it carries `SMB2_WRITEFLAG_WRITE_THROUGH`, the open has `FILE_WRITE_THROUGH`, or the open or share is persistent or continuously available. | invariant | RFC 22 §9.4 | T7.6 |
| R24 | A stable write and a `FLUSH` are answered once the journal has synced every covered byte, the existence commit of every pending overwrite of committed content has committed and, where the range covers committed content, a recorded sync mark covers the sync. An append or hole fill waits for no existence commit. | MUST | RFC 22 §9.4 | T7.6, T7.7 |
| R25 | A `FLUSH` through an open whose loss sequence is behind the file's is `STATUS_UNEXPECTED_IO_ERROR`, once per open, except as RFC 8 §5.1 says for a device re-initialisation. | invariant | RFC 22 §9.4, §16.5 | T7.7 |
| R26 | A read that reaches `MinimumCount` is answered with the bytes read; one below it on `ErrUnavailable` is held (the hold is E9's T9.5), never answered short, and past the pending timeout is `STATUS_UNEXPECTED_IO_ERROR`. | invariant | RFC 22 §9.4, §16.5 | T7.6 |
| R27 | A reply is never padded with zeros for bytes that were not read. | invariant | RFC 17 §5.2 | T7.6 |
| R28 | `READ` and `WRITE` payloads are not copied by the adapter: the data is a slice of the receive buffer or the buffer the service filled, sent in one gathered write. | invariant | RFC 20 §5.3 | T7.6 |
| R29 | A `WRITE`'s buffer is kept until the request has its final answer and every borrower has released it. | invariant | RFC 20 §5.3 | T7.6 |
| R30 | SMB `READ` and `WRITE` decode and encode allocate nothing. | bound | RFC 20 §6.10 | T7.6 |
| R31 | `MaxReadSize`, `MaxWriteSize` and `MaxTransactSize` are 8 MiB; a `READ` or `WRITE` asking more is `STATUS_INVALID_PARAMETER`. | bound | RFC 22 §3.3, MS-SMB2 3.3.5.12, 3.3.5.13 | T7.6 |
| R36 | A `READ` that succeeds with fewer bytes than its `MinimumCount`, at the end of file included, is `STATUS_END_OF_FILE`. | MUST | MS-SMB2 3.3.5.12 | T7.6 |
| R32 | The `Adapter` bytes start with an adapter-defined version, so a node of another version refuses what it cannot read. | invariant | RFC 22 §16.4 | T7.8 |
| R35 | The adapter keeps no durable state but the opaque `Adapter` bytes of another RFC's records, reached through the service. | invariant | RFC 22 §17 | T7.8 |

## 4. Decisions this epic takes

- **D1, one table per session, keyed by the volatile half.** The entry holds the persistent half,
  the tree, the `OpenRef` and write-through. Lookup compares both halves and the tree. Marker:
  `decision:` at the table. Prior art: MS-SMB2's `Session.OpenTable`.
- **D2, a volatile half is not reused in a session.** It comes from a counter of the session, never
  0 and never all ones, so a stale `FileId` names nothing. Marker: `decision:` at `Add`. Prior
  art: RFC 22 §6.1 (pending #8787).
- **D3, only a disconnected tree's refused `Add` closes the open.** RFC 20 §4.3 allows one call
  that changes state, and the `Open` is it. A `CREATE` whose tree was disconnected while the `Open`
  ran calls `Close` on the open it made, under a context that the connection's close does not cancel
  and that ends 30 s after it starts, or at a drain's deadline (pending [#8782](https://github.com/cubbit/dittofs/pull/8782)).
  Any other refused `Add` makes no second call: the open ends with its session, or at its timeout
  if it is kept. Marker: `decision:` at the `CREATE` handler. Prior art: the SMB plan's handler.
- **D4, one path parser.** `CREATE` and rename targets share one function that splits components,
  stream and type, then each component is looked up from the tree's root. Marker: `decision:` at
  the parser. Prior art: RFC 22 §12.1.
- **D5, dispatch by the open, not by the tree's kind.** A `READ` or `WRITE` resolves its `FileId`
  first; an entry holding a pipe endpoint goes to E6's endpoint, the others to the service.
  Marker: `decision:` at the row. Prior art: the SMB plan's T7.5 and T6.3.

## 5. Target tree

```text
internal/adapter/smb/
  wire/
    create.go        CREATE and its contexts, CLOSE            [T7.1]
    data.go          READ, WRITE, FLUSH                        [T7.6]
    adapter.go       the versioned, empty Adapter bytes        [T7.8]
  protocol/
    files.go         FileIDs: Add, Get, Remove, a tree's opens [T7.2]
  ops/
    fileid.go        current open, revoked answer, FreeState   [T7.2b]
    path.go          components and the stream suffix          [T7.3]
    create.go        CREATE                                    [T7.5]
    data.go          READ and WRITE rows                       [T7.6]
    flush.go         FLUSH and CLOSE rows                      [T7.7]
    table.go         the rows added to the command table       [T7.5 to T7.7]
internal/adapter/translate/
  access.go          generic rights, share access, options     [T7.4]
pkg/vfs, internal/vfs  CreateArgs.Xattrs and its apply          [T7.5]
```

## 6. Subtasks

### T7.1 `CREATE` and `CLOSE` wire structs

**Subtask T7.1 estimate: 4 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R2, R34.
- **Deliverables:**
  - Tagged structs for the `CREATE` and `CLOSE` requests and responses, in the generated codec.
  - A decoder of the context chain for every tag of Appendix D, each context's data refused unless
    its struct takes every byte.
  - The response contexts (`MxAc`, `QFid`, the lease and durable replies' layouts) encoded.
  - The create options as constants of `smb/wire`, `FileWriteThrough` included.
- **Acceptance criteria:**
  - Every request context of Appendix D decodes to a typed value; an unknown tag is kept as bytes
    and ignored (RFC 22 §16).
  - A chain whose next offset leaves the buffer, or does not advance, is refused.
- **Tests:**
  - Golden vectors for each context, encoded and decoded: catches a wrong offset or padding.
  - Golden vectors of the `CREATE` and `CLOSE` requests and responses, and fuzz of the decoder of
    each request: catches a field at the wrong offset.
  - Fuzz of the context chain, asserting that every length stays inside the buffer and that a
    decoded chain re-encodes to the same value: catches an out-of-bounds read and a loop.
- **Rules:** rule 2; rule 11.

### T7.2 The open table and the two halves of the `FileId`

**Subtask T7.2 estimate: 3 man-days.**

- **Track:** C. **Depends on:** S2; E1's `protocol.FileIDs`.
- **Covers:** R17, R18, R19, R20, R21.
- **Deliverables:**
  - The bodies of `protocol.FileIDs`' `Add`, `Get(tree, id)`, `GetAcrossTrees(id)`, only for the
    source of a copy or clone, and `Remove`, and a method listing a tree's opens for
    `TREE_DISCONNECT` (the signatures of
    [#8777](https://github.com/cubbit/dittofs/pull/8777), which merges first).
  - The persistent half from `vfs.EncodeFileID`, whose refusal `Add` returns; 0 for a pipe.
  - `Add` refusing an open of a tree disconnected meanwhile, checked under the table's lock
    (pending [#8777](https://github.com/cubbit/dittofs/pull/8777)).
- **Acceptance criteria:**
  - `vfs.DecodeFileID` of an issued persistent half names the open's shard and `OpenID`.
  - A `FileId` with one half changed, or of another tree or session, names nothing.
  - No volatile half is issued twice in a session, under concurrent `Add` and `Remove`.
- **Tests:**
  - Table of wrong `FileId`s against a filled table: catches a lookup that compares one half.
  - Concurrent `Add`, `Get` and `Remove` under `-race`: catches an unlocked map.
  - `Add` against a disconnected tree: catches an open left behind by a disconnect.
- **Rules:** rule 1; rule 4; rule 11. The change reports its mutex and block profiles.

### T7.2b Current open and revoked opens

**Subtask T7.2b estimate: 2 man-days.**

- **Track:** C. **Depends on:** T7.2; E3's T3.8.
- **Covers:** R21, R22.
- **Deliverables:**
  - One function that turns a request's `FileId` into an open: the all-ones `FileId` of a related
    member takes the chain's current open, which is checked against the member's tree.
  - A removal inside the chain clears the chain's current open.
  - For `ErrState` (`Revoked`): the reply `STATUS_FILE_CLOSED`, the entry removed, then
    `FreeState` in the handler (the SMB plan's amendment A2), in the same request and under its
    drain role, with no separate pass at drain.
- **Acceptance criteria:**
  - A related member after a failed `CREATE`, or after its own chain's `CLOSE`, is refused.
  - A revoked open answers `STATUS_FILE_CLOSED` once and its state is freed; a later request with
    the same `FileId` finds no entry and calls nothing.
- **Tests:**
  - A table over the resolution function, with the chain's current open set, cleared by a removal
    and of another tree: catches a current open that outlives its close.
  - An open revoked through `memory.New`: a service call with its `OpenRef` answers `ErrState`,
    that error goes to the revoked-open reply, and the same `FileId` is resolved again, with a
    wrapper recording `FreeState`: catches a missing `FreeState` or a second one.
- **Rules:** rule 1; rule 10.

### T7.3 Path resolution

**Subtask T7.3 estimate: 2 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R11, R13, R15.
- **Deliverables:**
  - One parser of a `CREATE` or rename target: components, stream name and type.
  - Resolution by `Lookup` from the tree's root, returning the last directory and name, and which
    component was missing.
- **Acceptance criteria:**
  - The service receives the directory and the last name, never a path.
  - A missing earlier component and a missing last one are told apart.
  - `name:`, `name:stream:` and a colon before a `\` are refused `STATUS_OBJECT_NAME_INVALID`
    (pending #8787).
- **Tests:**
  - A table of §12.1's forms: catches a type accepted or a case-sensitive `$DATA`.
  - A missing middle component and a missing last one: catches the two statuses swapped.
  - Fuzz of the parser, asserting that no component holds `\` or `:`: catches a split that leaks
    a separator into a name.
- **Rules:** rule 2; rule 8.

### T7.4 Access, share access and option translation

**Subtask T7.4 estimate: 2 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R4, R5, R6, R7.
- **Deliverables:**
  - In `internal/adapter/translate`, next to `AccessRights`: the file generic mapping,
    `ShareAccess` to the deny mode, the disposition, and the create options to `OpenRequest`
    fields.
  - Each refusal of a translation is a named value that can be counted. Who records RFC 20
    §10.1's `adapter_translation_refused_total` waits for
    [the NFS plan's §6.1](rfc-21-nfs-plan.md), point 4.
- **Acceptance criteria:**
  - Each generic bit maps to its `FILE_GENERIC_*` or `FILE_ALL_ACCESS` set; an unknown access bit
    stays, for the service to refuse.
  - The mapping is total over every bit of the mask and of `ShareAccess`.
- **Tests:**
  - A table over every access bit and each of the eight `ShareAccess` values: catches a dropped
    bit and an inverted deny mode.
  - `FILE_OPEN_FOR_BACKUP_INTENT` set and clear: catches a `Backup` that is never set.
  - A property test that the mapped mask holds no generic bit and maps to itself: catches a
    second mapping changing a grant.
  - Fuzz of the mapping over any access and share mask, with the same property: catches a mask that
    panics or keeps a generic bit.
- **Rules:** rule 8; rule 2.

### T7.5 The `CREATE` row

**Subtask T7.5 estimate: 5 man-days.**

- **Track:** C. **Depends on:** T7.1, T7.2, T7.2b, T7.4, T7.3; T2.5 for its stream and
  directory rows.
- **Covers:** R1, R2, R3, R5, R8, R9, R10, R11, R12, R14, R16, R33, R34.
- **Deliverables:**
  - The `CREATE` handler: one `Open` with disposition, access, deny mode, directory, name,
    `CreateArgs` and the options of Appendix D, with `SMBCaps`.
  - The volume serial of a share, one pure function of the `ShareID` in
    `internal/adapter/translate`, which E8 reuses for its file-system classes.
  - `CreateArgs.Xattrs` in `pkg/vfs`, the `xattrs` of `Namespace.Create` applied in its
    transaction, and `ExtA` passed as them (pending #8787).
  - The refusals of R34's context pairs and repeats.
  - `TWrp` decoded into `OpenRequest.Snapshot`, so such an open fails closed while T13.4 is
    parked.
  - A stream name passed through T2.5's field. The store neither lists nor creates named streams
    yet, so the stream rows are deferred (the SMB plan's §6.5).
  - A `CREATE` on `IPC$` handed to E6's endpoint (T6.3). Until T6.3 merges it is answered
    `STATUS_NOT_SUPPORTED`.
  - A refused `Add` answered with its status: a disconnected tree's as
    `STATUS_NETWORK_NAME_DELETED`, its open closed as D3 says; any other with no second call.
- **Acceptance criteria:**
  - One mutating service call per `CREATE`, D3's `Close` for a disconnected tree excepted.
  - Contexts of a lease or durable handle are answered as a server that grants none, until E9 and
    E10 land.
- **Tests:**
  - RFC 22 §18's generic-rights row and delete-through-parent row on `memory.New`: catches a
    generic bit reaching the service and a `DELETE` lost with the directory.
  - An open asking only `FILE_READ_ATTRIBUTES`, with a wrapper recording the service's `Open`,
    whose request carries the directory and the name: catches a handler that passes them only for
    `DELETE`. Whether listing grants the right is the service's decision, which today grants it to
    every caller.
  - §18's read-only attribute row and the read-only share cases: catches a narrowing that grants
    a write.
  - A `TWrp` open: catches a snapshot open answered from the live file.
  - A create with `ExtA` holding one refused name: catches a file left behind without its
    attributes.
  - A create whose `ExtA` values together pass the share's value bound, and one with
    `FILE_NO_EA_KNOWLEDGE` beside `ExtA` (pending #8787): catches a long list reaching the store
    and an option ignored.
  - A create with a valid `ExtA` and an open of an existing file carrying one, each read back with
    the service: catches attributes dropped, and attributes written over an existing file.
  - A `CREATE` carrying `AAPL` and an unknown 16-byte tag, and one per refused pair of R34:
    catches a refused unknown context and a durable pair served.
  - A `CREATE` with `MxAc` and `QFid`, compared with the service's `OpenResult`: catches an
    access or a file number the adapter computes.
  - `QFid` of two files of one share and of one file of each of two shares: catches a volume
    serial that is not the share's.
  - Open by file ID, a shared virtual disk context, and a stream delete on close asking `DELETE`,
    each with a wrapper recording `Open`: catches a refusal made after the call.
  - An `AlSi` above and below the end of file: catches a truncation or a changed size.
  - A `CREATE` whose tree is disconnected during the `Open`: catches an open left without a
    `FileId`. One whose `Add` is refused for another cause, with a wrapper that answers `Open` with an
    `OpenID` past 40 bits and records `Close`: catches a second mutating call.
- **Rules:** rule 1; rule 5; rule 8; rule 13.

### T7.6 `READ` and `WRITE`

**Subtask T7.6 estimate: 4 man-days.**

- **Track:** C. **Depends on:** T7.1, T7.2b, T7.5; E3's T3.7.
- **Covers:** R23, R24, R26, R27, R28, R29, R30, R31, R36.
- **Deliverables:**
  - The `READ`, `WRITE` and `FLUSH` wire structs and the `READ` and `WRITE` rows, with dispatch to
    a pipe or a file.
  - `WRITE`'s data as a slice of the receive buffer; `READ`'s reply as a header plus the service's
    buffer, lent to the encoder with `(*Buf).Attach` and sent in one gathered write.
  - Stability from the request's flag or the open's write-through. Persistent and continuously
    available stability is the service's (RFC 17 V19).
- **Acceptance criteria:**
  - A read below `MinimumCount` that meets `ErrUnavailable` is answered with an error and no bytes;
    with `MinimumCount` 0 the bytes read are answered at once. Holding the request is E9's T9.5,
    which adds the table's `Hold`.
  - Decode and encode allocate nothing.
- **Tests:**
  - Golden vectors of `READ`, `WRITE` and `FLUSH` in the SMB codec's suite, and their fuzz:
    catches a field at the wrong offset.
  - A `WRITE` in the harness, without a socket, with a wrapper recording the service's `Write`,
    asserting that its data is a slice of the request bytes handed in: catches a copy made in the
    handler.
  - A `READ` row's `Encode` called directly, not through the harness's reply bytes, comparing the
    payload segment it appends with the buffer handed to the service's `Read`: catches a copy on
    the way out.
  - A `READ` at the end of file with a `MinimumCount` of 1, and one with a `MinimumCount` one above
    the bytes left, both `STATUS_END_OF_FILE`: catches a short read answered as success.
  - `testing.AllocsPerRun` on each codec, registered in the `unit/adapter-allocs` cell: catches a copy or an escape on the data path.
  - §18's remote-outage row on `memory.New` with `vfstest.Faults`: catches a short or zero-padded
    reply.
  - A `WRITE` whose `Write` a fault wrapper delays, with the buffer pool poisoned on release:
    catches a buffer reused before the final answer.
  - A `WRITE` with the write-through flag, one on a `FILE_WRITE_THROUGH` open and a plain one,
    with a wrapper recording the service's `Write`: catches a stability flag dropped.
  - A `READ` and a `WRITE` one byte over 8 MiB: catches a size limit not enforced.
- **Rules:** rule 2; rule 4; rule 5; rule 7.

### T7.7 `FLUSH` and `CLOSE`

**Subtask T7.7 estimate: 2 man-days.**

- **Track:** C. **Depends on:** T7.2b, T7.5, T7.6.
- **Covers:** R24, R25.
- **Deliverables:**
  - `FLUSH` as `Commit`.
  - `CLOSE` as `Close`, with the post-query attributes when the request asks for them, and the
    entry removed.
- **Acceptance criteria:**
  - A loss is reported to each open once; a second `FLUSH` on the same open succeeds.
  - A closed `FileId` names nothing.
- **Tests:**
  - §18's loss row with two opens of one file: catches a loss reported once per file, or twice on
    one open.
  - The adapter's half of §18's stability row on `memory.New`, a `FLUSH` with a wrapper recording
    `Commit`, and one whose `Commit` fails: catches a `FLUSH` answered without the commit, or
    answered as success over its error. The SMB plan gives this row to T7.6 and T16.2: T7.6 holds
    the `WRITE` flag, and the stalled store and a crash beneath the service need the composed node,
    which is E16's.
  - `CREATE`, `WRITE`, `CLOSE`, `READ` as one chain without a socket, each member passed through
    E1's router with the chain state of the one before and run by the harness: catches a related
    member served after its chain's close.
- **Rules:** rule 5; rule 7.

### T7.8 `Adapter` bytes

**Subtask T7.8 estimate: 1 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R32, R35.
- **Deliverables:**
  - The SMB `Adapter` codec: a version and nothing else, and its decoder.
- **Acceptance criteria:**
  - An unknown version is refused.
  - SMB's packages import no metadata store, which E2's import test holds.
- **Tests:**
  - A golden value and a fuzz of the decoder: catches a format change without a version change.
- **Rules:** rule 2.

## 7. Order of work

```mermaid
flowchart LR
  S2(["S2 test foundations in CI"])
  S2 --> T1["T7.1 wire structs"]
  S2 --> T2["T7.2 open table"]
  S2 --> T4["T7.4 translation"]
  S2 --> T5["T7.3 paths"]
  S2 --> T9["T7.8 Adapter bytes"]
  T2 --> T3["T7.2b current and revoked"]
  T1 --> T6["T7.5 CREATE"]
  T3 --> T6
  T4 --> T6
  T5 --> T6
  T6 --> T7["T7.6 READ and WRITE"]
  T6 --> T8["T7.7 FLUSH and CLOSE"]
  T7 --> T8
  classDef sync fill:none,stroke:#888,stroke-width:2px
  class S2 sync
```

The open table and the `CREATE` row come first in risk: every later epic resolves its `FileId`
through them.

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| PR | Subtasks | Man-days | After | Why together |
|----|----------|----------|-------|--------------|
| 1 | T7.1, T7.8 | 5 | S2 | the wire bytes with no service call |
| 2 | T7.2, T7.2b | 5 | S2 | the table and every way a request reaches it |
| 3 | T7.4, T7.3 | 4 | S2 | pure translation and parsing of a `CREATE` |
| 4 | T7.5 | 5 | PR 1, 2, 3 | the first row that opens a file |
| 5 | T7.6, T7.7 | 6 | PR 4 | the data path end to end |

## 9. Open points

- **O1 to O4, settled by [#8787](https://github.com/cubbit/dittofs/pull/8787), still open.** The
  way `ExtA` reaches the service, the answer for conflicting or repeated create contexts, the
  stream split, and the reuse of a volatile half (the SMB plan's gaps 28, 30 and 35). This
  document follows the text of that pull request.
  [#8794](https://github.com/cubbit/dittofs/pull/8794), also open, changes how the names in `ExtA`
  are matched; R33 is read again when it merges.
- **O5, a `CREATE` of a null or guest session.** RFC 22 §4.4 lets one open with no client, and open
  state refuses an unknown client
  ([#8776](https://github.com/cubbit/dittofs/issues/8776)). That has to close before T7.5's row
  for those sessions.
- **O6, the refusal of `EncodeFileID`.** RFC 17 §3.4 shows it returning no error, while the code
  refuses a reference it cannot encode. T7.2 follows the code, as #8787 writes it.
- **O7, the id `QFid` carries.** RFC 22 Appendix D says the `FileId` `FileIdInformation` reports,
  which is 128 bits, while MS-SMB2 2.2.14.2.9 gives `DiskFileId` 8 bytes. This document follows
  MS-SMB2: the `Number`, which §9.1 allows as a file id, and the volume serial. No RFC states how
  the serial is derived from the `ShareID`, so E8 takes T7.5's function.
