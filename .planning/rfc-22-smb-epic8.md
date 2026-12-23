# Epic 8: SMB adapter v2 file information, directories and names

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md)
[§9.1](../docs/internals/rfcs/rfc-22-smb.md#9.1%20What%20is%20reported),
[§9.2](../docs/internals/rfcs/rfc-22-smb.md#9.2%20Not%20supported),
[§9.3](../docs/internals/rfcs/rfc-22-smb.md#9.3%20Timestamps%2C%20allocation%20and%20sparse%20files),
[§9.5](../docs/internals/rfcs/rfc-22-smb.md#9.5%20Extended%20attributes),
[§6.1](../docs/internals/rfcs/rfc-22-smb.md) for times set through an open,
[§16.5](../docs/internals/rfcs/rfc-22-smb.md) for the statuses,
[RFC 14 §9.4](../docs/internals/rfcs/rfc-14-open-state.md) for delete on close,
[§12](../docs/internals/rfcs/rfc-22-smb.md#12.%20Names),
[§13](../docs/internals/rfcs/rfc-22-smb.md#13.%20Rename%20and%20delete%20with%20open%20handles),
[§16.3](../docs/internals/rfcs/rfc-22-smb.md#16.3%20Namespace),
[Appendix B](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20B%20%E2%80%94%20private-use%20mapping),
[Appendix E](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20E%20%E2%80%94%20information%20classes) without the security and quota classes,
the reparse row of [Appendix F](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20F%20%E2%80%94%20control%20codes)
and the `QUERY_INFO`, `SET_INFO` and `QUERY_DIRECTORY` rows of
[Appendix G](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20G%20%E2%80%94%20commands%20and%20the%20service%20calls%20they%20make).
[RFC 7 §2.7](../docs/internals/rfcs/rfc-7-namespace-metadata.md#2.7%20Extended%20attributes%20and%20named%20streams) for extended attributes changed by folded name,
[RFC 17 §3.5](../docs/internals/rfcs/rfc-17-vfs.md#3.5%20What%20each%20method%20calls) and
[RFC 19 §3.7](../docs/internals/rfcs/rfc-19-authorization.md#3.7%20Listings%20hide%20what%20the%20caller%20cannot%20read) for the one name listing,
[RFC 20 §4.9](../docs/internals/rfcs/rfc-20-adapters.md) for `Fit` and §6.10 for the `QUERY_INFO` gate.
The epic is [E8 of the SMB plan](rfc-22-smb-plan.md#epic-8---file-information-directories-and-names).

**Track:** C.

**Epic 8 estimate: 11 subtasks, 34 man-days.**

The SMB plan gives this epic 8 subtasks and 22 man-days. The RFCs gain three service calls in a
pending #8794, `ChangeXattrs`, `LookupEntry` and `DeletePending`, so T8.3 is split into T8.3a
(delete pending in the service) and T8.3b (`QUERY_INFO`), T8.4 into T8.4a (extended attributes
matched without case) and T8.4b (`SET_INFO`), and T8.6 into T8.6a (the one name listing) and T8.6b
(`QUERY_DIRECTORY`). The rest of the difference comes from the sizes of the information classes,
the listing and the name rules.

**Depends on:** the RFC changes pending in #8794 (T8.3a, T8.4a, T8.6a, T8.7 and what follows them) and
#8787 (the attributes a create sets); synchronisation point S2 (E2 except T2.4 and T2.5). T2.4 before T8.1 and T8.5, E6's
T6.1 before the loopback rows (they need a tree), and
S2b for the stream rows. E7's open table, `FileId` lookup, path parser and `CREATE` row. E5 for the
calls SMB states, `OpenFilesKeepNames` among them. E3's error table and `ioctl` table. E1's state
types, where they have landed.

**Blocks:** E11 (a notification spells names as a listing does), E12 (the security and quota classes
go through the `QUERY_INFO` and `SET_INFO` rows) and E13 (the volume serial and the control codes),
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

### 1.2 Out of scope

- The security and quota information classes: E12.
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

### 2.1 How the rules apply

| Rule | Subtasks | How |
|------|----------|-----|
| 1, independent unit tests | all | Handlers on `memory.New` with `vfstest.Faults`, the one-call rule read from the mutation record, the mappings on vectors. |
| 2, fuzz tests | T8.1, T8.2, T8.4b, T8.5, T8.6b, T8.7 | Fuzz targets for the name mapping, every class input of `SET_INFO`, the rename and link targets, the `QUERY_DIRECTORY` pattern and the `GET_REPARSE_POINT` request. T8.3b and T8.8 decode no new bytes; T8.3a, T8.4a and T8.6a take no bytes from a peer. |
| 3, observability | all | No recorder is added to SMB code and no name or path reaches a label, span or log line. Spans are named by RFC 20's `core` from the command. |
| 4, leaks, allocations and profiles | T8.2, T8.3b, T8.4b, T8.5, T8.6b, T8.7, T8.8 | `QUERY_INFO` decode and encode registered at 0 allocations by T8.2 and T8.3b; each pipeline test ends with `adaptertest.CheckLeaks`. No subtask changes the session registry or the `FileId` tables, so no contention profile. |
| 5, known failures shrink | T8.3b to T8.8 | A suite test that turns green leaves its `known.yaml` in the same change, and the stream rename failures of §18 stay listed. |
| 6, v2 ignores v1 | all | Behaviour comes from RFC 22, MS-SMB2, MS-FSCC and MS-FSA. |
| 7, real dependencies | all | Bytes checked against MS-FSCC examples and Samba captures; client behaviour by smbtorture and Windows. |
| 8, translate, never decide | all | One mutating service call per request; the name, attribute and time mappings are pure functions; no handler branches on a mode or an ACL to allow an operation. |
| 9, code comments | all | Every `decision:` and `ponytail:` marker of §4 sits at its code site. |
| 10, a test must be able to fail | all | Every test in §6 names the bug it catches. |
| 11, exports | all | `translate` exports only what `smb/ops` calls; `wire` codecs only what `ops` and the scripted client call. |
| 12, only what is declared | all | Each row, struct and `ioctl` code lands with its first caller. |
| 13, nothing deferred is lost | T8.4b, T8.5, T8.7, T8.8 | §9 names the stream rows, §12.4's set and delete cases, which wait for a call that turns a file into a symlink, and the series this epic does not record, with their owners. |

## 3. Requirements and invariants

Sources are RFC 22 sections unless they name another document.

### 3.1 Names

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A valid UTF-8 name with no reserved character is converted both ways unchanged. | invariant | §12.3 | T8.1 |
| R2 | On a `posix` share a reserved character (a control character, one of `" * : < > ? \ \|`, a trailing space or period) is shown as its private-use code point, and an SMB name holding those points is converted back. U+F02A to U+F07F are ordinary characters there. | MUST | §12.3, App. B | T8.1 |
| R3 | On a `windows` share neither direction maps: a stored name, private-use points included, is shown and stored as it is, and a reserved character a call over NFS gave is seen in its private-use spelling. | invariant | §12.3, RFC 7 §3.8 | T8.1 |
| R4 | A name that is not valid UTF-8, or that the mapping cannot round-trip, is not listed and cannot be opened; a directory holding only such names answers `STATUS_DIRECTORY_NOT_EMPTY` to delete. | MUST | §12.3 | T8.1, T8.3a, T8.4b, T8.6b |
| R5 | A UTF-16 name with an unpaired surrogate is `STATUS_OBJECT_NAME_INVALID`. | MUST | §12.3 | T8.1 |
| R6 | A create, rename or link name is split into base, stream and type, then refused with `STATUS_OBJECT_NAME_INVALID` when the base or stream holds a forbidden character, or the base is a reserved device name of RFC 7 §3.8's list, `CONIN$` and `CON .txt` among them. A stream named `CON` passes, and a name holding Appendix B's points is not refused. | MUST | §12.3 | T8.1, T8.5 |
| R7 | On a `posix` share a device name made over NFS is listed and openable, and a trailing space or period sent over SMB is stored; on a `windows` share the second is refused. A name that converts to `.` or `..` is refused. | MUST | §12.3, RFC 7 §3.2 | T8.1 |
| R8 | A stored or stream name over the share's bound is refused `STATUS_OBJECT_NAME_INVALID`. | bound | §16.5, RFC 7 §3.2 | T8.1, T8.5 |

### 3.2 What is reported

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R9 | The file classes `Basic`, `Standard`, `Internal`, `Ea`, `Access`, `Position`, `Mode`, `Alignment`, `All`, `Stream`, `Compression` (always none), `NetworkOpen`, `AttributeTag`, `FullEa`, `Id` and `NormalizedName`, and the file system classes `FsVolume`, `FsSize`, `FsFullSize`, `FsDevice`, `FsAttribute`, `FsControl`, `FsObjectId` and `FsSectorSize` (4096), are answered in their MS-FSCC layouts. | MUST | §9.1, App. E.1 | T8.2, T8.3b |
| R10 | Every file id reported is RFC 7's `Number` or the 128-bit id formed from a keyed digest of the `ShareID` and `Number`, never a bit of the `FileID`. A stream reports its base file's id. | MUST | §9.1, §16.3 | T8.3b, T8.6b |
| R11 | The volume reports `NTFS`, the flags of E.2 with `CASE_SENSITIVE_SEARCH` only on a case-sensitive share, a maximum component length of 255, and the share name as its label; the volume serial and object id come from the `ShareID`, through the function `CREATE` uses. | MUST | §9.1, App. E.1, E.2 | T8.3b |
| R12 | `FsSize` and `FsFullSize` report the share's usage, or its project's, and the caller's quota where one applies. | invariant | App. E.1 | T8.3b |
| R13 | Attributes follow §16.3: directory and reparse from the file type; read-only, hidden, system, archive and sparse from their stored markers; `NORMAL` only when none is set and the file is not a directory; the ignored bits are never reported. | MUST | §16.3 | T8.3b, T8.6b |
| R14 | Creation, last access, last write and change times are Birth, Access, Modify and Change; the end of file is `Size` and the allocation size is `Charged` rounded up to 4096. | MUST | §9.3, §16.3 | T8.3b, T8.6b |
| R15 | Short names are empty everywhere and `FileAlternateNameInformation` is `STATUS_OBJECT_NAME_NOT_FOUND`. | MUST | §16.3, App. E.3 | T8.3b, T8.6b |
| R16 | `FileStandardInformation` and `FileAllInformation` report `DeletePending` as the service's `DeletePending` answers it, whichever open set the mark: a disposition set marks at once, delete on close when that open closes. | MUST | §13, §16.3, RFC 14 §9.4 (pending #8794) | T8.3a, T8.3b |
| R17 | A buffer under a class's fixed part is `STATUS_INFO_LENGTH_MISMATCH`; variable data that does not fit is cut and answered `STATUS_BUFFER_OVERFLOW`, carried as a value of its own and never as a truncated success. A list of streams or extended attributes returns whole entries only. | MUST | §16.5, MS-SMB2 3.3.5.20.1, 3.3.5.20.2, MS-FSA 2.1.5.12 | T8.3b |
| R18 | A class MS-FSCC does not document, and a query-only class on `SET_INFO`, is `STATUS_INVALID_INFO_CLASS`; a documented one that is not supported is `STATUS_NOT_SUPPORTED`. | SHOULD | MS-SMB2 3.3.5.20.1, 3.3.5.21.1 | T8.3b, T8.4b |
| R19 | A query or set of a class that needs a right the open does not hold is `STATUS_ACCESS_DENIED`: read attributes for `Basic`, `All`, `NetworkOpen` and `AttributeTag` queries and write attributes for `Basic` sets; read and write EA for `FullEa`; `DELETE` for rename and disposition; write data for end of file and allocation. | MUST | MS-SMB2 3.3.5.20.1, 3.3.5.21.1 | T8.3b, T8.4b, T8.5 |
| R20 | `QUERY_INFO` decode and encode allocate nothing. | bound | RFC 20 §6.10 | T8.2, T8.3b |

### 3.3 Setting information

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R21 | In `FileBasicInformation` zero leaves a time unchanged, -1 suspends that time's automatic update, -2 resumes it, a value below -2 is `STATUS_INVALID_PARAMETER`, and an explicit time sets and suspends it. | MUST | §9.3 (below -2 pending #8794) | T8.4b |
| R22 | The suspension is held with the open at the file's primary through `SetAttr`, not in the adapter, and lasts as long as the open's record. | MUST | §9.3 | T8.4b |
| R23 | A write through a suspending open does not move `LastWriteTime` or `LastAccessTime`; a write through another open does. | MUST NOT | §9.3 | T8.4b |
| R24 | `ChangeTime` is never suspended: -1 and -2 are accepted and change nothing, and the stored change time moves on every write. | MUST | §9.3 | T8.4b |
| R25 | DOS attributes are set through `SetAttr`; the ignored bits are accepted and dropped. | MUST | §16.3 | T8.4b |
| R26 | On a read-only file or directory, setting delete on close through disposition is `STATUS_CANNOT_DELETE`; `DispositionEx` with the ignore read-only flag through an open holding write attributes succeeds; a rename replacing it is `STATUS_ACCESS_DENIED`; reads, renames of it and attribute and EA sets, clearing included, succeed. | MUST | §16.3 | T8.4b, T8.5 |
| R27 | Setting the end of file truncates or extends; an allocation below the end of file truncates to the value rounded up to 4096, never growing the file; one above succeeds and moves neither the end of file nor the reported allocation. | MUST | §9.3 (rounding pending #8794) | T8.4b |
| R28 | Disposition is one `SetAttr` setting `DeleteOnClose` through the open; a create, link or rename into a marked directory is `STATUS_DELETE_PENDING`. | MUST | §13, §16.3, App. G | T8.4b, T8.5 |
| R29 | `Position` and `Mode` make no service call: they are held with the open and answered to its own queries, and write-through among them applies to later writes. | MUST | App. G (pending #8794) | T8.4b, T8.3b |
| R30 | SMB matches extended attribute names without case: one `SET_INFO` is one `ChangeXattrs` with the request's whole list, a set replaces the value of the matching name and keeps its spelling, an empty value removes; an EA through a `FileId` passes the open as `Target.Open`; a query by name takes the first matching name in byte order and a full query shows every name. | MUST | §9.5 (pending #8794) | T8.4a, T8.4b, T8.3b |
| R31 | `ChangeXattrs` applies its list in order in one transaction, all or none, with one `Version`, matching by the first upcase table on every share (a name that is not UTF-8 matches only its own bytes); its count and value bounds apply to the result. The attributes a create sets (`CreateArgs.Xattrs`, pending #8787), a `CREATE`'s `ExtA` list among them, are applied by the same rule. `SetXattr`, `RemoveXattr` and `Xattrs` still compare bytes. | MUST | §9.5, RFC 7 §2.7 (pending #8794) | T8.4a |
| R32 | A short name or valid data length set is `STATUS_NOT_SUPPORTED`, a volume label set `STATUS_ACCESS_DENIED`, an object id set `STATUS_NOT_SUPPORTED`. | MUST | App. E.3 | T8.4b |
| R52 | A `FileBasicInformation` time set through an open whose grant holds `FILE_WRITE_ATTRIBUTES`, a mode bit's grant included, stores the client's time, owner or not; the other changes such a set carries keep the owner rule. | invariant | §6.1 | T8.4b, T8.8 |
| R54 | A disposition set on a directory that holds any entry, one SMB hides included, is `STATUS_DIRECTORY_NOT_EMPTY` and changes nothing; an open with `FILE_DELETE_ON_CLOSE` on it succeeds, and its close succeeds and marks nothing while the directory holds an entry. | MUST | §13, RFC 14 §9.4 (pending #8794), MS-FSA 2.1.5.15.3, 2.1.5.5 | T8.3a, T8.4b |
| R55 | A `FullEa` set through an open of a reparse point is `STATUS_EAS_NOT_SUPPORTED` and makes no call. | MUST | §9.5 (pending #8794), MS-FSA 2.1.5.15.6 | T8.4b |
| R56 | A `ChangeXattrs` list whose values together pass the share's value bound, a repeated name counting each time, is refused `ErrInvalid` with `TooBig` and changes nothing; SMB answers `TooBig` with `STATUS_EA_TOO_LARGE`. | MUST | RFC 17 §3.5, §16.5 (pending #8794) | T8.4a, T8.4b |

### 3.4 Rename and link

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R33 | A rename or link target is a path from the share root, resolved as a `CREATE`'s. A rename is one `Rename` with the open as `from.Open`, a link one `Link`. | MUST | §13, App. G | T8.5 |
| R34 | The renaming open needs `DELETE`, which every other open of the file must have shared. With `ReplaceIfExists` a target open by anyone is `STATUS_ACCESS_DENIED`; without it an existing target is `STATUS_OBJECT_NAME_COLLISION`. | MUST | §13 | T8.5 |
| R35 | A rename of a directory with an open file or directory directly inside is `STATUS_ACCESS_DENIED`, while the same rename over NFS succeeds; a delete of it is answered by R54. | MUST | §13 | T8.5 |
| R36 | The delete run at the last close carries the grant of the open that set it, and one refused there leaves the file and is counted. | MUST | §13 | T8.5 |
| R37 | A rename or disposition through a stream's open that holds `DELETE` is `STATUS_NOT_SUPPORTED` (without it `STATUS_ACCESS_DENIED`), decided by the service; a target that starts with `:` or names a stream is `STATUS_NOT_SUPPORTED` from the request alone, except `b::$DATA`, which is `b`. | MUST | §12.1 | T8.4b, T8.5 |

### 3.5 Listing and case

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R38 | `QUERY_DIRECTORY` lists by `ReadDir` cursor, fits whole entries into the client's buffer with `Fit`, and answers every directory class of E.1. | MUST | App. E.1, G; RFC 20 §4.9 | T8.2, T8.6b |
| R39 | The pattern follows MS-FSA wildcards `*`, `?`, `<`, `>` and `"`. On the first query of an enumeration an empty pattern is `*`; a later query keeps the enumeration's pattern and takes a new one only when it restarts the scan. | MUST | §12.2 (pending #8794), MS-FSA 2.1.4.4, 2.1.5.6.3 | T8.6b |
| R40 | A non-empty pattern with no wildcard is answered by one `LookupEntry` of the name unmapped as §12.3 says, never a scan: the entry the scan would have matched, under its stored spelling, and a later query of the same enumeration is `STATUS_NO_MORE_FILES`, unless it restarts the scan. `.` and `..` are answered as a scan answers them. | MUST | §12.2, App. G (pending #8794) | T8.6b |
| R41 | Restart, reopen and single entry flags hold; a file that is not a directory is `STATUS_INVALID_PARAMETER`; on either path an open whose grant lacks `FILE_LIST_DIRECTORY` is `STATUS_ACCESS_DENIED`; an output length over `MaxTransactSize` is `STATUS_INVALID_PARAMETER`. | MUST | §12.2 (pending #8794), MS-SMB2 3.3.5.18 | T8.6b |
| R42 | The first query on an open with no match is `STATUS_NO_SUCH_FILE`, a later one, a restarted scan included, `STATUS_NO_MORE_FILES`, and a buffer under an entry's fixed part `STATUS_INFO_LENGTH_MISMATCH`. | MUST | MS-FSA 2.1.5.6 | T8.6b |
| R51 | `LookupEntry` answers the one entry a listing of the directory would yield for the name, compared as `Lookup` compares it, under its stored spelling, with the listing's rights, access-based filter and fields; a name the listing would not yield, hidden ones among them, is `ErrNotFound`. | MUST | RFC 17 §3.5, RFC 7, RFC 19 §3.7 (pending #8794) | T8.6a |
| R43 | Case rules are the share's; SMB adds no folding and offers no POSIX extensions. Stream names compare without case on every share, folded by the share's upcase table, or by the first table on a case-sensitive share. | MUST | §12.1, §12.2 | T8.6b, T8.8 |
| R44 | `FileStreamInformation` lists `::$DATA` (files only) and `:name:$DATA` for each stream. | MUST | §12.1 | T8.8 |

### 3.6 Reparse points

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R45 | Every `Symlink` is shown with `IO_REPARSE_TAG_SYMLINK` and its reparse buffer, no junction is reported, and every other tag is refused. | MUST | §12.4 (pending #8794), App. F | T8.7 |
| R46 | Every `/` of a stored target is shown as `\`, each component spelled as §12.3 spells names, in the buffer and in the symlink error response. | MUST | §12.4 | T8.7 |
| R47 | `SYMLINK_FLAG_RELATIVE` is set exactly when the stored target does not begin with `/`. | MUST | §12.4 | T8.7 |
| R48 | A target with a component SMB hides is `STATUS_IO_REPARSE_DATA_INVALID`, never shown altered. | MUST | §12.4 | T8.7 |
| R49 | The server follows no link: a `CREATE` of one without `FILE_OPEN_REPARSE_POINT` is `STATUS_STOPPED_ON_SYMLINK` with the symlink error response, which stays a failure. | MUST | §12.4, §16.5 | T8.7 |
| R50 | `SET_REPARSE_POINT` and `DELETE_REPARSE_POINT` are `STATUS_NOT_SUPPORTED` and change nothing; no `Unlink` with a `Create` stands in. | MUST NOT | §12.4, App. F, G (pending #8794) | T8.7 |
| R53 | An `FSCTL_GET_REPARSE_POINT` with an output buffer under the reparse header is `STATUS_BUFFER_TOO_SMALL`, one that holds the header and not the whole reply `STATUS_BUFFER_OVERFLOW` with what fits, and a file that is no reparse point `STATUS_NOT_A_REPARSE_POINT`. | MUST | §12.4, §16.5 (pending #8794), MS-FSA 2.1.5.10.14 | T8.7 |

## 4. Decisions this epic takes

- **D1. The name mapping is one pure function pair in `translate`**, taking the share's name rule,
  used by the path parser, the listing, the reparse buffer and the notification of E11. One place
  keeps a name spelled the same everywhere. `decision:` at the function.
- **D2. Access rights per information class are a pure table in `translate`, checked by the handler
  against the open's grant.** The class is inside the request, so one operation table row cannot carry
  it; the service still decides every change through the open. A stream's open is left out for rename
  and disposition: the service refuses those. `decision:` at the table.
- **D3. The listing reads pages of `ReadDir` and fits them with `translate.Fit`**, keeping the cursor
  of the last entry sent on the open. Entries hidden or unmatched are skipped before fitting. No
  buffer of unsent entries is kept: they are read again from the cursor. `ponytail:` one `ReadDir`
  again per page; keep the unsent tail on the open if profiles show the re-read.
- **D4. `LookupEntry` lands as its own subtask before `QUERY_DIRECTORY`.** It is a store call and a
  service call that share the listing's rights and filter, so it is tested against `ReadDir` itself.
  `decision:` at the service call: the listing and the one name answer cannot differ.
- **D5. `ChangeXattrs` lands as its own subtask before `SET_INFO`.** It is a service change with a
  `memory.New` implementation, and the attributes a create sets use the same matching.
- **D6. Delete pending and the non-empty directory are open state's, in T8.3a.** Only the service
  sees every open's mark and every entry, so the adapter asks and never infers. `decision:` at the
  entry read: it counts every entry and checks no right, or a hidden name would be deleted with its
  directory.

## 5. Target tree

```text
internal/adapter/translate/
  filenames.go        name mapping, both directions [T8.1]
  attributes.go       attribute bits, class access rights; times in times.go [T8.3b, T8.4b]
pkg/openstate/        DeletePending, the entry check [T8.3a]
pkg/vfs/              DeletePending [T8.3a], ChangeXattrs [T8.4a], LookupEntry [T8.6a]
internal/vfs/         their implementations [T8.3a, T8.4a, T8.6a]
pkg/vfs/vfstest/      Faults, Null and the mutation record [T8.4a, T8.6a]
internal/adapter/smb/
  wire/info.go        information class structs [T8.2]
  wire/dirinfo.go     directory classes [T8.2]
  wire/reparse.go     reparse and symlink error buffers [T8.7]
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
  - On a `posix` share `U+F029 U+F029` is refused.
- **Tests:**
  - Vectors of every row of Appendix B both ways, on both rules. Catches a wrong code point or a
    mapping applied on a `windows` share.
  - A table of hidden, refused and accepted names. Catches a device check applied to a stream, or a
    missing superscript device name.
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
  the set classes, with their codecs.
- **Acceptance criteria:**
  - Every class of E.1 but security and quota encodes and decodes; `QUERY_INFO` codec at 0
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
  - A set disposition on a directory holding any entry is refused `ErrNotEmpty`; clearing is never
    refused, and a read-only refusal is decided first.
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

### T8.3b QUERY_INFO

**Subtask T8.3b estimate: 4.5 man-days.**

- **Track:** C. **Depends on:** T8.1, T8.2, T8.3a, E7's `FileId` lookup.
- **Covers:** R9 to R20, R29, R30.
- **Deliverables:** the file and file system classes of `ops/queryinfo.go`: `GetAttr`, `StatFS`,
  `Xattrs`, `Access` and `DeletePending` calls, the attribute mapping, the class access table, and
  §16.3's golden file of attribute bits, times and ids.
- **Acceptance criteria:**
  - Each class makes only the read-only calls Appendix G names for it, and `All` also makes the
    calls its `Ea` and `Access` parts need; `NormalizedName` and `All` spell names through T8.1.
  - No 8 byte window of the `FileID` appears in any reported id.
  - `FullEa` by name returns the first match in byte order; the full query lists every name.
- **Tests:**
  - Each class on `memory.New` against its golden bytes. Catches `Charged` not rounded, a wrong time
    field or a stale attribute bit.
  - Query ids for a file and check the `FileID` is absent. Catches the handle leaking.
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

### T8.4a ChangeXattrs in the service

**Subtask T8.4a estimate: 3.5 man-days.**

- **Track:** C. **Depends on:** S2. Whichever of this and E7's T7.5 merges second makes the
  create apply its attributes by this rule (`CreateArgs.Xattrs`, pending #8787).
- **Covers:** R30, R31, R56.
- **Deliverables:** `ChangeXattrs(ctx, c Call, t Target, xs []Xattr) (WCC, error)` on the
  attributes interface, the metadata store's `Files.ChangeXattrs` and `memory.New`, and the `Faults`,
  `Null` and mutation record support; where E7's T7.5 has landed, its create applying its attributes (pending #8787) by the same rule.
- **Acceptance criteria:**
  - All or none, one `Version`, folded by the first upcase table, first stored spelling kept, empty
    value removes every match.
  - It refuses the names, values and counts `SetXattr` refuses, over the whole result.
- **Tests:**
  - Storetest rows: replace keeps spelling; remove of two names differing in case; a list whose last
    entry is over the bound changes nothing. Catches a partial apply or a byte compare.
  - A list whose values pass the bound only together, one name repeated among them: `TooBig`,
    nothing changes. Catches a bound checked value by value.
  - A non-UTF-8 stored name is matched only by its own bytes. Catches a fold of invalid bytes.
  - One `ChangeXattrs` is one entry of the mutation record. Catches a loop of `SetXattr`.
  - Where create attributes exist, a create with two differing in case stores one, the first spelling
    with the last value.
    Catches a create that still compares bytes.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.4b SET_INFO

**Subtask T8.4b estimate: 4 man-days.**

- **Track:** C. **Depends on:** T8.2, T8.3a, T8.3b, T8.4a, and the ruling of
  [#8591](https://github.com/cubbit/dittofs/issues/8591) on DOS attributes set by a non-owner.
- **Covers:** R4, R18, R19, R21 to R30, R32, R37, R52, R54, R55, R56.
- **Deliverables:** `ops/setinfo.go` for `Basic`, `EndOfFile`, `Allocation`, `Disposition`,
  `DispositionEx`, `Position`, `Mode` and `FullEa`. A time set passes the open in `Target.Open`: the
  service already stores it on the open's grant.
- **Acceptance criteria:**
  - Each request makes at most one mutating call; `Position` and `Mode` make none.
  - A -1 time suspends at the primary; the adapter keeps no time state.
  - The refusals of E.3 and the read-only attribute rules hold.
- **Tests:**
  - -1 on `LastWriteTime`, write through that open and through another: only the second moves it; -1
    on `ChangeTime` and an NFS `GETATTR` sees it move. Catches suspension in adapter memory.
  - -2 after -1, then a write: the time moves. An explicit time, then a write: it stays. Catches -2
    ignored, or an explicit time that does not suspend.
  - A group member who is not the owner sets a past `LastWriteTime` through an open granted write
    attributes: stored. A DOS attribute set through the same open: `STATUS_ACCESS_DENIED`. Catches the
    owner rule applied to times, or dropped for attributes. One set carrying a time and a
    DOS attribute is refused whole. Catches the time stored and the attribute refused.
  - `Mode` with write-through, then a write through that open asks for stable data, run when E7's
    `WRITE` row (T7.6) has landed. Catches the mode held and never applied.
  - A short name, valid data length, volume label and object id set: each status of R32. Catches one
    status used for all four.
  - Delete on close on a read-only directory: `STATUS_CANNOT_DELETE`. Catches a check on files only.
  - Allocation 1 GiB past the end: size and `space_used` unchanged. Catches a promised reservation.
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
  - Fuzz the set inputs. Catches a panic on a short `FullEa` chain, answered
    `STATUS_EA_LIST_INCONSISTENT`.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

### T8.5 Rename and link

**Subtask T8.5 estimate: 3 man-days.**

- **Track:** C. **Depends on:** T2.4, T8.1, T8.3a, T8.4b, E5's `OpenFilesKeepNames`, E7's `CREATE` and
  `CLOSE`, and E6's T6.1 for the loopback row.
- **Covers:** R6, R8, R19, R26, R28, R33 to R37.
- **Deliverables:** `ops/rename.go`: target parsed by the `CREATE` path parser, one `Rename` or `Link`.
- **Acceptance criteria:**
  - A replace of an open target and a rename of a directory with an open child are refused over SMB;
    the same over NFS succeeds.
  - A target naming a stream, `b::$DATA` aside, never reaches `Rename`.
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
  - Target `:other`: `STATUS_NOT_SUPPORTED` with no call recorded. Catches the existence of the
    target leaking. A rename to
    `b::$DATA` names the file `b`. Catches the default stream refused as a stream.
  - Rename over a read-only file: `STATUS_ACCESS_DENIED`, both files unchanged. Catches the marker
    ignored on a replace.
  - Rename through an open without `DELETE`: `STATUS_ACCESS_DENIED`, the name unchanged. Catches a
    rename that checks no right.
  - Fuzz the target. Catches a path escaping the share root.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

### T8.6a LookupEntry in the service

**Subtask T8.6a estimate: 3 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R51.
- **Deliverables:** `LookupEntry(ctx, c Call, dir Handle, name []byte, want EntryFields)` on the
  namespace interface, `Namespace.LookupEntry` in the metadata store and `memory.New`, and the
  `Faults` and `Null` support.
- **Acceptance criteria:**
  - For every name a listing yields it returns that entry; for every other it is `ErrNotFound`.
  - It is authorised as the listing is, not as `Lookup` is, and applies the access-based filter.
- **Tests:**
  - A property test over names known to trouble SMB clients: `LookupEntry` and a full `ReadDir`
    return the same entry. Catches a different fold or the caller's spelling returned.
  - On an access-based enumeration share, a hidden name is `ErrNotFound`. Catches the filter skipped.
  - A caller with search but no list right on the directory is refused. Catches `Lookup`'s rights used.
  - Storetest rows for case-sensitive and case-insensitive shares. Catches a byte compare.
- **Rules:** 1, 3, 6, 7, 8, 9, 10, 11, 12.

### T8.6b QUERY_DIRECTORY

**Subtask T8.6b estimate: 4 man-days.**

- **Track:** C. **Depends on:** T8.1, T8.2, T8.3b, T8.6a.
- **Covers:** R4, R10, R13 to R15, R38 to R43.
- **Deliverables:** `ops/querydir.go`: cursor on the open, the MS-FSA pattern match, `Fit`, the one
  name path.
- **Acceptance criteria:**
  - A directory of 10^4 entries lists each once across pages, hidden names skipped.
  - A non-empty pattern with no wildcard makes one `LookupEntry` and no `ReadDir`; an empty one lists.
  - A reparse point's entry carries its tag where the class puts the extended attribute size
    (MS-FSCC 2.4).
- **Tests:**
  - `readme` against a stored `README`, on a share that compares case and one that does not: not
    found and the stored spelling. Catches folding added by SMB.
  - A symlink listed by a class carrying the extended attribute size: the field holds the reparse
    tag. Catches the field left at zero.
  - List 10^4 entries with a small buffer. Catches an entry lost or repeated at a page edge.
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
  - A name with `:` created over NFS on a `windows` share lists as its private-use spelling.
    Catches a listing that skips the mapping.
  - Each status of R41 and R42. Catches `STATUS_NO_MORE_FILES` on the first empty scan.
  - smbtorture `smb2.dir`, run once `dfs` serves SMB. Catches a resume, restart or buffer limit a
    client sees and a handler test misses.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12.

### T8.7 Reparse points

**Subtask T8.7 estimate: 2 man-days.**

- **Track:** C. **Depends on:** #8794, T8.1, E3's `ioctl` table, E7's `CREATE` row.
- **Covers:** R45 to R50, R53.
- **Deliverables:** `GET_REPARSE_POINT`, the two refused codes, the symlink error response on
  `CREATE`, `wire/reparse.go`.
- **Acceptance criteria:**
  - `../a/b` shows `..\a\b` with the relative flag, `/srv/x` shows `\srv\x` without it.
- **Tests:**
  - The two targets above from links made over NFS. Catches `/` shown or every target absolute.
  - A target with a non-UTF-8 component: `STATUS_IO_REPARSE_DATA_INVALID`. Catches an altered target.
  - `CREATE` with and without `FILE_OPEN_REPARSE_POINT`. Catches a followed link or a success status.
  - Set and delete on a file: `STATUS_NOT_SUPPORTED`, file unchanged. Catches an `Unlink` and
    `Create`.
  - An output buffer under the header, one over it and under the reply, and a plain file: each
    status of R53. Catches one status for all three.
  - Fuzz the request. Catches a panic on a short input.
- **Rules:** 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

### T8.8 Streams and the suite rows

**Subtask T8.8 estimate: 2 man-days.**

- **Track:** C. **Depends on:** T8.3b to T8.7, T8.6b among them, S2b, and T2.5 for the stream rows.
- **Covers:** R43, R44, R52.
- **Deliverables:** `FileStreamInformation` from `Streams`; the §18 rows of §9's classes, times and EA names (§9.5),
  §12, §13 and §16.3's read-only attribute and delete of a directory, and the SMB half of §6.1's times through an open, run on `memory.New`.
- **Acceptance criteria:**
  - A directory lists no `::$DATA`; stream names differing in case are one stream.
  - The §18 rows this subtask owns are run on `memory.New`; the smbtorture suites wait for `dfs` to
    serve SMB.
- **Tests:**
  - A file and a directory with no named stream: the file lists `::$DATA`, the directory nothing.
    Catches a directory given a default stream.
  - The §18 rows named under Deliverables, on `memory.New`. Catches a row of one subtask broken by
    another.
  - A file and a directory with streams, run when the service lists them (§9, O4). Catches a wrong
    name form.
  - Two streams differing only in case, on a share that compares case: one stream, under the same
    wait. Catches stream names compared byte for byte.
  - The four suites run once `dfs` serves SMB. Catches a class left unimplemented.
- **Rules:** 1, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13.

## 7. Order of work

```mermaid
flowchart LR
  S2(["S2 test foundations in CI"])
  S2b(["S2b stream and directory RFC changes"])
  RFC(["#8794 and #8787 merged"])
  S2 --> T3a["T8.3a delete pending"]
  RFC --> T3a
  RFC --> T4a
  RFC --> T6a
  RFC --> T7
  T3a --> T3
  T3a --> T4b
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
  E7 --> T1
  E7 --> T7
  classDef sync fill:none,stroke:#888,stroke-width:2px
  class S2,S2b,RFC,T25,E3,E5,E6,E7 sync
```

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| PR | Subtasks | Man-days | After | Why together |
|----|----------|----------|-------|--------------|
| 1 | T8.3a, T8.4a, T8.6a | 8.5 | S2, #8794, #8787 | the three service changes |
| 2 | T8.1, T8.2 | 6 | S2, T2.4, E7 | pure mappings and codecs |
| 3 | T8.3b | 4.5 | PR 1, 2, E7 | the first row that reports a file |
| 4 | T8.4b, T8.5 | 7 | PR 1, 3, E5, E6 | every change through `SET_INFO` |
| 5 | T8.6b | 4 | PR 1, 3 | the listing |
| 6 | T8.7 | 2 | PR 2, E3, E7, #8794 | reparse points |
| 7 | T8.8 | 2 | PR 4, 5, 6, S2b, T2.5 | streams and the suite rows |

## 9. Open points

- **O1.** A junction, and storing a symlink target set over SMB, wait for a call that turns a file
  into a symlink and back (§12.4). Owner: the pull request that adds that call to RFC 7 and RFC 17.
- **O2.** RFC 22 states no access right per information class; R19 takes them from MS-SMB2.
- **O3.** The MS-FSA statuses of R42 and the wildcard rules of R39 are to be checked against MS-FSA
  2.1.5.6 and 2.1.4.4 by T8.6b before its vectors are written, the status of an invalid pattern
  among them. The statuses of an empty or too small extended attribute reply are checked by T8.3b
  against MS-FSA 2.1.5.12.
- **O4.** The service neither lists nor creates a named stream (no RFC names the call that creates
  one), so the stream rows of T8.4b, T8.5 and T8.8 run once it does. A stream's rename or disposition
  also needs the error table to tell its `ErrInvalid` from another's, which RFC 20 §4.5's key cannot
  today. Owner: unowned; the table key is E3, E7, E8 and E9's.
- **O5.** The volume serial derivation is stated by no RFC; this epic reports the value of the
  function `CREATE` uses.
- **O6.** §6.1 refuses a non-owner the DOS attributes through an open, which makes the Linux cifs
  client's delete of a file held open fail.
  [#8591](https://github.com/cubbit/dittofs/issues/8591) decides it before T8.4b closes; R52 and its
  test follow the RFC as it reads today.
- **O7.** On a `posix` share no RFC orders splitting a stream at `:` against unmapping the private-use
  characters, and `name:`, `name:stream:` and `a:s\b` are left open. Owner: the RFC pull request the
  SMB plan names for it (E7 and E8); T8.1 and T8.5 state what they answer once it settles.
- **O8.** `smb_names_hidden_total` (§19) counts what only SMB sees, and RFC 20 §10 has `core` record
  every metric: this epic records none until one of them says who does (E5, E8, E9 and E10's).
  `adapter_translation_refused_total` and `adapter_record_decode_failures_total` come with `translate`
  (E7, E8 and E12): no subtask here records them, and they land with the first of those epics whose
  code reaches RFC 20's recorder.
- **O9.** A `QUERY_DIRECTORY` buffer that holds an entry's fixed part and not its first name is
  `STATUS_BUFFER_OVERFLOW` with a cut name in MS-FSA, and MS-SMB2 3.3.4.4 sends a failure as an
  error response, which carries no entry. RFC 22 does not say; T8.6b settles it from a Windows
  capture before its vectors are written.
