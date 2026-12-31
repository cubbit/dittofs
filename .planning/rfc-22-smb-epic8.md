# Epic 8: SMB adapter v2 file information, directories and names

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md)
[§9.1](../docs/internals/rfcs/rfc-22-smb.md#9.1%20What%20is%20reported),
[§9.2](../docs/internals/rfcs/rfc-22-smb.md#9.2%20Not%20supported),
[§9.3](../docs/internals/rfcs/rfc-22-smb.md#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files),
[§9.5](../docs/internals/rfcs/rfc-22-smb.md#9.5%20Extended%20attributes),
[§5.1](../docs/internals/rfcs/rfc-22-smb.md) for access-based enumeration,
[RFC 7 §7.9](../docs/internals/rfcs/rfc-7-namespace-metadata.md#7.9%20The%20read-only%20marker%20refuses%20writes%20and%20deletes) and
[§6.5](../docs/internals/rfcs/rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused) for the read-only marker and the file ids,
[§6.1](../docs/internals/rfcs/rfc-22-smb.md) for times set through an open,
[§16.5](../docs/internals/rfcs/rfc-22-smb.md) for the statuses,
[RFC 14 §9.4](../docs/internals/rfcs/rfc-14-open-state.md) for delete on close,
[§12](../docs/internals/rfcs/rfc-22-smb.md#12.%20Names),
[§13](../docs/internals/rfcs/rfc-22-smb.md#13.%20Rename%20and%20delete%20with%20open%20handles),
[§16.3](../docs/internals/rfcs/rfc-22-smb.md#16.3%20Namespace),
[Appendix B](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20B%20%E2%80%94%20private-use%20mapping),
[Appendix E](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20E%20%E2%80%94%20information%20classes) without the security and quota classes, `FsControl` among them,
the reparse row of [Appendix F](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20F%20%E2%80%94%20control%20codes)
and the `QUERY_INFO`, `SET_INFO` and `QUERY_DIRECTORY` rows of
[Appendix G](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20G%20%E2%80%94%20commands%20and%20the%20service%20calls%20they%20make).
[RFC 7 §2.7](../docs/internals/rfcs/rfc-7-namespace-metadata.md#2.7%20Extended%20attributes%20and%20named%20streams) for extended attributes changed by folded name,
[RFC 17 §3.5](../docs/internals/rfcs/rfc-17-vfs.md#3.5%20What%20each%20method%20calls) and
[RFC 19 §3.7](../docs/internals/rfcs/rfc-19-authorization.md#3.7%20Listings%20hide%20what%20the%20caller%20cannot%20read) for the one name listing,
[RFC 20 §4.9](../docs/internals/rfcs/rfc-20-adapters.md) for `Fit` and §6.10 for the `QUERY_INFO` gate.
The epic is [E8 of the SMB plan](rfc-22-smb-plan.md#epic-8---file-information-directories-and-names).

**Track:** C.

**Epic 8 estimate: 13 subtasks, 42 man-days.**

The SMB plan gives this epic 8 subtasks and 22 man-days. The RFCs gained three service calls in
#8794, `ChangeXattrs`, `LookupEntry` and `DeletePending`, so T8.3 is split into T8.3a
(delete pending in the service) and T8.3b (`QUERY_INFO`), T8.4 into T8.4a (extended attributes and
names matched without case) and T8.4b (`SET_INFO`), and T8.6 into T8.6a (the one name listing and
the access-based filter) and T8.6b (`QUERY_DIRECTORY`). T8.3c and T8.3d add service pieces that no
other subtask builds: delete through an open, the open's granted access and the 128-bit file id.
The rest of the difference comes from the sizes of the information classes, the listing and the
name rules.

**Depends on:** synchronisation point S2 (E2 except T2.4 and T2.5). T2.4 before T8.1 and T8.5, E6's T6.1 before the
access-based filter of T8.6a and the loopback rows (they need a tree), and S2b for the stream rows.
E7's open table, `FileId` lookup, path parser and `CREATE` row. E5 for the calls SMB states,
`OpenFilesKeepNames` among them. E3's error table and `ioctl` table. E1's state types, where they
have landed. E13's T13.3a, the change mask of a file's flags, comes before T8.4b closes.

**Blocks:** E11 (a notification spells names as a listing does), E12 (the security and quota classes
go through the `QUERY_INFO` and `SET_INFO` rows) and E13 (the volume serial, the file id digest and the control codes),
each partly. E16.

## 1. Goal

A Windows client can ask what a file and a volume are, change them, list a directory, rename and
link, and see every stored name in a form it can open.

At the end of the epic:

- `QUERY_INFO` answers every file and file system class of Appendix E.1, with no allocation on the
  decode and encode path.
- `SET_INFO` sets times, DOS attributes, end of file, allocation, delete on close, position, mode and
  extended attributes, and refuses what Appendix E.3 refuses.
- `QUERY_DIRECTORY` lists a directory by cursor with MS-FSA wildcards, and finds one name without a
  scan of the directory in the adapter.
- Rename, link, symlinks and stream listing behave as RFC 22 §12 and §13 state.

### 1.1 In scope

- The name mapping of §12.3 and Appendix B, both directions.
- The information class structs, and the `QUERY_INFO`, `SET_INFO` and `QUERY_DIRECTORY` rows.
- Rename and link through `SET_INFO`, and `FSCTL_GET_REPARSE_POINT`.
- `FileStreamInformation`.
- The service calls `ChangeXattrs`, `LookupEntry` and `DeletePending`, their store calls and their
  `memory.New` and `vfstest` implementations, the folded matching of the attributes a create sets,
  and open state's refusal to mark a directory that holds an entry.
- In the service: the delete through an open (the ignore read-only option, the marking open's grant
  at the deferred unlink, the POSIX delete), the open's granted access, the 128-bit file id, the
  name comparison the adapter asks for and the access-based filter of a listing.

### 1.2 Out of scope

- The security and quota information classes, `FsControl` among them: E12. `FsSize` and `FsFullSize`
  only read the caller's quota.
- Object id control codes, sparse, zero data, copy, clone and every control code but the reparse
  codes: E13.
- Snapshot volume serials and file ids, and the §18 file id row: E13.
- `CHANGE_NOTIFY`: E11.
- `CREATE` itself, its contexts and `CLOSE`: E7. This epic adds only what `CREATE` calls for names,
  and the `STATUS_STOPPED_ON_SYMLINK` answer.
- Named stream rename and delete in the service: unowned (§9, O4).

### 1.3 Names used here

- **E1, E2, E3:** the SMB plan's foundations, test foundations and negotiation epics.
- **E5:** sessions.
- **E6:** trees, `IPC$` and the RPC services.
- **E7:** opens and the data path.
- **E8:** file information, directories and names, the epic of this document.
- **E9:** oplocks and leases.
- **E10:** durable and persistent handles, and replay.
- **E11:** byte-range locks and change notification.
- **E12:** security descriptors and quotas.
- **E13:** control codes and Previous Versions.
- **E16:** end-to-end suites green.
- **S1:** E1's exported surface has merged.
- **S2:** the SMB test foundations run in CI.
- **S2b:** the RFC changes for streams and directories have merged; E2's T2.5 follows them.
- **S9:** RFC 22's invariant that SMB keeps nothing durable but the `Adapter` bytes.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
|------|----------|-----|
| rule 1, Independent unit tests, under `-race` | all | Handlers on `memory.New` with `vfstest.Faults`, the one-call rule read from the mutation record, the mappings on vectors. |
| rule 2, Fuzz tests where relevant | T8.1, T8.2, T8.4b, T8.5, T8.6b, T8.7 | Fuzz targets for the name mapping, every class input of `SET_INFO`, the name list of a `FullEa` query, the rename and link targets, the `QUERY_DIRECTORY` pattern and the `GET_REPARSE_POINT` request. T8.3b decodes with T8.2's codecs and T8.8 decodes no new bytes; T8.3a, T8.3c, T8.3d, T8.4a and T8.6a take no bytes from a peer. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | all | No recorder is added to SMB code and no name or path reaches a label, span or log line. Spans are named by RFC 20's `core` from the command. |
| rule 4, Leaks, allocations and profiles | T8.2, T8.3b, T8.4b, T8.5, T8.6b, T8.7, T8.8 | `QUERY_INFO` decode and encode registered at 0 allocations by T8.2 and T8.3b; each pipeline test ends with `adaptertest.CheckLeaks`. No subtask changes the session registry. T8.3b charges an open's path, and `Remove`, `RemoveTree` and `end` give the charge back under the lock of the session's own `FileId` table, which only that session's requests take, so no contention profile. |
| rule 5, Known failures shrink | T8.3b, T8.4b, T8.5, T8.6b, T8.7, T8.8 | A suite test that turns green leaves its `known.yaml` in the same change, and the stream rename failures of §18 stay listed. |
| rule 6, v2 ignores v1 | all | Behaviour comes from RFC 22, MS-SMB2, MS-FSCC and MS-FSA. |
| rule 7, Real dependencies for properties of those dependencies | all | Bytes checked against MS-FSCC examples and Samba captures; client behaviour by smbtorture and Windows. |
| rule 8, Translate, never decide | all | One mutating service call per request; the name, attribute and time mappings are pure functions; no handler branches on a mode or an ACL to allow an operation. |
| rule 9, Code comment conventions | all | Every `decision:` and `ponytail:` marker of §4 sits at its code site. |
| rule 10, A test must be able to fail | all | Every test in §6 names the bug it catches. |
| rule 11, A symbol is exported only if an interface uses it | all | `translate` exports only what `smb/ops` calls; `wire` codecs only what `ops` and the scripted client call. |
| rule 12, Each subtask creates only what it declares | all | Each row, struct and `ioctl` code lands with its first caller. |
| rule 13, Nothing deferred is lost | T8.4b, T8.5, T8.7, T8.8 | §9 names the stream rows, §12.4's set and delete cases, which wait for a call that turns a file into a symlink, and the series this epic does not record, with their owners. |

## 3. Requirements and invariants

Sources are RFC 22 sections unless they name another document.

### 3.1 Names

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A valid UTF-8 name with no reserved character is converted both ways unchanged. | invariant | §12.3 | T8.1 |
| R2 | On a `posix` share a reserved character (a control character, one of `" * : < > ? \ \|`, a trailing space or period) is shown as its private-use code point, and an SMB name holding those points is converted back, U+F028 and U+F029 only in the run of spaces and periods that ends it. U+F02A to U+F07F are ordinary characters there. | MUST | §12.3, App. B | T8.1 |
| R3 | On a `windows` share neither direction maps: a stored name, private-use points included, is shown and stored as it is, and a reserved character a call over NFS gave is seen in its private-use spelling. | invariant | §12.3, RFC 7 §3.8 | T8.1 |
| R4 | A name that is not valid UTF-8, or that the mapping cannot round-trip, is not listed and cannot be opened; a directory holding only such names answers `STATUS_DIRECTORY_NOT_EMPTY` to delete. | MUST | §12.3 | T8.1, T8.3a, T8.4b, T8.6b |
| R5 | A UTF-16 name with an unpaired surrogate is `STATUS_OBJECT_NAME_INVALID`. | MUST | §12.3 | T8.1 |
| R6 | A create, rename or link path is split at `\` into components, and a component at the wire's `:`, before any private-use character is mapped back, so U+F022 never separates a stream. A component ending in `:`, a stream or type on any component but the last, and a type other than `$DATA` (matched without case) are `STATUS_OBJECT_NAME_INVALID`. The base, stream and type are then refused with the same status when the base or stream holds a forbidden character, or the base is a reserved device name of RFC 7 §3.8's list, `CONIN$` and `CON .txt` among them. A stream named `CON` passes, and a name holding Appendix B's points is not refused. | MUST | §12.1, §12.3 | T8.1, T8.5 |
| R7 | On a `posix` share a device name made over NFS is listed and openable, and a trailing space or period sent over SMB is stored; on a `windows` share the second is refused. A name that converts to `.` or `..` is refused. | MUST | §12.3, RFC 7 §3.2 | T8.1 |
| R8 | A stored or stream name over the share's bound is refused `STATUS_OBJECT_NAME_INVALID`. | bound | §16.5, RFC 7 §3.2 | T8.1, T8.5 |

### 3.2 What is reported

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R9 | The file classes `Basic`, `Standard`, `Internal`, `Ea`, `Access`, `Position`, `Mode`, `Alignment`, `All`, `Stream`, `Compression` (always none), `NetworkOpen`, `AttributeTag`, `FullEa`, `Id` and `NormalizedName`, and the file system classes `FsVolume`, `FsSize`, `FsFullSize`, `FsDevice`, `FsAttribute`, `FsObjectId` and `FsSectorSize` (logical 512, physical 4096), are answered in their MS-FSCC layouts. | MUST | §9.1, App. E.1 | T8.2, T8.3b |
| R10 | Every file id reported is RFC 7's `Number`, or the 128-bit id: a 64-bit keyed digest of the `ShareID` under the share's digest key, followed by `Number`. No bit of the `FileID` is in either. A stream reports its base file's id. | MUST | §9.1, §16.3, RFC 7 §6.5 | T8.3d, T8.3b, T8.6b |
| R11 | The volume reports `NTFS`, the flags of E.2 with `CASE_SENSITIVE_SEARCH` only on a case-sensitive share, a maximum component length of 255, and the share name as its label; the volume serial and object id come from the `ShareID`, through the function `CREATE` uses. | MUST | §9.1, App. E.1, E.2 | T8.3b |
| R12 | `FsSize` and `FsFullSize` report the share's usage, or its project's, from `StatFS`, and the caller's quota where one applies, from `Quota` with a zero principal, the caller as the share maps it. | invariant | App. E.1, App. G, RFC 17 §5.6 | T8.3b |
| R13 | Attributes follow §16.3: directory and reparse from the file type; read-only, hidden, system, archive and sparse from their stored markers; `NORMAL` only when none is set and the file is not a directory; the ignored bits are never reported. | MUST | §16.3 | T8.3b, T8.6b |
| R14 | Creation, last access, last write and change times are Birth, Access, Modify and Change; the end of file is `Size` and the allocation size is `Charged` rounded up to 4096. | MUST | §9.3, §16.3 | T8.3b, T8.6b |
| R15 | Short names are empty everywhere and `FileAlternateNameInformation` is `STATUS_OBJECT_NAME_NOT_FOUND`. | MUST | §16.3, App. E.3 | T8.3b, T8.6b |
| R16 | `FileStandardInformation` and `FileAllInformation` report `DeletePending` as the service's `DeletePending` answers it, whichever open set the mark: a disposition set without POSIX semantics marks at once, delete on close when that open closes. | MUST | §13, §16.3, RFC 14 §9.4 | T8.3a, T8.3b |
| R17 | A buffer under a class's fixed part is `STATUS_INFO_LENGTH_MISMATCH`; variable data that does not fit is cut and answered `STATUS_BUFFER_OVERFLOW`, carried as a value of its own and never as a truncated success. A list of streams or extended attributes returns whole entries only. | MUST | §16.5, MS-SMB2 3.3.5.20.1, 3.3.5.20.2, MS-FSA 2.1.5.12 | T8.3b |
| R18 | A class MS-FSCC does not document, and a query-only class on `SET_INFO`, is `STATUS_INVALID_INFO_CLASS`; a documented one that is not supported is `STATUS_NOT_SUPPORTED`. | SHOULD | MS-SMB2 3.3.5.20.1, 3.3.5.21.1 | T8.3b, T8.4b |
| R19 | A query or set of a class that needs a right the open does not hold is `STATUS_ACCESS_DENIED`: read attributes for `Basic`, `All`, `NetworkOpen` and `AttributeTag` queries and write attributes for `Basic` sets; read and write EA for `FullEa`; `DELETE` for rename and disposition; write data for end of file and allocation. The open's right is the granted access its entry carries. | MUST | MS-SMB2 3.3.5.20.1, 3.3.5.21.1 | T8.3d, T8.3b, T8.4b, T8.5 |
| R60 | An open's entry carries the access the service granted it, with `MAXIMUM_ALLOWED` and the generic rights resolved. | invariant | §16.4's `Open.Mode.Access` row, RFC 17 §3.0 | T8.3d |
| R20 | `QUERY_INFO` decode and encode allocate nothing. | bound | RFC 20 §6.10 | T8.2, T8.3b |

### 3.3 Setting information

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R21 | In `FileBasicInformation` zero leaves a time unchanged, -1 suspends that time's automatic update, -2 resumes it, a value below -2 is `STATUS_INVALID_PARAMETER`, and an explicit time sets and suspends it. | MUST | §9.3 | T8.4b |
| R22 | The suspension is held with the open at the file's primary through `SetAttr`, not in the adapter, and lasts as long as the open's record. | MUST | §9.3 | T8.4b |
| R23 | A write through a suspending open does not move `LastWriteTime` or `LastAccessTime`; a write through another open does. | MUST NOT | §9.3 | T8.4b |
| R24 | `ChangeTime` is never suspended: -1 and -2 are accepted and change nothing, and the stored change time moves on every write. | MUST | §9.3 | T8.4b |
| R25 | DOS attributes are set through `SetAttr`; the ignored bits are accepted and dropped. | MUST | §16.3 | T8.4b |
| R26 | On a read-only file or directory, setting delete on close through disposition is `STATUS_CANNOT_DELETE`; `DispositionEx` with the ignore read-only flag through an open holding write attributes succeeds; a rename replacing it is `STATUS_ACCESS_DENIED`; reads, renames of it and attribute and EA sets, clearing included, succeed. | MUST | §16.3, RFC 7 §7.9 | T8.3c, T8.4b, T8.5 |
| R27 | Setting the end of file truncates or extends; an allocation below the end of file truncates to the value rounded up to 4096, never growing the file; one above succeeds and moves neither the end of file nor the reported allocation. | MUST | §9.3 | T8.4b |
| R28 | A disposition without POSIX semantics is one `SetAttr` setting `DeleteOnClose` through the open. While the mark stands, a `CREATE` or a rename of the marked file, and a create, link or rename into a marked directory, are `STATUS_DELETE_PENDING`. | MUST | §13, §16.3, App. G, RFC 14 §9.4 | T8.4b, T8.5 |
| R29 | `Position` makes no service call, and `Mode` makes none until T10.2 adds `AttrChange.WriteThrough`: from then on a set that changes write-through is one `SetAttr` through the open (plan gap 21). Both are held with the open and answered to its own queries, and write-through among them applies to later writes. | MUST | §9.4, App. G | T8.4b, T8.3b |
| R30 | SMB matches extended attribute names without case: one `SET_INFO` is one `ChangeXattrs` with the request's whole list, a set replaces the value of the matching name and keeps its spelling, an empty value removes; an EA through a `FileId` passes the open as `Target.Open`; a query by name takes the first matching name in byte order and a full query shows every name. | MUST | §9.5 | T8.4a, T8.4b, T8.3b |
| R31 | `ChangeXattrs` applies its list in order in one transaction, all or none, with one `Version`, matching by the first upcase table on every share (a name that is not UTF-8 matches only its own bytes); its count and value bounds apply to the result. The attributes a create sets (`CreateArgs.Xattrs`), a `CREATE`'s `ExtA` list among them, are applied by the same rule. `SetXattr`, `RemoveXattr` and `Xattrs` still compare bytes. | MUST | §9.5, RFC 7 §2.7 | T8.4a |
| R32 | A short name or valid data length set is `STATUS_NOT_SUPPORTED`, a volume label set `STATUS_ACCESS_DENIED`, an object id set `STATUS_NOT_SUPPORTED`. | MUST | App. E.3 | T8.4b |
| R52 | A `FileBasicInformation` time or DOS attribute set through an open whose grant holds `FILE_WRITE_ATTRIBUTES`, a mode bit's grant included, stores the client's value, owner or not. | invariant | §6.1 | T8.4b, T8.8 |
| R54 | A disposition set on a directory that holds any entry, one SMB hides included, is `STATUS_DIRECTORY_NOT_EMPTY` and changes nothing; an open with `FILE_DELETE_ON_CLOSE` on it succeeds, and its close succeeds and marks nothing while the directory holds an entry. | MUST | §13, RFC 14 §9.4, MS-FSA 2.1.5.15.3, 2.1.5.5 | T8.3a, T8.4b |
| R57 | A disposition with `FILE_DISPOSITION_POSIX_SEMANTICS` is not delete pending: it unlinks the open's current name at once, and the opens keep the file alive. The refusals of a disposition hold for it: a missing `DELETE`, the read-only marker and a directory that holds an entry. | MUST | RFC 14 §9.4, §16.3, RFC 17 §5.3 | T8.3c, T8.4b |
| R55 | A `FullEa` set through an open of a reparse point is `STATUS_EAS_NOT_SUPPORTED` and makes no call. | MUST | §9.5, MS-FSA 2.1.5.15.6 | T8.4b |
| R56 | A `ChangeXattrs` list whose values together pass the share's value bound, a repeated name counting each time, is refused `ErrInvalid` with `TooBig` and changes nothing; SMB answers `TooBig` with `STATUS_EA_TOO_LARGE`. | MUST | RFC 17 §3.5, §16.5 | T8.4a, T8.4b |

### 3.4 Rename and link

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R33 | A rename or link target is a path from the share root, resolved as a `CREATE`'s. A rename is one `Rename` with the open as `from.Open`, a link one `Link`. | MUST | §13, App. G | T8.5 |
| R34 | The renaming open needs `DELETE`, which every other open of the file must have shared. With `ReplaceIfExists` a target open by anyone is `STATUS_ACCESS_DENIED`; without it an existing target is `STATUS_OBJECT_NAME_COLLISION`. | MUST | §13 | T8.5 |
| R35 | A rename of a directory with an open file or directory directly inside is `STATUS_ACCESS_DENIED`, while the same rename over NFS succeeds; a delete of it is answered by R54. | MUST | §13 | T8.5 |
| R61 | With `ReplaceIfExists` a rename over a directory, or of one over anything, is `STATUS_ACCESS_DENIED`. A link to a name that is taken is `STATUS_OBJECT_NAME_COLLISION` whatever `ReplaceIfExists` says, one of a directory `STATUS_FILE_IS_A_DIRECTORY`, and one of a file with no name left `STATUS_ACCESS_DENIED`; a link's path may start with a backslash, a rename's not. | MUST | §13 | T8.5 |
| R36 | The delete run at the last close carries the grant of the open that set it, a `DELETE` granted through the parent and withdrawn since included, and one refused there leaves the file and is counted. | MUST | §13, RFC 14 §9.4, RFC 7 §7.9 | T8.3c, T8.5 |
| R37 | A rename or disposition through a stream's open that holds `DELETE` is `STATUS_NOT_SUPPORTED`, decided by the service (without it `STATUS_ACCESS_DENIED`, decided by the adapter); a target that starts with `:` or names a stream is `STATUS_NOT_SUPPORTED` from the request alone, except `b::$DATA`, which is `b`. | MUST | §12.1 | T8.4b, T8.5 |

### 3.5 Listing and case

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R38 | `QUERY_DIRECTORY` lists by `ReadDir` cursor, fits whole entries into the client's buffer with `Fit`, and answers every directory class of E.1. A scan also yields `.` and `..`, which no directory stores and `ReadDir` does not return. | MUST | App. E.1, G; RFC 20 §4.9; RFC 7 §3.4 | T8.2, T8.6b |
| R39 | The pattern follows MS-FSA wildcards `*`, `?`, `<`, `>` and `"`. On the first query of an enumeration an empty pattern is `*`; a later query keeps the enumeration's pattern and takes a new one only when it restarts the scan. | MUST | §12.2, MS-FSA 2.1.4.4, 2.1.5.6.3 | T8.6b |
| R40 | A non-empty pattern with no wildcard is answered by one `LookupEntry` of the name unmapped as §12.3 says, never a scan: the entry the scan would have matched, under its stored spelling, and a later query of the same enumeration is `STATUS_NO_MORE_FILES`, unless it restarts the scan. `.` and `..` are answered as a scan answers them. | MUST | §12.2, App. G | T8.6b |
| R41 | Restart, reopen and single entry flags hold; a file that is not a directory is `STATUS_INVALID_PARAMETER`; on either path an open whose grant lacks `FILE_LIST_DIRECTORY` is `STATUS_ACCESS_DENIED`; an output length over `MaxTransactSize` is `STATUS_INVALID_PARAMETER`. | MUST | §12.2, MS-SMB2 3.3.5.18 | T8.6b |
| R42 | The first query on an open with no match is `STATUS_NO_SUCH_FILE`, a later one, a restarted scan included, `STATUS_NO_MORE_FILES`, and a buffer under an entry's fixed part `STATUS_INFO_LENGTH_MISMATCH`. | MUST | MS-FSA 2.1.5.6 | T8.6b |
| R51 | `LookupEntry` answers the one entry a listing of the directory would yield for the name, compared as `Lookup` compares it, under its stored spelling, with the listing's rights, access-based filter and fields; a name the listing would not yield, hidden ones among them, is `ErrNotFound`. | MUST | RFC 17 §3.5, RFC 7, RFC 19 §3.7 | T8.6a |
| R43 | Case rules are the share's; SMB adds no folding and offers no POSIX extensions. Stream names compare without case on every share, folded by the share's upcase table, or by the first table on a case-sensitive share. | MUST | §12.1, §12.2 | T8.6b, T8.8 |
| R58 | On a share with access-based enumeration, `ReadDir` and `LookupEntry` for a call that does not state `ListsEveryEntry` yield only the entries RFC 19 §3.7 lets through. The filter is the service's, never the adapter's. | MUST | §5.1, RFC 19 §3.7 | T8.6a |
| R59 | A wildcard pattern is matched under the share's case rule and a `FullEa` query by name under the first upcase table, with the fold `pkg/vfs` exports: the adapter has no fold of its own and imports no metadata package. | MUST | §9.5, §12.2, §16, RFC 17 §3.0 | T8.4a, T8.3b, T8.6b |
| R44 | `FileStreamInformation` lists `::$DATA` (files only) and `:name:$DATA` for each stream. | MUST | §12.1 | T8.8 |

### 3.6 Reparse points

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R45 | Every `Symlink` is shown with `IO_REPARSE_TAG_SYMLINK` and its reparse buffer, no junction is reported, and every other tag is refused. | MUST | §12.4, App. F | T8.7 |
| R46 | Every `/` of a stored target is shown as `\`, each component spelled as §12.3 spells names, in the buffer and in the symlink error response. | MUST | §12.4 | T8.7 |
| R47 | `SYMLINK_FLAG_RELATIVE` is set exactly when the stored target does not begin with `/`. | MUST | §12.4 | T8.7 |
| R48 | A target with a component SMB hides, or longer than a reparse buffer holds, is `STATUS_IO_REPARSE_DATA_INVALID`, never shown altered. | MUST | §12.4 | T8.7 |
| R49 | The server follows no link: a `CREATE` of one without `FILE_OPEN_REPARSE_POINT` is `STATUS_STOPPED_ON_SYMLINK` with the symlink error response, which stays a failure. | MUST | §12.4, §16.5 | T8.7 |
| R50 | `SET_REPARSE_POINT` and `DELETE_REPARSE_POINT` are `STATUS_NOT_SUPPORTED` and change nothing; no `Unlink` with a `Create` stands in. | MUST NOT | §12.4, App. F, G | T8.7 |
| R53 | An `FSCTL_GET_REPARSE_POINT` with an output buffer under the reparse header is `STATUS_BUFFER_TOO_SMALL`, one that holds the header and not the whole reply `STATUS_BUFFER_OVERFLOW` with what fits, and a file that is no reparse point `STATUS_NOT_A_REPARSE_POINT`. | MUST | §12.4, §16.5, MS-FSA 2.1.5.10.14 | T8.7 |

## 4. Decisions this epic takes

- **D1. The name mapping is one pure function pair in `translate`**, taking the share's name rule,
  `Capabilities.Names`,
  used by the path parser, the listing, the reparse buffer and the notification of E11. One place
  keeps a name spelled the same everywhere. `decision:` at the function.
- **D2. Access rights per information class are a pure table in `translate`, checked by the handler
  against the open's grant.** The class is inside the request, so one operation table row cannot carry
  it; the service still decides every change through the open. A stream's open is checked like any
  other, and one that holds the right for a rename or a disposition is then refused by the service.
  `decision:` at the table.
- **D3. The listing reads pages of `ReadDir` and fits them with `translate.Fit`**, keeping the cursor
  of the last entry sent on the open. Entries hidden or unmatched are skipped before fitting. No
  buffer of unsent entries is kept: they are read again from the cursor. `ponytail:` one `ReadDir`
  again per page; keep the unsent tail on the open if profiles show the re-read.
- **D4. `LookupEntry` and the access-based filter land as one subtask before `QUERY_DIRECTORY`.** The
  one name answer shares the listing's rights and filter, so it is tested against `ReadDir` itself.
  `decision:` at the service call: the listing and the one name answer cannot differ.
- **D5. `ChangeXattrs` lands as its own subtask before `SET_INFO`.** It is a service change with a
  `memory.New` implementation, and the attributes a create sets use the same matching.
- **D6. Delete pending and the non-empty directory are open state's, in T8.3a.** Only the service
  sees every open's mark and every entry, so the adapter asks and never infers. `decision:` at the
  entry read: it counts every entry and checks no right, or a hidden name would be deleted with its
  directory.
- **D7. The adapter asks the service for what only the service knows.** The granted access comes
  back from the open, the 128-bit id's digest and the name fold come from the service, so no key and
  no upcase table is in the adapter.

## 5. Target tree

```text
internal/adapter/translate/
  filenames.go        name mapping, both directions [T8.1]
  attributes.go       attribute bits, class access rights; times in times.go [T8.3b, T8.4b]
pkg/openstate/        DeletePending, the entry check [T8.3a]
pkg/vfs/              DeletePending [T8.3a], delete options [T8.3c], granted access and wide
                      file id [T8.3d], ChangeXattrs and name comparison [T8.4a], LookupEntry [T8.6a]
internal/vfs/         their implementations [T8.3a, T8.3c, T8.3d, T8.4a], LookupEntry and the
                      listing's filter [T8.6a]
pkg/metadata/         the deferred unlink's open grant [T8.3c], the share's file id digest [T8.3d],
                      ChangeXattrs [T8.4a], LookupEntry [T8.6a]
pkg/vfs/vfstest/      Faults, Null and the mutation record [T8.3a, T8.3c, T8.4a, T8.6a]
internal/adapter/smb/
  wire/info.go        information class structs [T8.2]
  wire/dirinfo.go     directory classes [T8.2]
  wire/reparse.go     reparse and symlink error buffers [T8.7]
  protocol/           the open's Access [T8.3d], Position and Mode [T8.4b] fields
  ops/queryinfo.go    QUERY_INFO [T8.3b, T8.8]
  ops/setinfo.go      SET_INFO [T8.4b]
  ops/rename.go       rename and link [T8.5]
  ops/querydir.go     QUERY_DIRECTORY and the pattern match [T8.6b]
  ioctl/reparse.go    the three reparse codes [T8.7]
```

## 6. Subtasks

### T8.1 Name mapping

**Subtask T8.1 estimate: 3 man-days.**

- **Track:** C. **Depends on:** S2, T2.4, E7's path parser and `CREATE` row.
- **Covers:** R1 to R8.
- **Deliverables:** `filenames.go`: stored name to SMB name (shown or hidden) and SMB name to stored
  name, by the share's name rule; the checks on base and stream for create, rename and link, called
  by the path parser so that `CREATE` refuses a name and opens a private-use spelling.
- **Acceptance criteria:**
  - The three cases of §12.3 hold on `posix` and `windows` shares; the mapping is total over any bytes.
  - `a:s:$DATA`, `a:s:$data` and a stream named `CON` pass; `CON:s`, `a:s*t`, a 300 character stream
    name, `CONIN$` and `CON .txt` are refused.
  - `a:`, `a:s:`, `a:s\b` and `a:s:$INDEX_ALLOCATION` are refused; U+F022 in a component starts no
    stream.
  - On a `posix` share `U+F029 U+F029` is refused.
- **Tests:**
  - Vectors of every row of Appendix B both ways, on both rules. Catches a wrong code point or a
    mapping applied on a `windows` share.
  - A table of hidden, refused and accepted names, those of the split among them. Catches a device
    check applied to a stream, a missing superscript device name, or a split after unmapping.
  - A UTF-16 name with an unpaired surrogate: `STATUS_OBJECT_NAME_INVALID`. Catches a replacement
    character stored in its place.
  - On `memory.New`, a name with `:` created by a call stating `SpellsReservedNames` on a `windows`
    share is shown by the mapping as its private-use spelling. Catches a second mapping on top of
    RFC 7's.
  - `CREATE` of `a*b` and of `CON`: `STATUS_OBJECT_NAME_INVALID`; `CREATE` of the private-use
    spelling of a stored name opens that file. Catches a check or a mapping no request reaches.
  - Fuzz: any bytes either hide or round-trip. Catches two stored names shown as one.
- **Rules:** 1, 2, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.2 Information class structs

**Subtask T8.2 estimate: 3 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R9, R20, R38.
- **Deliverables:** tagged structs of the file, file system and directory classes, and the inputs of
  the set classes and the name list of a `FullEa` query, with their codecs.
- **Acceptance criteria:**
  - Every class of E.1 but the security, quota and `FsControl` ones encodes and decodes; `QUERY_INFO` codec at 0
    allocations in `unit/adapter-allocs`.
- **Tests:**
  - Golden bytes from MS-FSCC examples and Samba captures for each class. Catches a wrong offset or
    padding.
  - Fuzz every input decoder. Catches a panic or an allocation past the request's length.
  - The allocation gate. Catches a boxed value on the query path.
- **Rules:** 1, 2, 3, 4, 6, 7, 8, 9, 10, 11, 12.

### T8.3a Delete pending in the service

**Subtask T8.3a estimate: 2 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R4, R16, R54.
- **Deliverables:** `Opens.DeletePending`, `Deps.Entries` and `ErrNotEmpty` in open state,
  `HasEntries` over the store wired where `openstate.New` is built, the node and `memory.New`,
  `DeletePending(ctx, c Call, h Handle) (bool, error)` on the attributes interface, its error
  mapping, and the `Faults` and `Null` support.
- **Acceptance criteria:**
  - A set disposition on a directory holding any entry is refused `ErrNotEmpty`; clearing is
    never refused for the entries it holds, and a read-only refusal is decided first.
  - A close with delete on close marks nothing while the directory holds an entry, on every close
    path.
  - `DeletePending` is true whichever open made the mark, and false for an open that asked delete on
    close and has not closed.
- **Tests:**
  - Set disposition on a directory with a visible child and with only a name SMB hides, then create
    inside: refused, not pending, create succeeds. Catches the listing's filter used for emptiness.
  - Open with delete on close and close, timeout and revoke: the directory stays. Catches the check
    on one close path only.
  - The same three paths on an empty directory: it is removed. Catches an entry read that always
    answers that there is one.
  - Mark through one open, read through another; an unclosed delete-on-close open reads false.
    Catches the flag of one open reported for the file.
  - A create into the directory held between the entry read and the mark of a set disposition: it
    waits, then is refused. Catches the read and the mark outside the directory's admission lock
    (RFC 14 §9.4).
  - A failing entry read: the set fails, the close marks nothing. Catches an error read as empty.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.3c Delete through an open in the service

**Subtask T8.3c estimate: 3.5 man-days.**

- **Track:** C. **Depends on:** S2, T8.3a.
- **Covers:** R26, R36, R57.
- **Deliverables:** `AttrChange.IgnoreReadOnly` and `AttrChange.DeleteNow` (RFC 17 §5.3), the first
  honoured where the service refuses a read-only file today; the store's `Unlink` taking the marking open's grant (RFC 7 §11.1's
  `OpenGrant`, with its `IgnoreReadOnly`), and the deferred unlink passing it in place of resolving the principal afresh; the
  unlink at once of the open's current name; `memory.New`, `Faults` and `Null` support.
- **Acceptance criteria:**
  - With the option, through an open holding `FILE_WRITE_ATTRIBUTES`, a read-only file is marked and
    removed at its close; without either it is refused.
  - A mark set before the read-only marker is not refused at the close.
  - A `DELETE` granted through the parent still removes the name after that grant is withdrawn.
  - A POSIX delete removes the name while other opens stay open, and sets no delete pending.
  - Either field without `DeleteOnClose` true, `DeleteNow` beside a change other than these, and
    `DeleteNow` through a named stream's open, are each `ErrInvalid`.
- **Tests:**
  - Open with `DELETE` granted only by the parent's delete child, set disposition, withdraw it,
    close: the name is gone. Catches the principal resolved afresh. No privilege is involved.
  - The option with and without `FILE_WRITE_ATTRIBUTES`, and a plain mark on a read-only file.
    Catches the option ignored or honoured for any open.
  - Mark, then set the read-only marker, then close. Catches the marker refusing an accepted mark.
  - A POSIX delete with a second open: lookup is not found, the second open reads, `DeletePending` is
    false, and a create of the name succeeds. Catches the delete held to the last close.
  - A POSIX delete on a directory with an entry, on a read-only file without the option, and through
    an open without `DELETE`: each refused.
    Catches a second path without the checks.
  - A remove through a stream's open, at open state: refused. Catches the base file's name unlinked.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.3d Granted access and the 128-bit file id

**Subtask T8.3d estimate: 2.5 man-days.**

- **Track:** C. **Depends on:** S2. E7's T7.5b adds `protocol.Open`'s `Access` and makes `CREATE` keep
  the granted access there. Whichever of this
  and E6's T6.1 merges second makes `TREE_CONNECT` keep the digest on the tree.
- **Covers:** R10, R19, R60.
- **Deliverables:** `OpenResult.Granted` (RFC 17 §3.0), on a reconnect and a replay too, which the entry's `Access` is set
  from (O15); the digest of the `ShareID` under the share's digest key
  (RFC 7 §6.5), answered by `StatFS` as `FilesystemInfo.FileIDHigh` and kept on `protocol.Tree` (O15).
- **Acceptance criteria:**
  - An open asking `MAXIMUM_ALLOWED` carries the resolved mask, never the bit.
  - The 128-bit id of a file is the same after a restart, differs between two shares and ends in the
    file's `Number`.
  - The share's digest key leaves the service in no result, log or label.
  - A reconnect and a replay answer the access stored with the open, after an ACL change too.
- **Tests:**
  - `MAXIMUM_ALLOWED` and a narrower request on one file: the two entries' masks. Catches the
    requested mask or `MaximalAccess` kept as the grant.
  - The digest before and after a restart. Catches a key minted per process.
  - Two `ShareID`s under one key, and one fixed vector. Catches a digest that leaves out the `ShareID`,
    which two shares, each with its own key, would not show.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.4a ChangeXattrs and name comparison in the service

**Subtask T8.4a estimate: 4 man-days.**

- **Track:** C. **Depends on:** S2. Whichever of this and E7's T7.5 merges second
  makes the create apply its attributes by this rule (`CreateArgs.Xattrs`), and whichever of this and
  E6's T6.1 merges second makes `TREE_CONNECT` keep `Fold` and `Names` on the tree.
- **Covers:** R30, R31, R56, R59.
- **Deliverables:** `ChangeXattrs(ctx, c Call, t Target, xs []Xattr) (WCC, error)` on the
  attributes interface, the metadata store's `Files.ChangeXattrs` and `memory.New`, and the `Faults`,
  `Null` and mutation record support; where E7's T7.5 has landed, its create applying its attributes
  by the same rule; and `vfs.FoldRule`, `vfs.FoldUpcase`, `Capabilities.Fold` and `Capabilities.Names` (RFC 17 §3.0), with
  the upcase fold answering a name that is not UTF-8 unchanged (RFC 16 §4.6), where today it still
  folds that name's valid letters.
- **Acceptance criteria:**
  - All or none, one `Version`, folded by the first upcase table, first stored spelling kept, empty
    value removes every match.
  - It refuses the names, values and counts `SetXattr` refuses, over the whole result.
  - `A.TXT` and `a.txt` fold alike under an upcase rule and not under a case-sensitive one.
- **Tests:**
  - Storetest rows: replace keeps spelling; remove of two names differing in case; a list whose last
    entry is over the bound changes nothing. Catches a partial apply or a byte compare.
  - A list whose values pass the bound only together, one name repeated among them: `TooBig`,
    nothing changes. Catches a bound checked value by value.
  - A non-UTF-8 stored name is matched only by its own bytes: `a` 0xFF is not `A` 0xFF. Catches a fold
    of the valid letters around invalid bytes, which the fold's test expects today.
  - Comparison rows under both rules, one with a letter Go upcases and the table leaves alone, such as
    the long s. Catches Go's case folding used in its place.
  - One `ChangeXattrs` is one entry of the mutation record. Catches a loop of `SetXattr`.
  - Where create attributes exist, a create with two differing in case stores one, the first spelling
    with the last value.
    Catches a create that still compares bytes.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.3b QUERY_INFO

**Subtask T8.3b estimate: 4.5 man-days.**

- **Track:** C. **Depends on:** T8.1, T8.2, T8.3a, T8.3d, T8.4a, E7's `FileId` lookup.
- **Covers:** R9 to R20, R29, R30, R59.
- **Deliverables:** the file and file system classes of `ops/queryinfo.go`: `GetAttr`, `StatFS`,
  `Quota`, `Streams`, `XattrSizes`, `XattrValues` and `DeletePending` calls, `Quota` answering for
  the caller when its principal is zero (RFC 17 §5.6), the attribute mapping, the class
  access table checked against the open's `Access`, and
  §16.3's golden file of attribute bits, times and ids.
- **Acceptance criteria:**
  - Each class makes only the read-only calls Appendix G names for it, `All`'s `XattrSizes` and the
    `Quota` of `FsSize` and `FsFullSize` among them.
  - `Access`, alone and in `All`, is the open's `Access` with no service call.
  - `NormalizedName` and `All` spell names through T8.1.
  - No 8 byte window of the `FileID` appears in any reported id.
  - `FullEa` by name matches with `vfs.FoldUpcase` and returns the first match in byte order;
    the full query lists every name.
- **Tests:**
  - Each class on `memory.New` against its golden bytes. Catches `Charged` not rounded, a wrong time
    field or a stale attribute bit.
  - Query ids for a file and check the `FileID` is absent. Catches the handle leaking.
  - `FsSize` and `FsFullSize` for a caller whose quota is tighter than the share's, for one whose limit
    is under the share's total while the share has less free than the quota leaves, and on a share
    that squashes all. Catches the share's numbers reported alone, the total and the free space taken
    from one source, or the signed-in user's quota.
  - `Access` through an open for read alone, after the file's ACL grants more and then less: the
    open's grant each time. Catches the caller's rights of now reported.
  - `FileAlternateNameInformation`: `STATUS_OBJECT_NAME_NOT_FOUND`. Catches a short name made up.
  - Buffers one byte under the fixed part and one byte under the whole answer. Catches a truncated
    success.
  - Each class through an open lacking its right. Catches a missing access check.
  - An error from `vfstest.Faults` on each call. Catches a swallowed service error.
  - `All` on a file with extended attributes reports their size. Catches an EA size left at zero.
  - `Standard` and `All` through a second open after a set disposition report `DeletePending` 1.
    Catches the querying open's own flag.
  - An undocumented and an unsupported class: each status of R18. Catches one status for both.
  - §16.3's golden file, request to neutral call to reply, and a property test that every input of
    each decoded field maps to a value or a named refusal. Catches a default standing for a value
    the table lacks.
- **Rules:** 1, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12.

### T8.4b SET_INFO

**Subtask T8.4b estimate: 4 man-days.**

- **Track:** C. **Depends on:** T8.2, T8.3a, T8.3b, T8.3c, T8.3d, T8.4a and E13's T13.3a (the
  change mask of a file's flags).
- **Covers:** R4, R18, R19, R21 to R30, R32, R37, R52, R54, R55, R56, R57.
- **Deliverables:** `ops/setinfo.go` for `Basic`, `EndOfFile`, `Allocation`, `Disposition`,
  `DispositionEx`, `Position`, `Mode` and `FullEa`, and the `Position` and `Mode` fields on
  `protocol.Open` that hold the two (O15). A time set passes the open in `Target.Open`: the service
  already stores it on the open's grant. A `Basic` set names in the change mask only the attributes it
  carries.
- **Acceptance criteria:**
  - Each request makes at most one mutating call; `Position` makes none, and `Mode` none until T10.2
    adds `AttrChange.WriteThrough` (R29).
  - A -1 time suspends at the primary; the adapter keeps no time state.
  - The refusals of E.3 and the read-only attribute rules hold.
- **Tests:**
  - -1 on `LastWriteTime`, write through that open and through another: only the second moves it; -1
    on `ChangeTime` and an NFS `GETATTR` sees it move. Catches suspension in adapter memory.
  - -2 after -1, then a write: the time moves. An explicit time, then a write: it stays. Catches -2
    ignored, or an explicit time that does not suspend.
  - A group member who is not the owner sets a past `LastWriteTime` through an open granted write
    attributes: stored, and so is a DOS attribute set with it. Catches the owner rule applied to
    either. The same set through an open without write attributes: `STATUS_ACCESS_DENIED`, neither
    stored. Catches one of the two stored.
  - `Mode` with write-through, then a write through that open asks for stable data, run when E7's
    `WRITE` row (T7.6) has landed. Catches the mode held and never applied.
  - A `Basic` set of the hidden attribute on a sparse file: the sparse flag stays. Catches a set that
    replaces every flag.
  - A short name, valid data length, volume label and object id set: each status of R32. Catches one
    status used for all four.
  - Delete on close on a read-only directory: `STATUS_CANNOT_DELETE`. Catches a check on files only.
  - Allocation past the end: size and `space_used` unchanged. Catches a promised reservation.
  - The §18 read-only rows but the rename over, which T8.5 runs. Catches a disposition that deletes
    a read-only file.
  - Each set class through an open lacking its right: `STATUS_ACCESS_DENIED`, no mutating call.
    Catches a missing access check.
  - End of file below and above the size; allocation 5000 on a 10000 byte file leaves 8192. Catches
    a truncate to the unrounded value, or an extend that is dropped.
  - A zero time, then a query: unchanged. A time of -3: `STATUS_INVALID_PARAMETER`. A query-only
    class set: `STATUS_INVALID_INFO_CLASS`. Catches zero stored as 1601.
  - Disposition on a directory with a child, and on one holding only a name SMB hides:
    `STATUS_DIRECTORY_NOT_EMPTY`. Catches `ErrNotEmpty` mapped to another status.
  - A `FullEa` set through an open of a symlink: `STATUS_EAS_NOT_SUPPORTED`, no call. Catches the
    set reaching the service.
  - A `FullEa` list whose values together pass the bound: `STATUS_EA_TOO_LARGE`. Catches `TooBig`
    answered `STATUS_INVALID_PARAMETER`.
  - Two EAs differing in case in one request leave one. Catches one `SetXattr` per entry.
  - A stream open with `DELETE` sets disposition: `STATUS_NOT_SUPPORTED`, run when the service lists
    and creates streams (§9, O4). Catches the adapter deleting a stream.
  - `DispositionEx` with POSIX semantics on an open file: the name is gone before the close, and
    `Standard` reports no link and `DeletePending` 0. Catches the flag dropped.
  - A `FullEa` list with a name or `Flags` MS-FSCC 2.4.16 does not allow, behind an entry that is well:
    `STATUS_INVALID_EA_NAME`, no call. Catches a name stored that MS-FSA refuses.
  - A `FullEa` chain cut short: `STATUS_EA_LIST_INCONSISTENT` (MS-SMB2 3.3.5.21.1), no call. Catches the
    status of any other body that does not decode.
  - Fuzz the set inputs. Catches a panic on a short `FullEa` chain, and a refused set that changed the
    file.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

### T8.5 Rename and link

**Subtask T8.5 estimate: 3 man-days.**

- **Track:** C. **Depends on:** T2.4, T8.1, T8.3a, T8.3c, T8.4b, E5's `OpenFilesKeepNames`, E7's `CREATE` and
  `CLOSE`, and E6's T6.1 for the loopback row.
- **Covers:** R6, R8, R19, R26, R28, R33 to R37, R61.
- **Deliverables:** `ops/rename.go`: target parsed by the `CREATE` path parser, one `Rename` or `Link`.
- **Acceptance criteria:**
  - A replace of an open target and a rename of a directory with an open child are refused over SMB;
    the same over NFS succeeds.
  - A target naming a stream, `b::$DATA` aside, never reaches `Rename`.
  - A target `b:`, `b::$INDEX_ALLOCATION` or `d:s\b` is `STATUS_OBJECT_NAME_INVALID`.
- **Tests:**
  - Over loopback, rename a directory with a file directly inside it open: `STATUS_ACCESS_DENIED`
    over SMB, success over NFS. Catches `OpenFilesKeepNames` not set, or `STATUS_SHARING_VIOLATION`.
  - A link, then a write through one name read through the other; a link to a forbidden name is
    refused. Catches a link sent as a rename, or a link name left unchecked.
  - Create, link and rename into a directory marked delete on close: `STATUS_DELETE_PENDING`. Catches
    another status or an entry added to it.
  - `ReplaceIfExists` with an open and with a closed target, and without it. Catches the two statuses
    swapped.
  - As an administrator with backup intent, delete on close and close on a file whose DACL excludes
    them; then make the delete fail: the `CLOSE` succeeds, the file stays and
    `vfs_deferred_unlink_refusals_total` (RFC 17 §7) rises. Catches the grant dropped at close.
  - Rename and link to each invalid target above: `STATUS_OBJECT_NAME_INVALID`, no call. Catches the
    split rules applied to `CREATE` alone.
  - Target `:other`: `STATUS_NOT_SUPPORTED` with no call recorded. Catches the existence of the
    target leaking. A rename to
    `b::$DATA` names the file `b`. Catches the default stream refused as a stream.
  - Rename over a read-only file: `STATUS_ACCESS_DENIED`, both files unchanged. Catches the marker
    ignored on a replace.
  - Rename through an open without `DELETE`: `STATUS_ACCESS_DENIED`, the name unchanged. Catches a
    rename that checks no right.
  - With `ReplaceIfExists`, a file over a directory and a directory over an empty one:
    `STATUS_ACCESS_DENIED`, every name kept. Catches an empty directory replaced, as POSIX has it.
  - Link a directory, and to a name that is taken with `ReplaceIfExists`: `STATUS_FILE_IS_A_DIRECTORY`,
    `STATUS_OBJECT_NAME_COLLISION`. Catches another status, or the name taken from its file.
  - Fuzz the target. Catches a path escaping the share root.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

### T8.6a LookupEntry and the access-based filter in the service

**Subtask T8.6a estimate: 4.5 man-days.**

- **Track:** C. **Depends on:** S2, and E6's T6.1 for the share's flag.
- **Covers:** R51, R58.
- **Deliverables:** `LookupEntry(ctx, c Call, dir Handle, name []byte, want EntryFields)` on the
  namespace interface, `Namespace.LookupEntry` in the metadata store and `memory.New`, the `Faults`
  and `Null` support, and the access-based filter of RFC 19 §3.7 in `ReadDir`, which lists every
  entry today, and in `LookupEntry`.
- **Acceptance criteria:**
  - For every name a listing yields it returns that entry; for every other it is `ErrNotFound`.
  - It is authorised as the listing is, not as `Lookup` is, and applies the access-based filter.
  - On an access-based enumeration share a call not stating `ListsEveryEntry` lists only the
    entries whose file itself grants the caller read data, read attributes, read extended
    attributes and read the ACL, all four, by its ACL, its mode or its owner's implicit rights; the
    directory's list right does not count as read attributes, and a privileged caller is listed
    every entry (RFC 19 §3.7). It pages with no entry lost or repeated.
- **Tests:**
  - A property test over names known to trouble SMB clients: `LookupEntry` and a full `ReadDir`
    return the same entry. Catches a different fold or the caller's spelling returned.
  - On an access-based enumeration share, a hidden name is `ErrNotFound`. Catches the filter skipped.
  - `ReadDir` of one directory with `SMBCaps` and with `NFSv3Caps`, the share asking the filter and
    not. Catches an unfiltered listing, or NFS filtered.
  - A file whose ACL lacks any one of the four rights is hidden. Catches a filter that any one
    satisfies, or one on read data alone.
  - Small pages with filtered entries at a page edge. Catches a cursor lost on a skipped entry.
  - A caller with search but no list right on the directory is refused. Catches `Lookup`'s rights used.
  - Storetest rows for case-sensitive and case-insensitive shares. Catches a byte compare.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.6b QUERY_DIRECTORY

**Subtask T8.6b estimate: 4 man-days.**

- **Track:** C. **Depends on:** T8.1, T8.2, T8.3b, T8.4a, T8.6a.
- **Covers:** R4, R10, R13 to R15, R38 to R43, R59.
- **Deliverables:** `ops/querydir.go`: cursor on the open, the MS-FSA pattern match over
  names folded by `Capabilities.Fold`, `.` and `..` added to a scan (`.` by `GetAttr`, `..` by `Lookup`, left out where that is `ErrAccess`), `Fit`, the one name path.
- **Acceptance criteria:**
  - A directory of 2,000 entries lists each once across pages, hidden names skipped.
  - A non-empty pattern with no wildcard makes one `LookupEntry` and no `ReadDir`; an empty one lists.
  - A reparse point's entry carries its tag in the class's reparse tag field, and in the extended
    attribute size only for a class without one (MS-FSCC 2.4).
- **Tests:**
  - `readme` against a stored `README`, on a share that compares case and one that does not: not
    found and the stored spelling. Catches folding added by SMB.
  - A symlink listed by `IdExtdDirectory` and by a class without a reparse tag field: the tag is in
    the tag field for the first and in the extended attribute size for the second. Catches the field left at zero, or the tag put in both.
  - `*.TXT` against a stored `a.txt` on a share that compares case and one that does not. Catches a
    byte compare in the pattern match.
  - A scan of a subdirectory and of the share's root yields `.` and `..` once, and only `.` for a
    caller who may list and not traverse. Catches them missing, or the whole listing refused.
  - List 2,000 entries with a small buffer. Catches an entry lost or repeated at a page edge.
  - Wildcard vectors from MS-FSA and Samba, and the empty pattern. Catches `<`, `>` and `"` treated
    as literals, or an empty pattern matching nothing.
  - A probe on a `posix` share for a stored name holding `:`, sent in its private-use spelling, then
    a restarted query. Catches the name not unmapped, or the restart answered `STATUS_NO_MORE_FILES`.
  - A probe for one name, then a second query. Catches a scan, or the entry answered twice.
  - A probe and a scan on an open without `FILE_LIST_DIRECTORY`. Catches the check on one path only.
  - `.` and `..` probed. Catches `ErrNotFound` for names no directory stores.
  - A directory holding only hidden names lists empty. Catches a hidden name listed.
  - On an access-based enumeration share, probe a name the caller cannot read:
    `STATUS_NO_SUCH_FILE`. Catches the one name path bypassing the filter.
  - A second query with another pattern and no restart keeps the first; a restarted scan with no
    match is `STATUS_NO_MORE_FILES`. Catches the pattern replaced mid-scan.
  - A name with `:` created over NFS on a `posix` share lists as its private-use spelling.
    Catches a listing that skips the mapping.
  - Each status of R41 and R42. Catches `STATUS_NO_MORE_FILES` on the first empty scan.
  - smbtorture `smb2.dir`, run once `dfs` serves SMB. Catches a resume, restart or buffer limit a
    client sees and a handler test misses.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12.

### T8.7 Reparse points

**Subtask T8.7 estimate: 2 man-days.**

- **Track:** C. **Depends on:** T8.1, E3's `ioctl` table, E7's `CREATE` row.
- **Covers:** R45 to R50, R53.
- **Deliverables:** `GET_REPARSE_POINT`, the two refused codes, the symlink error response on
  `CREATE`, `wire/reparse.go`.
- **Acceptance criteria:**
  - `../a/b` shows `..\a\b` with the relative flag, `/srv/x` shows `\srv\x` without it.
- **Tests:**
  - The two targets above from links made over NFS. Catches `/` shown or every target absolute.
  - A target with a non-UTF-8 component: `STATUS_IO_REPARSE_DATA_INVALID`. Catches an altered target.
  - On a `posix` share a target component holding a reserved character is shown in its private-use
    spelling. Catches the buffer skipping the mapping.
  - `CREATE` with and without `FILE_OPEN_REPARSE_POINT`. Catches a followed link or a success status.
  - Set and delete on a file: `STATUS_NOT_SUPPORTED`, file unchanged. Catches an `Unlink` and
    `Create`.
  - An output buffer under the header, one over it and under the reply, and a plain file: each
    status of R53. Catches one status for all three.
  - Fuzz the request. Catches a panic on a short input.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

### T8.8 Streams and the suite rows

**Subtask T8.8 estimate: 2 man-days.**

- **Track:** C. **Depends on:** T8.3b, T8.4b, T8.5, T8.6b, T8.7, S2b, and T2.5 for the stream rows.
- **Covers:** R43, R44, R52.
- **Deliverables:** `FileStreamInformation` from `Streams`; the §18 rows of §9's classes, times and EA names (§9.5),
  §12, §13 and §16.3's read-only attribute and delete of a directory, the SMB half of §6.1's times through an open, and §16.6's non-failure in a chain, run on `memory.New`.
- **Acceptance criteria:**
  - A directory lists no `::$DATA`; stream names differing in case are one stream.
  - The §18 rows this subtask owns are run on `memory.New`; the smbtorture suites wait for `dfs` to
    serve SMB.
- **Tests:**
  - A file and a directory with no named stream: the file lists `::$DATA`, the directory nothing.
    Catches a directory given a default stream.
  - The §18 rows named under Deliverables, on `memory.New`. Catches a row of one subtask broken by
    another.
  - A non-failure in a chain, as §16.6 writes it. Catches a related `CLOSE` refused after a
    `QUERY_INFO` that answers `STATUS_BUFFER_OVERFLOW`.
  - A file and a directory with streams, run when the service lists them (§9, O4). Catches a wrong
    name form.
  - Two streams differing only in case, on a share that compares case: one stream, under the same
    wait. Catches stream names compared byte for byte.
  - smbtorture `smb2.getinfo`, `smb2.setinfo`, `smb2.dir` and `smb2.streams`, run once `dfs` serves SMB. Catches a class left unimplemented.
- **Rules:** 1, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

## 7. Order of work

```mermaid
flowchart LR
  S2(["S2 test foundations in CI"])
  S2b(["S2b stream and directory RFC changes"])
  S2 --> T3a["T8.3a delete pending"]
  T3a --> T3
  T3a --> T4b
  T3a --> T3c["T8.3c delete through an open"]
  S2 --> T3c
  T3c --> T4b
  T3c --> T5
  S2 --> T3d["T8.3d granted access, file id"]
  T3d --> T3
  T3d --> T4b
  T4a --> T3
  T4a --> T6
  E6 --> T6a
  T3a --> T5
  T25(["T2.5 of E2"]) --> T8
  S2 --> T2["T8.2 class structs"]
  S2 --> T4a["T8.4a ChangeXattrs"]
  S2 --> T1["T8.1 name mapping"]
  T24(["T2.4 service changes of E2"]) --> T1
  T24 --> T5
  T1 --> T3["T8.3b QUERY_INFO"]
  T2 --> T3
  T3 --> T4b["T8.4b SET_INFO"]
  T4a --> T4b
  T4b --> T5["T8.5 rename and link"]
  T3 --> T6["T8.6b QUERY_DIRECTORY"]
  S2 --> T6a["T8.6a LookupEntry"]
  S2b --> T8
  T6a --> T6
  T1 --> T7["T8.7 reparse points"]
  T5 --> T8["T8.8 streams and suite rows"]
  T6 --> T8
  T7 --> T8
  E3(["E3 error and ioctl tables"]) --> T7
  E5(["E5 sessions"]) --> T5
  E7(["E7 opens and CREATE"]) --> T3
  E6(["E6 T6.1 trees"]) --> T5
  E13(["E13 T13.3a flags mask"]) --> T4b
  E7 --> T1
  E7 --> T7
  classDef sync fill:none,stroke:#888,stroke-width:2px
  class S2,S2b,T25,E3,E5,E6,E7,E13 sync
```

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| PR | Subtasks | Man-days | After | Why together |
|----|----------|----------|-------|--------------|
| 1 | T8.3a, T8.3c | 5.5 | S2 | delete on close in the service |
| 2 | T8.3d, T8.4a | 6.5 | S2 | what a query asks the service for |
| 3 | T8.6a | 4.5 | S2, E6 | the listing's two service changes |
| 4 | T8.1, T8.2 | 6 | S2, T2.4, E7 | pure mappings and codecs |
| 5 | T8.3b | 4.5 | PR 1, 2, 4, E7 | the first row that reports a file |
| 6 | T8.4b, T8.5 | 7 | PR 1, 5, E5, E6, E13 | every change through `SET_INFO` |
| 7 | T8.6b | 4 | PR 3, 5 | the listing |
| 8 | T8.7 | 2 | PR 4, E3, E7 | reparse points |
| 9 | T8.8 | 2 | PR 6, 7, 8, S2b, T2.5 | streams and the suite rows |

## 9. Open points

- **O1.** A junction, and storing a symlink target set over SMB, wait for a call that turns a file
  into a symlink and back (§12.4). Owner: the pull request that adds that call to RFC 7 and RFC 17.
- **O2.** RFC 22 states no access right per information class; R19 takes them from MS-SMB2.
- **O3. Settled** for `QUERY_DIRECTORY` by MS-FSA 2.1.4.4 and 2.1.5.6.3, with
  [RFC 22 §12.2](../docs/internals/rfcs/rfc-22-smb.md#12.2%20Case): an invalid pattern is
  `STATUS_OBJECT_NAME_INVALID`. The statuses of an empty or too small extended attribute reply are
  checked by T8.3b against MS-FSA 2.1.5.12.
- **O4.** The service neither lists nor creates a named stream (no RFC names the call that creates
  one), so the stream rows of T8.4b, T8.5 and T8.8 run once it does. A stream's rename
  also needs the error table to tell its `ErrInvalid` from another's, which RFC 20 §4.5's key cannot
  today; a disposition's only `ErrInvalid` is a stream's, so its handler answers it. `Streams` answers `[]File`, and a `File` has no stream name, so `FileStreamInformation` also
  needs the call to answer names. Owner: unowned; the table key is E3, E7, E8 and E9's.
- **O5.** The volume serial derivation is stated by no RFC; this epic reports the value of the
  function `CREATE` uses.
- **O8.** `smb_names_hidden_total` (§19) counts what only SMB sees, and RFC 20 §10 has `core` record
  every metric: this epic records none until one of them says who does (E5, E8, E9 and E10's).
  `adapter_translation_refused_total` and `adapter_record_decode_failures_total` come with `translate`
  (E7, E8 and E12): no subtask here records them, and they land with the first of those epics whose
  code reaches RFC 20's recorder.
- **O9. Settled** by [RFC 22 §12.2](../docs/internals/rfcs/rfc-22-smb.md#12.2%20Case): a buffer that holds
  an entry's fixed part and not its first name is `STATUS_INFO_LENGTH_MISMATCH`, from what Samba
  answers and without the Windows capture this point asked for.
- **O10. Settled** by [RFC 17 §5.3](../docs/internals/rfcs/rfc-17-vfs.md#5.3%20Open%20and%20close): `AttrChange.IgnoreReadOnly`
  and `AttrChange.DeleteNow` beside `DeleteOnClose`; RFC 22 §16.3 maps every `DispositionEx` flag.
- **O11. Settled** by [RFC 22 §12.2](../docs/internals/rfcs/rfc-22-smb.md#12.2%20Case) (`.` and `..`) and its Appendix G
  (`Quota` for `FsSize` and `FsFullSize`), with [RFC 17 §5.6](../docs/internals/rfcs/rfc-17-vfs.md#5.6%20Quota) for whose quota.
- **O12. Settled** by [RFC 7 §6.5](../docs/internals/rfcs/rfc-7-namespace-metadata.md#6.5%20A%20protocol%27s%20numeric%20file%20id%20is%20a%20stored%20number%2C%20never%20reused):
  the share's digest key, already in its record, keys the digest; no installation secret is added.
  `StatFS` answers the digest as `FilesystemInfo.FileIDHigh`.
- **O13. Settled** by [RFC 17 §3.0](../docs/internals/rfcs/rfc-17-vfs.md#3.0%20Value%20types): `OpenResult.Granted`. The
  `Access` class answers it, with no service call (RFC 22 Appendix G).
- **O14. Settled** by [RFC 17 §3.0](../docs/internals/rfcs/rfc-17-vfs.md#3.0%20Value%20types): `pkg/vfs` exports the
  store's `FoldRule` with its `Fold`, and `Capabilities.Fold` is the share's.
- **O15.** Epic 1's document lets the owner of `protocol.Open` add fields, and an epic it names; it
  names E6 and not E8. E7's or epic 1's document has to allow the `Access`, `Position` and `Mode`
  fields, and E6's the `FileIDHigh`, `Fold` and `Names` fields of `protocol.Tree`.
