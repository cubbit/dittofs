# Epic 7: SMB adapter v2 opens and the data path

**Sources:** RFC 22 [§6.1](../docs/internals/rfcs/rfc-22-smb.md#6.1%20Opening%20a%20file),
§9.4, §3.3's transfer sizes, §6.4's reconnect refusal, §9.1's file ids, §9.3's allocation size,
§9.5's attributes at a create, §17's rows this
epic owns, §12.1's stream paths at `CREATE`, §16.3's
rights and open by ID, §16.4's open rows and
`Adapter` bytes, §16.5's read-only narrowing paragraph and gone-open rows, Appendix D's decoding,
and Appendix G's
`CREATE`, `CLOSE`, `READ`, `WRITE` and `FLUSH`;
[RFC 17 §3.4](../docs/internals/rfcs/rfc-17-vfs.md#3.4%20IDs%20and%20their%20encodings)'s `FileId`
codec, §3.1's create arguments, §5.2's short read and
§5.3's open fields; RFC 7 §2.7's attributes and
§3.2's refused names;
[RFC 19 §2.4, §3.2 and §3.4](../docs/internals/rfcs/rfc-19-authorization.md); and
RFC 20 §2.2's wire IDs, §4.3's `Close` calls, §4.7's joined record and
[RFC 20 §5.3, §5.5 and §6.10](../docs/internals/rfcs/rfc-20-adapters.md#5.3%20No%20copies%20on%20the%20data%20path);
MS-SMB2 2.2.13, 2.2.14 and 3.3.5; and MS-FSA 2.1.5.1, 2.1.5.3 and 2.1.5.4.
The epic is [E7 of the SMB plan](rfc-22-smb-plan.md#epic-7---opens-and-the-data-path).

**Track:** C.

**Epic 7 estimate: 11 subtasks, 29.5 man-days.**

The SMB plan sizes the epic at 8 subtasks and 21 man-days. Three of them are split: T7.2 into the
table (T7.2a) and the ways a request reaches it (T7.2b), T7.5 into the attributes a create sets, in
the service and the store (T7.5a), and the row (T7.5b), and T7.6 into the reply's lent bytes, in the
generator and `core` (T7.6a), and the rows (T7.6b). Those service and `core` changes, the response
contexts, the reply's attributes and times, the symlink and type-option rules of RFC 22 §6.1 and
§12.4, the golden files and the data-path gates add the rest.

T7.2a ([#9047](https://github.com/cubbit/dittofs/pull/9047)), T7.5a
([#9045](https://github.com/cubbit/dittofs/pull/9045)) and T7.6a
([#9052](https://github.com/cubbit/dittofs/pull/9052)) are merged, 6.5 man-days, so 23 are left.

**Depends on:** synchronisation point S2 (E2 except T2.4 and T2.5). S2b and E2's T2.5
([#8852](https://github.com/cubbit/dittofs/pull/8852)), for the directory rows, are merged. The
stream rows wait for the store's named streams, which no epic owns yet (the SMB plan's §6.5). E3's
T3.8, the error table, for the subtasks whose tests assert its statuses: T7.2b, T7.5b, T7.6b and
T7.7. The four `OpenRequest` fields of RFC 17 §5.3, merged: `DirectoryOnly`, `NonDirectory` and
`RefuseSymlink` ([#9071](https://github.com/cubbit/dittofs/pull/9071)) for T7.4 and T7.5b, and
`OverwriteMarkers` with the markers a create stores
([#9072](https://github.com/cubbit/dittofs/pull/9072)) for T7.5b. They are no
part of this estimate. E1's state types and open table are used where they have landed.

**Blocks:** E8; partly E6, E9, E11, E12 and E13.

## 1. Goal

An SMB client can open a file, read and write it, flush it and close it, on the v2 core. A
`CREATE` is one `Open` call that carries every option and context of Appendix D that is not a
lease's or a durable handle's. The `FileId` it returns names the open on every later request, its
persistent half readable by any node. `READ` and `WRITE` copy no payload, a `READ` inside a compound
excepted, and a write the client asked to be stable is on stable storage when its reply leaves.

### 1.1 In scope

- The command structs of `CREATE` and `CLOSE` in `smb/ops`, every create context of Appendix D
  decoded or answered, the response contexts, and the create options as constants of `smb/wire`.
- The open table: both halves of the `FileId`, the current open of a related chain, and the
  answer for a `FileId` of another tree or of an open that is gone.
- Path resolution for `CREATE` and for rename targets, and the one parser of a stream suffix.
- Access, share access and create-option translation in `internal/adapter/translate`, and a file's
  attributes, times and allocation size as the `CREATE` and `CLOSE` replies carry them.
- The `CREATE`, `CLOSE`, `READ`, `WRITE` and `FLUSH` rows, and their dispatch to a file or to a
  pipe on `IPC$`.
- The versioned, empty SMB `Adapter` bytes.

### 1.2 Out of scope

- Lease and oplock requests (`RqLs`) and their breaks: E9.
- Durable, persistent and replay contexts, and app instance takeover: E10.
- The security descriptor of `SecD` and its translation: E12. This epic decodes the context's
  bytes and, until E12, refuses a `CREATE` that would have to apply them (T7.5b).
- `QUERY_INFO`, `SET_INFO`, directory listing, rename, link, the name mapping, named stream
  listing and reparse points: E8. This epic answers a `CREATE` that meets a symlink with
  `STATUS_STOPPED_ON_SYMLINK`, and E8's T8.7 adds the body of that error response, with the target.
- Pipe endpoints and the RPC interfaces, and closing the opens a `TREE_DISCONNECT` removes: E6.
- Byte-range locks and change notification: E11.
- The snapshot views behind `TWrp`: E13's T13.4, parked.
- The status of each `vfs` error and the hold of a held request: E3's T3.7 and T3.8, and the held
  rows' `Hold` of E9's T9.5.

### 1.3 Names used here

- **E1, E2, E3:** the SMB plan's foundations, test foundations and negotiation epics.
- **E5:** sessions.
- **E6:** trees, named pipes and RPC.
- **E7:** opens and the data path, the epic of this document.
- **E8:** file information, directories and names.
- **E9:** oplocks and leases.
- **E10:** durable and persistent handles, and replay.
- **E11:** byte-range locks and change notification.
- **E12:** security descriptors.
- **E13:** control codes and Previous Versions.
- **E16:** interoperability and performance.
- **S2:** the SMB test foundations run in CI.
- **S2b:** the RFC changes for the stream and directory rows, of the SMB plan's gaps 23 and 25, have
  merged, and so has E2's T2.5, which they unblocked.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
|------|----------|-----|
| rule 1, Independent unit tests, under `-race` | all | handlers run on `vfstest/memory`, with `vfstest.Faults` for failures |
| rule 2, Fuzz tests where relevant | T7.1, T7.3, T7.4, T7.6a, T7.6b, T7.8 | create contexts, path and stream parsing, access masks and `Adapter` bytes |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T7.5b, T7.6b, T7.7 | the pipeline's per-request metrics and traces; no second set in handlers |
| rule 4, Leaks, allocations and profiles | T7.2a, T7.6a, T7.6b | 0-allocation gates on `READ` and `WRITE` decode and encode; lock profiles of the `FileId` table; no goroutine of this epic |
| rule 5, Known failures shrink | T7.5b, T7.6b, T7.7 | remove the entries these rows turn green |
| rule 6, v2 ignores v1 | all | behaviour from RFC 22 and MS-SMB2 |
| rule 7, Real dependencies for properties of those dependencies | T7.6b, T7.7 | the journal's and the store's part of stability, a crash beneath the service included, is tested on the composed node in E16; this epic tests the adapter's part |
| rule 8, Translate, never decide | T7.3, T7.4, T7.5b | rights, deny modes and refusals are the service's |
| rule 9, Code comment conventions | all | D1 to D5 leave `decision:` markers; T7.6a removed a stale one |
| rule 10, A test must be able to fail | all | each test names the defect it catches, and is seen to fail on it |
| rule 11, A symbol is exported only if an interface uses it | all | |
| rule 12, Each subtask creates only what it declares | all | |
| rule 13, Nothing deferred is lost | T7.5b | named streams stay a row of the SMB plan's §6.5 ledger |

## 3. Requirements and invariants

### 3.1 `CREATE`

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A `CREATE` is one `Open`: disposition, desired access, share access as the deny mode, directory, name and options in one atomic step. | invariant | RFC 22 §6.1 | T7.5b |
| R2 | Each create option and context maps to one service concept, is accepted as a hint, is ignored or is refused, as Appendix D lists. | invariant | RFC 22 §6.1, Appendix D | T7.1, T7.5b |
| R3 | `FILE_OPEN_BY_FILE_ID` and `SVHDX_OPEN_DEVICE_CONTEXT` are answered `STATUS_NOT_SUPPORTED`. | invariant | RFC 22 §16.3, Appendix D | T7.5b |
| R4 | `GENERIC_READ`, `GENERIC_WRITE`, `GENERIC_EXECUTE` and `GENERIC_ALL` in `DesiredAccess` are mapped by the `CREATE` handler before `Open`, never by the codec. No generic bit reaches the service. | MUST | RFC 22 §6.1 | T7.4 |
| R5 | `MAXIMUM_ALLOWED` is passed as `vfs.MaximumAllowed` and resolved by the service, which refuses it when the granted set is empty or a right also named is outside it. E2's T2.4 builds and tests that refusal. | MUST | RFC 19 §3.4 | T7.4, T7.5b |
| R6 | The deny mode is the complement of `ShareAccess` over read, write and delete. | invariant | RFC 22 §16.4 | T7.4 |
| R7 | `FILE_OPEN_FOR_BACKUP_INTENT` sets `OpenRequest.Backup`; privilege applies only when the session's principal is privileged, to that open and every request through it, never to another handle or to `MaximalAccess`. E2's T2.4 builds and tests that scope in the service, and E12's T12.5 runs §18's row over `CREATE`. | invariant | RFC 22 Appendix D, §17 | T7.4 |
| R8 | A read-only share grants a `MAXIMUM_ALLOWED` open, or one asking only read rights, of an existing file, with every other right stripped from the grant and from `MaximalAccess`. | invariant | RFC 22 §16.5, RFC 19 §3.2 | T7.5b |
| R9 | On a read-only share, a `CREATE` asking a right outside the read row, or a disposition that creates, overwrites or supersedes, is `ErrReadOnly`, answered `STATUS_MEDIA_WRITE_PROTECTED`, and so is every `WRITE` through the tree. | invariant | RFC 22 §16.5 | T7.5b, T7.6b |
| R10 | The read-only attribute refuses `FILE_WRITE_DATA`, `FILE_APPEND_DATA`, overwrite and supersede of a file with `STATUS_ACCESS_DENIED`, and delete on close of a file or directory with `STATUS_CANNOT_DELETE`; `MaximalAccess` omits both write rights. | invariant | RFC 22 §16.3 | T7.5b |
| R11 | `DELETE` asked at open is granted when the file's rights grant it or the parent grants delete child, and `FILE_READ_ATTRIBUTES` when the file grants it or the directory grants listing, so the handler passes the directory and the name, except for an empty name (T7.3). | MUST | RFC 22 §6.1 | T7.3, T7.5b |
| R12 | The reply carries the service's `MaximalAccess` for `MxAc`, and for `QFid` the file's 64-bit `Number` and the share's volume serial, derived from the `ShareID`. The adapter computes no access and no file number. | invariant | RFC 22 §6.1, §9.1, Appendix D, MS-SMB2 2.2.14.2.9 | T7.5b |
| R13 | A path is split into stream and type at its colons: `name:stream` and `name:stream:$DATA` name a stream, `name::$DATA` and `name` the file; any other type is `STATUS_OBJECT_NAME_INVALID`; `$DATA` is matched without case. The split is at the wire's `:`, before private-use characters are mapped back; a component ending in `:`, and a stream or type on an inner component, are refused. | invariant | RFC 22 §12.1 | T7.3 |
| R14 | `FILE_DELETE_ON_CLOSE` on a stream `CREATE` that asks `DELETE`, by its bit or by `GENERIC_ALL` (R4), is `STATUS_NOT_SUPPORTED`, decided from the request before any open state changes. | invariant | RFC 22 §12.1 | T7.5b |
| R15 | A missing last component is `STATUS_OBJECT_NAME_NOT_FOUND` and a missing earlier one `STATUS_OBJECT_PATH_NOT_FOUND`. An earlier component that is a symlink is `STATUS_STOPPED_ON_SYMLINK` with that link's target in a `CREATE`'s path, with or without `FILE_OPEN_REPARSE_POINT`, and `STATUS_OBJECT_PATH_NOT_FOUND` in a rename target's. Any other earlier component that is no directory is `STATUS_OBJECT_PATH_NOT_FOUND`. | invariant | RFC 22 §12.4, §16.5 | T7.3 |
| R16 | An allocation size above the end of file succeeds, reserves nothing and changes neither the end of file nor the reported allocation, so on an empty file the reply's `AllocationSize` is 0; an `AlSi` never truncates. | invariant | RFC 22 §9.3 | T7.5b |
| R33 | `ExtA` is `CreateArgs.Xattrs`: set on a file the `Open` creates, in its transaction and in the list's order, with no right asked on the new file. Names match without case by `ChangeXattrs`'s rule: a later value replaces the earlier one and keeps the first spelling, and an empty value removes. A refused name, value or count creates nothing. On a file the `Open` overwrites or supersedes the list goes over its own attributes, asks `FILE_WRITE_EA` and is judged before the content goes; a file only opened keeps its attributes. A value past the share's value bound, or a list whose values together pass it, a repeated name counting each time, is `STATUS_EA_TOO_LARGE`. `FILE_NO_EA_KNOWLEDGE` beside `ExtA` is `STATUS_ACCESS_DENIED`. | invariant | RFC 17 §3.1, §5.3, RFC 7 §2.7, RFC 22 §9.5, §16.5, Appendix D | T7.1, T7.5a, T7.5b |
| R34 | An unknown create context is ignored. `DHnQ` beside `DHnC` is ignored; `DH2Q` beside `DHnQ`, `DHnC` or `DH2C`, `DH2C` beside `DHnQ` or `DHnC`, and a listed context carried twice are `STATUS_INVALID_PARAMETER`. | invariant | RFC 22 Appendix D, §16 | T7.1, T7.5b |
| R37 | The reply's `CreateAction` is `FILE_CREATED` when `OpenResult.Created` is set, and otherwise `FILE_SUPERSEDED`, `FILE_OVERWRITTEN` or `FILE_OPENED` by the disposition. Its times, `AllocationSize`, `EndOfFile` and `FileAttributes` are those of `OpenResult.File`, mapped as RFC 22 §16.3 maps them. | MUST | MS-SMB2 2.2.14, RFC 22 §9.3, §16.3 | T7.4, T7.5b |
| R38 | A field value nothing maps, in a `CREATE` of a file, is refused before `Open`: a `CreateDisposition` above 5, a `ShareAccess` bit above 7 or an option bit of `0xFF000000` is `STATUS_INVALID_PARAMETER`, `FILE_RESERVE_OPFILTER` or the bit `0x80` `STATUS_NOT_SUPPORTED`, and an `ImpersonationLevel` above 3 `STATUS_BAD_IMPERSONATION_LEVEL`. Every other option bit Appendix D omits is a hint, accepted and ignored, except beside `FILE_DIRECTORY_FILE` (R42). | MUST | RFC 22 §16, MS-SMB2 2.2.13, MS-FSA 2.1.5.1; smbtorture's `smb2.create.gentest` and `smb2.create.impersonation` | T7.4, T7.5b |
| R42 | `FILE_DIRECTORY_FILE` sets `OpenRequest.DirectoryOnly` and a directory as `CreateArgs.Kind`; `FILE_NON_DIRECTORY_FILE` sets `NonDirectory`, and a directory's named stream opens with it. An object of the wrong type is `STATUS_NOT_A_DIRECTORY` or `STATUS_FILE_IS_A_DIRECTORY`, before access and share modes, and an overwrite or supersede of a directory with neither option is `STATUS_FILE_IS_A_DIRECTORY`. Decided from the request alone, before `Open`, are `STATUS_INVALID_PARAMETER`: both options together, and `FILE_DIRECTORY_FILE` with a disposition other than `FILE_CREATE`, `FILE_OPEN` and `FILE_OPEN_IF`, or with an option outside MS-FSA's `ValidDirectoryCreateOptions`, unless Appendix D answers that option `STATUS_NOT_SUPPORTED`. `FILE_DELETE_ON_CLOSE` without `DELETE` is the service's `ErrInvalid`, `STATUS_INVALID_PARAMETER`, and beside `FILE_DIRECTORY_FILE` is served. | MUST | RFC 22 §6.1, Appendix D | T7.4, T7.5b |
| R43 | Without `FILE_OPEN_REPARSE_POINT` the handler sets `OpenRequest.RefuseSymlink`, and a last component that is a symlink is `STATUS_STOPPED_ON_SYMLINK` whatever the type options, the stream and the disposition, `FILE_CREATE` included. | MUST | RFC 22 §6.1, §12.4 | T7.4, T7.5b |
| R44 | A `FileAttributes` bit of `0xFFFF8048`, whatever the disposition, and `FILE_ATTRIBUTE_TEMPORARY` with `FILE_DIRECTORY_FILE` and a disposition that may create, are `STATUS_INVALID_PARAMETER` before `Open`. A file made, overwritten or superseded takes read-only, hidden, system and archive from the request, archive always added for a data file; the other bits are ignored. The handler passes them as `Create.Attrs`, with `OverwriteMarkers` on an overwrite or supersede that names no stream. An overwrite or supersede of a hidden or system file whose bits do not say so is `STATUS_ACCESS_DENIED`, the file unchanged, and a create with read-only and `FILE_DELETE_ON_CLOSE` is `STATUS_CANNOT_DELETE`, with nothing made. A file only opened, and a named stream's file, keep theirs. | MUST | RFC 22 §16.3, RFC 17 §5.3 | T7.4, T7.5b |
| R45 | With `FILE_NO_INTERMEDIATE_BUFFERING`, `FILE_APPEND_DATA` is cleared from `DesiredAccess` before the generic rights are mapped. A `DesiredAccess` of 0, as sent or after that, is `STATUS_ACCESS_DENIED` with no service call. | MUST | RFC 22 §6.1 | T7.4, T7.5b |

### 3.2 `FileId` and the open table

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R17 | The persistent half is derived from the open's `OpenID`, unique across the installation, and names the open's shard. Every `CREATE` states `SMBCaps`, so every SMB open has one. | MUST | RFC 22 §6.1, §17, RFC 17 §3.4 | T7.2a |
| R18 | The volatile half names an entry of the gateway node's table, is never all ones, is never reissued in its session and is invalid on any other node. Outside a reconnect (E10), a persistent half other than that entry's, or a volatile half naming no entry, is `STATUS_FILE_CLOSED`. | invariant | RFC 22 §6.1 | T7.2a |
| R19 | An ID encoding held in a table is reversible from that table, or refused. | MUST | RFC 20 §2.2 | T7.2a |
| R20 | A volatile half is never reissued while a held request names it. | invariant | RFC 20 §2.2 | T7.2a |
| R21 | A request acts only on an open of its own tree; another tree's `FileId` is `STATUS_FILE_CLOSED`. The source of a copy or clone is the one exception. | invariant | SMB plan T7.2 | T7.2a, T7.2b |
| R22 | A `FileId` whose open is gone, `ErrState` (`BadState`, `StaleState` or `StaleClient`), is answered `STATUS_FILE_CLOSED` and its entry is removed, except by a copy or a clone, which names two opens and leaves both entries, since the error does not say which is gone. `ErrState` (`NotYours`) on a `FileId` is answered the same, but its entry stays: the open is live and another client's or principal's. | invariant | RFC 22 §16.5 | T7.2b |

### 3.3 The data path

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R23 | A `WRITE` is unstable unless it carries `SMB2_WRITEFLAG_WRITE_THROUGH`, the open has `FILE_WRITE_THROUGH`, or the open is persistent or its share continuously available. | invariant | RFC 22 §9.4 | T7.6b |
| R24 | A stable write and a `FLUSH` are answered once the journal has synced every covered byte, the existence commit of every pending overwrite of committed content has committed and, where the range covers committed content, a recorded sync mark covers the sync. An append or hole fill waits for no existence commit. | MUST | RFC 22 §9.4 | T7.6b, T7.7 |
| R25 | A `FLUSH` through an open whose loss sequence is behind the file's is `STATUS_IO_DEVICE_ERROR`, once per open, except as RFC 8 §5.1 says for a device re-initialisation. | invariant | RFC 22 §9.4, §16.5 | T7.7 |
| R26 | A read that reaches `MinimumCount` with at least one byte is answered with the bytes read. One that meets `ErrUnavailable` below it, or with no byte read, is never answered short or empty: E9's T9.5 holds it, `STATUS_IO_DEVICE_ERROR` past the pending timeout, and until T9.5 it is that status at once. One that meets `ErrIO` there is `STATUS_IO_DEVICE_ERROR` at once, never held, and one that meets `ErrCorrupt` or `ErrLost` is answered at once with the status E3's O6 settles for it. | invariant | RFC 22 §9.4, §16.5, RFC 17 §5.2 | T7.6b |
| R27 | A reply is never padded with zeros for bytes that were not read. | invariant | RFC 17 §5.2 | T7.6b |
| R28 | `READ` and `WRITE` payloads are not copied by the adapter: the data is a slice of the receive buffer or the buffer the service filled, sent in one gathered write. A reply inside a compound is the exception: `core` copies it once into the joined record (RFC 20 §4.7). So are signing and encryption, as RFC 20 §5.5 says. | invariant | RFC 20 §5.3, §5.5 | T7.6a, T7.6b |
| R29 | A `WRITE`'s buffer is kept until the request has its final answer and every borrower has released it, and a create-context value kept past its request is copied. | invariant | RFC 20 §5.3 | T7.5b, T7.6b |
| R30 | SMB `READ` and `WRITE` decode and encode allocate nothing. | bound | RFC 20 §6.10 | T7.6a, T7.6b |
| R31 | `MaxReadSize`, `MaxWriteSize` and `MaxTransactSize` are 8 MiB; a `READ` or `WRITE` asking more is `STATUS_INVALID_PARAMETER`. | bound | RFC 22 §3.3, MS-SMB2 3.3.5.12, 3.3.5.13 | T7.6b |
| R36 | A `READ` of a file, of non-zero length at or past its end, whatever its `MinimumCount`, and any `READ` of a file that succeeds with fewer bytes than its `MinimumCount`, are `STATUS_END_OF_FILE`. So is one whose `MinimumCount` is above its `Length`, a `Length` of 0 included. Both are judged by the request's own `Length`. A pipe's short `READ` is `STATUS_SUCCESS` (RFC 22 §3.3). | MUST | MS-SMB2 3.3.5.12 | T7.6b |
| R39 | A `READ` of a file whose count the reply pool's room lowers below its `MinimumCount` is `STATUS_INSUFFICIENT_RESOURCES`, with no bytes, when its `Length` and the file's size at the read could meet that `MinimumCount`. Where they could not, R36 holds: `STATUS_END_OF_FILE`. | invariant | RFC 22 §16.5's `DelayResources` row | T7.6b |
| R40 | A `READ` or `WRITE` of a file whose `Offset`, or `Offset` plus `Length`, is past 2^63 - 1 is `STATUS_INVALID_PARAMETER`, with no service call. | MUST | MS-FSA 2.1.5.3, 2.1.5.4; smbtorture's `smb2.rw.invalid`, but its largest file (O12) | T7.6b |
| R41 | A `CLOSE` that asks for the post-query attributes answers them with the flag set when they can be read, and otherwise the flag and every attribute field 0. Failing to read them never stops the `Close`. | MUST | MS-SMB2 3.3.5.10 | T7.7 |
| R32 | The `Adapter` bytes start with an adapter-defined version, so a node of another version refuses what it cannot read. | invariant | RFC 22 §16.4 | T7.8 |
| R35 | The adapter keeps no durable state but the opaque `Adapter` bytes of another RFC's records, reached through the service. | invariant | RFC 22 §17 | T7.8 |

## 4. Decisions this epic takes

- **D1, one table per session, keyed by the volatile half.** The entry holds the persistent half,
  the tree, the `OpenRef` and write-through. Lookup compares both halves and the tree.
  `Get` answers a copy of the entry, so T7.2a has a method that changes an entry under the table's
  lock, for E8's `Position` and `Mode` rows (T8.4b). `CREATE` keeps the granted access in the entry's
  `Access` (T7.5b), which `FLUSH` reads (T7.7) and E8's queries and sets do. E8 also adds to the entry
  `Position` and `Mode` fields (T8.4b), which this document allows. RFC 22 §9.4 keeps
  write-through with the service's open, set by `OpenRequest.WriteThrough`, which E10's T10.2a builds.
  Until then this field holds the mark; after it the field stays, and only answers queries of the
  mode ([epic 10](rfc-22-smb-epic10.md) §9). Marker: `decision:` at the table.
  Prior art: MS-SMB2's `Session.OpenTable`.
- **D2, a volatile half is not reused in a session.** It comes from a counter of the session, never
  0 and never all ones, so a stale `FileId` names nothing. Marker: `decision:` at `Add`. Prior
  art: RFC 22 §6.1.
- **D3, only a disconnected tree's refused `Add` closes the open.** RFC 20 §4.3 allows one call
  that changes state, and the `Open` is it. A `CREATE` whose tree was disconnected while the `Open`
  ran calls `Close` on the open it made
  ([RFC 20 §4.3](../docs/internals/rfcs/rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call)).
  The context of that call is not cancelled by the connection's close and ends 30 s after it
  starts, or 30 s after the connection's close if that is sooner, or at a drain's deadline. Until it
  ends, the handler retries a `Close` whose error RFC 22 §16.5 says to hold, on RFC 22 §6.3's
  backoff. An open whose `Close` failed stays with its session. Any other refused `Add` makes no
  second call: the open ends with its session, or at its timeout if it is kept.
  Marker: `decision:` at the `CREATE` handler. Prior art: the SMB plan's handler.
- **D4, one path parser.** `CREATE` and rename targets share one function that splits components,
  stream and type, then each component is looked up from the tree's root. It tells its caller which
  form it met, and the caller picks the status where the two differ:

  | Form | `CREATE` | Rename target |
  |------|----------|---------------|
  | starts with `\`, as in `\dir` | `STATUS_INVALID_PARAMETER` (MS-SMB2 3.3.5.9), before any other refusal | `STATUS_INVALID_PARAMETER` (MS-FSA 2.1.5.15.12) |
  | starts with `:`, as in `:s` | `STATUS_OBJECT_NAME_INVALID` | `STATUS_NOT_SUPPORTED` (RFC 22 §12.1) |
  | names a stream, as in `b:s` | the stream | `STATUS_NOT_SUPPORTED` (RFC 22 §12.1) |
  | `b::$DATA` | the file `b` | the name `b` |
  | any other type, as in `b:s:$X` | `STATUS_OBJECT_NAME_INVALID` | `STATUS_OBJECT_NAME_INVALID` |
  | any other empty component, as in `dir\` and `dir\\f` | `STATUS_OBJECT_NAME_INVALID` | `STATUS_OBJECT_NAME_INVALID` |
  | a first component `..`, as in `..\..` | `STATUS_OBJECT_PATH_SYNTAX_BAD`, as smbtorture's `smb2.mkdir` expects | `STATUS_OBJECT_NAME_INVALID` |
  | any other `.` or `..` component | `STATUS_OBJECT_NAME_INVALID` | `STATUS_OBJECT_NAME_INVALID` |

  A symlink, or another object that is no directory, met before the last component has R15's status
  for each caller.

  A name that starts with `:` takes that row whatever follows. An empty `CREATE` name is the root,
  and an empty rename target is `STATUS_INVALID_PARAMETER`. `.` and `..` are refused by the parser
  because `Lookup` would resolve them. An empty component, `.` and `..` are names
  [RFC 7 §3.2](../docs/internals/rfcs/rfc-7-namespace-metadata.md#3.2%20A%20name%20is%20bytes%2C%20and%20it%20is%20validated%20at%20the%20boundary)
  refuses (RFC 22 §16.5). Refusing `dir\` is stricter than MS-FSA 2.1.5.1, which strips a trailing
  `\` from a directory's name, and is revisited if a client is found to send one.
  Marker: `decision:` at the parser. Prior art: RFC 22 §12.1.
- **D5, dispatch by the open, not by the tree's kind.** A `READ`, `WRITE`, `CLOSE` or `FLUSH`
  resolves its `FileId` first; an entry holding a pipe endpoint goes to E6's endpoint, the others
  to the service. A pipe has no service open
  ([epic 1](rfc-22-smb-epic1.md)), so its `CLOSE` closes the endpoint and removes the entry, and
  its `FLUSH` is answered success, neither with a service call. E6 owns the endpoint and how it
  closes; this epic owns the four rows. E6 adds the entry's endpoint field after T7.2a, so the pipe
  branches are written by whichever merges second, this epic's row or T6.3, which in the SMB plan
  names the `CREATE`, `WRITE` and `READ` rows only. Marker: `decision:` at the row. Prior art: the
  SMB plan's T7.5 and T6.3.

## 5. Target tree

```text
internal/adapter/smb/
  wire/
    const.go         the create options                        [T7.1]
    gen/gen.go       a resources.Buf reply field accepted      [T7.6a]
    gen/emit.go      that field attached                       [T7.6a]
    codec.go         the offsets before it, filled first       [T7.6a]
    adapter.go       the versioned, empty Adapter bytes        [T7.8]
  protocol/
    state.go         FileIDs: Add, Get, GetAcrossTrees, Remove,
                     AddTree, a tree's opens, a change        [T7.2a]
    readbuf.go       READ's buffer pool                        [T7.6b]
  ops/
    fileid.go        current open, the answer for a gone open  [T7.2b]
    path.go          components and the stream suffix          [T7.3]
    create.go        CREATE: structs, contexts, handler        [T7.1, T7.5b]
    close.go         CLOSE: structs, handler                   [T7.1, T7.7]
    read.go          READ: structs, handler                    [T7.6b]
    write.go         WRITE: structs, handler                   [T7.6b]
    flush.go         FLUSH: structs, handler                   [T7.7]
    codec_gen.go     generated from those structs              [T7.1, T7.6b]
    table.go         the rows added to the command table       [T7.5b to T7.7]
    handlers.go      the read pool's field                     [T7.6b]
  smb.go             the read pool made and handed over        [T7.6b]
internal/adapter/core/
  chain.go           every part of a held reply joined, counted [T7.6a]
  hold.go            every part of a parked reply counted      [T7.6a]
  pipeline.go        every part of a lone reply counted        [T7.6a]
internal/adapter/translate/
  access.go          generic rights, share access, options     [T7.4]
  attributes.go      a file's attribute bits, allocation size  [T7.4]
  volume.go          the volume serial of a ShareID            [T7.5b]
internal/vfs/opens.go  a snapshot open is ErrNotFound       [T7.5b]
pkg/vfs, internal/vfs, pkg/metadata
                     CreateArgs.Xattrs and its apply           [T7.5a]
```

## 6. Subtasks

### T7.1 `CREATE` and `CLOSE` command structs

**Subtask T7.1 estimate: 4 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R2, R33, R34.
- **Deliverables:**
  - Tagged structs for the `CREATE` and `CLOSE` requests and responses in `ops/create.go` and
    `ops/close.go`, with their codec generated into `ops/codec_gen.go` (RFC 20 §2.5 and §5.1).
  - A decoder of the context chain for every tag of Appendix D, each context's data refused unless
    its struct takes every byte. An `ExtA` of more than 1024 entries, the count a file may hold, is
    refused `STATUS_INVALID_PARAMETER` before the list is made, with a `decision:` marker, since
    RFC 7's count bounds the result and not the list. A context whose `NameLength` is below 4 is
    refused `STATUS_INVALID_PARAMETER` (MS-SMB2 3.3.5.9).
  - The response contexts (`MxAc`, `QFid`, the lease and durable replies' layouts) encoded.
  - The create options as constants of `smb/wire`, `FileWriteThrough` included.
- **Acceptance criteria:**
  - Every request context of Appendix D decodes to a typed value; an unknown tag is kept as bytes
    and ignored (RFC 22 §16).
  - A chain whose next offset leaves the buffer, or does not advance, is refused, and so is a tag of
    fewer than 4 bytes.
- **Tests:**
  - Golden vectors for each context, encoded and decoded: catches a wrong offset or padding.
  - Golden vectors of the `CREATE` and `CLOSE` requests and responses, and fuzz of the decoder of
    each request: catches a field at the wrong offset.
  - Fuzz of the context chain, asserting that every length stays inside the buffer and that a
    decoded chain re-encodes to the same value: catches an out-of-bounds read and a loop.
  - A golden vector of `ExtA` with two attributes, so the first entry's step to the second is not
    0: catches an attribute list read with the context chain's rule, which refuses a step that is
    not a multiple of 8.
  - Tags of 0 to 3 bytes, refused, and of 4, 5 and 17, unknown and ignored, as smbtorture's
    `smb2.create.blob` sends: catches a short tag taken for an unknown one.
  - An `ExtA` of 1025 entries of one name with empty values, refused, and one of 1024, decoded:
    catches a list the count of the result does not bound.
- **Rules:** rule 2; rule 11.

### T7.2a The open table and the two halves of the `FileId`

**Subtask T7.2a estimate: 3 man-days.**

- **Status:** merged in [#9047](https://github.com/cubbit/dittofs/pull/9047). Closing the opens a
  `TREE_DISCONNECT` removes is [epic 6](rfc-22-smb-epic6.md)'s T6.1c
  ([#8987](https://github.com/cubbit/dittofs/issues/8987)); a pipe's `FileId` waits for E6's endpoint
  field.
- **Track:** C. **Depends on:** S2; E1's `protocol.FileIDs`.
- **Covers:** R17, R18, R19, R20, R21.
- **Deliverables:**
  - The bodies of `protocol.FileIDs`' `Add`, `Get(tree, id)`, `GetAcrossTrees(id)`, only for the
    source of a copy or clone (E13's T13.2), and `Remove`, and a method listing a tree's opens for
    `TREE_DISCONNECT` (the signatures of [epic 1](rfc-22-smb-epic1.md)'s T1.1).
  - `AddTree`, which E6's `TREE_CONNECT` calls, and the set of connected trees, from which the
    method listing a tree's opens drops the tree and removes those opens in the same lock hold.
  - The persistent half from `vfs.EncodeFileID`, given a copy of the `OpenRef` whose `State` is
    cut to its shard, since it refuses any other; `Add` returns its refusal. It is 0 for a pipe,
    a branch that lands with E6's endpoint field (D5).
  - A method that changes an entry's own fields under the table's lock, found as `Get` finds it,
    for E8's T8.4b.
  - `Add` refusing with `core.ErrNoTree` an open of a tree that is not in the set, one disconnected
    meanwhile included, checked under the table's lock.
- **Acceptance criteria:**
  - `vfs.DecodeFileID` of an issued persistent half names the open's shard and `OpenID`.
  - A `FileId` with one half changed, or of another tree, names nothing. A lookup reads its own
    session's table alone: two sessions' pipes can have equal `FileId`s, their persistent half being 0.
  - No volatile half is issued twice in a session, under concurrent `Add` and `Remove`.
- **Tests:**
  - Table of wrong `FileId`s against a filled table: catches a lookup that compares one half.
  - Concurrent `Add`, `Get` and `Remove` under `-race`: catches an unlocked map.
  - A change through one lookup, read by the next `Get`, and one racing a `Remove`, which finds nothing
    or is lost with the entry: catches a change made to a copy, and an entry put back.
  - `Add` for a tree never added and for one disconnected, both `core.ErrNoTree`: catches an open
    left behind by a disconnect.
  - Two concurrent listings of one tree, with `Add` running beside them: each open goes to one
    caller, and a later `Add` is refused. Catches an open closed twice or by nobody.
  - `GetAcrossTrees` with an open of another tree, and with a pipe once E6's field exists, which
    it answers false: catches a pipe taken as the source of a copy.
- **Rules:** rule 1; rule 4; rule 11. The change reports its mutex and block profiles.

### T7.2b Current open and gone opens

**Subtask T7.2b estimate: 1 man-days.**

- **Track:** C. **Depends on:** T7.2a, E3's T3.8.
- **Covers:** R21, R22.
- **Deliverables:**
  - One function that turns a request's `FileId` into an open. A related member is on the chain's
    current open whatever `FileId` it sends (MS-SMB2 3.3.5.2.7.2), and is refused
    `STATUS_INVALID_HANDLE` when the members before it used and made none; one with no `FileId`, as
    an `ECHO`, leaves the current open as it was, where that section refuses what follows it. The all-ones `FileId` in
    any other request names no open, `STATUS_FILE_CLOSED`.
  - `State.Chained`, which the router sets for a related member that follows another.
  - The current open looked up in the table again for each related member, on the member's tree. One
    that a member of the chain, another request or its tree's disconnect closed is
    `STATUS_FILE_CLOSED`, a pipe's included ([epic 1](rfc-22-smb-epic1.md)), with nothing to clear.
  - For a service call on an open answered `ErrState` (`BadState`, `StaleState` or `StaleClient`):
    the reply `STATUS_FILE_CLOSED` and the entry removed.
  - For `ErrState` (`NotYours`): the reply `STATUS_FILE_CLOSED`, the entry left (R22).
- **Acceptance criteria:**
  - A related member after a failed `CREATE`, or after its own chain's `CLOSE`, is refused.
  - An open the service answers gone is `STATUS_FILE_CLOSED` and leaves the table, except after a
    copy or a clone (R22); a later request with the same `FileId` finds no entry and calls nothing.
- **Tests:**
  - A table over the resolution function, with the chain's current open set, removed and of another
    tree: catches a current open that outlives its close.
  - A related member that sends another open's `FileId`, and one that sends a `FileId` that names
    nothing: each is served on the current open. Catches a member that acts on the file it names.
  - A `vfstest.Faults` wrapper answering a service call on an open with `ErrState` `BadState`,
    `StaleState` and `StaleClient`, each in turn, then the same `FileId` sent again: catches an
    error answered with another status and an entry left behind. The same with `NotYours`, whose
    entry is still in the table: catches a live open dropped.
  - An open that is not the chain's current one removed, then a related member: it is served on the
    current open. Catches a current open lost to another's removal.
  - A pipe removed between two members of a related chain, once E6's field exists: catches a
    member served from a closed pipe.
- **Rules:** rule 1; rule 10.

### T7.3 Path resolution

**Subtask T7.3 estimate: 2.5 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R11, R13, R15.
- **Deliverables:**
  - One parser of a `CREATE` or rename target: components, stream name and type, and the form it
    refuses, with D4's status for each of the two callers.
  - Each component and the stream name, once split, passed through E8's T8.1
    ([#8937](https://github.com/cubbit/dittofs/pull/8937), merged): `translate.NewNameFromSMB` for the
    last base name of a rename target or of a `CREATE` that may create, which also refuses a device
    name, and `translate.NameFromSMB` for every other. They own §12.3's rules, the refusal of an unpaired
    surrogate among them; this subtask only answers their errors.
  - Resolution by `Lookup` from the tree's root, returning the last directory and name, and which
    component was missing or stopped the walk, with a symlink's `File` for its target (R15). An empty
    name has neither: it returns the tree's root handle.
- **Acceptance criteria:**
  - The service receives the directory and the last name, never a path. An empty name, which opens
    the share's root, is opened by handle: `OpenRequest.H` is the root, `Dir` and `Name` empty.
  - A missing earlier component and a missing last one are told apart.
  - `name:`, `name:stream:` and a colon before a `\` are refused `STATUS_OBJECT_NAME_INVALID`.
  - Each form of D4's table has its status for a `CREATE` and for a rename target.
- **Tests:**
  - A table of §12.1's forms and of D4's, `.` and `..` as the first, a middle and the last
    component included, run once as a `CREATE` and once as a rename target: catches a type accepted,
    a case-sensitive `$DATA`, an empty component skipped, a `..` resolved and one caller given the
    other's status.
  - The private-use spelling of `a*b` sent to a service whose `posix` share stores `a*b`, and found,
    and `a*b` itself refused `STATUS_OBJECT_NAME_INVALID`: catches a component that skips the mapping.
  - `CON` and `con.txt` as the last name of a `CREATE` that may create and as a rename target,
    `STATUS_OBJECT_NAME_INVALID`, and under `FILE_OPEN` on a `posix` share that holds them, found:
    catches the device check missing, or applied to an open.
  - A name below a symlink, below a file and below a missing name, as a `CREATE` with and without
    `FILE_OPEN_REPARSE_POINT` and as a rename target (§18's §12.4 row): catches a link followed, one
    answered as a missing path, and the target of the wrong link.
  - A missing middle component and a missing last one: catches the two statuses swapped.
  - An empty name, opened on `memory.New`: catches the root asked for as a directory and an empty
    name, which the service refuses.
  - Fuzz of the parser, asserting that no component holds `\` or `:` or is `.` or `..`: catches a
    split that leaks a separator into a name, and a component `Lookup` would resolve.
- **Rules:** rule 2; rule 8.

### T7.4 Access, share access, option and attribute translation

**Subtask T7.4 estimate: 3.5 man-days.**

- **Track:** C. **Depends on:** S2; T7.1, for the `CREATE` structs of its golden file
  and the option constants its bits are compared with; the three `OpenRequest` fields of
  [#9071](https://github.com/cubbit/dittofs/pull/9071).
- **Covers:** R4, R5, R6, R7, R37, R38, R42, R43, R44, R45.
- **Deliverables:**
  - In `internal/adapter/translate`, next to `AccessRights`: the file generic mapping,
    `ShareAccess` to the deny mode, the disposition, and the create options to `OpenRequest`
    fields, the type options and the reparse option among them. The options are translated with the
    access and the disposition, so that no caller skips a refusal that needs two of them (R42, R45).
    `translate` imports only the standard
    library and `pkg/vfs`, so it declares the option bits it reads itself, as it does NFS's access bits.
  - There too, a `CREATE`'s `FileAttributes` to the markers of `Create.Attrs`, with R44's refusals from
    the request alone.
  - There too, a `File`'s attribute bits and its allocation size (R37), for the replies of T7.5b and
    T7.7, beside `translate.Filetime`, which is there already for the times. E8's T8.3b reuses them for its classes.
  - Each refusal of a translation is a named value that can be counted. Who records RFC 20
    §10.1's `adapter_translation_refused_total` waits for
    [the NFS plan's §6.1](rfc-21-nfs-plan.md), point 4.
- **Acceptance criteria:**
  - Each generic bit maps to its `FILE_GENERIC_*` or `FILE_ALL_ACCESS` set; an unknown access bit
    stays, for the service to refuse.
  - The mapping is total: every value of each field maps, is a named hint or is refused with R38's
    status.
- **Tests:**
  - A table over every access bit and each of the eight `ShareAccess` values: catches a dropped
    bit and an inverted deny mode.
  - A golden file of the generic mapping of §6.1, which §16.3's rights point names, from the request to
    the neutral call to the reply, as RFC 22 §16.6 asks, byte for byte. E8's T8.3b
    holds the attribute bits, times and ids. Catches a mapping changed by mistake.
  - A table of R38's refusals, with every option bit alone, and a property test that any value of
    each field maps or gives a named refusal: catches a default standing for a value nothing maps.
  - A table of files, a directory, a symlink, each marker and none, sizes around 4096 and a time
    before 1970, to the reply's fields: catches a wrong bit, epoch or rounding.
  - The option bits compared with `smb/wire`'s, in a test of `smb/ops`: catches the two apart.
  - `FILE_DIRECTORY_FILE` beside each other option bit and each disposition, and both type options:
    catches an option `ValidDirectoryCreateOptions` allows refused, or one outside it served.
  - Each `FileAttributes` bit alone, with and without `FILE_DIRECTORY_FILE`, under each disposition:
    catches a bit of `0xFFFF8048` ignored, and archive added to a directory.
  - `FILE_APPEND_DATA` alone, with `FILE_READ_DATA` and inside `GENERIC_WRITE`, each with and without
    `FILE_NO_INTERMEDIATE_BUFFERING`, and a `DesiredAccess` of 0: catches the bit cleared after the
    generic mapping, and an empty access passed to the service.
  - `FILE_OPEN_FOR_BACKUP_INTENT` set and clear: catches a `Backup` that is never set.
  - A property test that the mapped mask holds no generic bit and maps to itself: catches a
    second mapping changing a grant.
  - Fuzz of the mapping over any access and share mask, with the same property: catches a mask that
    panics or keeps a generic bit.
- **Rules:** rule 8; rule 2.

### T7.5a The attributes a create sets

**Subtask T7.5a estimate: 1.5 man-days.**

- **Status:** merged in [#9045](https://github.com/cubbit/dittofs/pull/9045).
- **Track:** C. **Depends on:** S2.
- **Covers:** R33.
- **Deliverables:**
  - `CreateArgs.Xattrs` in `pkg/vfs`, carried by `internal/vfs` to `pkg/metadata`'s `NewFile`,
    and applied in the transaction of `Namespace.Create`.
  - The rule that matches names without case as one function of the service, shared with
    `ChangeXattrs` (E8's T8.4a): the subtask that merges first builds it.
- **Acceptance criteria:**
  - A refused name, value or count makes no file.
- **Tests:**
  - A create with one refused name, `ErrInvalid` with `BadName`, and one with a name past the store's
    bound, `ErrNameTooLong`: catches a file left behind without its attributes.
  - A create with more distinct names than the store's count bound, `ErrNoSpace` and no file made:
    catches a bound left to T7.1's decoder, which counts entries and not names.
  - A create whose values pass the share's value bound only together, once with distinct names and
    once with one name repeated, both `ErrInvalid` with `TooBig` and no file made: catches a bound
    checked value by value or on the result only.
  - A create whose list holds `Foo`, then `foo` with another value, and one whose list sets `Bar`,
    then `bar` with an empty value: the first file has one attribute, `Foo` with the second value,
    the second has none. Catches names compared by bytes and an empty value stored.
  - An open of an existing file carrying a list, which does not overwrite it: catches attributes written over an existing file.
- **Rules:** rule 1; rule 8.

### T7.5b The `CREATE` row

**Subtask T7.5b estimate: 5 man-days.**

- **Track:** C. **Depends on:** T7.1, T7.2a, T7.2b, T7.4, T7.3, T7.5a, E3's T3.8; the four
  `OpenRequest` fields of [#9071](https://github.com/cubbit/dittofs/pull/9071) and
  [#9072](https://github.com/cubbit/dittofs/pull/9072); the store's named streams (the
  SMB plan's §6.5) for its stream rows.
- **Covers:** R1, R2, R3, R5, R8, R9, R10, R11, R12, R14, R16, R29, R33, R34, R37, R38, R42, R43,
  R44, R45.
- **Deliverables:**
  - The `CREATE` handler: one `Open` with disposition, access, deny mode, directory and name (the
    root's handle for an empty name), `CreateArgs` and the options of Appendix D, with `SMBCaps`.
  - The reply's `CreateAction` and file fields (R37), through T7.4's functions.
  - Every create-context value kept past the request copied out of the receive buffer.
  - Until E12, a `CREATE` carrying `SecD` whose disposition can create a file is answered
    `STATUS_NOT_SUPPORTED` before `Open`, so no file is left with the inherited ACL in place of the
    client's. With `FILE_OPEN` or `FILE_OVERWRITE`, which create nothing, the context is ignored.
  - The volume serial of a share, one pure function of the `ShareID` in
    `internal/adapter/translate`, which E8 reuses for its file-system classes.
  - `ExtA` passed as `CreateArgs.Xattrs` (T7.5a).
  - The refusals of R34's context pairs and repeats, before the answer to a reconnect context.
  - `TWrp` decoded into `OpenRequest.Snapshot`. While T13.4 is parked a token names no snapshot (RFC 22
    §15), so the service's refusal of such an open, `ErrInvalid` today, becomes `ErrNotFound`,
    `STATUS_OBJECT_NAME_NOT_FOUND`.
  - A stream name passed through T2.5's field. The store neither lists nor creates named streams
    yet, so the stream rows are deferred (the SMB plan's §6.5).
  - A `CREATE` on `IPC$` handed to E6's endpoint (T6.3). Until T6.3 merges it is answered
    `STATUS_NOT_SUPPORTED`.
  - The type options as `CreateArgs.Kind`, `DirectoryOnly` and `NonDirectory` (R42), and `RefuseSymlink`
    without `FILE_OPEN_REPARSE_POINT` (R43). The handler does not set `RegularOnly`, which would refuse
    a symlink too (RFC 17 §3.0). The service judges the type before it records the open, so no delete on
    close reaches an object of the wrong type.
  - The refusals T7.4 decides from the request alone (R38, R42, R44, R45), answered before `Open` and
    after the check of a name that starts with `\` (D4).
  - `Create.Attrs` and `OverwriteMarkers` from the request's `FileAttributes` (R44).
  - After `Add`, the entry copied into `State.Slot` and `State.Current` pointed at it, the chain's
    current open that [epic 1](rfc-22-smb-epic1.md) gives this epic to set.
  - `OpenResult.Granted` kept as the entry's `Access`.
  - A refused `Add` answered with its status: a disconnected tree's as
    `STATUS_NETWORK_NAME_DELETED`, its open closed as D3 says; any other with no second call.
- **Acceptance criteria:**
  - One mutating service call per `CREATE`, D3's calls for a disconnected tree excepted.
  - Until E9 and E10 land, a context asking for a lease or a durable handle is answered as a server
    that grants none, and a reconnect context (`DHnC`, `DH2C`) is `STATUS_OBJECT_NAME_NOT_FOUND`
    with no `Open`, since no open is durable
    ([RFC 22 §6.4](../docs/internals/rfcs/rfc-22-smb.md#6.4%20Durable%20and%20persistent%20handles)).
- **Tests:**
  - RFC 22 §18's generic-rights row and delete-through-parent row on `memory.New`: catches a
    generic bit reaching the service and a `DELETE` lost with the directory.
  - An open asking only `FILE_READ_ATTRIBUTES`, with a wrapper recording the service's `Open`,
    whose request carries the directory and the name: catches a handler that passes them only for
    `DELETE`. Whether listing grants the right is the service's decision, which today grants it to
    every caller.
  - The `CREATE` steps of §18's read-only attribute row, whose other steps are E8's T8.8: catches a
    write right granted on a read-only file.
  - On a read-only share (§16.5): `MAXIMUM_ALLOWED` on an existing file, granted the read row alone;
    `DELETE`, `WRITE_DAC` and `FILE_WRITE_DATA`, each asked by name, and a create, an overwrite, a
    supersede and a `FILE_OPEN_IF` of a missing file, each `STATUS_MEDIA_WRITE_PROTECTED`. Catches a
    narrowing that grants a write, or one that refuses the read.
  - Each disposition on a missing and on an existing file, the reply's `CreateAction` and file fields
    compared with the file read back with the service: catches an overwrite answered as an open, and
    the size from before it.
  - A golden file of §16.4's open rows (`Access`, `Deny`, `Backup`, `Caps`, `Via` and
    `Delete.OnClose`), from the request to the neutral call to the reply, as RFC 22 §16.6 asks:
    catches a field dropped on the way to `Open`.
  - Each of R38's refusals, with a wrapper recording `Open`: catches one made after the call.
  - A `TWrp` open, `STATUS_OBJECT_NAME_NOT_FOUND`: catches a snapshot open answered from the live file.
  - A `CREATE` with `SecD` under each disposition, with a wrapper recording `Open`: catches a
    descriptor dropped from a new file.
  - `FILE_DIRECTORY_FILE` under each disposition on a missing name: `FILE_CREATE` and `FILE_OPEN_IF`
    make a directory, `FILE_OPEN` is `STATUS_OBJECT_NAME_NOT_FOUND` and the others are
    `STATUS_INVALID_PARAMETER`, as is any with `FILE_NON_DIRECTORY_FILE` too, with nothing made. On an existing directory
    `FILE_OPEN_IF` opens it and `FILE_CREATE` is `STATUS_OBJECT_NAME_COLLISION`. Catches a regular file
    made in place of a directory.
  - §18's §6.1 type options row: a file, a directory, a symlink with `FILE_OPEN_REPARSE_POINT` and
    `dir:stream` with each type option, the stream once the store has named streams (the SMB plan's
    §6.5). The refused ones again with `FILE_DELETE_ON_CLOSE` and `DELETE`: the same status, but for
    the stream with `FILE_DIRECTORY_FILE`, which is `STATUS_NOT_SUPPORTED` before `Open` (R14), and
    the object still there once the session has ended. Catches an open, and so a delete, of an
    object of the other type.
  - `FILE_NON_DIRECTORY_FILE` with `FILE_OPEN_REPARSE_POINT` on a directory, under `FILE_OPEN` and
    `FILE_OPEN_IF`: `STATUS_FILE_IS_A_DIRECTORY`. The same on a symlink: the link itself opens. Catches the
    reparse option turning the type check off.
  - `FILE_DELETE_ON_CLOSE` with `DELETE` beside `FILE_DIRECTORY_FILE` on an empty directory, and beside
    `FILE_NON_DIRECTORY_FILE` on a file: served, and the object is gone after its `CLOSE`. Without
    `DELETE`: `STATUS_INVALID_PARAMETER`. Catches a directory's delete refused.
  - A symlink as the last component without `FILE_OPEN_REPARSE_POINT`, with each type option and none,
    under each disposition those options allow: `STATUS_STOPPED_ON_SYMLINK`, and the link and its target
    unchanged. Catches a link followed, and `FILE_CREATE` answered as a collision.
  - `\dir` with `FILE_DIRECTORY_FILE` and `FILE_OPEN_IF`, as smbtorture's `smb2.create.leading-slash`
    sends: `STATUS_INVALID_PARAMETER`. Catches the option refused before the name.
  - §18's §16.3 row on attributes at a create, but its NFSv4 step: catches an attribute asked at create
    lost, and a hidden file overwritten by a client that does not know it is hidden.
  - An overwrite that names a stream, once the store has named streams, and a `FILE_OPEN` of an
    existing file, each with `FILE_ATTRIBUTE_HIDDEN`: the file's markers are its own. Catches
    markers replaced by an open that may not.
  - The unbuffered steps of §18's generic-rights row, with a wrapper recording `Open`: catches an append
    right granted on an unbuffered open, and an access of 0 that reaches the service.
  - A `CREATE` with `DHnC` and one with `DH2C`, with a wrapper recording `Open`: catches a reconnect
    answered by opening the path. One with `DH2C` beside `DHnQ` is `STATUS_INVALID_PARAMETER`: catches
    the reconnect answered before the pair is checked. One with `DHnQ` beside `DHnC` is answered as
    the reconnect: catches a pair refused that Appendix D ignores.
  - A lease request, a `DHnQ` and a `DH2Q`: each `CREATE` succeeds with `SMB2_OPLOCK_LEVEL_NONE` and
    no lease or durable context in the reply. Catches a grant answered that nobody holds.
  - A `CREATE` in the harness, then `State.Current` compared with the table's entry: catches a
    related member with no current open.
  - A `CREATE` of a new file in a plain directory and in a setgid one, the file read back with the
    service: its group is the caller's in the first and the directory's in the second (epic 5 hands
    this epic a new file's group): catches a `CREATE` that names a group of its own.
  - A kept create-context value, with the buffer pool poisoned on release: catches a value that
    still points into the receive buffer.
  - A create with `ExtA` holding a name the store refuses, `STATUS_OBJECT_NAME_INVALID`, and one whose
    values pass the bound only together, `STATUS_EA_TOO_LARGE`, each with no file made:
    catches one status for both.
  - A create with `FILE_NO_EA_KNOWLEDGE` beside `ExtA`: catches an option ignored.
  - A create with a valid `ExtA`, read back with the service: catches a list dropped or reordered.
  - A `CREATE` carrying `AAPL` and an unknown 16-byte tag, one per refused pair of R34
    and one with a listed context twice: catches a refused unknown context, and a durable pair or a
    repeat served.
  - A `CREATE` with `MxAc` and `QFid`, compared with the service's `OpenResult`: catches an
    access or a file number the adapter computes.
  - `QFid` of two files of one share and of one file of each of two shares: catches a volume
    serial that is not the share's.
  - Open by file ID, a shared virtual disk context, and a stream delete on close asking `DELETE`
    and one asking `GENERIC_ALL`, each with a wrapper recording `Open`: catches a refusal made
    after the call, and a check of the mask before it is mapped.
  - An `AlSi` above and below the end of file, and one on an empty file, the reply's `AllocationSize` the
    file's own, 0 for the empty one (R16): catches a truncation, or a hint reported as allocated.
  - The checks `smb2.create.blob` makes after its allocation size, which §18 lists as a known failure,
    as tests of our own: catches a create context broken behind a failure we expect.
  - A `CREATE` whose tree is disconnected during the `Open`: catches an open left without a
    `FileId`. One whose `Add` is refused for another cause, with a wrapper that answers `Open` with an
    `OpenID` past 40 bits and records `Close`: catches a second mutating call.
  - The disconnected tree's `Close` answered once by a fault wrapper with an error §16.5 says to
    hold: catches a `Close` not retried.
- **Rules:** rule 1; rule 5; rule 8; rule 13.

### T7.6a A reply's lent bytes in the generator and `core`

**Subtask T7.6a estimate: 2 man-days.**

- **Status:** merged in [#9052](https://github.com/cubbit/dittofs/pull/9052).
- **Track:** C. **Depends on:** S2.
- **Covers:** R28, R30.
- **Deliverables:**
  - The SMB2 generator encodes a reply field that holds a `resources.Buf` through `(*Buf).Attach` (the
    SMB plan's §6.4): `gen/gen.go` accepts the field type and `gen/emit.go` attaches it. `Attach`
    empties the buffer the encoder indexes, so in `wire/codec.go` the length and offset before it are
    filled first, and the generated `EncodeWire` sets `out.B` first and attaches last.
  - `core`'s chain `join` and `hold` take every part of a member's reply through `AppendBuffers`,
    since after `Attach` `reply.B` is the empty tail.
  - Every count of a reply's bytes in `core` counts every part: `hold`'s, which `room` holds against the
    record cap and which is each member's `reply_bytes`; a lone reply's, in `pipeline.go`; and a parked
    reply's, in `hold.go`.
- **Acceptance criteria:**
  - A reply with an attached field encodes to the bytes the same reply has with the field copied
    in, and allocates nothing.
- **Tests:**
  - A test struct with a `resources.Buf` field, empty and filled, encoded both ways and compared,
    and under `testing.AllocsPerRun`: catches an offset of 0, a wrong length, the head written twice
    and an escape.
  - Three replies, the middle one with bytes attached, joined by `core` and compared byte for byte:
    catches a payload dropped by the join.
  - Two replies of one compound with attached data, each under the record cap and together past it,
    with a reply pool large enough that its quarter does not split them first: they leave in two
    records. Catches a `hold` that counts the empty tail.
  - A lone reply, a chain's member and a parked reply, each with attached data, their spans'
    `reply_bytes` compared with the bytes sent: catches a count of the empty tail.
- **Rules:** rule 2; rule 4.

### T7.6b `READ` and `WRITE`

**Subtask T7.6b estimate: 4 man-days.**

- **Track:** C. **Depends on:** T7.1, T7.2b, T7.5b, T7.6a, E3's T3.8.
- **Covers:** R9, R23, R24, R26, R27, R28, R29, R30, R31, R36, R39, R40.
- **Deliverables:**
  - The `READ` and `WRITE` structs in `ops/read.go` and `ops/write.go`, and their rows, with dispatch to a pipe or a file.
  - A `Bound` hook on `READ`'s row that sizes the reply by the request's count, so `core` does not
    reserve the 8 MiB maximum for every `READ`. A count up to 8 MiB is lowered to what fits the room
    `core` hands the hook, never below one byte, as `Invocation.Bound` asks. The hook only lowers:
    `core` drops its error outside an NFSv4 compound. For a count over 8 MiB it returns the
    bound of a reply with no data and leaves the count as sent, and the handler refuses it before it
    draws a buffer (R31).
  - The row's decoded value holding the generated request and, beside it, the `Length` as sent, which
    the hook leaves. When `Read` answers fewer bytes than `MinimumCount`, the handler compares it with
    that `Length` and with `ReadResult.File.Size` less the offset: above either it is
    `STATUS_END_OF_FILE` (R36), and otherwise a `vfs.Delay` of cause `DelayResources` (R39). With the
    reply pool and the record cap of today no `READ` within 8 MiB is lowered, a member of a chain
    included: `core` hands each SMB member the room of a whole reply, and sends the replies the chain
    holds first when the next would pass the cap (RFC 20 §4.7). Only a member of an NFSv4 `COMPOUND` is
    given what the others leave.
  - `Offset` checked against R40 before it becomes the service's signed one.
  - `READ`'s buffer drawn from a read pool of the SMB handlers, as NFSv3 draws from
    `protocol.NewReadPool`: the reservation `core` takes at the `Bound` already charges its bytes.
    The buffer is cut to the bytes read, since past them a pooled buffer holds an earlier read's
    bytes.
  - `./internal/adapter/smb/ops/` added to the `adapter-allocs` cell of `test/suites.yaml`.
  - `WRITE`'s data as a slice of the receive buffer; `READ`'s reply as a header plus the service's
    buffer, lent to the encoder with `(*Buf).Attach` and sent in one gathered write outside a
    compound.
  - Stability from the request's flag or the open's write-through. Persistent and continuously
    available stability is the service's (RFC 17 V19).
- **Acceptance criteria:**
  - A read that meets `ErrUnavailable` below `MinimumCount`, or with no byte read, is
    `STATUS_IO_DEVICE_ERROR` at once, with no bytes; one that reaches `MinimumCount` with at least
    one byte is answered with the bytes read. E9's T9.5 adds the table's `Hold`, and with it §18's
    `STATUS_PENDING`.
  - Decode and encode allocate nothing.
- **Tests:**
  - T7.7's tests that send a `READ` or a `WRITE`: a closed `FileId` in a `READ`, and its two chains.
  - Golden vectors of `READ` and `WRITE` in the SMB codec's suite, and their fuzz:
    catches a field at the wrong offset.
  - A `WRITE` in the harness, without a socket, with a wrapper recording the service's `Write`,
    asserting that its data is a slice of the request bytes handed in: catches a copy made in the
    handler.
  - A `READ` row's `Encode` called directly, not through the harness's reply bytes, comparing the
    payload segment it appends with the buffer handed to the service's `Read`: catches a copy on
    the way out.
  - A signed and a sealed lone `READ`, checked and opened with the session's keys: catches a lent
    payload left out of the signature or sent in the clear. Written with this subtask or with E3's
    T3.3 and T3.4, whichever merges second.
  - A short `READ` that succeeds, the payload's length compared with the bytes read: catches a
    buffer sent uncut.
  - The bytes allocated by a `READ` handled repeatedly, far below the count asked, in the
    `unit/adapter-allocs` cell and skipped under `-race` as the codec gates are: catches a fresh
    buffer per `READ`, which the codec's gate does not see.
  - A `READ` of non-zero length at the end of file with a `MinimumCount` of 0 and one with 1, and
    one with a `MinimumCount` one above the bytes left, all `STATUS_END_OF_FILE`; a zero-length
    `READ` there with a `MinimumCount` of 0 succeeds: catches a short or empty read answered as
    success.
  - In the middle of a file, a `MinimumCount` above `Length`, and a `Length` of 0 with a
    `MinimumCount` of 1, both `STATUS_END_OF_FILE`: catches a full read answered as success.
  - A `READ` and a `WRITE` of one byte at 2^63 - 2, at 2^63 - 1, at 2^63 and at 2^64 - 1, and of none at
    2^63 - 1 and at 2^63: R40's status from one byte at 2^63 - 1 and from none at 2^63 on. Catches an
    offset turned negative and a read cut to no byte.
  - A `WRITE` through an open made before its share became read-only is
    `STATUS_MEDIA_WRITE_PROTECTED`: catches another status for it.
  - The bytes `core` reserves for a small `READ`: catches a missing `Bound` hook.
  - `testing.AllocsPerRun` on each codec, registered in the `unit/adapter-allocs` cell: catches an
    escape on the data path; the slice tests above catch copies.
  - A read ended by `ErrUnavailable` from `vfstest.Faults`, with a `MinimumCount` of 0 and no byte
    read, below `MinimumCount` and at it: `STATUS_IO_DEVICE_ERROR` with no bytes twice, then the
    bytes. The same with `ErrIO`, and with `ErrCorrupt` and `ErrLost`, each with the
    status of its row in T3.8's table, which E3's O6 settles. Catches a short, empty or
    zero-padded reply. §18's remote-outage row, with its `STATUS_PENDING`, is T9.5's.
  - A `WRITE` whose `Write` a fault wrapper delays, with the buffer pool poisoned on release:
    catches a buffer reused before the final answer.
  - A `WRITE` with the write-through flag, one on a `FILE_WRITE_THROUGH` open and a plain one,
    with a wrapper recording the service's `Write`: catches a stability flag dropped.
  - A `READ` past the room of a small reply pool, in the middle of a file, with a `MinimumCount` of 1
    and one equal to its count: the first is served short, the second is
    `STATUS_INSUFFICIENT_RESOURCES`. The second again at the end of file, with fewer bytes left than
    its `MinimumCount` but more than the lowered count, and with a `MinimumCount` above its `Length`:
    each `STATUS_END_OF_FILE`. Catches a count not lowered, a false end of file and a missed one.
  - Two related `READ`s of 8 MiB in one chain, each with a `MinimumCount` of 8 MiB, on a file that holds
    both: each answers all its bytes. Catches a member given only the room the one before it left.
  - A `READ` and a `WRITE` one byte over 8 MiB, and a `READ` of `0xFFFFFFFF` bytes, each
    `STATUS_INVALID_PARAMETER`; for the two `READ`s, no buffer drawn from the read pool and a
    reservation with no data in it: catches a size limit not enforced, or enforced after the memory
    is taken.
  - A `READ` and a `WRITE` of a pipe entry, with a wrapper recording every service call: catches a
    call made with the pipe's zero `OpenRef`. Written by whichever merges second, this row or T6.3.
- **Rules:** rule 2; rule 4; rule 5; rule 7.

### T7.7 `FLUSH` and `CLOSE`

**Subtask T7.7 estimate: 2 man-days.**

- **Track:** C. **Depends on:** T7.2b, T7.5b, E3's T3.8.
- **Covers:** R24, R25, R41.
- **Deliverables:**
  - `FLUSH` as `Commit` of the whole file, `STATUS_ACCESS_DENIED` through an open that may neither
    write nor append (MS-SMB2 3.3.5.11), and success on a file with no content, a directory or a
    symlink.
  - `CLOSE` as `Close`. When the request asks for the post-query attributes, one `GetAttr` comes
    before it, since `Close` answers no `File` and can delete the file, mapped by T7.4's functions; a
    `GetAttr` that fails clears the reply's flag and the `Close` still runs (R41). The entry is removed
    once `Close` succeeds. A `Close` that fails leaves the entry, so a later `CLOSE` or the session's
    end still reaches the open, unless its error says the open is gone (R22).
  - On a pipe entry, `CLOSE` closing E6's endpoint and removing the entry, and `FLUSH` answered
    success, neither with a service call (D5).
- **Acceptance criteria:**
  - A loss is reported to each open once; a second `FLUSH` on the same open succeeds.
  - A closed `FileId` names nothing.
- **Tests:** those that send a `READ` or a `WRITE` are written with T7.6b, and the pipe's with T6.3.
  - Golden vectors of `FLUSH` in the SMB codec's suite, and its fuzz.
  - A `CLOSE` with the flag and one without, on a file written since its `CREATE`; one with the flag
    on a delete-on-close file, which has the attributes and leaves no name; and one whose `GetAttr` a
    fault wrapper fails, the flag 0, the fields 0 and the open closed. Catches stale attributes, a
    query made after the delete, and an open left behind by a failed query.
  - The `FileId` of a successful `CLOSE` sent again in a `READ` and a `CLOSE`, both
    `STATUS_FILE_CLOSED` with no service call: catches an entry left in the table.
  - §18's loss row with two opens of one file, the loss made with `memory.New`'s `Content.Lose`:
    catches a loss reported once per file, or twice on one open.
  - The adapter's half of §18's stability row on `memory.New`, a `FLUSH` with a wrapper recording
    `Commit`, and one whose `Commit` fails: catches a `FLUSH` answered without the commit, or
    answered as success over its error. The SMB plan gives this row to T7.6 and T16.2: T7.6b holds
    the `WRITE` flag, and the stalled store and a crash beneath the service need the composed node,
    which is E16's.
  - `CREATE`, `WRITE`, `CLOSE`, `READ` as one chain without a socket, each member passed through
    E1's router with the chain state of the one before and run by the harness: catches a related
    member served after its chain's close.
  - `CREATE`, `READ`, `CLOSE` as one compound served by `core`, the `READ`'s header and data read
    from the joined record: catches a payload lost between the row and the wire.
  - A `CLOSE` whose `Close` a fault wrapper fails once with an error that does not say the open is
    gone, then a second `CLOSE`: catches an entry removed before the open was closed.
  - `FLUSH` then `CLOSE` of a pipe entry, with a wrapper recording every service call, once E6's
    field exists: catches a call made with the pipe's zero `OpenRef`.
  - Epic 5's rows with opens (its R39, for the opens of RFC 14 §12's L52, R53 and R59): two sessions
    holding opens, a `LOGOFF` of one closes its opens alone and the other's still serve. For R59 the two are guest sessions, and
    a dropped connection of one closes its opens alone too. Written with this subtask or with E5's
    T5.4, whichever merges second.
- **Rules:** rule 5; rule 7.

### T7.8 `Adapter` bytes

**Subtask T7.8 estimate: 1 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R32, R35.
- **Deliverables:**
  - The SMB `Adapter` codec: a version and nothing else, and its decoder. Empty bytes, which every
    SMB record carries today (RFC 22 §16.4), decode as the empty state, and nothing calls the encoder
    until a record has something to carry.
- **Acceptance criteria:**
  - An unknown version is refused, and empty bytes are not.
  - SMB's packages import no metadata store, which E2's import test holds.
- **Tests:**
  - A golden value, empty bytes, an unknown version and a fuzz of the decoder: catches a format change
    without a version change, and a record of today refused.
- **Rules:** rule 2.

## 7. Order of work

```mermaid
flowchart LR
  S2(["S2 test foundations in CI"])
  S2 --> T1["T7.1 command structs"]
  S2 --> T2["T7.2a open table"]
  S2 --> T5["T7.3 paths"]
  S2 --> T9["T7.8 Adapter bytes"]
  S2 --> T10["T7.5a create attributes"]
  S2 --> T11["T7.6a lent bytes"]
  E1(["E1's protocol.FileIDs"]) --> T2
  E3(["E3's T3.8, the error table"]) --> T3 & T6 & T7 & T8
  T10 --> T6
  T11 --> T7
  T2 --> T3["T7.2b current and gone"]
  T1 --> T4["T7.4 translation"]
  T1 --> T6["T7.5b CREATE"]
  T3 --> T6
  T4 --> T6
  ST(["the store's named streams, stream rows"]) -.-> T6
  T5 --> T6
  OT(["#9071, the type and symlink fields"]) --> T4 & T6
  OM(["#9072, OverwriteMarkers"]) --> T6
  T1 & T3 --> T7
  T3 --> T8
  T6 --> T7["T7.6b READ and WRITE"]
  T6 --> T8["T7.7 FLUSH and CLOSE"]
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
| 2 | T7.2a (merged, #9047), T7.2b | 4 | S2; E3's T3.8 for T7.2b | the table and every way a request reaches it |
| 3 | T7.3, T7.4 | 6 | PR 1; #9071 for T7.4 | pure translation and parsing of a `CREATE` |
| 4 | T7.5a (merged, #9045) | 1.5 | S2 | the service and the store alone |
| 5 | T7.5b | 5 | PR 1, 2, 3, 4, E3's T3.8, #9071 and #9072; the store's named streams for the stream rows | the first row that opens a file |
| 6 | T7.6a (merged, #9052) | 2 | S2 | the generator and `core` alone |
| 7 | T7.6b, T7.7 | 6 | PR 5, 6, E3's T3.8 | the data path end to end |

## 9. Open points

- **Moved work.** The SMB plan's T7.2 closes the open of a disconnected tree's `CREATE`; the call is
  the handler's, so it is T7.5b's (D3). The opens a `TREE_DISCONNECT` removes are closed by epic 6's
  T6.1c.
- **O1 to O4, settled.** The way `ExtA` reaches the service, the answer for conflicting or
  repeated create contexts, the stream split, and the reuse of a volatile half (the SMB plan's gaps
  28, 30 and 35) are now the RFCs' text
  ([#8787](https://github.com/cubbit/dittofs/pull/8787)), and so are how the names in `ExtA` match
  (R33) and `SET_INFO` `Mode` changing write-through (D1)
  ([#8794](https://github.com/cubbit/dittofs/pull/8794)).
- **O5, settled.** RFC 22 §4.4 gives each guest session a client record of its own and has a null
  session open no file ([#8791](https://github.com/cubbit/dittofs/pull/8791), closing
  [#8776](https://github.com/cubbit/dittofs/issues/8776)).
- **O6, settled.** RFC 17 §3.4 shows `EncodeFileID` returning an error, as the code does.
- **O7 to O12, settled** ([#9044](https://github.com/cubbit/dittofs/pull/9044)):
  - **O7, the id `QFid` carries.** RFC 22 Appendix D gives the 64-bit `Number` as `DiskFileId` and the
    volume serial `FsVolume` reports as `VolumeId` (R12). E8 takes T7.5b's function for the serial.
  - **O8, the type options.** RFC 22 §6.1 maps both (R42) and adds the refusal of a symlink (R43). SMB
    sets `DirectoryOnly`, `NonDirectory` and `RefuseSymlink`, and not `RegularOnly` (RFC 17 §3.0), so
    `FILE_NON_DIRECTORY_FILE` with `FILE_OPEN_REPARSE_POINT` no longer opens a directory.
  - **O9, a `READ` with no byte to answer.** RFC 22 §16.5 has the end-of-file row (R26, R36).
  - **O10, `CREATE`'s `FileAttributes`.** RFC 22 §16.3 maps them (R44). `smb2.create.gentest` is a known
    failure of §18, since `TEMPORARY` and `OFFLINE` are not stored.
  - **O11, the allocation size a `CREATE` asks for.** RFC 22 §9.3 does not report the hint (R16), and §18
    lists `smb2.create.blob` and `smb2.durable-open.alloc-size` as known failures.
  - **O12, the largest file.** It is 2^63 - 1 (R40), and §18 lists `smb2.rw.invalid` as a known failure.
