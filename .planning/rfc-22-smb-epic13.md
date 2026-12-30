# Epic 13: SMB adapter v2 control codes and Previous Versions

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md)
[§10](../docs/internals/rfcs/rfc-22-smb.md#10.%20Control%20codes),
[Appendix F](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20F%20%E2%80%94%20control%20codes), the `IOCTL`
rows of Appendix G, §9.1 (file ids), §9.3 (sparse files), §15 (the empty snapshot listing) and
[§16.5](../docs/internals/rfcs/rfc-22-smb.md#16.5%20Errors);
[RFC 17 §5.2](../docs/internals/rfcs/rfc-17-vfs.md#5.2%20Read) and
[§5.9](../docs/internals/rfcs/rfc-17-vfs.md#5.9%20Copy%20and%20clone);
RFC 13 Appendix B's `clone_max_len`;
[RFC 20 §4.3](../docs/internals/rfcs/rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call),
[§4.6](../docs/internals/rfcs/rfc-20-adapters.md#4.6%20Held%20requests) and
[§6.5](../docs/internals/rfcs/rfc-20-adapters.md#6.5%20Cancellation);
[MS-SMB2 3.3.5.15](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-smb2/c348a671-7750-49f8-9e61-cc59fa1a5701)
and its subsections, MS-FSCC 2.3 and MS-FSA 2.1.5.10.
The epic is E13 of the SMB plan.

**Track:** C.

**Epic 13 estimate: 6 subtasks, 12.5 man-days.**

The SMB plan gives this epic 4 subtasks and 9 man-days, T13.4 apart. T13.2 is split into copychunk
and duplicate-extents, and T13.3 into a store piece and its handlers. The difference is the store
piece (the code had no sparse marker), the general `IOCTL` checks no other document states, and the
empty snapshot listing.

**Depends on:** synchronisation point S2. The rest is by subtask: E3's `ioctl` table and error table
(T3.5, T3.8) for T13.1, and its `HoldCodec` (T3.7) for T13.5; E6's `TREE_CONNECT` (T6.1b) for T13.3b
and T13.5;
E7's open table and rows (T7.2a, T7.2b, T7.5b, T7.6b, T7.7); E8's granted access and digest (T8.3d)
and its volume object id (T8.3b). Three open points of §9 are answered first as well: the RFC changes
of O2's directory row for T13.1, O4 for T13.3a and O1 for T13.3b.

The split ids are not in the SMB plan. T6.1b is epic 6's document's, in
[#8939](https://github.com/cubbit/dittofs/pull/8939), and T7.2a, T7.2b, T7.5b and T7.6b are epic 7's,
in [#8826](https://github.com/cubbit/dittofs/pull/8826), both open.

**Blocks:** E16, and E8's T8.4b, which needs T13.3a (O4).

---

## 1. Goal

A client copies, clones, zeroes and maps a file's data on the server, each control code one service
call or a loop of reads, and gets a clear refusal for every code this server does not have.

At the end of the epic:

- Explorer, `robocopy` and the Linux client copy between files of one namespace with no data on the
  network, between two trees of a session too.
- A copy reads only what the source's open may read and writes only what the destination's may write.
- A resume key is worth nothing in another session and after its open closes.
- No request makes the server loop, allocate or copy past a stated bound.
- Every code of Appendix F answers what the appendix says, or is another epic's.

### 1.1 In scope

- The checks MS-SMB2 3.3.5.15 makes before any control code runs, but for the two E3 owns.
- The payload structs of the codes below, and the refusals of Appendix F.
- The resume key, both copychunk codes and both duplicate-extents codes.
- `SET_ZERO_DATA`, `QUERY_ALLOCATED_RANGES`, `SET_SPARSE` and the stored sparse marker.
- The object id codes, and `SRV_ENUMERATE_SNAPSHOTS` answering no snapshot.
- The §18 rows of §10 and §9.1's file ids on `memory.New`.

### 1.2 Out of scope

- `VALIDATE_NEGOTIATE_INFO`, the `Flags` rule, the `IOCTL` structs and the table: E3's T3.5.
- `QUERY_NETWORK_INTERFACE_INFO`: E5's T5.6. The pipe codes: E6's T6.3. The reparse codes: E8's T8.7.
- Snapshots in the listing, `@GMT` tokens and `TWrp`: T13.4, parked by
  [its row in the deferral ledger](rfc-22-smb-plan.md#65-deferral-ledger).
- Holds and their bounds, a write held behind a clone included: E9's T9.5.
- The channel sequence of an `IOCTL`: E10's T10.3.
- The clone hold and the 4 GiB copy on the composed node, the suites, and Explorer across
  namespaces: E16.
- Judging a copy, its locks, its quota and its chunks: the service and the engine, both built.

### 1.3 Names used here

- **E2:** the SMB test foundations; its T2.2 is the Samba captures.
- **E3:** negotiation and the connection's stages, with the error and `ioctl` tables.
- **E5:** sessions and channels.
- **E6:** trees and the services of `IPC$`.
- **E7:** opens and the data path.
- **E8:** file information, directories and names.
- **E9:** leases, oplocks and holds.
- **E10:** durable handles and replay.
- **E13:** this epic.
- **E15:** the SMB suites turned on for v2, with their lists of known failures.
- **E16:** the suites, the end-to-end rows and the benchmarks.
- **S2:** the SMB test foundations run in CI.
- **S24:** RFC 22 §17's invariant on copies and clones, not a synchronisation point.
- **Limits response:** `STATUS_INVALID_PARAMETER` with a 12-byte body holding the server's three
  copychunk limits (MS-SMB2 3.3.5.15.6.2). A **plain** failure has the error body.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
|------|----------|-----|
| rule 1, Independent unit tests, under `-race` | all | Decoders on fixed bytes; handlers on `memory.New` through `smbharness`; the store piece in the store conformance suite. |
| rule 2, Fuzz tests where relevant | T13.1, T13.2a, T13.2b, T13.3b | The payload structs join `FuzzCodec`; the copychunk request, decoded by hand (D2), has its own target. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T13.1, T13.2a | The `IOCTL` command's series count these requests. An unknown control code is a debug field and never a label. No resume key is logged. |
| rule 4, Leaks, allocations and profiles | T13.1, T13.2a, T13.2b, T13.3b, T13.5 | Each pipeline test ends with `adaptertest.CheckLeaks`. The fixed payload structs are registered at 0 allocations. |
| rule 5, Known failures shrink | T13.5 | The suites are off until E15, which rewrites their `known.yaml`; T13.5 hands it the tests of O2 that fail. |
| rule 6, v2 ignores v1 | all | Behaviour comes from RFC 22, RFC 17, MS-SMB2, MS-FSCC and MS-FSA. |
| rule 7, Real dependencies for properties of those dependencies | T13.1, T13.3a | Vectors from T2.2's Samba captures; the marker runs on every store the conformance suite runs on. |
| rule 8, Translate, never decide | all | The service judges rights, locks, overlap and namespaces. The one right the adapter checks is D4's. |
| rule 9, Code comment conventions | all | Every marker of §4 sits at its code site. |
| rule 10, A test must be able to fail | all | Every test in §6 names the bug it catches. |
| rule 11, A symbol is exported only if an interface uses it | all | One exported handler per code, called by the table. |
| rule 12, Each subtask creates only what it declares | all | Each struct and code lands with its handler. |
| rule 13, Nothing deferred is lost | T13.3b, T13.5 | T13.4 stays in the ledger, and §9 names each suite difference and its owner. |

## 3. Requirements and invariants

Sources are RFC 22 sections unless they name another document.

### 3.1 Every control code

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A DFS referral, network interface, negotiate validation or pipe wait request whose `FileId` is not all ones is `STATUS_INVALID_PARAMETER`, and looks up no open. | MUST | MS-SMB2 3.3.5.15 | T13.1 |
| R2 | Every other code resolves its open first, refused codes included: one that names no open of the request's tree is `STATUS_FILE_CLOSED`. | MUST | MS-SMB2 3.3.5.15, §16.5 | T13.1 |
| R3 | An input, or a maximum input or output response, over the 8 MiB of `MaxTransactSize` is `STATUS_INVALID_PARAMETER`. | bound | §3.3, MS-SMB2 3.3.5.15 | T13.1 |
| R4 | An input of at least one byte that starts inside the headers, off an 8-byte boundary or runs past the message is `STATUS_INVALID_PARAMETER`. With no input its offset is not checked. Nothing is read at the request's output offset. | MUST | MS-SMB2 3.3.5.15 | T13.1 |
| R5 | No response carries more output than the request's `MaxOutputResponse`. | MUST NOT | MS-SMB2 3.3.5.15 | T13.1, T13.2a, T13.3b |
| R6 | ODX, resilient handles, compression, trim, integrity streams and shared virtual disks are `STATUS_NOT_SUPPORTED`, with no service call. | invariant | §10, App. F | T13.1 |
| R7 | Both DFS referral codes are `STATUS_FS_DRIVER_REQUIRED`, with no open looked up. | invariant | App. F, MS-SMB2 3.3.5.15.2 | T13.1 |
| R8 | A code in no row of Appendix F is `STATUS_NOT_SUPPORTED`, and the connection stays. | MUST | MS-SMB2 3.3.5.15.8 | T13.1 |
| R9 | A file's control code on a named pipe makes no service call. | invariant | MS-SMB2 3.3.5.15.6, D7 | T13.1, T13.2a |
| R10 | A request makes at most one mutating service call. | invariant | RFC 20 §4.3 | T13.2a, T13.2b, T13.3b |
| R36 | A `CreditCharge` too small for the request is `STATUS_INVALID_PARAMETER`: one credit per 64 KiB of the larger of two sums, the input and output counts, and the maximum input and output responses. A charge of zero pays for 64 KiB. | MUST | MS-SMB2 3.3.5.15, 3.3.5.2.5 | T13.1 |

### 3.2 Resume key and copychunk

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R11 | The resume key is 24 opaque bytes that name one open, in a reply of 32 bytes. A smaller output buffer is `STATUS_INVALID_PARAMETER`. | MUST | MS-SMB2 3.3.5.15.5, App. F | T13.2a |
| R12 | A key names an open of the requesting session only. One of another session or node, of a closed open, or altered is `STATUS_OBJECT_NAME_NOT_FOUND`. A key never comes to name a later open. | MUST | App. F, §6.1, MS-SMB2 3.3.5.15.6 | T13.2a |
| R13 | The source may be on another tree of the session. | invariant | §10, MS-SMB2 3.3.5.15.6 | T13.2a, T13.2b |
| R14 | A request holds at most 256 chunks, each of 1 byte to 1 MiB, and 16 MiB in all. One over a limit, with a chunk of no byte or a negative target offset other than -1, whose input is too short for its head or its chunks, or whose destination is a pipe gets the limits response and copies nothing. | bound | App. F, MS-SMB2 3.3.5.15.6 | T13.2a |
| R15 | An output buffer under the 12 bytes of `SRV_COPYCHUNK_RESPONSE` is a plain `STATUS_INVALID_PARAMETER`. | MUST | §16.5, MS-SMB2 3.3.5.15.6 | T13.2a |
| R16 | The limits response is a value of its own and no failure, so a related request after it runs. A plain failure with the same status stays a failure, so one after it does not. | MUST | §16.5 | T13.2a |
| R17 | The request's chunks are one `Copy`, in the order sent. The reply counts the chunks and bytes written, which may be short, and a short copy is a success. | invariant | §10, App. F, RFC 17 §5.9 | T13.2a, T13.5 |
| R18 | The source's open needs read data and the destination's write data. `FSCTL_SRV_COPYCHUNK` needs read data on the destination too, and `FSCTL_SRV_COPYCHUNK_WRITE` does not. Else `STATUS_ACCESS_DENIED`, nothing copied. | MUST | MS-SMB2 3.3.5.15.6, RFC 17 §5.9 | T13.2a |
| R19 | A copy or clone whose source and destination ranges overlap in one file is `STATUS_INVALID_PARAMETER` (`ErrInvalid`) and changes nothing. | MUST | §10, S24 | T13.2a, T13.2b, T13.5 |
| R20 | A copy or clone between namespaces is `STATUS_NOT_SUPPORTED` (`ErrCross`) and changes nothing. | MUST | §10, S24 | T13.2a, T13.2b, T13.5 |
| R21 | A copy or clone from an incomplete source is `STATUS_IO_DEVICE_ERROR` at once and changes nothing. The service's refusal waits (O10). | invariant | §16.5, RFC 17 §5.9 | T13.5 |
| R37 | A copy or clone with a range that ends past the source's size is `STATUS_INVALID_PARAMETER` (`ErrInvalid`) and changes nothing. | MUST | RFC 17 §5.9, V26 | T13.2a, T13.2b |

### 3.3 Duplicate-extents

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R22 | Both codes are one `Clone`, answered only when done, at any alignment. | invariant | §10, App. F | T13.2b |
| R23 | A range over `clone_max_len`, 1 GiB as RFC 13 proposes it, is `STATUS_INVALID_PARAMETER` and changes nothing. | bound | §10, App. F, S24 | T13.2b |
| R24 | An input shorter than its struct is `STATUS_INVALID_PARAMETER`, and a source `FileId` that is not in the session `STATUS_INVALID_HANDLE`. | MUST | MS-SMB2 3.3.5.15.17, 3.3.5.15.18 | T13.2b |
| R25 | An `_EX` request whose structure size is not 48 is `STATUS_NOT_SUPPORTED`, and its unknown flags are ignored. | MUST | MS-FSA 2.1.5.10, `FSCTL_DUPLICATE_EXTENTS_TO_FILE_EX` | T13.2b |
| R26 | A range of no byte succeeds with no service call. | SHOULD | MS-FSA 2.1.5.10, `FSCTL_DUPLICATE_EXTENTS_TO_FILE` | T13.2b |

### 3.4 Ranges, sparse files, object ids and snapshots

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R27 | `SET_ZERO_DATA` is one `Deallocate` of the range, sparse or not, and never changes the file's size. | invariant | App. F, MS-FSA 2.1.5.10, `FSCTL_SET_ZERO_DATA` | T13.3b |
| R28 | A zero request with a short input, a negative offset, or a start past its end is `STATUS_INVALID_PARAMETER`. A start equal to its end succeeds. | MUST | MS-FSA 2.1.5.10, `FSCTL_SET_ZERO_DATA` | T13.3b |
| R29 | `QUERY_ALLOCATED_RANGES` answers the data ranges `Seek` finds, cut to the range asked and to the file's size. A zero ref under a newer overwrite record is data. | invariant | §10, App. F, RFC 17 §5.2 | T13.3b |
| R30 | A query with a short input, or a negative or overflowing range, is `STATUS_INVALID_PARAMETER`. One of no byte, or that starts at or past the end, succeeds with no range, whatever the output buffer. | MUST | MS-FSA 2.1.5.10, `FSCTL_QUERY_ALLOCATED_RANGES`; Samba's `fsctl_qar` for the buffer (O2) | T13.3b |
| R31 | A buffer under one range is `STATUS_BUFFER_TOO_SMALL`. One that holds some of the ranges and not all is `STATUS_BUFFER_OVERFLOW`, with the ranges that fit in its output buffer (O1), and stays a failure, so a related request after it does not run. | MUST | §16.5, MS-SMB2 3.3.5.15 | T13.3b, T13.5 |
| R32 | One query answers at most 4096 ranges, and stops at the request's deadline. | bound | RFC 24 §5.1, D5 | T13.3b |
| R33 | `SET_SPARSE` sets or clears the sparse attribute and nothing else. No input means set. A directory is `STATUS_INVALID_PARAMETER`. | invariant | §9.3, App. F, MS-FSA 2.1.5.10, `FSCTL_SET_SPARSE` | T13.3a, T13.3b |
| R34 | The object id is §9.1's 128-bit file id, never the `FileID`. Setting or deleting one is `STATUS_NOT_SUPPORTED`. An output buffer under the reply's 64 bytes is `STATUS_INVALID_PARAMETER`. | MUST | §9.1, App. F, App. E.3, MS-FSCC 2.3 | T13.1, T13.3b, T13.5 |
| R35 | The snapshot listing is empty: a count of zero, and zero returned. An output buffer under 16 bytes is `STATUS_INVALID_PARAMETER`. | invariant | §15, MS-SMB2 3.3.5.15.1 | T13.3b |

## 4. Decisions this epic takes

- **D1. The resume key is the source's `FileId` and 8 fixed bytes, all compared.** It is resolved with
  `GetAcrossTrees` in the requester's own session, so there is no key table, no lifetime and nothing
  to bound: the key dies with the open. Volatile halves are never reissued in a session (RFC 22
  §6.1), so a key cannot name a later open and needs no generation. The key is no secret: its holder
  already has the `FileId`, and another session's table does not know it. Marker: `decision:` at the
  resolver. Prior art: Samba's key holds the two
  halves of the open's id (`source3/modules/offload_token.c`).
- **D2. The copychunk request is decoded in two steps.** The 32-byte head goes through the codec, and
  the count is checked before a chunk is read or a slice made. An input too short for the head gets
  the limits response before the codec sees it. A `max=` tag would turn 257 chunks
  into a decode error, and the client would never learn the limits. Marker: `decision:`. Prior art:
  Samba checks the limits after the decode.
- **D3. Only the adapter's own limit checks give the limits response.** The service's `ErrInvalid`
  (an overlap, a range past the source's end, a negative source offset, a target offset of -1, which
  MS-SMB2 leaves out of the limits) is a plain failure. The Linux client
  lowers its limits for the whole mount to what the body says, so the body never carries anything
  else. Marker: `decision:`.
- **D4. The adapter checks read data on the destination of `FSCTL_SRV_COPYCHUNK`.** The service sees
  one `Copy` for both codes and cannot tell them apart. The check reads the open's `Access`, as E8
  checks a class's right. Marker: `decision:`. Prior art: Samba,
  `source3/modules/offload_token.c`. The service judges
  the source, and takes one opened with execute alone, as Windows and Samba do (smbtorture's
  `smb2.ioctl.copy_chunk_bad_access`).
- **D5. An allocated range query stops at 4096 ranges, 64 KiB of reply.** Each range costs two
  admitted `Seek` calls, and 8 MiB of output would ask a million. A client
  continues from the last range, as it must after any overflow. The Linux client asks 1024 at most. At the deadline
  the ranges found are answered the same way, and with none found the `Seek`'s error. Data zeroed
  between its two `Seek` calls is left out, and the loop goes on past it. Marker: `ponytail:`, replaced by one service call that lists
  ranges if fragmented files show it in a profile.
- **D6. The change of flags names the flags it changes.** `AttrChange` replaces every flag at once, so
  a sparse set that read the flags first would undo a hidden set that ran between. A mask beside the
  flags, as `ModeMask` is beside the mode, makes it one step. A guard on the change time was the
  alternative; under a steady writer it fails for ever. Marker: none.
- **D7. A file's control code on a pipe is `STATUS_NOT_SUPPORTED`,** and a copychunk whose destination
  is a pipe gets the limits response, as MS-SMB2 3.3.5.15.6 says. It says so of a source on a pipe too,
  but no key is given for a pipe and `GetAcrossTrees` finds none, so such a key is
  `STATUS_OBJECT_NAME_NOT_FOUND`. The codes E6 owns are not touched.
  Marker: `decision:`.
- **D8. A source on a tree that encrypts may be copied or cloned by a request on one that
  does not.** The bytes
  do not cross the network, the caller holds an open on each, and MS-SMB2 has no such check. The caller
  got its resume key through an encrypted open, so it could read and write the data itself.
  Marker: `decision:`.
- **D9. No control code of this epic takes longer than its call.** A copychunk is 16 MiB at most and
  answers a short count at the 30 s deadline. A `Clone` past it is the service's delay, held and run
  again by T9.5's row with no worker between attempts, and a run again after the clone ended finds it
  done. `CANCEL` ends a hold and lets a running attempt finish (RFC 20 §6.5), so nothing is told
  cancelled that was applied. Marker: none, both rules are the RFCs'.
- **D10. A copy of no chunk succeeds with zeros,** after the service judged both opens. MS-SMB2 sets
  no lower limit on the count. Prior art: Samba, which says it checked this against Windows.
  Marker: `decision:`.

## 5. Target tree

```text
internal/adapter/smb/ops/
  ioctl.go                 the general checks and the open's lookup [T13.1]
  errors.go                the rows for a directory [T13.1] and the limits response [T13.2a]
internal/adapter/smb/ops/ioctl/
  refused.go               the refused codes [T13.1]
  copychunk.go             resume key, both copychunk codes [T13.2a]
  clone.go                 both duplicate-extents codes [T13.2b]
  ranges.go                zero data, allocated ranges [T13.3b]
  sparse.go                [T13.3b]
  objectid.go              [T13.3b]
  snapshots.go             the empty listing [T13.3b]
pkg/metadata/, pkg/vfs/    the sparse marker, the mask of changed flags [T13.3a]
```

## 6. Subtasks

### T13.1 General checks and refused codes

**Subtask T13.1 estimate: 2.5 man-days.**

- **Track:** C. **Depends on:** S2, E3's T3.5, E3's T3.8, E7's T7.2b, and the RFC change of O2's
  directory row.
- **Covers:** R1 to R9, R34, R36.
- **Deliverables:** in the `IOCTL` handler, after T3.5's `Flags` check and before the table: the all-ones
  check, the open's lookup, the size checks and the call of E3's check of the credit charge (O7), which
  every later code gets; the refused codes as rows
  of the table; `ErrIsDir` on an `IOCTL` as `STATUS_INVALID_PARAMETER` (O2). A check T3.5 already has
  when this starts stays there.
- **Acceptance criteria:**
  - The order is `Flags`, all ones or lookup, sizes, credit charge, then the code.
  - Each code's row says whether it takes an open and whether it takes a pipe, so a new code cannot
    leave either out.
- **Tests:**
  - A table of every code of Appendix F, with an open, with an open of another tree, with no open, and
    with all ones. Catches a refused code that skips the lookup, a lookup that ignores the tree, or a DFS
    code that makes one.
  - Each refused code, the object id set, extended set and delete, and an unknown one through a wrapper
    that records service calls: the status, no call, and an `ECHO` answered after it. Catches a refusal that closes the connection.
  - The input count and each maximum at 8 MiB and one byte over. Catches a limit off by one, or
    checked on one field.
  - An input offset inside the header, at 4 past a boundary, and with a count past the message, on
    bytes written by hand. Catches a read past the end. A wild output offset still succeeds: catches
    a check on a field the server must ignore.
  - Every file code on a pipe, with a recording wrapper: no call. Catches a call made with the pipe's
    zero open.
  - No input, with an offset of 0 and with one past the message: served. Catches the offset checked when
    there is nothing at it, which refuses a `SET_SPARSE` with no buffer.
  - A charge of 0 and of 1 at 64 KiB and one byte over, and a charge of 2 at 128 KiB and one byte over,
    each sum in turn the larger, and an output count of `0xFFFFFFFF` beside an input: R36. Catches one sum checked, a sum
    that wraps, or a charge of zero always let through.
  - `ErrIsDir` injected on an `IOCTL` and on a `READ`: `STATUS_INVALID_PARAMETER`, and E3's status.
    Catches the row changed for every command.
- **Rules:** 1, 2, 3, 4, 6, 7, 8, 9, 10, 11, 12.

### T13.2a Resume key and copychunk

**Subtask T13.2a estimate: 3 man-days.**

- **Track:** C. **Depends on:** T13.1, E7's T7.2a, E7's T7.5b, E8's T8.3d.
- **Covers:** R5, R9 to R20, R37.
- **Deliverables:** the key's encoder and resolver; `SRV_REQUEST_RESUME_KEY`; both copychunk codes over
  one `Copy`; the function from the chunk lengths and the bytes copied to the three counts; the typed
  value behind the limits response, with its `NotFailure` row if T3.8 left it out.
- **Acceptance criteria:**
  - The key is resolved before the output buffer and the limits are checked, as MS-SMB2 orders them. An
    input too short for the head has no key to resolve, and only its output buffer is checked first.
  - Lengths are summed in 64 bits.
  - The byte count within a cut chunk is reported apart from the whole chunks written.
- **Tests:**
  - A resume key request with 31 bytes of output and with 32: refused, then a reply of 32 bytes whose
    context length is 0 and whose first 24 bytes work in a copychunk. Catches a reply of another
    length, or a short buffer not refused.
  - 256 chunks and 257, a chunk of 1 MiB and one byte more, 16 MiB in all and one byte more, a chunk
    of no byte, a count above the chunks sent, an input of 31 bytes and of none, a
    target offset of -2, and a destination on a pipe: success at each limit, the limits response past
    it, on hand-written bytes, with no `Copy` recorded. Catches an off-by-one, or a decode error in
    place of the limits. 256 chunks of `0xFFFFFFFF` bytes catch a sum that wraps.
  - Fuzz the request: no panic, no slice longer than the input allows, and what is accepted is within
    the three limits. Catches an allocation sized by the count.
  - A key used in a second session of the same user, after its open closed, after 1000 later opens,
    and with each of its 24 bytes changed in turn: `STATUS_OBJECT_NAME_NOT_FOUND`. Catches a key looked
    up node-wide, one that outlives its open, or bytes not compared.
  - A source on another tree of the session: copied. Catches `Get` used for the source.
  - A source opened without read data, a destination without write data, and a destination without
    read data through each of the two codes: refused, refused, refused for `FSCTL_SRV_COPYCHUNK` and
    allowed for the other. The destination's bytes are unchanged. Catches rights read from the
    caller's ACL, or one rule for both codes.
  - A client rule of the source's share that starts to refuse the caller after the open: refused.
    Catches only the destination's share admitted.
  - The counts over a table: all copied, stopped between chunks, stopped inside one, first chunk
    refused. `vfstest.Faults` tears a `Copy` for the pipeline half. Catches a short copy reported whole,
    which a client takes as the file copied.
  - Overlapping ranges, a range one byte past the source's end, a target offset of -1, a directory at
    either end, an injected `ErrCross` and an output buffer of 8 bytes: a plain error, `STATUS_NOT_SUPPORTED` for `ErrCross`, and a related `CLOSE` after it not run.
    A 257-chunk request and a related `CLOSE`: run. Catches the two answers of one status mixed.
  - A right shift within one file sent as chunks from the end backwards, as the Linux client sends it:
    the shifted bytes. Catches chunks sorted or joined.
  - No chunk: success and three zeros. The same with a source lacking read data: refused. Catches the
    service skipped.
- **Rules:** 1, 2, 3, 4, 6, 8, 9, 10, 11, 12.

### T13.2b Duplicate-extents

**Subtask T13.2b estimate: 1.5 man-days.**

- **Track:** C. **Depends on:** T13.1, E7's T7.2a, E7's T7.5b.
- **Covers:** R10, R13, R19, R20, R22 to R26, R37.
- **Deliverables:** both structs and both codes over one `Clone`.
- **Acceptance criteria:**
  - The status of a refused `Clone` is the error table's. The handler reads no length and no namespace.
  - The clone is atomic with and without the `_EX` flag that asks for it, so the flag changes nothing.
- **Tests:**
  - Each struct against a vector written by hand from MS-FSCC, since no Samba capture holds either
    request, the first's fields checked against Samba's `fsctl_dup_extents_to_file`. Catches the two
    halves of the source's `FileId` swapped.
  - A source closed, of another session, and of another tree: `STATUS_INVALID_HANDLE` twice, then
    cloned. The request's own open closed: `STATUS_FILE_CLOSED`. Catches one status for both ends.
  - A source without read data and a destination without write data: refused and unchanged.
  - An input one byte short, an `_EX` size of 47 and 49, and an unknown flag: each status of R24 and
    R25. Catches the flag refused.
  - No byte: success and no recorded call, with a missing source still refused.
  - Overlapping ranges of one file, and adjacent ones: refused and unchanged, then cloned. A range one
    byte past the source's end, and a directory at either end: refused and unchanged. Catches a clone
    cut to the source's size.
  - `ErrInvalid` and `ErrCross` injected on `Clone`: their statuses, and never the limits response.
    `memory.New` has no `clone_max_len`: `TestV26` in `internal/vfs/integration` already holds the
    service to it on the engine, and T16.1 runs it through SMB.
- **Rules:** 1, 2, 4, 6, 7, 8, 9, 10, 11, 12.

### T13.3a The sparse marker

**Subtask T13.3a estimate: 1 man-days.**

- **Track:** C. **Depends on:** S2, and the RFC change of O4.
- **Covers:** R33.
- **Deliverables:** the sparse marker RFC 7 §2.1 lists and the code lacks, exported by `pkg/vfs`; a mask
  of the flags a change names, on `AttrChange` and in the store (D6), used by T13.3b and by E8's
  `Basic` set. A change with no mask behaves as today.
- **Acceptance criteria:**
  - Files stored before the marker existed read back with it clear, and no other flag moves its bit.
  - A masked change is judged as an unmasked one is, immutable and append-only files included.
  - A mask that names the sparse flag on a directory is `ErrIsDir`, and nothing changes.
- **Tests:**
  - Conformance rows: set sparse on a hidden file, clear it, and set hidden on a sparse one. Catches
    a flag lost.
  - The sparse flag named on a directory, set and clear, beside a hidden change: `ErrIsDir`, and neither
    flag moves. Catches a refusal left to the adapter, or one made after a part is stored.
  - Two callers change different flags of one file at once, many times, under `-race`: both changes
    hold. Catches a read and a write in two steps.
  - A mask naming the immutable flag from an unprivileged caller: refused. Catches the mask used to
    pass the flag check.
- **Rules:** 1, 6, 7, 8, 9, 10, 11, 12.

### T13.3b Ranges, sparse, object ids and the empty listing

**Subtask T13.3b estimate: 3 man-days.**

- **Track:** C. **Depends on:** T13.1, T13.3a, E6's T6.1b, E7's T7.5b, E8's T8.3b, E8's T8.3d and the RFC
  change of O1.
- **Covers:** R5, R10, R27 to R35.
- **Deliverables:** `SET_ZERO_DATA`, `QUERY_ALLOCATED_RANGES`, `SET_SPARSE`, `GET_OBJECT_ID`,
  `CREATE_OR_GET_OBJECT_ID` and `SRV_ENUMERATE_SNAPSHOTS`; the typed value of an overflowing range
  query, whose row is a failure and whose body holds the ranges.
- **Acceptance criteria:**
  - `SET_SPARSE` is one `SetAttr`, whose mask names the sparse flag alone. The service refuses it on a
    directory. An input longer than its struct is read as far as the struct.
  - An object id reply names the volume's object id as the birth volume and the file's id as the birth
    object, with a zero domain.
  - The listing makes the `Snapshots` call, so the share still admits the caller. T13.4 replaces its
    encoder.
- **Tests:**
  - A file of data, hole and data, with buffers of 0, 15, 16, 31 and 32 bytes: too small twice,
    overflow with the first range twice, then both ranges. Catches a range cut in half, or an
    overflow with no range, which the Linux client reads as no data left.
  - The same file queried from inside each part, past the end, for no byte, and with an end that
    wraps. The hole at the end of the file is not a range. Catches ranges not cut to the request, or
    an end past the size.
  - A file of 4097 ranges and an 8 MiB buffer: 4096 and overflow, and a second query from there gives
    the last. Catches no bound, or a success that hides the rest.
  - A `Seek` that fails with a delay after three ranges: those three and overflow. One that fails
    first: its error. Catches an endless hold of a long query.
  - A truncate between two `Seek` calls, forced by a hold on the second: the ranges below the new end.
    Catches `ErrPastEnd` sent to the client as a failure.
  - A query through an open without read data, and a zero through one without write data:
    `STATUS_ACCESS_DENIED`. Catches a right not judged.
  - Zero across the end of the file, past it, over nothing, and with the start after the end: the
    bytes read back, the size unchanged, one status refused. Catches a file grown, or a negative
    length sent to the service.
  - Zero and an allocated range query on a directory: `STATUS_INVALID_PARAMETER`. The object id of one:
    answered, as MS-FSA has it. Catches one rule for every code.
  - Zero a range another open has locked: `STATUS_FILE_LOCK_CONFLICT` and the bytes unchanged.
  - Sparse with no input, with 0, with 1 and with 0xFF, each followed by a query of the attributes; a
    directory; and a file with data and holes whose ranges stay the same. Catches an absent input read
    as clear, or a clear that fills holes.
  - The object id of a file equals its `FileIdInformation` id, and the reply holds no 8-byte window of
    its `FileID`. Catches the handle's id on the wire.
  - Output buffers of 63 and 15 bytes for the object id and the listing: refused. Of 64 and 16:
    answered whole.
- **Rules:** 1, 2, 4, 6, 8, 9, 10, 11, 12, 13.

### T13.5 The rows on memory.New

**Subtask T13.5 estimate: 1.5 man-days.**

- **Track:** C. **Depends on:** T13.2a, T13.2b, T13.3b, E3's T3.7, E6's T6.1b, E7's T7.6b, E7's T7.7,
  E8's T8.3b.
- **Covers:** R17, R19 to R21, R31, R34.
- **Deliverables:** the SMB rows of §18 for §10 and §9.1's file ids, the copychunk step of §16.5's delay
  causes, and §16.6's two chain rows, through the whole pipeline; the list, on E15's
  issue, of the `smb2.ioctl` tests of O2 that this epic leaves failing. E15 writes their `known.yaml`
  entries when it turns the suite on, and T16.3 works through them.
- **Acceptance criteria:**
  - Each step that needs the engine or a real client is named with its owner: the write held behind a
    512 MiB clone, `clone_max_len` and the 4 GiB copy are T16.1's, Explorer is T16.5's, and the NFSv3
    handle is T16.6's.
- **Tests:**
  - A failure an `IOCTL` shares, and a copychunk failure in a chain, as §16.6 writes them. Catches a
    `NotFailure` row keyed by a shared error.
  - An overlapping copychunk and clone through two trees of one share: refused, the file unchanged.
    Catches the same file not known as such across trees.
  - Copychunk and clone with `ErrIncomplete` from `vfstest.Faults`: `STATUS_IO_DEVICE_ERROR` at
    once, with no interim. The service cannot refuse such a source yet (O10).
    Catches the error held.
  - A copy held in the service until its interim is seen, then released: the copy's own reply. A
    `CANCEL` sent between the two changes neither. Catches a copy reported cancelled and applied.
  - The file ids of one file from `FileIdInformation`, `FileInternalInformation`, `QFid` and the object
    id, again after a restart over the same store, and of a file on another share. Catches ids that disagree, or a digest
    made anew by each process.
- **Rules:** 1, 4, 5, 6, 8, 9, 10, 11, 12, 13.

## 7. Order of work

T13.1 and T13.3a start together. T13.2a and T13.2b do not wait for each other.

```mermaid
flowchart LR
  S2{{"S2 test foundations"}}:::sync --> T1["T13.1 checks, refusals"]
  S2 --> T3a["T13.3a sparse marker"]
  E3(["E3 T3.5, T3.8"]):::ext --> T1
  n72(["E7 T7.2a, T7.2b"]):::ext --> T1
  T1 --> T2a["T13.2a copychunk"]
  T1 --> T2b["T13.2b duplicate-extents"]
  T1 --> T3b["T13.3b ranges, sparse, ids"]
  T3a --> T3b
  n72 --> T2a
  n72 --> T2b
  n75(["E7 T7.5b CREATE"]):::ext --> T2a
  n75 --> T2b
  n75 --> T3b
  n8d(["E8 T8.3d access, digest"]):::ext --> T2a
  n8d --> T3b
  n8b(["E8 T8.3b QUERY_INFO"]):::ext --> T3b
  n8b --> T5
  T2a --> T5["T13.5 rows"]
  T2b --> T5
  T3b --> T5
  n37(["E3 T3.7 HoldCodec"]):::ext --> T5
  E6(["E6 T6.1b TREE_CONNECT"]):::ext --> T5
  E6 --> T3b
  n76(["E7 T7.6b, T7.7"]):::ext --> T5
  T3a --> n84(["E8 T8.4b SET_INFO"]):::ext
  nO2(["O2, an RFC change"]):::ext --> T1
  nO1(["O1, an RFC change"]):::ext --> T3b
  nO4(["O4, an RFC change"]):::ext --> T3a
  T5 --> E16(["E16"]):::ext
  classDef sync stroke:#b07d00
  classDef ext stroke:#888888
```

Checkpoints: after T13.2a a client copies on the server; after T13.3b every code of Appendix F
answers.

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| PR | Subtasks | Man-days | After | Why together |
|----|----------|----------|-------|--------------|
| 1 | T13.3a | 1 | S2, O4 | store and service, reviewed by other people |
| 2 | T13.1 | 2.5 | T3.5, T3.8, T7.2b, O2 | every later code goes through it |
| 3 | T13.2a, T13.2b | 4.5 | PR 2, T7.2a, T7.5b, T8.3d | one resolver for the source |
| 4 | T13.3b, T13.5 | 4.5 | PR 1, 2, 3, T3.7, T6.1b, T7.5b, T7.6b, T7.7, T8.3b, T8.3d, O1 | the last codes and the epic's rows |

## 9. Open points

- **O1. An overflowing range query must carry the ranges that fit.** RFC 22 §16.5 left
  `QUERY_ALLOCATED_RANGES` out of the statuses whose response keeps its body, so it sent the error
  body and no range. MS-SMB2 3.3.5.15 says the data SHOULD be copied, Samba does so, and
  `smb2.ioctl.sparse_qar_truncated` asserts it. The Linux client's `SEEK_DATA` asks with room for one
  range, takes the overflow as success and reads an answer with no range as no data left, so a
  sparse-aware copy could **lose data without an error**. Windows up to Server 2012 R2 sends the
  error alone (MS-SMB2 note 380). R31 keeps the status a failure in a chain, as §16.6's row
  asserts, and adds the body. Settled: RFC 22 §16.5 says so.
- **O2. Statuses where RFC 22 and `smb2.ioctl` differ.** This document follows RFC 22, or the service
  where it is silent, and T13.5 hands the failing tests to E15. §18's list of expected failures
  names none of them. Owner: a ruling on RFC 22 §10, §16.5 and §18, before E16's burn-down; until
  then E15 lists them as planned. The
  last row is settled: §16.5 has its exception.

  | Case | Here | The suite, and where it is from |
  |------|------|------|
  | copychunk onto an overlapping range | `STATUS_INVALID_PARAMETER` | success; the Linux client's collapse of under 1 MiB sends one and fails |
  | copychunk past the source's end | `STATUS_INVALID_PARAMETER`, nothing copied | `STATUS_INVALID_VIEW_SIZE`, with the chunks before it copied |
  | copychunk meeting a lock | the error body | the same status with a 12-byte body of zeros (MS-SMB2 3.3.5.15.6.1) |
  | clone onto an overlapping range, or past the source's end | `STATUS_INVALID_PARAMETER` | `STATUS_NOT_SUPPORTED` (MS-FSCC 2.3.8, MS-FSA) |
  | clone past the destination's end | grows the file | cut to the destination's size, which stays, as Samba does to match Windows; `dup_extents_len_beyond_dest` |
  | clone meeting another open's lock, on either range | `STATUS_FILE_LOCK_CONFLICT`: RFC 17 §5.9 judges a clone's locks as a read's and a write's | success; `dup_extents_src_lock`, `dup_extents_dest_lock` |
  | clone from a sparse file to one that is not | cloned | `STATUS_NOT_SUPPORTED` (MS-FSA) |
  | ranges of a file that is not sparse, after a zero or a copy of a hole | the hole is no range: §9.3 lets every file have holes | one full range (MS-FSA); `sparse_punch`, `sparse_copy_chunk` |
  | clearing sparse on a file with holes | the holes stay | fully allocated (MS-FSA); `sparse_punch`, `sparse_hole_dealloc` |
  | copychunk to an open with append data and no write data | `STATUS_ACCESS_DENIED`: the service asks for write data | allowed by MS-SMB2 3.3.5.15.6 and Samba; no test |
  | ranges asked from the file's end or past it, with a buffer under one range | success, no range, as Samba | `STATUS_BUFFER_TOO_SMALL`: MS-FSA exempts a range of no byte alone; no test |
  | zero, allocated ranges, sparse, a copy or a clone on a directory | `STATUS_INVALID_PARAMETER`, as §16.5 | the same for sparse; MS-FSA has `STATUS_NOT_SUPPORTED` for a clone onto a directory |

- **O3. A copy out of an encrypting share.** D8 lets a request that is signed and not encrypted copy
  from a share that encrypts into one that does not. Settled in review (Marco): it is allowed.
- **O4. A mask of changed flags.** RFC 17's `AttrChange` and RFC 7 §11.1 have no field for D6. E8's
  `Basic` set needs it as much: it must keep the sparse marker and the immutable flag of a file whose
  other attributes it sets, and `Apply` replaced every flag before the change. The change
  also says that a mask naming the sparse flag on a directory is `ErrIsDir`. Agreed in review (Marco). Owner: a change to
  RFC 17 and RFC 7, before T13.3a. Settled: RFC 7 §2.1 and §11.1 and RFC 17's `AttrChange` have it. [#8932](https://github.com/cubbit/dittofs/pull/8932) makes E8's T8.4b
  depend on T13.3a, with its mask and its test.
- **O5. Who may set sparse: settled.** Sparse is a stored marker, so RFC 7 §7.7 lets an open whose
  grant holds write attributes set it, whoever owns the file. An open with write data alone, which
  MS-FSA lets set it too, keeps the owner rule.
- **O6. The status of a refused code.** Appendix F says `STATUS_NOT_SUPPORTED`. MS-SMB2 3.3.5.15 has
  `STATUS_INVALID_DEVICE_REQUEST` for the shared virtual disk codes, and for a code the server allows
  and the file system lacks. This document gives one status to all. Owner: RFC 22.
- **O7. The checks of R1, R3, R4 and R36.** The first three are general to `IOCTL`, and E3's document does
  not state them. T13.1 builds what T3.5 left out. MS-SMB2 3.3.5.2.5 asks R36's check of every command
  with a payload, and no document states it: E3's R22 charges a request and never compares the charge
  with its sizes. Settled in review (Marco): the check is E3's, where a request is
  charged, and T13.1 only calls it. Owner: E3's document for the function, and E7's and E8's for calling
  it. If T3.6 merges without it, T13.1 adds it there.
- **O8.** A copy whose chunks lie apart is judged over the whole range between them, so a lock in a gap
  refuses it, by a `ponytail:` in `internal/vfs/copy.go`. Owner: the RFC 17 plan, if a client is seen
  refused.
- **O9.** The SMB plan counts 4 subtasks and 9 man-days, and its gap 35 proposes generation bits in the
  resume key, which D1 makes needless. The next change to the SMB plan carries both.
- **O10. The refusal of an incomplete source.** RFC 17 §5.9 has the service refuse one, and
  `internal/vfs/copy.go` does not, by a `decision:`, since no file carries the mark. R21 is met here by
  the adapter's status alone. Owner: RFC 12, whose snapshot view brings the mark, as
  [the RFC 17 plan's ledger](rfc-17-vfs-plan.md) already records.
