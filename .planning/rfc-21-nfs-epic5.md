# Epic 5: NFS adapter v2 NFSv4 namespace, attributes and data

**Sources:** [RFC 21](../docs/internals/rfcs/rfc-21-nfs.md) §2.3's NFSv4 sizes and the `READ`
hook, §5.1's `lease_time`, §5.2's two special stateids that name no open (all zeros, all ones),
§7.1, §7.2 and §7.3 for NFSv4, §7.4's single-node part, §8 other than the ACL attributes, §9.1 and
§9.2's NFSv4 rules, §11's decoding paragraph for `fattr4` and the `READ` and `WRITE` data,
§11.3's NFSv4 column and rules other than exclusive create, the ACL paragraphs and `mode_umask`,
§10's ruling on `NFS4ERR_WRONGSEC`, §11.5's rows for the service errors this epic's operations
meet and the drain roles of its operations, §11.6's golden vectors for the NFSv4 attribute table and for those rows, §12's N7, N8,
N9, N16's ctime half, N17's and N23's adapter halves, N19's NFSv4 half, N20's not-supported rows and
N26 for its translations, §13's rows named in §3 below, Appendix B other than its ACL rows and
`mode_umask`, Appendix C's layout row, and Appendix D's NFSv4 file-handle, name, attribute, listing
and I/O rows;
[RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.3's one mutating call, its exemption of
`Find` and its clamp of a `READ`, §4.5's error table, §4.7's `Invocation.Bound` and `Role`, §4.10's
NFSv4 entry points and their files, §5.3's data path, §5.4's vectors and fuzzing for this epic's
codecs, §6.10's 0-allocation gates for NFSv4 `READ`, `WRITE` and `GETATTR`, and §7.1's call-site
rule for `Root` and `SecInfo`;
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0's `FilesystemInfo.MountedOn` and
`Capabilities.UTF8Only`, §4.3's `TypeError`, §4.9's sentence that the service returns the
pseudo-filesystem's `fsid`, change attribute and mount crossings, and §5.10's `LOOKUPP` at a
share's root, for the service's half (T5.2);
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md) §4.5, for the owner strings this epic puts on
the wire. Every citation is `develop`'s text, which reaches `feat/storage-v2` with the cherry-pick
of RFC changes.
Cited, not owned: RFC 8881, RFC 7530 and RFC 7862 for the bytes, attribute numbers and status
values; RFC 20 §2.5's layout of `ops/`.
**Track:** C.
**Epic 5 estimate: 9 subtasks, 27.25 man-days.**
**Depends on:** **S2**, NFS's test foundations in CI: E1's request state (`protocol.State`,
`SetFH`) and NFSv4 table with its members' table, E2's `nfsharness` and knfsd's captures cut into
golden files, S0's `vfstest.Mutations` and golden helper. Beyond S2, pieces of three epics broken
down beside this one, each named by id in the subtask that takes it (§9, point 3): **E4**'s
`translate` package and server-time choice (T4.4), its `READ` reply segment with `Attach` (T4.2), its
linked-list kind (T4.6), its access-mask table (T4.8) and `translate.Fit` with the colliding-name
fixture (T4.11); **E3**'s scripted client (T3.2) and `core`'s own refusals in NFSv4's tables,
`ErrNoFH` among them (T3.4); **E7**'s resolution of a `Claimed` caller (T7.1), without which an
`AUTH_SYS` call is refused at admission, and its owner schemes (T7.2), without which `owner` and
`owner_group` spelled `name@domain` answer `ErrInvalid`.
**Blocks:** E6, whose ACL attributes ride T5.3's `fattr4`, T5.4's and T5.5's `GETATTR`,
`SETATTR`, `VERIFY` and `NVERIFY`, and T5.6's `CREATE`; E9, whose `OPEN` takes the current filehandle T5.1's operations set and whose stateids
extend T5.5's stateid function; E12, whose `READ_PLUS` reuses T5.8's hook and whose attributes join
T5.4's encoder; S4, whose namespace half is T5.9's; E16, which runs these rows end to end. E12's
T12.4 edits this epic's `write.go`, `setattr.go` and `remove.go`, and E9's T9.9 extends its
`read.go`, `write.go` and `setattr.go`.

---

## 1. Goal

Epic 5 gives NFSv4 every operation that needs no client state: an NFSv4 client walks the
pseudo-filesystem into a share, reads and sets attributes, creates, links, renames and removes,
lists directories, and reads and writes under the anonymous stateids, each operation one row of
E1's members' table and at most one mutating service call.

**At the end of the epic:**

- `PUTROOTFH`, `LOOKUP` and `GETATTR` walk from the pseudo-root into a share over loopback, the
  share's root reporting the share's `fsid` and its own mount node's number as its
  `mounted_on_fileid`, with no pseudo-filesystem code in the adapter;
- `GETATTR` answers every REQUIRED attribute and every Appendix B attribute but the ACL ones and
  `mode_umask`, per minor version, from the `File`, the share's `StatFS` or a fixed value, leaving
  out what it does not serve, its decode and encode at 0 allocations; `fattr4` decodes into one
  optional field per attribute;
- `SETATTR`, `VERIFY`, `NVERIFY`, `ACCESS`, `CREATE`, `LINK`, `REMOVE`, `RENAME`, `READLINK` and
  `READDIR` answer from one mutating call at most, `change_info4` never atomic, cookies the
  service's digests and the verifier the share's;
- `READ` and `WRITE` serve the all-zeros stateid as an anonymous open and `COMMIT` commits on one,
  a `READ` clamped by its row's `Bound` hook to the room the compound leaves it and never below one
  byte, its data a segment of the reply, never copied;
- `OPENATTR`, `DELEGPURGE`, `SET_SSV` and the five layout and device operations answer
  `NFS4ERR_NOTSUPP` from one handler, and each NFSv4.1 code added here sent under NFSv4.0 is
  answered `NFS4ERR_OP_ILLEGAL`.

### 1.1 In scope

The generator's bitmap-selected attributes, with a second decoder (its linked lists are E4's);
`ops/v4`'s rows for `PUTFH`, `PUTROOTFH`, `PUTPUBFH`, `GETFH`, `SAVEFH`, `RESTOREFH`, `LOOKUP`,
`LOOKUPP`, `SECINFO`, `SECINFO_NO_NAME`, `GETATTR`, `SETATTR`, `VERIFY`, `NVERIFY`, `ACCESS`,
`CREATE`, `LINK`, `REMOVE`, `RENAME`, `READLINK`, `READDIR`, `READ`, `WRITE`, `COMMIT`, and the
not-supported rows of `OPENATTR`, `DELEGPURGE`, `SET_SSV` and the layout and device operations,
each with its drain role; the NFSv4 error rows of every service error these operations meet, with
their golden file; the import test's NFS entry files for `Root` and `SecInfo`; the service's half
of the pseudo-filesystem's mount crossing, capabilities and `SECINFO` styles, `LOOKUPP` at a
share's root, and the `TypeError` its type refusals carry (T5.2); a tearing fault in `vfstest.Faults`; golden files for every row; the loopback
rows named in §3.

### 1.2 Out of scope

- `acl`, `dacl`, `sacl`, `aclsupport`, `mode_umask`, `mode_set_masked`, a `mode` set with an ACL,
  `who` in an ACE, and `mode_umask` and `acl` in `suppattr_exclcreat`: E6, which adds them to
  T5.3's attribute struct and T5.4's `supported_attrs`.
- Every stateid but the two special ones that name no open: the current stateid, open, lock and
  delegation stateids, their principal check and their per-request drain roles (E9's T9.3, E10). Until
  E9, a `READ`, `WRITE` or `SETATTR` quoting one is `NFS4ERR_BAD_STATEID` (D3).
- `OPEN`, its exclusive create's `CreateVerifier`, an `OPEN` of a delete-pending file, and the
  "§11.3 read-only marker" row, which needs an `OPEN` for write: E9. This epic answers the
  delete-pending and read-only refusals its own operations meet (R36, R42).
- The session precondition: this epic's NFSv4.1 cases on `nfsharness` run with no `SEQUENCE`;
  E8, when it adds the session precondition to the rows, starts them with one.
- The session's reply budget: E8's T8.7 sets `protocol.State`'s budget (`MaxReply`, `MaxCached`, `Grant`, `Budgeted`) in `SEQUENCE` and makes
  A1's runner change; T5.8's hook reads `Grant`. The NFSv4.1 session steps of the §2.3 row: E8.
- `core`'s own refusals in NFSv4's tables, `ErrNoFH`, `ErrMoved` and `ErrDraining` among them: E3.
  The drain test: E10's T10.9. `fs_locations` naming another gateway on a drain is a (cluster) part, in the
  plan's deferral ledger, row "RFC 21's (cluster) parts".
- `WANT_DELEGATION` and `GET_DIR_DELEGATION`: E10's T10.8. `ALLOCATE` (T12.7), `IO_ADVISE`,
  `WRITE_SAME`, `COPY_NOTIFY`, `LAYOUTERROR`, `LAYOUTSTATS` (T12.7) and the xattr operations
  (T12.6): E12. Advertising no pNFS role in `EXCHANGE_ID` (N20's other half): E8's T8.3.
- NFSv3's halves of the rows this epic shares with E4 ("App. B directory link count", "§9.2 change
  info", N7, N8, N19): E4. RFC 21 §13's "§8.1 ctime" as written, an SMB client and an NFSv3
  `GETATTR` (§9, point 5; E16's T16.6, R49), pynfs's attribute tests, and "§9.1 loss verifier",
  which needs a loss below the service (E16's T16.2, R18): E16.
- Snapshots over NFS (a snapshot's `fsid`, its root's `mounted_on_fileid`, `NFS4ERR_ROFS`): the
  plan's deferral ledger, row "Snapshots over NFS". The namespace move over NFS: row "The
  namespace move over NFS". A batched `Spell`: row "A batched `Spell`".
- RFC 21 §11.5's `TypeError` rows for operations outside this epic: `OPEN`, `LOCK` and `LOCKT`
  (E9), `COPY`, `CLONE`, `DEALLOCATE` and `SEEK` (E12), each answered by its own valid errors when
  its row lands. NFSv3 has no status for either case and maps the sentinel, so E4 adds nothing. T5.2
  builds the service's `TypeError` at every site, theirs included.
- Who records `adapter_translation_refused_total{reason="attribute"}`, whose producer is T5.5's
  translation: open with the RFC's author (rule 3); no recorder is added here.

### 1.3 Names used here

- **E1**, epic 1, the NFS surface: `protocol.State` and `SetFH`, the NFSv4 table and its members'
  table, the vector check and `FuzzCodec`.
- **E2**, epic 2, test foundations: `nfsharness`, whose runner exempts a call by the request it
  came in, and knfsd's captures cut into golden files.
- **E3**, the RPC layer: each call's `Identity` built at route, `core`'s refusals in every table
  (T3.4) and the scripted client, `adaptertest/nfsclient` (T3.2).
- **E4**, NFSv3 and MOUNT, which builds the encoder's `resources.Buf` segment for a `READ` (T4.2),
  the `translate` package with its times and server-time choice (T4.4), the generator's linked
  lists (T4.6), the access-mask table (T4.8), `translate.Fit` and the colliding-name fixture
  (T4.11), and NFSv3's halves of the shared rows.
- **E5**, this epic. **E6**, the NFSv4 ACL attributes. **E7**, identity's NFS side: a `Claimed`
  caller resolved (T7.1) and the owner schemes behind `Spell` and `Find` (T7.2).
- **E8**, clients and sessions, which owns `SEQUENCE` and the session's reply budget.
- **E9**, opens, stateids and locks. **E10**, delegations and the back channel.
- **E12**, the NFSv4.2 operations. **E13**, RPCSEC_GSS, with the privilege of a Kerberos caller.
- **E16**, E2E green: the suites, the cross-protocol rows, the composed node's rows and the
  totality test.
- **A1**, an amendment to RFC 20 §4.3 and §4.7, agreed in #5166: the compound runner asks a
  member's `Bound` hook again just before the member runs.
- **S0**, the shared test pieces of the RFC 22 implementation plan's epic 2: `vfstest.Mutations`,
  `adaptertest/golden`, the import test's call-site rules.
- **S2**, NFS's test foundations in CI, after E2 and S0: what this epic starts from.
- **S4**, an NFSv4.1 session over loopback, after E8's T8.8, which needs E3's T3.2, E5's T5.4, T5.8
  and T5.9, and E8's T8.6 and T8.7.
- **S6a**, `Spell`, `Find` and resolution in the service (RFC 18's implementation plan's S2),
  which already holds on `feat/storage-v2`: `SchemeUID` and `SchemeGID` answer on `memory.New`,
  while `SchemeOwner` answers `ErrInvalid` until E7's T7.2.

## 2. How the general rules apply

The rules are those of [the RFC 21 implementation plan's §1.5](rfc-21-nfs-plan.md#15-general-rules-for-each-epic),
cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests, under `-race` ([`CLAUDE.md`, "Writing tests"](../CLAUDE.md#writing-tests)) | all | each handler on `nfsharness` against `memory.New` (kind 2), errors through `vfstest.Faults` (kind 3), with T5.8's tearing fault, also kind 3, the one-call rule from S0's `vfstest.Mutations`; the generated codecs against second decoders written by hand; the pure translations (attributes, `ACCESS` bits, flavours, the listing's fit, stateids) as functions of their inputs; T5.2's service half in `internal/vfs`'s own tests; no other double |
| rule 2, fuzz tests where relevant | T5.3, T5.5 | a bitmap type in `wire`'s generated test codec, which `wire`'s fuzz target checks against its second decoder (the list type's is E4's T4.6); `fattr4`'s `attrlist4`, which rule 2 names, gets `FuzzAttrs` in `ops/v4`: decode in T5.3, then the attribute translation in T5.5, no panic, a value or a named refusal (R4, R33); every generated struct is already in E1's `FuzzCodec` |
| rule 3, observability follows RFC 25 and RFC 20 §10 | T5.5 | no recorder in NFS code; each row named after its operation, so `core` names its span and `op` label; `adapter_translation_refused_total{reason="attribute"}` waits for the decision on who records it (§1.2), and T5.5's refusal is a named value it can count then; no label, attribute or log line carries a name, a path or an owner string |
| rule 4, profiling: leaks, allocations and contention | T5.4, T5.8 | `GETATTR`'s, `READ`'s and `WRITE`'s decode and encode at 0 allocations, registered in `unit/adapter-allocs` (R60); every loopback test ends with `adaptertest.CheckLeaks`; no registry, table or timer here, so no mutex profile |
| rule 5, public interface and internals, at the layer that consumes a value ([`CLAUDE.md`, "Verifying a change"](../CLAUDE.md#verifying-a-change)) | all | each translation is asserted on the reply bytes a client decodes: `nfsharness`'s for a member, the scripted client's over loopback for §3's last table; T5.2's service fields on the `GETATTR`, `SECINFO_NO_NAME` and `LOOKUPP` replies that read them, in T5.2, T5.4 and T5.9 |
| rule 6, known failures shrink | none | no `pynfs`, `cthon04` or `nfstest` test runs before the cutover, and nothing here is listed in a `known.yaml` |
| rule 7, v2 ignores v1 | all | nothing from `develop`'s `v4` package, its `pseudofs` and attribute encoder included; attribute numbers and statuses from RFC 8881, RFC 7530 and RFC 7862 |
| rule 8, real dependencies for properties of those dependencies | T5.1 to T5.9 | golden files cut from knfsd's captures where E2's areas hold the operation, written by hand from RFC 8881 and RFC 7530 under epic 1's naming where they do not; real TCP over loopback through `core` |
| rule 9, code comment conventions ([`CLAUDE.md`, "Code comments"](../CLAUDE.md#code-comments)) | T5.1 to T5.8 | each decision of §4 leaves the marker it names; RFC 21 §2.3's `ponytail:` on one transfer size at `maxread`'s and `maxwrite`'s constant, and its `decision:` on an unclamped `READDIR` at `READDIR`'s hook; the `ponytail:` notes on a `GetAttr` of the directory for the cookie verifier (T5.7, D9) and on one `Spell` per owner and group (T5.4, D4) |
| rule 10, a test must be able to fail | all | each test names the break it catches; none asserts a stub's answer; a golden vector is cut from a capture or written from the RFC, never from the encoder under test |
| rule 11, a symbol is exported only if an interface uses it | T5.1, T5.2, T5.4, T5.8 | no export in `nfs/wire`: the generated code uses the runtime's existing `Bool` and arrays; exported: T5.2's two `pkg/vfs` fields and `vfserr.TypeError`, for every adapter; T5.4's three flag constants in `pkg/vfs`, `FlagHidden`, `FlagSystem` and `FlagArchive`, for every adapter, which may not import `entity` to name them; T5.1's `AddShare`, `Grant`, `Policy`, `Admit`, `Quiesce` and `RemoveShare` in `pkg/vfs/vfstest/memory`, for every adapter's tests, which may not import `entity` to build a share themselves; T5.4's two memory fixtures there, `AddGroup` and `MintUnnamedUser`, for every adapter's tests of owner strings, for the same reason; and T5.8's `Tear` on `vfstest.Faults`, for every adapter's tests. Every handler, the attribute struct and the translations stay unexported in `ops/v4` |
| rule 12, each subtask creates only what it declares | all | each row lands with its handler, error rows, golden files and tests; the generator's bitmap kind with its first consumer named by id (T5.3's struct); `stateid.go` with its first consumer, `SETATTR` (T5.5); nothing for an operation another epic owns |
| rule 13, translate, never decide | all | each handler makes the calls Appendix D names, at most one mutating, and maps their errors; no handler branches on a file's mode, owner or ACL, or on whether a handle is a pseudo directory's; what the service lacked (the mount crossing, a pseudo directory's capabilities, `SECINFO`'s two styles, `LOOKUPP` at a share's root, a type refusal naming a symbolic link) is added to the service by T5.2, not composed in a handler; `READLINK`'s refusal of a non-symlink and `VERIFY`'s comparison are the protocol's encodings, each with its `decision:` (D7, D10) |
| rule 14, nothing deferred is lost | all | §1.2 names the owner of each part of an obligation this epic leaves out; D3's interim answer names E9 |

## 3. Requirements and invariants

Every MUST and MUST NOT that RFC 21, RFC 20 and RFC 17 place on this epic, numbered so that
subtasks and tests can cite them. R69 to R73 were added after review and sit with their topic, so
the numbers are not in order and no number is missing.

**Decoding and the generator**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Every field the tags carry is bounded: NFSv4 file handles at 128 bytes, every other opaque, string and array at §2.3's transfer sizes | MUST | RFC 21 §11 (decoding), §7.1 | T5.1, T5.3 |
| R2 | `fattr4`'s `attrlist4` is decoded into one optional field per attribute the `attrmask` bitmap selects, so the attribute translation reads fields, never bytes | MUST | RFC 21 §11 (decoding) | T5.3 |
| R3 | A procedure has no codec of its own: its request and reply structs are decoded and encoded by the one generated codec | MUST | RFC 21 §11 (decoding) | T5.3, T5.7 |
| R4 | Every decoder of a peer's bytes is fuzzed, `fattr4`'s `attrlist4` among them: no panic, every read inside the buffer, and a value that matches a second decoder or re-encodes to bytes that decode to the same value; the codec's runtime is checked against a second decoder written by hand | MUST | RFC 20 §5.4; RFC 21 §11 (decoding), §11.6 | T5.3 |
| R5 | Every row added has a golden vector from the specifications or the reference captures, never only from the codec under test, and §11.6's golden files for the NFSv4 attribute table and for each §11.5 row added here, for NFSv4.0 and NFSv4.1, map each value to its neutral one and back | MUST | RFC 20 §5.4; RFC 21 §11.6 (golden vectors) | T5.1, T5.4, T5.5, T5.6, T5.7, T5.8 |

**File handles and the pseudo-filesystem**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R6 | A file handle is the service's opaque handle, returned unchanged; no handler parses one or branches on whether it is a pseudo directory's, and the adapter holds no pseudo-filesystem code | MUST NOT | RFC 21 §7.1; RFC 20 §4.10 | T5.1 |
| R7 | `PUTFH`, `GETFH`, `SAVEFH` and `RESTOREFH` make no service call; the next operation's call admits the handle, and a stale or refused one is reported there | MUST | RFC 20 §4.10; RFC 21 App. D | T5.1 |
| R8 | `PUTROOTFH` and `PUTPUBFH` are each one `Root` with the zero `ShareRef`; `SECINFO` and `SECINFO_NO_NAME` are `SecInfo`; `Root` and `SecInfo` are called from `putrootfh.go`, `putpubfh.go` and `secinfo.go` and from no other file of the adapter's NFSv4 code | MUST | RFC 20 §4.10, §7.1; RFC 21 App. D | T5.1, T5.2 |
| R9 | `LOOKUP` is `Lookup`, and `LOOKUPP` is `Lookup` of `..` | MUST | RFC 21 App. D | T5.1 |
| R10 | `LOOKUPP` at a share's root answers the pseudo directory the share sits in, as the service computes it for a call whose `Caps` has `SeesPseudoFS`, which `NFSv4Caps` sets, while NFSv3's `..` at a share's root, under `NFSv3Caps`, which does not, stays the root; no rule reads `Call.Protocol` (§9, point 11). That node is never another share's mount, since no share's path is an ancestor of another's, so the answer is always a pseudo directory's handle; at the pseudo-root `LOOKUPP` is `NFS4ERR_NOENT` (D12) | MUST | RFC 17 §3.0 (as #5735 and #5736 amend it), §5.10; RFC 16 §2.3.1; RFC 21 §11.5 (`ErrNotFound`), App. D | T5.2, T5.9 |
| R11 | `SECINFO` answers the flavours `SecInfo` returns, encoded and none added: on a pseudo directory every flavour admitted by a share at or below it whose state and client rules admit the caller, whatever its `MinProof` and `MinProtection`, and on a share's path the share's `Flavors` | MUST | RFC 21 §7.4, App. D | T5.1, T5.2 |
| R12 | A pseudo handle whose path no longer leads to a share is `ErrStale`, answered `NFS4ERR_STALE`; a pseudo-filesystem `LOOKUP` of a removed share's path is `NFS4ERR_NOENT` | MUST | RFC 21 §7.4, §11.5 (`ErrStale`) | T5.1 |
| R13 | A share's root reports the share's own `fsid`, and `mounted_on_fileid` the numeric id of the pseudo-filesystem node it is mounted on, that node's own `Number`, never its parent's, so two shares mounted side by side report different values (RFC 8881 §5.8.2.23: "the fileid of the underlying directory", read); the service computes both, `fsid` from the `File` and `mounted_on_fileid` as `StatFS`'s `FilesystemInfo.MountedOn`, and the attribute encoder formats them (D12; §9, point 1) | MUST | RFC 21 §7.1 (`Number`), §7.4; RFC 17 §3.0, §4.9; RFC 20 §4.10 | T5.2, T5.4, T5.7 |
| R14 | A pseudo directory's `fsid` is one reserved value, never a share's, and its change attribute is `ShareList.Version`, as its `File` reports | MUST | RFC 21 §7.4 | T5.4 |
| R15 | `fs_locations` lists no location on a single node and never names a server outside the installation; `fs_locations_info` is not supported | MUST NOT | RFC 21 §7.4, §12 (N9) | T5.4 |

**Attributes**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R16 | Every REQUIRED attribute of RFC 8881 is supported and in `supported_attrs`, `named_attr` among them, reading false on every object | MUST | RFC 21 §8.1, §8.2, App. B | T5.4 |
| R17 | `supported_attrs` lists, per minor version, the Appendix B attributes encoded, and never `sec_label`, the layout attributes on a single node, or Appendix B's not-supported list | MUST NOT | RFC 21 §8.2, App. B | T5.4 |
| R18 | `change` is the file's `Version` with the engine's overlay, writes not yet committed included, reported as the service answers it: it moves on every write the primary accepts and never on an operation that changed nothing, and never moves backward | invariant | RFC 21 §8.1, §9.2, §12 (N7), App. B | T5.4 |
| R19 | `change_attr_type` is `NFS4_CHANGE_TYPE_IS_UNDEFINED` | MUST | RFC 21 §8.1, App. B | T5.4 |
| R20 | `maxread` and `maxwrite` are 1 MiB and `maxfilesize` 2^63 − 1, fixed and not a setting | MUST | RFC 21 §2.3, §8.1 | T5.4 |
| R21 | The fields map as §11.3's NFSv4 column: `type`, `mode`, `owner`, `owner_group`, `numlinks` (a file's `Nlink`, a directory's 2 + `Subdirs`, never below 2, a share's root the same), `size`, `space_used` (`Charged`), `rawdev`, `fileid`, `fsid` derived from the `ShareID`, `time_access`, `time_modify`, `time_metadata`, `time_create`, `change`, and `hidden`, `system` and `archive` from `Flags`; the read-only and sparse markers have no NFSv4 attribute | MUST | RFC 21 §11.3, App. B | T5.2, T5.4 |
| R22 | `fileid` is the stored `Number`, never the `FileID` the handle carries, which no field of any reply carries; a named stream is never reached | MUST NOT | RFC 21 §7.1, §11.3 | T5.4 |
| R71 | A `GETATTR` reply is bounded by the attributes its request asks for, never by every attribute at its tag maximum, so a compound holding a `GETATTR` is not refused for the cap a short `READ` would fit | MUST | RFC 21 §2.3, §13 ("§2.3 a compound's reply under the record cap"); RFC 20 §4.3, §4.7 (`Bound`) | T5.4, T5.9 |
| R23 | `fh_expire_type` is `FH4_PERSISTENT`; `unique_handles` and `homogeneous` are true; a released file's handle is `NFS4ERR_STALE` | MUST | RFC 21 §7.1, App. B | T5.1, T5.4 |
| R24 | `owner` and `owner_group` are RFC 18 §4.5's owner strings for the call's proof kind, `name@domain` with proof `Secret` or above and the decimal uid or gid with `Claimed` or `None`, and the decimal form on any proof for a principal minted without a name; a principal `Spell` cannot spell is never an error | MUST | RFC 21 §11.3, §11.5 (`ErrUnknownPrincipal`), App. B; RFC 18 §4.5 | T5.4 |
| R69 | An owner or group is written `65534` only when it has neither a name nor a uid or gid: one the name scheme cannot spell is written in its decimal form first. A `SETATTR` sending back the `owner` or `owner_group` a `GETATTR` gives for the file's current owner or group leaves it unchanged, `65534` included | MUST | RFC 18 §4.5; RFC 21 §11.3 | T5.4, T5.5 |
| R25 | The share's attributes come from where Appendix B says: `case_insensitive`, `case_preserving`, `maxname`, `maxlink`, `no_trunc`, `chown_restricted` and `cansettime` from `Capabilities` and the share's case rule; `time_delta` from `Capabilities.TimeGranularity`; `files_*`, `space_avail`, `space_free` and `space_total` from `StatFS`; `quota_avail_hard`, `quota_avail_soft` and `quota_used` from `Quota` for the caller's principal, found as D19 says; `xattr_support` true where `Capabilities.Xattrs`; `clone_blksize` 0; `suppattr_exclcreat` the part of its list this epic serves | MUST | RFC 21 App. B | T5.4 |
| R26 | `fs_charset_cap` follows the share's name rule: on a case-sensitive `posix` share `FSCHARSET_CAP4_CONTAINS_NON_UTF8` set and `FSCHARSET_CAP4_ALLOWS_ONLY_UTF8` clear; under the `windows` rule or on any case-insensitive share the reverse, read from `Capabilities.UTF8Only` | MUST | RFC 21 §7.3, App. B; RFC 17 §3.0 | T5.2, T5.4 |
| R27 | `lease_time` is 90 s | MUST | RFC 21 §5.1 | T5.4 |
| R28 | `time_metadata` reports the file's `Change`, which moves on every change whatever an SMB client suspended on its own open | invariant | RFC 21 §8.1, §11.3, §12 (N16) | T5.4, T5.9 |
| R29 | `GETATTR`, `VERIFY` and `NVERIFY` are `GetAttr`, and the comparison is the adapter's | MUST | RFC 21 App. D | T5.4, T5.5 |
| R30 | `SETATTR` is `SetAttr`, the one mutating call of its request; a `Find` that resolves an owner string the request carries is outside the rule | MUST | RFC 21 App. D; RFC 20 §4.3 | T5.5 |
| R31 | `SET_TO_SERVER_TIME4` sets a server-chosen time and `SET_TO_CLIENT_TIME4` a client-given one, stored as given | MUST | RFC 21 §11.3 (Times) | T5.5 |
| R32 | A set of `owner` or `owner_group` naming a string no principal holds is `ErrUnknownPrincipal`, answered `NFS4ERR_BADOWNER`; who may set either is the service's, refused `ErrPerm`, answered `NFS4ERR_PERM` | MUST | RFC 21 §8.1, §11.5 (`ErrUnknownPrincipal`, `ErrPerm`); RFC 18 §4.5 | T5.5 |
| R33 | Every wire value of the attribute translation maps to one neutral value or a named refusal, never to a default | invariant | RFC 21 §11, §12 (N26) | T5.5 |
| R34 | `ACCESS` is `Access`: the bits reported are those `Access` grants of the bits asked, each bit reporting the rights §8.1's table gives it on a file and on a directory | MUST | RFC 21 §8.1 | T5.5 |
| R35 | A bit with no right on the file's type is never reported; `XAREAD`, `XAWRITE` and `XALIST` are never reported on a minor version before 2 | MUST NOT | RFC 21 §8.1 | T5.5 |
| R36 | A `WRITE`, a `SETATTR` of `size`, and a `REMOVE` or a `RENAME` over a file an SMB client marked read-only are `NFS4ERR_ACCESS`, and `ACCESS` reports no `MODIFY` or `EXTEND` for it | MUST | RFC 21 §11.3 (read-only marker), §11.5 (`ErrAccess`) | T5.5, T5.6, T5.8 |
| R70 | A `VERIFY` or `NVERIFY` naming a write-only attribute (`time_access_set`, `time_modify_set`) or `rdattr_error` is `NFS4ERR_INVAL`, checked before any attribute is compared | protocol rule | RFC 8881 §18.15.4, §18.31.4 ("the error NFS4ERR_INVAL is returned", read; no RFC 21 text) | T5.5 |
| R37 | A `GETATTR`, and a `READDIR`'s attribute request, naming an attribute not served answers without it, never refused | MUST | RFC 21 §8.2, App. B | T5.4, T5.7 |
| R38 | A pseudo directory reports a filesystem's attributes as a share does, from what the service answers for it: a name limit, case rules, a time granularity and its character-set capability | MUST | RFC 21 §7.4, App. B (`fileid`, `mounted_on_fileid`, `rawdev`: pseudo-filesystem per RFC 17 §4.9) | T5.2, T5.4 |

**Names and listings**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R39 | A name is passed through unvalidated and unconverted; RFC 7's refusal is `NFS4ERR_INVAL` or `NFS4ERR_BADNAME`, and a name past the share's limit `NFS4ERR_NAMETOOLONG` | MUST | RFC 21 §7.3, §11.5 (`ErrInvalid`, `ErrNameTooLong`) | T5.1, T5.6 |
| R40 | `CREATE`, `LINK`, `REMOVE`, `RENAME` and `READLINK` are `Create`, `Link`, `Unlink`, `Rename` and `GetAttr` (the stored target, `File.Target`), each one call | MUST | RFC 21 App. D; RFC 20 §4.3 | T5.6 |
| R41 | `change_info4`'s `before` and `after` are the directory's `Version` read just before and just after the operation, and `atomic` is always false | MUST | RFC 21 §9.2, §11.3 (change info), §12 (N19) | T5.6 |
| R42 | A `CREATE`, `LINK` or `RENAME` into a delete-pending directory is `ErrDeletePending`, answered `NFS4ERR_ACCESS` | MUST | RFC 21 §11.3 (delete pending), §11.5 | T5.6 |
| R43 | A `REMOVE` or `RENAME` of a file an SMB open denies delete to is `ErrShareViolation`, answered `NFS4ERR_FILE_OPEN` | MUST | RFC 21 §11.5 (`ErrShareViolation`) | T5.6 |
| R44 | An NFS `RENAME` of a directory, or `REMOVE` of an empty one, is not refused because a file below it is open: the adapter adds no check of its own | MUST NOT | RFC 21 §7.3 | T5.6 |
| R45 | `READDIR` is `ReadDir`, asking for each entry's `File` and handle when attributes are asked | MUST | RFC 21 §11.3 (listings), App. D | T5.7 |
| R46 | The cookie is the service's cursor, the digest RFC 7 orders the last entry returned by, unchanged, so a resume on any node returns the entries after it; its top bit is clear, and it is never 0, 1 or 2, the cookies NFS reserves, which the service's digest never takes | MUST | RFC 21 §7.2, §12 (N8); RFC 7 §3.5; RFC 17 §3.0 (`Cursor`) | T5.7 |
| R72 | A cookie the client sends that the service never hands out, 1, 2 or one with its top bit set, is `NFS4ERR_BAD_COOKIE` with no `ReadDir`; any other non-zero cookie is passed to the service as a cursor, and one never issued resumes after the position its digest names, which lists only what the caller may list from there | MUST | RFC 21 §7.2, App. D (`ReadDir`); RFC 8881 §18.23.3 ("cookie values of one and two SHOULD NOT be used", read), §15.1.1.2 (`NFS4ERR_BAD_COOKIE`, read) | T5.7 |
| R47 | A reply never ends inside a collision chain: it ends before the chain or holds all of it, and a chain that does not fit the client's `maxcount` at all is `NFS4ERR_TOOSMALL` | MUST NOT | RFC 21 §7.2, §12 (N8) | T5.7 |
| R48 | The cookie verifier is a constant of the share; one other than the share's is `NFS4ERR_NOT_SAME` on a non-zero cookie, and ignored on cookie 0; a zero verifier with a non-zero cookie is accepted | MUST | RFC 21 §7.2, §12 (N8) | T5.7 |
| R49 | A `READDIR`'s `maxcount` is not clamped to the room, as a `READ`'s count is: a compound whose `READDIR`, with the operations around it, would pass the cap is refused | MUST NOT | RFC 21 §2.3 (`READDIR` decision) | T5.7, T5.9 |
| R50 | An entry listed with no attributes the caller may read is answered through the per-entry attribute error RFC 8881 defines where the request asks for it, and fails the `READDIR` with that error where it does not; it is never encoded with empty attributes | invariant | RFC 21 §11, §12 (N26) | T5.7 |

**Data**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R51 | The all-zeros stateid, `other` and `seqid` both zero, is an anonymous open, `Read` and `Write` on `vfs.Anonymous(h)`, checked per operation against deny modes; the all-ones stateid, `other` and `seqid` both all ones, is anonymous for `READ` and for a `SETATTR` not setting `size`, as RFC 8881 has it, and refused for `WRITE` and for a `SETATTR` setting `size` (D3); any other stateid whose `other` is all zeros or all ones is `NFS4ERR_BAD_STATEID`, the current stateid (`other` zero, `seqid` one) among them until E9 serves it | MUST | RFC 21 §5.2 (special stateids), App. D; RFC 8881 §8.2.3 (read) | T5.5, T5.8 |
| R52 | A `READ` is clamped by its row's `Bound` hook to what is left of the record cap, every member's result head counted by core, answered as a short read, never below one byte; in a session the hook also lowers its room by what the session's `ca_maxresponsesize`, copied into `Request.State`, falls short of the cap | MUST | RFC 21 §2.3; RFC 20 §4.3, §4.7 (`Invocation.Bound`) | T5.8 |
| R53 | A `READ`'s data is its own segment of the reply, lent by `Attach`, never copied; a `WRITE`'s is a slice of the receive buffer | MUST | RFC 21 §11 (decoding); RFC 20 §5.3 | T5.8 |
| R54 | An `UNSTABLE4` write is `Write` with unstable stability; `DATA_SYNC` and `FILE_SYNC` are both a stable write, and the reply says `FILE_SYNC`; `COMMIT` is `Commit` | MUST | RFC 21 §9.1 | T5.8 |
| R55 | The verifier of every `WRITE` and `COMMIT` reply is the service's, passed through; a `COMMIT` after a loss carries the changed verifier and succeeds, never success under the old one | MUST | RFC 21 §9.1, §12 (N23) | T5.8 |
| R56 | A stable `WRITE` whose sync may have lost it (`DelayCommit`), and a stability reply waiting on a stalled store, are `ErrDelay`, answered `NFS4ERR_DELAY`, never success | MUST | RFC 21 §9.1, §11.5 (`ErrDelay`) | T5.8 |
| R57 | A transient refusal is `NFS4ERR_DELAY` for as long as it lasts, never "no space" because a deadline passed; `ErrNoSpace` is `NFS4ERR_NOSPC` at once, and `ErrQuota` `NFS4ERR_NOSPC` for a share-wide or project quota and `NFS4ERR_DQUOT` for a user or group one | MUST NOT | RFC 21 §9.1, §11.5, §12 (N17) | T5.6, T5.8 |
| R58 | On a `READ`, `ErrIO`, `ErrUnavailable`, `ErrCorrupt` and `ErrLost` are a short read of the verified bytes, then `NFS4ERR_DELAY` for `ErrUnavailable` and `NFS4ERR_IO` for the others | MUST | RFC 21 §11.5 | T5.8 |
| R59 | `ErrLocked` and `ErrShareViolation` on I/O are `NFS4ERR_LOCKED` | MUST | RFC 21 §11.5 | T5.8 |
| R60 | `READ`, `WRITE` and `GETATTR` decode and encode at 0 allocations, `GETATTR` on a request naming no ACL attribute, since an ACL reply allocates for its list and its `who`s (E6) | bound | RFC 20 §6.10 | T5.4, T5.8 |
| R61 | `OPENATTR` is `NFS4ERR_NOTSUPP`; so are `DELEGPURGE`, `SET_SSV`, and on a single node `LAYOUTGET`, `LAYOUTCOMMIT`, `LAYOUTRETURN`, `GETDEVICEINFO` and `GETDEVICELIST` | MUST | RFC 21 §8.2, §12 (N20), App. B, App. C, App. D | T5.8 |

**Errors and the drain**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R62 | Each service error this epic's operations meet has its NFSv4 row: `ErrNotFound`, `ErrExist`, `ErrNotEmpty`, `ErrNotDir`, `ErrIsDir`, `ErrAccess`, `ErrStale` (`ErrWrongShare` included), `ErrCross` (`CrossShare`, `CrossProject`) as `NFS4ERR_XDEV`, `ErrDelay` of every cause, `ErrNoSpace`, `ErrIncomplete`, `ErrQuota`, `ErrInvalid`, `ErrReadOnly`, `ErrNameTooLong`, `ErrInconsistent`, `ErrPerm`, `ErrIO`, `ErrGrace`, `ErrDeletePending`, `ErrUnknownPrincipal` and `ErrWrongSecurity` (`NFS4ERR_WRONGSEC` on whichever operation meets it, D23), each as §11.5 answers it | MUST | RFC 21 §10, §11.5; RFC 20 §4.5 | T5.1, T5.4, T5.5, T5.6, T5.8 |
| R73 | A call refused for the type of a file one of its handles names, the error a `vfs.TypeError`, is answered from the error and the operation alone, as RFC 21 §11.5's rows key them by each operation's valid errors: `ErrNotDir` naming a symbolic link is `NFS4ERR_SYMLINK` on `LOOKUP` and `LOOKUPP` at every minor version and on `LINK` from NFSv4.1, and `NFS4ERR_NOTDIR` on `LINK` over NFSv4.0, `CREATE`, `REMOVE`, `RENAME`, `READDIR` and `SECINFO`; `ErrInvalid` is, from NFSv4.1, `NFS4ERR_SYMLINK` for a symbolic link and `NFS4ERR_WRONG_TYPE` for another type on `READ`, `WRITE` and `COMMIT`, and `NFS4ERR_WRONG_TYPE` for either on a `SETATTR` of `size`, and over NFSv4.0 `NFS4ERR_INVAL`; `ErrIsDir` is `NFS4ERR_ISDIR`, but `NFS4ERR_WRONG_TYPE` on a `SETATTR` of `size` from NFSv4.1; the adapter never reads the file's type to choose | MUST | RFC 21 §11.5 (the `TypeError` rows); RFC 17 §4.3 (`TypeError`); RFC 8881 §15.2 and RFC 7530 §13.2 (read) | T5.2, T5.5, T5.6, T5.7, T5.8 |
| R63 | Each NFSv4.1 operation code this epic adds a row for, sent under NFSv4.0, is answered `NFS4ERR_OP_ILLEGAL` | MUST | RFC 21 §11.5 (`core`'s own refusals) | T5.9 |
| R64 | Each row declares its drain role: `PUTFH` and `GETATTR` context, `COMMIT` a flush, `LAYOUTRETURN` a release, and every other row of this epic none, so the drain refuses it | MUST | RFC 21 §11.5 (what runs while draining); RFC 20 §4.7 (`Role`) | T5.1, T5.4, T5.8 |

**The RFC's test rows**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R65 | "§2.3 a compound's reply under the record cap"'s NFSv4.0 steps: a `READ` answered short beside `GETATTR`s, two `READ`s, and the compounds refused `NFS4ERR_RESOURCE` before any operation runs | test row | RFC 21 §13 | T5.9 |
| R66 | "§8 attributes"'s single-node steps: every REQUIRED attribute in `supported_attrs`, `named_attr` among them and false, `sec_label` absent, `fs_charset_cap` set by the share's name rule | test row | RFC 21 §13 | T5.9 |
| R67 | "App. B directory link count *(1 node)*"'s NFSv4 half | test row | RFC 21 §13 | T5.9 |
| R68 | "§9.2 change info"'s NFSv4 step on one node: 64 parallel creates in one directory, each `change_info4` with `atomic` false | test row | RFC 21 §13 | T5.9 |

Not obligations of this epic: §7.3's name spellings under the `windows` rule and §7.4's pseudo
handles minted from a digest, which the service computes; §9.1's waits of a stability reply and
§9.2's rules that `change` moves per staged write and that `GETATTR` is answered at the primary,
which the service keeps and this epic reports unchanged (R18); §8.1's privilege rules (E7, E13) and
ACL attributes (E6); §11.3's exclusive create (E9) and umask (E6); §11.5's state, session and lock
rows and the per-request drain roles of `WRITE` and `LOCK` (E3, E8, E9, E10); the namespace move and
snapshots (§1.2).

## 4. Decisions this epic takes

- **D1. Linked lists are E4's generated kind.** `READDIR`'s `dirlist4`, like NFSv3's `entry3` and
  MOUNT's `exportnode`, is an XDR linked list (RFC 4506 §4.19). E4's T4.6 builds the generator's
  `xdr:"list,max=N"` kind (E4's D1) for MOUNT's `EXPORT` before this epic's `READDIR` needs it, so
  T5.7 tags its entries with it and builds no kind of its own; `READDIR`'s own `Bound` clamps the
  reply to its `maxcount`. An entry cannot hold T5.4's `fattr` itself: the generator refuses a
  struct whose largest encoding passes 2,147,483,647 bytes, and a `fattr`'s is 840,961,872, its
  owner strings at 1 MiB each and `fs_locations`' lists, so a list of three entries would pass it.
  So `entry4` is `{Cookie, Name, Mask, Vals}`: `Mask` is `fattr4`'s `attrmask` and `Vals` its
  `attr_vals`, the `attrlist4` opaque (RFC 8881 §3.3.7), written only by `fattr`'s generated
  encoder and bounded at every attribute a reply carries at its `attrMax`, 271,884 bytes with the
  ACL attributes' full lists, which the handler checks before an entry joins the page. A page then
  holds at most 7,780 entries, the most that keep `READDIR4resok` under the generator's bound, and
  a client whose `maxcount` would hold more reads on from its cookie (a `decision:` marker at
  `maxEntries`); the bytes are RFC 8881's `entry4`, and the tests
  read each entry's attributes back with `GETATTR`'s decoder. A `decision:` marker at `entry4`
  names the overturn: the generator bounding a list by its row's `Bound` rather than by a count,
  as its list kind's own decision has it, after which the entry holds a `fattr`.
- **D2. `fattr4` is a struct of optional fields tagged by attribute number.** A struct tagged
  `xdr:"bitmap"` holds its `attrmask` in a fixed `[3]uint32`, which holds every attribute number up
  to NFSv4.2's highest, and one value field per attribute tagged `attr=N`, never a pointer, with the
  existing `since=` tag for the minor version it is served from, and one more field, `unserved`, a
  flag the decode sets (below). The mask is the presence record, and stays a true one: a
  field is present when its bit is set, and never otherwise, so filling a reply sets bits and values in a struct the
  handler holds by value, and the codec moves nothing to the heap (R60's gate covers the codec;
  `core`'s own request and reply per call are `core`'s); a variable-length value (an owner string)
  is a slice into the receive buffer on decode and into the reply's storage on encode, and a
  `bitmap4` value inside `fattr4` (`supported_attrs`, `suppattr_exclcreat`) is a fixed array held
  at the decoder's maximum of eight words, never cut to three, so a `VERIFY` or `NVERIFY` value
  holding one is never truncated. A word of the
  mask past the third is read: in a value the client sent, a bit set there is an unserved attribute
  like any other (below), and in an attribute request it is dropped; the tag is
  `xdr:"bitmap,max=8"`, so a mask of more
  than eight words is `ErrDecode` and its count is checked against the bytes left before a word is
  read (RFC 20 §5.2). An attribute request (`GETATTR`'s and `READDIR`'s `bitmap4`) decodes into the
  same fixed `[3]uint32` under the same bound, never a slice, so `GETATTR`'s decode allocates
  nothing either; the encoder writes as many words as the highest one set. This is what keeps R60's gate at 0 allocations; `wire`'s
  test codec's `FAttr`, a `[]uint32` mask, is test data and stays as it is. The generator writes its decode as the mask,
  then `attrlist4`'s length, then each field whose bit is set, in bit order, the bit test inline in
  the generated code, and its encode the reverse, setting a bit for each field present. In a value
  the client sent (`SETATTR`, `CREATE`, `VERIFY`, `NVERIFY`), a bit with no field, one not served
  at the request's minor version, or one set in a word past the third, is not a decode error: the
  decode sets `unserved`, clears the mask, skips `attrlist4` whole by its length, reads no attribute
  and returns no error, so no field reads as present with a zero value. Each consumer (T5.5's
  `SETATTR`, `VERIFY`, `NVERIFY` and the `createattrs` translation T5.6 calls, later E9's `OPEN`)
  answers `errAttrNotSupp` from `unserved`, through one method of the struct, before it reads a
  field. With every bit served, bytes left in
  `attrlist4` after the last field, or too few for it, are `ErrDecode`; an attribute request
  (`GETATTR`, `READDIR`'s) is a plain `bitmap4`, never this struct, and drops what it does not
  serve (R37). Prior art: knfsd's `nfsd4_decode_fattr` decodes by hand, bit by bit (from memory). A
  `decision:` marker at the generated decode names why an unserved bit is noted for the consumer
  rather than refused by the decode, and why no attribute is read and the mask is cleared then: `core` wraps every member's
  decode error into `ErrDecode`, which a client reads as `NFS4ERR_BADXDR`, never
  `NFS4ERR_ATTRNOTSUPP`, reading past an attribute whose layout the decode does not know would
  read the next one from the wrong bytes, and a mask left set over fields never read would show
  them present with zero values.
- **D3. Until E9, a stateid other than the two special ones is `NFS4ERR_BAD_STATEID`.** `READ`,
  `WRITE` and `SETATTR` turn the stateid into an `OpenRef` through one function in `stateid.go`,
  which maps all zeros to `vfs.Anonymous(h)`, all ones to the same for `READ` and to
  `NFS4ERR_BAD_STATEID` for `WRITE` (RFC 21 §5.2, "refused for `WRITE`"), and every other value to
  `NFS4ERR_BAD_STATEID`. A special stateid is matched by `other` and `seqid` together, as RFC 8881
  §8.2.3 (read) tells them apart: all zeros is `other` zero and `seqid` 0, all ones `other` all ones
  and `seqid` all ones; `other` zero with `seqid` 1 is NFSv4.1's current stateid, which E9 serves, and
  every other `seqid` beside a reserved `other` is `NFS4ERR_BAD_STATEID`, as §8.2.3 requires. RFC 8881 §8.2.3 treats all ones in `WRITE` and `SETATTR` as the anonymous
  value, and RFC 21 §5.2 departs from it where data changes: a `SETATTR` setting `size` changes data
  as a `WRITE` does (RFC 8881 §18.30.3 gives it `WRITE`'s locking), so under all ones it is refused
  as `WRITE` is, and a `SETATTR` not setting `size` treats all ones as anonymous, as RFC 8881 does.
  A second `decision:` marker at that branch names the departure and its ceiling: overturned if a
  client is seen setting `size` under all ones. `NFS4ERR_BAD_STATEID` for every other value
  is rule 1's answer to a stateid never issued, and no stateid can be issued before E9's `OPEN`. E9's T9.3 owns that one function and extends it with the rest. A `decision:`
  marker at the function names, in the code's own terms, what overturns it: stateids issued by
  `OPEN`. E9's T9.3 withdrew this interim answer and its marker: every other stateid reaches the
  service as the reference its bytes name, and the current stateid is served from NFSv4.1.
- **D4. The owner scheme is picked by the call's proof kind.** `Spell` takes no `Call`, so
  `GETATTR` asks for `SchemeOwner` when the call's proof is `Secret` or above and for `SchemeUID`
  or `SchemeGID` when it is `Claimed` or `None`, as RFC 18 §4.5 divides them; a `SETATTR` of
  `owner` asks `Find` for the string under `SchemeOwner` and of `owner_group` under
  `SchemeOwnerGroup`, E7's T7.2 schemes (E7's D2), which map a decimal string by number whatever the
  proof; a proven `GETATTR` of `owner_group` spells under `SchemeOwnerGroup` likewise. `Spell`'s
  `ErrUnknownPrincipal` under `SchemeOwner` or `SchemeOwnerGroup` is asked again under `SchemeUID`
  or `SchemeGID`, the decimal form RFC 18 §4.5 allows on any proof, and only a principal neither
  spells is written `65534`, so it is never an error (R69). `65534` reads back as a principal of its
  own, so a `SETATTR` of `owner` or `owner_group` reading `65534` first spells the file's current
  owner or group as this `GETATTR` would, and drops the attribute from the change when they match:
  sending back what `GETATTR` showed changes no owner. `SetAttr` is still called with what is left,
  an empty change included, so who may set attributes stays the service's answer and a caller it
  refuses gets its status (`NFS4ERR_PERM`), never `NFS4_OK` without the call;
  any other error of `Spell` is answered by its §11.5 row, so until E7's T7.2 a `GETATTR` of
  `owner` on a `Secret` caller is `NFS4ERR_INVAL`, which only a Kerberos caller (E13) meets. One `Spell` per
  owner and group, with no adapter cache, which RFC 21 §11.1 forbids: a `ponytail:` marker names the
  ceiling, a `READDIR` of 10^4 entries asking for both is 2·10^4 calls, and the upgrade, a batched
  `Spell` in RFC 17 when T5.7's `BenchmarkReadDir` shows it. A `decision:` marker at the spelling. Prior art:
  knfsd's idmapper falls back to the numeric form when no name maps (from memory).
- **D5. `fsid` is the `ShareID`, split in two.** `fsid4` is two 64-bit words and a `ShareID` 16
  bytes, so `major` is its first 8 bytes and `minor` its last 8, with no fold to collide; a pseudo
  directory's `File` carries the zero `ShareID`, which gives the one reserved value `{0, 0}`, the
  value no minted share's random ID takes. The adapter does not branch on the pseudo-filesystem to
  report it (R6). Prior art: knfsd reports `fsid=0` for its NFSv4 pseudo-root export (from memory).
  A `decision:` marker names its ceiling: a `ShareID` minted zero would report the
  pseudo-filesystem's `fsid`.
- **D6. `change` is `Version`'s counter.** `entity.File`'s comment has the NFSv4 change attribute
  report `Version`'s counter half, which only rises; `changeid4` is that 64-bit counter. A
  `decision:` marker at the encoder, overturned if the journal's counter can ever fall when its
  epoch rises.
- **D7. `VERIFY` and `NVERIFY` compare encoded bytes.** The adapter encodes the attributes the
  client sent from the file's `GetAttr` answer, with the same encoder `GETATTR` uses, and compares
  them with the client's `attrlist4` byte for byte, answering `NFS4ERR_NOT_SAME` or `NFS4ERR_SAME`;
  an attribute it does not serve is `NFS4ERR_ATTRNOTSUPP`, as RFC 8881 §18.31 has it (from
  memory), and a write-only attribute or `rdattr_error` in the client's mask is `NFS4ERR_INVAL`
  before anything is compared (R70), which the two operations check themselves: `GETATTR` refuses
  a write-only attribute too, but answers `rdattr_error` as `NFS4_OK` wherever the attributes were
  read (RFC 8881 §18.7.3, a `decision:` at the encoder), so a comparison of bit 11 would answer
  `NFS4ERR_SAME` or `NFS4ERR_NOT_SAME` where the RFC asks for the refusal. Prior art: knfsd's `nfsd4_verify` compares the encoded buffers (from memory). A
  `decision:` marker: an attribute with two encodings of one value, such as an owner string, can
  compare unequal; overturned if a client is seen relying on `VERIFY` of `owner`. The two
  operations share that comparison in `verify.go`, each in its own file otherwise.
- **D8. One `ReadDir` per `READDIR`, sized from `maxcount`.** `ReadDir`'s `max` counts entries,
  `maxcount` bytes, so the listing asks for as many entries as `maxcount` holds at the encoded size
  of the attributes asked plus a 16-byte name, encodes entries until the next would pass
  `maxcount`, and ends the page at the end of the last whole collision chain that fits (the entries
  sharing a cursor), as E4's `translate.Fit` (E4's D7, T4.11) answers it; a first chain that does
  not fit is `NFS4ERR_TOOSMALL`. A page the service fills
  short is answered short, never with a second `ReadDir`. A `ponytail:` marker names the ceiling:
  longer names leave entries read and not sent; upgrade to a byte-bounded `ReadDir` in RFC 17 when
  T5.7's `BenchmarkReadDir` shows the waste. Prior art: knfsd's `nfsd4_encode_readdir` stops
  at the byte budget and resumes from the last cookie sent (from memory).
- **D9. The cookie verifier is the share's `ShareID`, folded to 64 bits by E4's fold in
  `translate` (E4's D6, T4.4), read from a `GetAttr` of the listed directory on every page**,
  before listing, so a client's verifier is checked before
  anything is read. An entry's `File` cannot stand in for the directory's: in a pseudo directory
  each entry is another share's root, whose `Share` is not the directory's, and the adapter does not
  branch on the pseudo-filesystem (R6). A `ponytail:` marker at that call names its ceiling, one
  extra read per page, and the upgrade, a directory `File` on `vfs.Page`, an RFC 17 change, when
  T5.7's `BenchmarkReadDir` shows the extra call. A `decision:` marker names when the fold is overturned: a share's
  ID changing while its listings persist, or two shares' IDs folding to one verifier a client
  compares across them.
- **D10. `READLINK` of a non-symlink is `NFS4ERR_INVAL`, and `NFS4ERR_WRONG_TYPE` from
  NFSv4.1.** Appendix D maps `READLINK` to `GetAttr`
  and the stored target, so the adapter reads `File.Target`; a file of another type has no target
  to encode, and RFC 7530 §16.25.5 answers it `NFS4ERR_INVAL` and RFC 8881 §18.24.4
  `NFS4ERR_WRONG_TYPE` (both read). This reads the
  file's type to encode a reply, not to authorise it (rule 13). A `decision:` marker, overturned
  if the service gains a `Readlink` that refuses it itself.
- **D11. `SECINFO`'s flavours, and `SECINFO_NO_NAME`'s two styles.** `FlavorNone` and `FlavorSys`
  are `AUTH_NONE` and `AUTH_SYS`; `FlavorKrb5`, `FlavorKrb5i` and `FlavorKrb5p` are
  `RPCSEC_GSS` with the Kerberos v5 OID and `rpc_gss_svc_none`, `_integrity` and `_privacy`, in the
  order the service answers. `FlavorNTLM`, an SMB flavour with no NFS spelling, is left out: the
  mapping is total, its refusal named. `SECINFO_NO_NAME` lands in T5.2 with the service's two
  styles, never before them: on `feat/storage-v2` an empty-name `SecInfo` of the pseudo-root is
  `ErrNotFound`, so `SECINFO_STYLE4_CURRENT_FH` there would answer `NFS4ERR_NOENT`, which a Linux
  NFSv4.1 mount with no `sec=` sends as its first probe and fails on, where today's
  `NFS4ERR_NOTSUPP` lets it fall back. `SECINFO_STYLE4_CURRENT_FH` is `SecInfo` of the current
  filehandle with an empty name, and `SECINFO_STYLE4_PARENT` `SecInfo` of it with `..`; the style
  is decoded as a plain `uint32`, so a value that is neither is no decode error but `NFS4ERR_INVAL`
  before any call, as knfsd answers it (from memory). Over NFSv4.1 and NFSv4.2 both styles, and
  `SECINFO`, leave no current filehandle, through T5.1's `protocol.ClearFH`, as RFC 8881 §2.6.3.1.1.8 has it (from memory), and over NFSv4.0 `SECINFO` keeps it,
  as RFC 7530 §16.31 says (§9, point 6). Prior art: knfsd lists `AUTH_SYS`
  and the `krb5` pseudo-flavours by OID the same way (from memory). A `decision:` marker at the
  mapping on `FlavorNTLM`.
- **D12. The pseudo-filesystem's missing answers are the service's, added by T5.2.** RFC 17 §4.9
  has the service return a share root's mount crossing and §5.10 has NFSv4's `LOOKUPP` at a share's
  root leave to the pseudo-filesystem, but `feat/storage-v2`'s service does neither; its `StatFS` of
  a pseudo handle answers the zero `FilesystemInfo`; `SecInfo` of a pseudo directory with an empty
  name is `ErrNotFound`, and of a share's root with `..` the share's own flavours; a pseudo
  directory's `File` has its `Nlink` but no `Subdirs`; and `Capabilities` carries no name rule for
  `fs_charset_cap`. Rule 13 makes each a service change, never a sequence in a handler. The shape,
  which the user chose (§9, point 1): `vfs.FilesystemInfo` gains `MountedOn uint64`,
  the number of the pseudo-filesystem node the share is mounted on (its own `Number()`, RFC 8881
  §5.8.2.23's underlying directory), which `StatFS` answers and the adapter
  writes as a share root's `mounted_on_fileid` (a `File` whose `Parent` is itself), and as `fileid`
  everywhere else and wherever it is zero; `vfs.File` is the store's record (`entity.File`), so no
  field that is never stored is added there; RFC 17 §3.0 names both fields, and RFC 17 §4.9's and
  RFC 20 §4.10's sentences that the crossing comes back "in the `File`" are amended to name
  `StatFS`, in the pull request §9, point 7 names. `Capabilities` gains
  `UTF8Only bool`, which the service computes from the name rule and the case rule, so the adapter
  reads one bit and decides nothing. `StatFS` of a pseudo directory answers the installation's
  fixed capabilities: case-sensitive and case-preserving, 255-byte names, `UTF8Only`, and a time
  granularity of 1 ns. `Lookup` of `..` at a share's root, from a call whose `Caps` has
  `SeesPseudoFS`, the bit `NFSv4Caps` sets (RFC 17 §3.0 as #5735 and #5736 amend it, which lets no
  rule read `Call.Protocol`; §9, point 11), answers the pseudo directory above it, and at the pseudo-root
  `ErrNotFound`; without it, the root itself, as today. The node above a share's root is never
  another share's mount: no share's path is an ancestor of another's (RFC 16 §2.3.1, RFC 7 §2.8),
  which the store's share index refuses at create, so `..` there always answers a pseudo
  directory's handle, and RFC 17 §5.10 says so. `SecInfo` with an
  empty name answers the directory's own flavours, and with `..` at a share's root the pseudo
  directory's. A pseudo directory's `File` reports `Subdirs` as the children the caller would be
  admitted to, as its listing shows them (RFC 17 §4.9), so `numlinks` reveals no share the caller
  cannot see and is 2 +
  `Subdirs` there with no branch. Changing `MountedOn`'s shape once E5 and RFC 22's adapter read it
  costs both adapters' encoders; no marker, since the amended RFCs state the rule.
- **D13. One not-supported handler.** `OPENATTR`, `DELEGPURGE`, `SET_SSV` and the layout and
  device operations are rows pointing at one function in `handlers.go`, each with the minor versions
  RFC 8881 defines it in, so an NFSv4.1 code sent under NFSv4.0 is `NFS4ERR_OP_ILLEGAL` through
  E1's mapping; their shared argument type takes the rest of the compound, as `ILLEGAL`'s does.
  Prior art: knfsd's operation table points unsupported operations at one stub (from memory). No
  marker.
- **D14. `ErrInvalid` is answered by operation, since it names no cause.** RFC 21 §11.5 answered
  `ErrInvalid` `NFS4ERR_BADNAME` "for the name" and `NFS4ERR_INVAL` otherwise, but the service's
  `ErrInvalid` does not say which: a `CREATE`'s may come from its `createattrs`, and a `RENAME`'s
  from a rename into its own descendant. The row answers `NFS4ERR_BADNAME` for `LOOKUP`, `LINK`,
  `REMOVE` and `SECINFO`, whose only argument it can refuse is a name, and `NFS4ERR_INVAL` for every
  other operation, `CREATE` and `RENAME` included, which RFC 21 §7.3 allows for a name RFC 7
  refuses; the user chose this over an RFC 17 cause naming the name (§9, point 2), and §11.5's row
  is amended to say so. An `ErrInvalid` carrying RFC 17's `TypeError` is not this row's: R73's rows
  answer it. Prior art: none found. A `decision:` marker at the row, overturned when RFC 17 gives
  `ErrInvalid` a cause naming a refused name.
- **D15. A `change_info4` whose `before` the service did not capture.** `WCC.Before` is nil where
  the service cannot capture the directory atomically or the caller may not read it; the adapter
  then writes `before` as 0, with `atomic` false as always, so the client revalidates the
  directory. A `decision:` marker at the encoder, overturned if a client is seen trusting a 0
  `before`.
- **D16. `fs_locations` is always empty, with no call.** On a single node `MoveTarget` answers
  the zero `Addr` always, and the drain towards another gateway is a (cluster) part (§1.2), so the
  attribute is encoded as an empty list and `MoveTarget` is not called. A `decision:` marker names
  the trigger: the cluster stage's drain, when `MoveTarget` can answer an address.
- **D17. The share's fixed attributes.** `vfs.Capabilities` holds no `maxlink`, `no_trunc`,
  `chown_restricted` or `cansettime`, and `FilesystemInfo` no capacity but `Usage` and `Quota`, so:
  `maxlink` is 2^32 − 1, `Nlink`'s range; `no_trunc`, `chown_restricted` and `cansettime` are true,
  as RFC 7 refuses a long name, keeps ownership changes to the privileged and stores a client time;
  `space_total` is the share's or project's hard limit where one is set, and with none 2^63 − 1,
  `space_avail` and `space_free` that less `Usage`, floored at 0 (`max(0, limit - usage)`), and
  `files_*` likewise from the file quota, the figures E4's `FSSTAT` reports (E4's D10), so `df` reads
  the same over both versions; one function in `translate` computes them for both. `quota_avail_hard`
  and `quota_avail_soft` are what the caller's own limits leave by the same rule, the soft figure
  never above the hard one, and with no limit of the caller's own 2^63 - 1 less its usage. The
  ceiling: a caller with no limit of its own is told of room that a share or project limit refuses
  earlier, which `space_avail` reports. The floor matters because a limit is written apart from
  the counted usage: lowered below it, the unsigned difference would wrap and report a full share
  as nearly empty. A
  `decision:` marker at the encoder, overturned when the service reports a capacity, the one RFC 17
  `FilesystemInfo` field E4's D10 names as its upgrade too.
  Prior art: knfsd answers `space_*` from the exported filesystem's `statfs` (from memory).
  `suppattr_exclcreat` lists `mode`, `owner`, `owner_group` and the `time_*_set` attributes; E6 adds
  `mode_umask` and `acl`.
- **D18. A listing's filesystem attributes per share.** In a pseudo directory every entry is
  another share's root, so `READDIR` asking for a filesystem attribute calls `StatFS` once per share
  its entries name, kept for the request, and once for a share's own directory; asking for
  `mounted_on_fileid` alone calls it only for an entry that is a share's root (`File.IsRoot()`),
  since every other entry reports its `fileid` (D12). The Linux client asks for
  `mounted_on_fileid` in its default bitmaps (from memory), so a listing of an ordinary directory
  makes no `StatFS` for it. A `ponytail:` marker names the ceiling, one `StatFS` per share listed in a pseudo
  directory, and the upgrade, the pseudo-filesystem's answers carried on its `DirEntry`, when a
  pseudo directory of many shares shows in a profile.
- **D19. The principal a quota attribute is asked for.** `Quota` refuses the zero principal
  `ErrInvalid`, and a `Claimed` call carries none (`Evidence.Principal` is zero below
  `ProofSecret`), so a `GETATTR` of a quota attribute finds the caller's principal first: at
  `ProofSecret` and above it is `Evidence.Principal`; at `ProofClaimed` it is `Find` of the decimal
  `Claims.UID` under `SchemeUID`, a lookup RFC 20 §4.3 leaves outside the one-call rule; at
  `ProofNone`, or when `Find` answers `ErrUnknownPrincipal`, there is none, and the three quota
  attributes are left out of the reply's mask while the rest is answered `NFS4_OK`, as for an
  attribute not served (R37), never failing the whole `GETATTR`. So does a principal for which
  `Quota` answers `ErrInvalid`, one that is no user or group, as root and the anonymous principal a
  claimed uid can name are: the three are left out the same way rather than failing the `GETATTR`
  with `NFS4ERR_INVAL`, a `decision:` marker overturned if `Quota` comes to answer `ErrInvalid` for
  a cause the client should see. A `decision:` marker names the ceiling: a squashed caller is
  reported its own uid's quota, not the squashed identity's, since squashing is the service's;
  overturned when RFC 17's `Quota` takes the call's own resolved
  principal for a zero `p`. Prior art: knfsd answers the quota attributes from the caller's uid
  (from memory).
- **D20. A client's empty name, `.` and `..` never reach the service's sentinels.** RFC 17 reads
  `Lookup` of `..` as the parent, which is `LOOKUPP`, and `SecInfo` of an empty name as the current
  filehandle's style, so a client's `LOOKUP ".."` or `SECINFO ""` passed through would be answered
  as those operations. The handlers of `LOOKUP`, `SECINFO`, `CREATE`, `LINK`, `REMOVE` and `RENAME`
  refuse a zero-length name `NFS4ERR_INVAL` and `.` or `..` `NFS4ERR_BADNAME` before any call, as
  RFC 8881 answers them (from memory, read when T5.1 is written), and pass every other name
  through unchanged (R39), `/` and NUL included, which RFC 7 refuses. This is the wire's encoding
  of a component, not a name rule. A `decision:` marker at the check, overturned if RFC 17 gives
  the parent and the current-filehandle style their own arguments rather than in-band names.
- **D21. `GETATTR`'s reply is bounded by its mask.** With no `Bound` hook a row is bounded at its
  reply's `MaxWire` (RFC 20 §4.7), which adds every attribute of `fattr4` at its tag maximum, the
  owner strings at RFC 21 §11's 1 MiB each, so every compound holding a `GETATTR` would pass the
  cap and be refused (RFC 20 §4.3). The hook ignores the room and answers the sum of the maxima of
  the attributes the request's `bitmap4` asks for and the row serves at its minor version, plus the
  mask and length words. An owner or group string is bounded at 511 bytes: RFC 18's 255-byte
  limit on a local name, `@`, and a domain of at most 255 bytes (inferred: a DNS name's limit, from
  memory; RFC 18 states none for a directory name or the domain); a spelling `Spell` answers past
  that is written in its decimal form, R69's fallback, so the bound holds. E6 adds its ACL
  attributes' maxima when it adds the attributes. `READLINK` keeps its reply's `MaxWire`: the
  service stores no limit on a link's target, so its 1 MiB bound stands, and one `GETATTR` of
  fixed-size attributes after it still fits the header room. Prior art: knfsd sizes a `GETATTR`
  reply from the requested bitmap before encoding (from memory, `nfsd4_getattr_rsize`). A
  `decision:` marker at the hook on the owner limit, overturned if RFC 18 sets a longer one.
- **D22. The members' `Cacheable` column.** E3's NFSv4.0 duplicate-request cache stores a
  `COMPOUND` only when a member that ran has a `Cacheable` row (E3's D5), so each member this epic
  adds sets the column: `SETATTR` (T5.5), `CREATE`, `LINK`, `REMOVE`, `RENAME` (T5.6) and `WRITE`
  (T5.8) are `Cacheable`, the non-idempotent set E4's D13 gives NFSv3, and every other row of this
  epic is not. Each subtask's role test reads the column beside `Role`. Prior art: knfsd's NFSv3
  cache types (from memory). No marker: the column is the record.
- **D23. `ErrWrongSecurity` is `NFS4ERR_WRONGSEC` on whichever operation meets it.** `PUTFH` makes
  no call (RFC 20 §4.10), so a share's flavour minimums are met by the next operation's call, a
  `GETATTR` or a `READ` as well as a `LOOKUP`, and the row answers `NFS4ERR_WRONGSEC` there, though
  RFC 8881 §2.6.3.1.1.7 (read) has the put-filehandle operation answer it itself and allows it on
  no operation but those, `LOOKUP`, `LOOKUPP` and `OPEN` by name (and `LINK` and `RENAME` for their
  saved filehandle, §2.6.3.1.2).
  RFC 21 §10 rules that this departure follows from RFC 20 §4.10, as the user chose (§9, point 8),
  and its §13 row on `HostCall` already expects `NFS4ERR_WRONGSEC` on a `LOCK`. One row for every
  operation, none keyed by operation; `SECINFO`'s two styles never meet it, since T5.2 admits them
  without the share's minimums. Prior art: knfsd answers `NFS4ERR_WRONGSEC` at the put-filehandle
  operation itself unless the next operation may answer it (from memory, `need_wrongsec_check`), a
  gate at entry RFC 20 §4.10 rules out. A `decision:` marker at the
  row names the departure and its trigger: a supported client seen to fail on `NFS4ERR_WRONGSEC`
  from such an operation worse than with the `EPERM` Linux reports.

## 5. Target tree

```text
internal/adapter/nfs/
  wire/
    gen/gen.go, emit.go        T5.3  the bitmap kind (D2)
    gen/gen_test.go            T5.3
    codec_types_test.go        T5.3  a bitmap type for the generated test codec
    codec_fuzz_test.go         T5.3  its second decoder, written by hand
  ops/v4/
    putfh.go, putrootfh.go, putpubfh.go, getfh.go, savefh.go, restorefh.go   T5.1
    lookup.go, lookupp.go, secinfo.go                                        T5.1  secinfo.go: SECINFO; T5.2  SECINFO_NO_NAME
    attrs.go                   T5.3  the fattr4 struct; T5.4  its encoder; T5.5  its translation to Attrs
    getattr.go                 T5.4
    setattr.go, stateid.go     T5.5  stateid.go: D3's one function
    verify.go, nverify.go, access.go   T5.5
    create.go, link.go, remove.go, rename.go, readlink.go   T5.6
    readdir.go                 T5.7
    readdir_bench_test.go      T5.7  BenchmarkReadDir, run by hand (the ponytail triggers)
    read.go, write.go, commit.go   T5.8
    handlers.go                T5.8  the not-supported handler (D13)
    errors.go                  T5.1, T5.4, T5.5, T5.6, T5.8  the service errors' rows
    fuzz_test.go               T5.3, T5.5  FuzzAttrs
    codec_test.go              T5.3  no codec declared outside the generated file (R3)
    loopback_test.go           T5.9
  wire/testdata/golden/
    rfc-nfs4-*.hex             T5.1, T5.4 to T5.8  where no capture holds the operation or the row
internal/adapter/nfs/protocol/
  auth.go                      T5.2  NFSv4Caps, with SeesPseudoFS, stated on every NFSv4 call (E3's route)
internal/adapter/adaptertest/
  imports_test.go              T5.1  NFS's entry files for Root and SecInfo
pkg/vfs/
  types.go                     T5.2  FilesystemInfo.MountedOn, Capabilities.UTF8Only (D12, §9 point 1)
  vfserr/vfserr.go, errors.go  T5.2  TypeError, aliased in pkg/vfs and listed in Errors() (R73, §9 point 9)
  vfstest/faults.go            T5.8  Tear: the call reaches the service, its answer cut short, then an error
  vfstest/memory/shares.go     T5.1  AddShare, Grant, Policy, Admit, Quiesce, RemoveShare: share fixtures for adapter tests
internal/vfs/
  pseudo.go, names.go, shares.go   T5.2  StatFS's MountedOn, UTF8Only and a pseudo directory's capabilities; LOOKUPP; SecInfo's two styles; Subdirs
  names.go, data.go, copy.go, attrs.go, opens.go, locks.go, watches.go, errors.go
                               T5.2  every refusal for a handle's file type returned as TypeError (RFC 17 §4.3)
```

## 6. Subtasks

### T5.1 File-handle operations, the pseudo-filesystem walk and `SECINFO`

**Subtask T5.1 estimate: 3 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R1, R5, R6, R7, R8, R9, R11, R12, R23, R39, R62, R64.
- **Deliverables:** rows and handlers in `ops/v4`: `PUTFH`, `GETFH`, `SAVEFH` and `RESTOREFH`
  over `protocol.State` with no service call; `PUTROOTFH` and `PUTPUBFH`, one `Root` with the zero
  `ShareRef` each, setting the current filehandle through `SetFH`; `LOOKUP` (`Lookup`) and
  `LOOKUPP` (`Lookup` of `..`); `SECINFO` (`SecInfo` with a name, D11) in `secinfo.go`, where T5.2
  adds `SECINFO_NO_NAME`; each row with the minor versions RFC 8881 defines it in, its drain role, `PUTFH`
  context, and its `Needs`: every row of this epic carries `NeedsFH` but `PUTFH`, `PUTROOTFH`,
  `PUTPUBFH` and `RESTOREFH`, which needs only the saved filehandle, so no handler checks a
  precondition its row carries. `protocol.ClearFH(r)`, beside `SetFH`: the current filehandle and
  stateid zeroed and `NeedsFH` lowered in `r.Level`, so a `GETFH` after it is refused by `core`
  rather than answered an empty handle; `SECINFO` over NFSv4.1 calls it, as T5.2's
  `SECINFO_NO_NAME` will (D11).
  `RESTOREFH` refuses a nil saved filehandle before copying it: `NFS4ERR_RESTOREFH` over NFSv4.0
  (RFC 7530 §16.29.4, read) and `NFS4ERR_NOFILEHANDLE` from NFSv4.1 (RFC 8881 §18.27.3 and
  §15.1.16.4, read). The error rows these meet: `ErrNotFound`, `ErrNotDir`, `ErrAccess`, `ErrStale`,
  `ErrInvalid` (D14), `ErrNameTooLong`, `ErrDelay`, `ErrWrongSecurity` (D23); `ErrNotDir` as a
  `TypeError` waits for T5.2's service change and lands in T5.5 (R73). The import test's NFS entry
  files for `Root` and `SecInfo` (`putrootfh.go`, `putpubfh.go`, `secinfo.go`), added to S0's
  call-site list. In `pkg/vfs/vfstest/memory/shares.go`, the share fixtures its cases build on
  `memory.New`, `AddShare`, `Grant`, `Policy`, `Admit`, `Quiesce` and `RemoveShare`, through the
  store's own calls, since an adapter's test may not import `entity` to build a share itself, as
  E4's T4.11 puts its colliding-name fixture there for the same reason; each with a test in that
  package. Golden files: knfsd's captures where they hold an operation, by hand from RFC 8881
  for `PUTPUBFH`, `LOOKUPP` and `SECINFO` where they do not. Consumed by T5.2 (`secinfo.go`, the
  flavour mapping and `ClearFH`, for `SECINFO_NO_NAME`), T5.8 (the current filehandle), T5.9, E9's
  `OPEN`, S4, and every adapter's tests (the fixtures).
- **Acceptance criteria:**
  - `PUTFH` of any handle of up to 128 bytes succeeds; the operation after it reports a stale
    handle `NFS4ERR_STALE`, and a 129-byte handle is `NFS4ERR_BADXDR`.
  - `SAVEFH` then `RESTOREFH` gives back the saved filehandle; `PUTROOTFH` sets the pseudo-root's
    handle as `Root` answers it.
  - `SECINFO` encodes the service's flavours in order, `FlavorNTLM` left out.
  - After `SECINFO`, a `GETFH` over NFSv4.0 answers the directory's handle, and over NFSv4.1
    `NFS4ERR_NOFILEHANDLE` (D11).
  - `PUTROOTFH, RESTOREFH, GETFH` answers `RESTOREFH` `NFS4ERR_RESTOREFH` over NFSv4.0 and
    `NFS4ERR_NOFILEHANDLE` over NFSv4.1, and never an empty handle.
  - `Root` or `SecInfo` called from a file of `ops/v4` other than the three entry files fails the
    import test, naming the file.
- **Tests:** on `nfsharness` against `memory.New`, each member with the state its case builds:
  `PUTFH` of a released directory's handle followed by `LOOKUP`, the `LOOKUP` answering
  `NFS4ERR_STALE` and `PUTFH` succeeding (catches a handle checked at entry, R7), so the case needs
  no operation of a later subtask; `LOOKUP` of a
  share's mount from the pseudo-root answering the share's root handle, and of a removed share's
  path `NFS4ERR_NOENT` (catches an adapter-side pseudo table, R6, R12); `SECINFO` on a pseudo
  directory above a Kerberos-only share and one admitting `AUTH_SYS`, the reply listing both
  flavours (catches a flavour dropped or added, R11); each error row through `vfstest.Faults` on
  `Lookup` and `SecInfo`, the reply's status checked (catches an unmapped error, R62); each row's
  `Role` read from the table (catches `PUTFH` refused while draining, R64), and each row's
  `Cacheable` against D22 here and in T5.5, T5.6 and T5.8 (catches a mutating member left out of
  E3's cache). The import test's new
  case with a deliberate `Root` call in another file of its test data (catches an entry outside
  its files, R8). A refused share, with admission now in every service call (RFC 20 §4.10): on
  `memory.New`, a quiesced share and one whose client rules exclude the caller, `PUTFH` of its
  root then `LOOKUP` refused, and a `LOOKUP` across its junction from the pseudo directory refused
  (catch the share reachable by walking the pseudo-filesystem, which CLAUDE.md's invariant 2
  records); a pseudo `READDIR` leaving out the share the client rules exclude, and listing the
  quiesced one as the pseudo directory it is mounted on, is T5.7's case, and `LOOKUPP` and
  `SECINFO_NO_NAME` of the parent out of either share T5.2's. Each fixture's own test in
  `vfstest/memory`: a share it adds found by `Root`, quiesced refused `ErrDelay`, removed refused
  `ErrStale` (catches a fixture that writes past the store's own rules). Their caller is a proven principal that is
  not the administrator, added to `memory.New`'s store by the case (proof `Ticket`, a uid), so
  they need no T7.1; each refused case is paired with the same compound on a share admitting that
  caller, answering `NFS4_OK`, and the refusals answer as RFC 17 §4.9's admission steps have it: a
  quiesced share `NFS4ERR_DELAY` (`ErrDelay`) and a client outside the share's rules
  `NFS4ERR_ACCESS` (`ErrAccess`); T5.2's and T5.7's refused-share cases use the same caller and
  control. `GETFH` after `SECINFO` over NFSv4.1 refused (catches `ClearFH` leaving `NeedsFH`
  raised, D11); `PUTROOTFH, RESTOREFH, GETFH` over NFSv4.0 and NFSv4.1 (catches a nil saved
  filehandle copied). `SECINFO` on a Kerberos-only share over
  `AUTH_SYS` answering its flavours, never `NFS4ERR_WRONGSEC` (catches `SecInfo` admitted with the
  minimums, RFC 8881 §2.6.3.1). The name table of D20 for `LOOKUP` and `SECINFO`: `""`
  `NFS4ERR_INVAL`, `.` and `..` `NFS4ERR_BADNAME`; for `LOOKUP` alone, since `SecInfo` inside a share
  does not look the name up (`internal/vfs/shares.go`'s `ponytail:`), `/` and a name holding NUL
  passed to the service and refused there (catch a client name read as a service sentinel, D20,
  R39). No test double
  beyond those.
- **Rules:** rule 9: D11's, D14's, D20's and D23's `decision:` markers.

### T5.2 The service's half: the mount crossing, a pseudo directory's answers, `LOOKUPP`, `SECINFO_NO_NAME` and type refusals

**Subtask T5.2 estimate: 3.25 man-days.**

- **Track:** C. **Depends on:** S2, T5.1; `vfs.Caps` with `SeesPseudoFS` (#5735, #5736 for the
  text, #5734 for the code). T5.1 only for `SECINFO_NO_NAME`'s row.
- **Covers:** R5, R8, R10, R11, R13, R21, R26, R38, R62, R64, R73.
- **Deliverables:** as D12 has it (§9, point 1), in the service:
  `vfs.FilesystemInfo.MountedOn uint64`, which `StatFS` fills with the number of the
  pseudo-filesystem node the share is mounted on; `vfs.Capabilities.UTF8Only bool`, from the share's name rule and
  case rule (a snapshot's `MountedOn`, the browse directory's number in RFC 17 §3.0, is the
  deferred "Snapshots over NFS" row of §1.2); `StatFS` of a pseudo directory answering D12's fixed
  capabilities; a pseudo directory's `File` with `Subdirs` counting only the children the caller
  would be admitted to, as its listing does (RFC 17 §4.9); the `SeesPseudoFS` bit of `vfs.Caps`, which
  #5734 declares in `NFSv4Caps` and E3's route states on every NFSv4 call (§9, point 11), read in
  one named place, and `Lookup` of `..` at a share's
  root from a call that sets it answering that pseudo directory, and at the pseudo-root
  `ErrNotFound`; `SecInfo` with
  an empty name answering the directory's own flavours, and with `..` at a share's root the pseudo
  directory's, both styles admitted as today's `SecInfo` is, without the share's minimums
  (`secure` false), so `SECINFO_NO_NAME` never meets `ErrWrongSecurity`. In the adapter, once
  those styles answer: `SECINFO_NO_NAME`'s row in `secinfo.go` (D11), minor versions 1 and 2, drain
  role none, `NeedsFH`, its style decoded as a plain `uint32`, `SECINFO_STYLE4_CURRENT_FH` and
  `SECINFO_STYLE4_PARENT` mapped to `SecInfo` with an empty name and with `..`, any other value
  `NFS4ERR_INVAL` with no call, the current filehandle cleared through T5.1's `ClearFH`, the
  flavours through T5.1's mapping, and its golden files written by hand from RFC 8881 §18.45. And, as RFC 17 §4.3
  declares it (§9, point 9): `vfserr.TypeError{Err, Symlink}`, aliased in `pkg/vfs`, with five
  values in `vfs.Errors()`, `ErrNotDir` and `ErrInvalid` with `Symlink` set and clear and `ErrIsDir`
  with it clear, which the service returns at every site that refuses a call for the type of a file
  one of its handles names, `Symlink` set for a symbolic link: `Lookup`, `ReadDir`, `Create`,
  `Link`, `Unlink`, `Rmdir`, `Rename` and `Watch` on a handle that is no directory, and `Open`,
  `Read`, `Write`, `Commit`, `Deallocate`, `Seek`, a size set through `SetAttr`, `Copy`, `Clone`,
  `Lock` and `TestLock` on a directory or a file that holds no content. Where the refusal comes
  back from the store (its not-a-directory error, which `errors.go` maps to `ErrNotDir`), the
  service tells a handle's file from an entry met by name and reads the handle's type for
  `Symlink`, so a refusal for an entry carries no `TypeError`. RFC 17 §3.0's value-type table names the two fields, RFC 17 §4.9's and
  RFC 20 §4.10's sentences on the `File` name `StatFS`, and RFC 17 §4.3 declares `TypeError`, in
  the RFC pull request §9, point 7 names. Consumed by T5.4's
  encoder (`mounted_on_fileid`, `numlinks`, `fs_charset_cap`, a pseudo directory's attributes),
  T5.1's `LOOKUPP`, R73's rows in T5.5 and their cases in T5.6 to T5.8, E9's
  and E12's rows (§1.2), and RFC 22's adapter, which reads the same `StatFS` and maps `TypeError` by
  its sentinel.
- **Acceptance criteria:**
  - `StatFS` of a share mounted at `/a/b` reports `MountedOn` equal to `/a/b`'s own `Number`, and
    of a second share at `/a/c` `/a/c`'s, the two different, and
    `UTF8Only` false on a case-sensitive `posix` share and true otherwise; `StatFS` of `/a` reports
    D12's fixed capabilities.
  - `Lookup` of `..` at the share's root answers `/a`'s handle for a call stating `NFSv4Caps` and
    the root itself for one stating `NFSv3Caps` or `SMBCaps`, whatever its `Protocol` label; at the pseudo-root,
    from a call that sets it, `ErrNotFound`, where `feat/storage-v2`'s
    `pseudoChild` answers the pseudo-root itself: a deliberate change, since RFC 8881 §18.14.3 has
    `LOOKUPP` at the root of the server's namespace answer `NFS4ERR_NOENT` (from memory), and a
    call without it keeps today's answer.
  - `SecInfo` of `/a` with an empty name answers what it answers for `a` from the pseudo-root; of
    the share's root with `..`, `/a`'s flavours.
  - `PUTROOTFH, SECINFO_NO_NAME(SECINFO_STYLE4_CURRENT_FH)` over NFSv4.1 answers the pseudo-root's
    flavours, never `NFS4ERR_NOENT`; `PUTFH` of a share's root then the `PARENT` style answers the
    pseudo directory's; a style of 2 is `NFS4ERR_INVAL` with no call; a `GETFH` after either style
    is `NFS4ERR_NOFILEHANDLE`.
  - `/a`'s `File` with two shares below it reports `Subdirs` 2, and 1 to a caller one of them
    excludes by its client rules.
  - At every site listed above, a handle naming a symbolic link, a FIFO, a regular file or a
    directory, whichever the call cannot act on, is refused with a `TypeError` of the sentinel the
    site returns, `Symlink` set for the symbolic link alone; each still matches its sentinel under
    `errors.Is`, and `vfs.Errors()` holds the five values.
- **Tests:** in `internal/vfs`, beside the pseudo-filesystem's tests: each criterion above, each
  failing with its change reverted (catch a crossing not reported, R13, a name rule ignored, R26, a
  pseudo directory's zero capabilities, R38, `SECINFO_NO_NAME` failing at the pseudo-root, R11,
  `Subdirs` not counted, R21, `LOOKUPP` answering the root, R10); the type refusals as one table
  over every site and each file type it refuses, on `memory.New` (catches a site returning a bare
  sentinel or `Symlink` wrong, R73); `Subdirs` of `/a` for the excluded caller beside an admitted
  one (catches a link count that shows a share the listing hides, R21); the `..` cases under every
  protocol label and the zero one, and under each profile, each answering by `SeesPseudoFS` alone
  (catches the rule keyed on the protocol or the bit missing from `NFSv4Caps`, R10); `Lookup` of `..` and
  `SecInfo` with `..` from inside a quiesced share and a client-rule-restricted one, refused
  (`ErrDelay`, `ErrAccess`), each beside the same call on an admitted share, with T5.1's caller, and
  either `SecInfo` style on a Kerberos-only share at `Claimed` answering its flavours (catch the
  new styles admitted unlike `SecInfo`); on `nfsharness` against `memory.New`, the
  `SECINFO_NO_NAME` cases above, each against its hand-written golden file, the `PARENT` style from
  a quiesced and a client-rule-restricted share's root refused with T5.1's caller and control, the
  row's `Role` and `Cacheable` read from the table, and each error row through `vfstest.Faults` on
  `SecInfo` (catch the pseudo-root probe failing, R11, an unknown style read as a decode error or
  passed to the service, D11, `ClearFH` skipped, the drain role missing, R64, and an unmapped
  error, R62); `MountedOn` of two sibling shares compared (catches the parent's
  number written for every share, R13); a rename of a directory over a symbolic link's entry,
  answered without a `TypeError` naming it (catches the cause set for an entry met by name, which
  no handle names, R73). The adapter's reading of each
  is tested where it is encoded, in T5.4 to T5.9. No test double beyond `vfstest.Faults`.
- **Rules:** rule 9: D11's marker covers `SECINFO_NO_NAME`'s mapping too; rule 13: the service
  decides the crossing, the styles and the type refusal, so no handler composes them.

### T5.3 `fattr4` in the generator

**Subtask T5.3 estimate: 2.25 man-days.**

- **Track:** C. **Depends on:** S2.
- **Covers:** R1, R2, R3, R4.
- **Deliverables:** the generator's `xdr:"bitmap"` kind with its fields tagged `attr=N` and
  `since=` (D2), the bit tests inline in the generated code, no new runtime; a bitmap type in
  `wire`'s `codec_types_test.go`; `ops/v4`'s `attrs.go` declaring the `fattr4` struct with a field
  for every attribute T5.4 encodes and T5.5 decodes, by value with the mask in a fixed array, the
  `bitmap4` values in eight-word arrays and the `unserved` flag the generated decode sets (D2); `FuzzAttrs` in `ops/v4` over the decode; `codec_test.go`, which parses
  `ops/v4` and fails on a method of the generated codec's names declared outside the generated
  file, naming it. Consumed by T5.4, T5.5 (the translation, and `FuzzAttrs`' second leg), T5.6
  (`createattrs`), T5.7 (an entry's attributes), and E6 and E12, which add their fields.
- **Acceptance criteria:**
  - Decoding a mask with bits 1, 4 and 33 set reads three fields in that order, and encoding them
    writes the same mask and `attrlist4`.
  - A mask holding a bit with no field, one not served at the request's minor version, or one set
    in its fourth word decodes with no error: `unserved` set, the mask cleared, `attrlist4` skipped
    by its length and no field read.
  - A mask of more than eight words, or, with every bit served, an `attrlist4` longer or shorter
    than its fields, is `ErrDecode`.
  - A `supported_attrs` value of four words decodes whole and encodes back to the same bytes.
- **Tests:** in `gen_test.go`, a bitmap struct generated and one whose `attr` numbers repeat
  refused (catches two fields on one bit). In `wire`'s `codec_fuzz_test.go`, the bitmap type's
  generated codec against a second decoder written by hand from RFC 8881 §3.2, §3.3.7, §5.6 and
  §5.7, seeded with
  the `GETATTR` and `SETATTR` arguments and replies of knfsd's captures and `wire`'s
  `codec-setattr-args.hex` (catches a field read out of bit order, R2, R4). `FuzzAttrs`' decode leg:
  no panic, every read inside the bytes, and decode → encode → decode yields the same value (R4);
  a mask of nine words refused (catches the bound missing, D2); a mask with an unserved bit, and
  one with a bit in its fourth word, each with a non-empty `attrlist4`, decoded with no error,
  `unserved` set and the mask zero (catches the decode refusing it, which `core` would answer
  `NFS4ERR_BADXDR`, reading on from the wrong bytes, or a bit left present over a zero field, D2); a
  four-word `supported_attrs` round trip (catches a nested `bitmap4` cut to three words, D2).
  `codec_test.go` with a handler of its test data
  declaring its own decode, failing and naming the file (catches a procedure with a codec of its
  own, R3); T5.7's `dirlist4` is the first consumer of a generated list kind it guards. No test
  double.
- **Rules:** rule 2: the two targets; rule 9: D2's `decision:` marker.

### T5.4 `GETATTR` and every Appendix B attribute

**Subtask T5.4 estimate: 4.25 man-days.**

- **Track:** C. **Depends on:** T5.2, T5.3, T7.1, T7.2. T7.1 and T7.2 only for the `owner` rows:
  an `AUTH_SYS` call admitted, and `name@domain` spelled; the rest does not wait.
- **Covers:** R5, R13, R14, R15, R16, R17, R18, R19, R20, R21, R22, R23, R24, R25, R26, R27, R28,
  R29, R37, R38, R60, R62, R64, R69, R71.
- **Deliverables:** `getattr.go`: `GetAttr` of the current filehandle, then `StatFS` only when a
  filesystem attribute is asked, or `mounted_on_fileid` on a share's root (`File.IsRoot()`, D18),
  `Quota` only for a quota attribute, with the caller's principal found as D19 says, and
  `Spell` for `owner` and `owner_group` (D4); its drain role, context; its `Bound` hook (D21).
  `attrs.go`'s encoder from a `File`, its handle (the current filehandle for `GETATTR`, the
  entry's `EntryHandle` for `READDIR`), its share's `FilesystemInfo` and the request's minor
  version, `filehandle` (attribute 19) written from that handle: the request's `bitmap4`
  masked by what is served (R37), `supported_attrs` per minor version, every REQUIRED attribute,
  every Appendix B attribute but the ACL rows and `mode_umask`, `fsid` (D5), `change` (D6),
  `numlinks` (R21), `mounted_on_fileid` (D12), `fs_locations` (D16), the fixed values (D17),
  `maxread` and `maxwrite` with RFC 21 §2.3's `ponytail:`, `lease_time`. `ErrIO`'s row. `GETATTR`'s
  decode and encode registered in `unit/adapter-allocs`. §11.6's golden file for the attribute
  table. Consumed by T5.5 (`VERIFY`'s encoder), T5.7 (each entry's attributes), T5.9, E6 and E12.
- **Acceptance criteria:**
  - `supported_attrs` holds, at each of minor versions 0, 1 and 2, every attribute REQUIRED at that
    minor version,
    `fs_charset_cap` and `suppattr_exclcreat` only from 1, `change_attr_type`, `xattr_support` and
    `clone_blksize` only at 2, and never `sec_label`, a layout attribute or Appendix B's
    not-supported list.
  - A `GETATTR` asking for `sec_label`, a layout attribute and an undefined bit beside `size` is
    answered `NFS4_OK` with `size` alone.
  - Every field of §11.3's NFSv4 column encodes from its `File` field; `fileid` is `Number`, and
    no encoded byte equals the handle's `FileID`.
  - A directory with `Subdirs` −1 reports `numlinks` 2, one with 3 reports 5.
  - `owner` on an `AUTH_SYS` call is a decimal uid; on a proven call, a principal with a uid and no
    name is its decimal uid; `65534` only when `Spell` refuses both schemes.
  - Decode and encode of `GETATTR` allocate nothing.
  - `GETATTR` of `filehandle` answers the bytes `PUTFH` put.
  - The `Bound` hook answers, for `type` and `size`, the two fixed sizes and the mask's words, and
    for every attribute served, a figure under the cap; an owner string
    `Spell` answers past D21's limit is written in its decimal form.
  - With usage above a lowered limit, `space_avail`, `space_free` and `files_avail` are 0.
  - `quota_used` over `AUTH_SYS` reports the claimed uid's usage; for a uid no principal holds, the
    bare number's (RFC 18 §4.3) with no directory configured, and with one the reply is `NFS4_OK`
    without the quota attributes.
- **Tests:** on `nfsharness` against `memory.New`: a file with every field set, its `GETATTR`
  reply compared with the hand-written attribute table's golden file, each field from the RFC's
  XDR (catches a field mapped from the wrong source, R21, R22, R5); `supported_attrs` per minor
  version (catches an attribute advertised before its version, R17, R16); the unserved-attribute
  request above (catches a `GETATTR` refused, R37); the pseudo directory `/a` with a share mounted
  at `/a/b`: `/a` reporting the `{0, 0}` `fsid`, the share's root its own `fsid` and `/a/b`'s number
  as `mounted_on_fileid`, `/a` reporting `numlinks` 4 with two shares below it and a non-zero
  `maxname` (catch the crossing dropped by the encoder, R13, the pseudo `fsid` taken from a share,
  R14, and a pseudo directory reported as a zero filesystem, R38); a `posix` and a `windows`
  share's `fs_charset_cap` (catches the flags swapped, R26); a write then `GETATTR` showing `change`
  moved, and a `SETATTR` changing nothing then `GETATTR` showing it unmoved (catches a `change`
  built from anything but `Version`, R18); `fs_locations` empty (R15); `owner` over `AUTH_SYS` as
  `SchemeUID` answers on `memory.New`, and `Spell` refused `ErrUnknownPrincipal` through
  `vfstest.Faults` written `65534` (catches the refusal answered as an error, R24); on a proven call,
  a principal minted with uid 2000 and no name answered `2000`, not `65534` (catches the decimal
  fallback skipped, R69); `name@domain`
  for a proven call, and `owner_group` under `SchemeOwnerGroup` (catches a group spelled from the
  user scheme, R24). `AllocsPerRun` at 0 for decode and encode (catches an allocation, R60). A share
  whose limit is set below its usage on `memory.New` (catches the free figures wrapping, R25);
  `GETATTR` of `quota_used` over `AUTH_SYS` for a minted uid and for an unknown one (catches the
  zero principal passed and the whole `GETATTR` failing, R25). `PUTFH` of a Kerberos-only share's
  root then `GETATTR` over `AUTH_SYS`, `PUTFH` answered `NFS4_OK` and `GETATTR` `NFS4ERR_WRONGSEC`
  (catches the refusal moved to `PUTFH`, or answered `NFS4ERR_ACCESS` off the operations RFC 8881
  lists, D23, R62). `GETATTR` of `filehandle` after
  `PUTFH` compared with the `PUTFH` bytes (catches the attribute left out or taken from the
  `File`, R16). The `Bound` hook's answers above, each failing when the hook is removed and the
  reply's `MaxWire` stands in (catches the default bound, R71); the compound cases are T5.9's. No
  test double.
- **Rules:** rule 4: the allocation gate; rule 9: D4's, D5's, D6's, D16's, D17's, D19's and D21's
  markers.

### T5.5 `SETATTR`, `VERIFY`, `NVERIFY` and `ACCESS`

**Subtask T5.5 estimate: 3 man-days.**

- **Track:** C. **Depends on:** T5.1, T5.4, T4.4, T4.8, T7.2. T7.2 only for the `owner` and
  `owner_group` rows; T5.1 only for the `LOOKUP` case of R73.
- **Covers:** R5, R29, R30, R31, R32, R33, R34, R35, R36, R51, R62, R69, R70, R73.
- **Deliverables:** in `attrs.go`, `errAttrNotSupp` and the struct's one method, which answers it
  where the decode set `unserved` (D2), and which `SETATTR`, `VERIFY`, `NVERIFY` and the
  translation call before they read a field, and E9's `OPEN` after them; the translation
  from the decoded `fattr4` to `vfs.Attrs`, total, an unserved bit refused `errAttrNotSupp` by
  that method and a read-only attribute's set `NFS4ERR_INVAL`,
  `SET_TO_SERVER_TIME4` through E4's server-time choice (T4.4), owner strings through `Find` (D4), which RFC 20 §4.3 leaves outside the one-call rule and E2's runner
  exempts by request; `FuzzAttrs`' second leg through the translation; `stateid.go` (D3);
  `setattr.go`: one `SetAttr` on `vfs.Target{H: current}`, its stateid through `stateid.go`, and its
  `attrsset`; `verify.go` and `nverify.go` (D7); `access.go`: one `Access` call, the bits NFSv3 and NFSv4
  share mapped through E4's `translate` access-mask table (T4.8, E4's D8), and in `ops/v4` only what
  NFSv4 adds: the xattr bits by minor version and no bit reported without a right on the file's
  type. The
  error rows of `errAttrNotSupp`, `NFS4ERR_ATTRNOTSUPP`, of `ErrPerm`, `ErrUnknownPrincipal`, and
  RFC 21 §11.5's three `TypeError` rows for every operation of this epic, keyed by operation and
  minor version as R73 has them, landing here with their first cases, a `SETATTR` of `size` and a
  `LOOKUP`, once T5.2's service returns `TypeError`; T5.6, T5.7 and T5.8 add their operations'
  cases. Golden files from knfsd's captures, by hand
  from RFC 8881 for `VERIFY` and `NVERIFY` where they hold none. Consumed by T5.6
  (`createattrs`), T5.8 (the
  stateid function), T5.9, E6, which adds the ACL attributes to the translation, and E9, which
  extends `stateid.go`.
- **Acceptance criteria:**
  - A `SETATTR` of `size`, `mode`, `owner`, `owner_group`, `time_access_set` and `time_modify_set`
    reaches `SetAttr` as one change, the server-time arm as a server-chosen time and the client
    arm as given.
  - An `owner` naming no principal is `NFS4ERR_BADOWNER` and `SetAttr` is not called.
  - A `SETATTR` of `owner` `65534` on a file whose owner `GETATTR` shows as `65534` leaves the owner
    unchanged; on a file owned by uid 1000 it changes it. The first still reaches `SetAttr`, one
    entry in the call record, and from a caller the service refuses answers its status, not
    `NFS4_OK`.
  - A `SETATTR` of `size` under the all-ones stateid, or under any stateid neither special, is
    `NFS4ERR_BAD_STATEID` with no call; a `SETATTR` of `mode` under all ones reaches `SetAttr`.
  - `ACCESS` asking every bit of a directory reports `LOOKUP` and `DELETE` where granted and never
    `EXECUTE`; of a file, never `LOOKUP` or `DELETE`; `XAREAD` only at minor version 2.
  - `VERIFY` of the file's own `size` succeeds, of another `NFS4ERR_NOT_SAME`; `NVERIFY` the
    reverse; either naming `time_modify_set` or `rdattr_error` is `NFS4ERR_INVAL`.
  - A `SETATTR` of `size` on a symbolic link or a FIFO is `NFS4ERR_INVAL` at minor version 0 and
    `NFS4ERR_WRONG_TYPE` at 1; on a directory, `NFS4ERR_ISDIR` at 0 and `NFS4ERR_WRONG_TYPE` at 1.
  - A `LOOKUP` from a symbolic link's handle is `NFS4ERR_SYMLINK` at minor versions 0 and 1, and
    from a regular file's `NFS4ERR_NOTDIR`.
  - A `SETATTR`, `VERIFY` or `NVERIFY` whose mask holds `sec_label`, `change_attr_type` at minor
    version 1, which serves it only from 2, or a bit in its fourth word, beside `mode`, is
    `NFS4ERR_ATTRNOTSUPP` with no service call; a `SETATTR` of `change_attr_type` at minor version 2 is `NFS4ERR_INVAL`, a read-only
    attribute.
- **Tests:** on `nfsharness` against `memory.New`: each case above, the one-call rule checked by
  the harness, `Find` exempted by the request's owner string (catches a second mutating call, R30);
  the stateid cases (catches `SETATTR` under a stateid read as anonymous, R51); a property test of
  the `ACCESS` mapping, `translate`'s table included, over every bit, file type and minor version
  against §8.1's table written out in the test (catches a bit reported with no right, R35, and a
  shared bit `translate` maps unlike §8.1's table, whose fix then goes in `translate`); `ACCESS` on a file the read-only marker
  holds, answered without `MODIFY` and `EXTEND` (catches a mask computed in the adapter, R36, R34);
  `SETATTR` of `size` on that file `NFS4ERR_ACCESS` (R36); `ErrPerm` injected on `SetAttr` through
  `vfstest.Faults` answering `NFS4ERR_PERM` (R32); a `GETATTR` of `owner` then a `SETATTR` sending it
  back, on a file whose owner spells as `65534`, with the owner read again unchanged (catches a
  round trip that hands the file to nobody, R69); `FuzzAttrs` from bytes through the translation,
  a value or a named refusal (catches a default for an unknown value, R33); `NVERIFY` of
  `time_modify_set` followed by a `REMOVE` in one compound, answered `NFS4ERR_INVAL` with the file
  still there (catches a write-only attribute compared, R70); an owner-string table for `SETATTR` of
  `owner`: `"1000"`, `"007"`, `"+5"`, `"4294967296"`, `"-1"`, `"alice@DOMAIN"` beside
  `"alice@domain"`, each answered as `Find` under D4's scheme answers it, a string no principal
  holds `NFS4ERR_BADOWNER` and nothing changed (catches the adapter parsing a number or folding a
  domain itself, R32, R33); the `SETATTR` of `size` above on a symbolic link, a FIFO and a
  directory made through the service, and the `LOOKUP` from a symbolic link's and a regular file's
  handle, each at minor versions 0 and 1 (catches the cause ignored, `NFS4ERR_SYMLINK` sent on a
  `SETATTR`, whose valid errors hold none, or `NFS4ERR_WRONG_TYPE` sent to an NFSv4.0 client, R73); the `NFS4ERR_ATTRNOTSUPP` cases above,
  nothing in the call record and the reply's status read (catches a consumer that skips the method
  and reads a value whose decode read none, or the refusal left to the decode, which `core`
  answers `NFS4ERR_BADXDR`, D2). No test double.
- **Rules:** rule 9: D3's and D7's markers; rule 13: `ACCESS` reports the service's answer, never
  a mode check of its own.

### T5.6 Name operations and `change_info4`

**Subtask T5.6 estimate: 2.75 man-days.**

- **Track:** C. **Depends on:** T5.5.
- **Covers:** R5, R36, R39, R40, R41, R42, R43, R44, R57, R62, R73.
- **Deliverables:** `create.go` (`Create` for `NF4DIR`, `NF4LNK`, `NF4BLK`, `NF4CHR`, `NF4SOCK`
  and `NF4FIFO`, `NF4REG` refused `NFS4ERR_BADTYPE` as RFC 8881 §18.4 has it, from memory; its
  `createattrs` through T5.5's translation; the new object made current through `SetFH`),
  `link.go` (`Link` from the saved filehandle into the current directory), `remove.go`
  (`Unlink`), `rename.go` (`Rename` from the saved directory to the current one), `LINK` and
  `RENAME` refusing a nil saved filehandle `NFS4ERR_NOFILEHANDLE` before any call (RFC 8881
  §15.1.2.5, RFC 7530's same definition, read), `readlink.go`
  (`GetAttr`, D10); `change_info4` from each result's directory `WCC`, `atomic` false, `before` 0
  where the `WCC` has none (D15). The error rows of `ErrExist`, `ErrNotEmpty`, `ErrIsDir`,
  `ErrCross`, `ErrReadOnly`, `ErrNoSpace`, `ErrQuota`, `ErrInconsistent`, `ErrDeletePending` and
  `ErrShareViolation`'s `NFS4ERR_FILE_OPEN` for `REMOVE` and `RENAME`. Golden files from knfsd's
  captures. Consumed by T5.9 and E16.
- **Acceptance criteria:**
  - Each operation makes its one call; `RENAME` answers both directories' `change_info4`, each
    `before` and `after` the `WCC`'s `Version`s and `atomic` false.
  - A name of bytes that are not UTF-8 reaches the service unchanged.
  - A `RENAME` of a directory with an open file below it succeeds.
- **Tests:** on `nfsharness` against `memory.New`: each operation's success reply against its
  golden file and the one-call rule (catches a second call, R40); `change_info4` read against the
  directory's `Version` before and after from `memory.New` (catches a pair taken from one read, or
  `atomic` true, R41); a non-UTF-8 name created and found by `Lookup` with the same bytes
  (catches a conversion, R39); `CREATE` into a directory made delete-pending through the service,
  `NFS4ERR_ACCESS` (R42); `REMOVE` and `RENAME` of a file an SMB open made through the service
  denies delete to, `NFS4ERR_FILE_OPEN`, and of a file marked read-only, `NFS4ERR_ACCESS` (catch the
  two rows swapped by operation, R43, R36); `RENAME` of a directory holding an open file, served
  (catches a check added in the adapter, R44); `ErrDelay` of `DelayCapacity` and `ErrQuota` of each
  scope injected through `vfstest.Faults`, answered `NFS4ERR_DELAY`, `NFS4ERR_NOSPC` and
  `NFS4ERR_DQUOT` (catches a transient answered as no space, R57); D20's name table for `CREATE`,
  `LINK`, `REMOVE` and `RENAME`, each name on either side of `RENAME` (catches `..` reaching the
  service as the parent, D20); `PUTFH, LINK` and `PUTFH, RENAME` with no `SAVEFH`, each
  `NFS4ERR_NOFILEHANDLE` with no call made (catches a nil target reaching the service); `LINK`
  into a symbolic link's handle, `NFS4ERR_NOTDIR` at minor version 0 and `NFS4ERR_SYMLINK` at 1, and
  `CREATE`, `REMOVE` and `RENAME` into one, `NFS4ERR_NOTDIR` at both (catches the symlink status
  sent where RFC 8881 §15.2 or RFC 7530 §13.2 lists none, R73). No test
  double.
- **Rules:** rule 9: D10's, D15's and D20's markers.

### T5.7 `READDIR`

**Subtask T5.7 estimate: 2.75 man-days.**

- **Track:** C. **Depends on:** T5.4, T4.4, T4.6, T4.11.
- **Covers:** R3, R5, R13, R37, R45, R46, R47, R48, R49, R50, R72, R73.
- **Deliverables:** `readdir.go`: the row with its own `Bound`, `maxcount` unclamped with RFC 21
  §2.3's `decision:`; its reply's `dirlist4` tagged with E4's list kind (T4.6, D1); one `ReadDir`
  sized as D8 says, with `EntryHandle | EntryFile` when attributes are asked; the page cut by
  `translate.Fit` (E4's T4.11, D8); the cookie verifier from the directory's `GetAttr` (D9), checked before listing; `StatFS` per share listed (D18); each entry's
  attributes through T5.4's encoder, its request masked as `GETATTR`'s; an entry with no `File`
  answered through `rdattr_error` or failing the `READDIR` with `NFS4ERR_ACCESS` (R50). Golden files
  from knfsd's captures. Consumed by T5.9 and E16.
- **Acceptance criteria:**
  - Each entry's cookie is its `DirEntry.Cursor`, never 0, 1 or 2; resuming from the last one
    returns the entries after it.
  - With two names sharing a digest, a `maxcount` that ends between them ends the page before the
    pair, and a `maxcount` that holds neither is `NFS4ERR_TOOSMALL`.
  - A verifier other than the share's with a non-zero cookie is `NFS4ERR_NOT_SAME`; a zero one is
    accepted.
  - Listing a pseudo directory asking for `mounted_on_fileid` reports each share's root with its
    own mount node's number, one per share.
  - A cookie of 1, of 2, and one with its top bit set are `NFS4ERR_BAD_COOKIE` with no `ReadDir`;
    a non-zero cookie never issued lists the entries after its position.
- **Tests:** `Fit`'s own property test is E4's T4.11; here, on `nfsharness` against `memory.New`, a directory listed in pages
  whose cookies resume it with every entry once (catches a positional cookie, R46), the two verifier
  cases (R48), the three reserved cookies refused with no entry in the call record and a forged one
  answered the entries after it (catches a reserved cookie passed through, or a forged one refused,
  R72), the pseudo directory's listing above (catches a share root's crossing missing from a
  listing, R13), and a listing by a caller who may list but not traverse, with and without
  `rdattr_error` asked (catches an entry encoded with empty attributes, R50); E4's T4.11 fixture,
  the share with its hash key fixed and its colliding pair, as RFC 21 §13's "§7.2 cookies *(1
  node)*" row has it (catches the chain cut on real data, or `maxcount` sized unlike `Fit`'s budget,
  R47); an entry's `filehandle` attribute equal to the handle `Lookup` gives for its name
  (catches the directory's handle written for every entry, R16); a pseudo `READDIR` leaving out a
  share whose client rules exclude the caller, and listing a quiesced one as the pseudo directory
  it is mounted on, its `filehandle`, `fsid` and `fileid` that directory's, with the caller and
  control case T5.1 states (catches a refused share listed, or a paused mount listed with its
  root's handle beside a pseudo directory's attributes); `READDIR` of a symbolic link's handle,
  `NFS4ERR_NOTDIR` at minor versions 0 and 1 (catches `NFS4ERR_SYMLINK`, which `READDIR`'s valid
  errors hold in neither RFC, R73). `BenchmarkReadDir` in `readdir_bench_test.go`, run by
  hand: a 10^4-entry directory on `memory.New` listed in pages with `owner`, `owner_group` and
  `mounted_on_fileid` asked, reporting ns per entry, allocations and the service calls per page,
  the measure D4's, D8's, D9's and D18's markers name as their trigger. No test double.
- **Rules:** rule 9: D8's `ponytail:`, D9's two markers and D18's `ponytail:`.

### T5.8 `READ`, `WRITE`, `COMMIT` and the not-supported rows

**Subtask T5.8 estimate: 3.5 man-days.**

- **Track:** C. **Depends on:** T5.1, T5.5, T4.2.
- **Covers:** R5, R36, R51, R52, R53, R54, R55, R56, R57, R58, R59, R60, R61, R62, R64, R73.
- **Deliverables:** `read.go` with its `Bound` hook (R52: the room, in which core counts every member's
  result head, lowered, when `Budgeted` is set, by what `protocol.State`'s `Grant` falls short of the
  record cap; `ok` false where the room cannot hold one byte, as RFC 20 §4.7's `Bound`
  says), its row wrapped as a clamping row (`wrapBound(row, true)`) and its data a `resources.Buf` segment through `Attach` (E4's T4.2); `write.go` with
  the stability mapping and the verifier passed through; `commit.go`, `Commit` on
  `vfs.Anonymous(h)`, drain role flush; both through T5.5's `stateid.go`; the error rows of
  `ErrLocked` and `ErrShareViolation` on I/O, `ErrIncomplete`, `ErrGrace` and a `READ`'s short read
  before `ErrUnavailable`, `ErrCorrupt`, `ErrLost` and `ErrIO`; `READ`'s and `WRITE`'s decode and
  encode in `unit/adapter-allocs`; the not-supported rows (D13), `LAYOUTRETURN`'s role a release;
  E4's D15 offset checks for `WRITE`, and for `SETATTR`'s `size` in T5.5's translation;
  `vfstest.Faults`' `Tear(op, n, err)`, a fault injection of kind 3 that lets the call reach the
  service, keeps the first n bytes of its answer and returns err, with its own test in
  `faults_test.go`; §11.6's golden file of every §11.5 row this epic adds, for NFSv4.0 and NFSv4.1.
  Consumed by T5.9, E9, E12's `READ_PLUS`, which reuses the hook, E8, whose `SEQUENCE` sets
  the budget, and every adapter's tests, through `Tear`.
- **Acceptance criteria:**
  - `READ` and `WRITE` under all zeros reach `Read` and `Write` on `vfs.Anonymous(h)`; under all
    ones `READ` does and `WRITE` is `NFS4ERR_BAD_STATEID`; under any other stateid both are
    `NFS4ERR_BAD_STATEID` with no call, `{other 0, seqid 1}`, `{other 0, seqid 7}` and
    `{other all ones, seqid 0}` among them.
  - The hook handed 1 MiB of room returns the count asked up to it; with `Grant` 512 KiB and `Budgeted` set,
    at most what fits in 512 KiB; with no room for one byte, `ok` false.
  - `DATA_SYNC` and `FILE_SYNC` are answered `FILE_SYNC`; `UNSTABLE4` `UNSTABLE4`.
  - A `COMMIT`'s reply carries the verifier `Commit` answered, byte for byte, and succeeds.
  - A `READ` torn after 100 bytes with `ErrUnavailable` answers those 100 bytes with `eof` false;
    torn after 0, `NFS4ERR_DELAY`.
  - `OPENATTR` under minor version 0 is `NFS4ERR_NOTSUPP`, `SET_SSV` under minor version 1
    `NFS4ERR_NOTSUPP`.
- **Tests:** on `nfsharness` against `memory.New`: each criterion above, the reply bytes compared
  (catch a stateid read as anonymous, R51, a stable write answered `DATA_SYNC`, R54, a `COMMIT`
  answered from anything but `Commit`, R55); the hook as a function of its room and state (catches
  a count past the room or a zero count, R52); `Write` answering `ErrDelay` of `DelayCommit` and of
  `DelayCapacity` through `vfstest.Faults`, `NFS4ERR_DELAY` (catches a success or a no-space,
  R56, R57); `Read` torn through `Tear` (R58); `ErrLocked` and `ErrShareViolation` on `Write`
  through `vfstest.Faults`, both `NFS4ERR_LOCKED` (catches `NFS4ERR_FILE_OPEN` or
  `NFS4ERR_SHARE_DENIED` leaking to I/O, R59); `WRITE` to a file the read-only marker holds,
  `NFS4ERR_ACCESS` (R36); the `READ` reply's data segment the very buffer `Read` filled (catches a
  copy, R53); each row's `Role` (R64); the error-row golden file read as a pure table (catches a row
  answered differently at one minor version, R5, R62); `READ`, `WRITE` and `COMMIT` of a symbolic
  link and of a FIFO made through the service, `NFS4ERR_INVAL` at minor version 0 and
  `NFS4ERR_SYMLINK` and `NFS4ERR_WRONG_TYPE` at 1, and of a directory `NFS4ERR_ISDIR` at both, by
  T5.5's `TypeError` rows (catches I/O keyed like `SETATTR`, or a 4.1 status sent to an NFSv4.0
  client, R73); `AllocsPerRun` at 0 (R60). The case of a
  `COMMIT` after a real loss needs a loss below the service, and is E16's "§9.1 loss verifier" row.
  The edges of a 64-bit offset, as E4's D15 sets them for NFSv3: a `WRITE` whose offset plus count
  passes `maxfilesize` and a `SETATTR` of `size` 2^63 answered `NFS4ERR_FBIG`, a `COMMIT` whose
  offset plus count wraps `NFS4ERR_INVAL`, a `READ` at 2^63 no data and `eof`, and a `READ` of
  `count` 0 answered no data, the one-byte floor applying to the clamp alone (catch an offset
  converted to a negative `int64`, and a zero count raised).
  No test double beyond `vfstest.Faults` and its `Tear`.
- **Rules:** rule 4: the allocation gates; rule 11: `Tear` exported for every adapter's tests.

### T5.9 Loopback rows: the namespace half of S4 and the RFC's rows

**Subtask T5.9 estimate: 2.5 man-days.**

- **Track:** C. **Depends on:** T5.1, T5.2, T5.4, T5.6, T5.7, T5.8, T3.2, T3.4, T7.1, and for its
  two R63 decode-order cases E1's T1.4, `core`'s check of a member's `Versions` before its decode
  (§9, point 10).
- **Covers:** R10, R28, R49, R63, R65, R66, R67, R68, R71.
- **Deliverables:** `ops/v4/loopback_test.go`, through `core` over loopback on `memory.New`, sent
  by E3's scripted client (T3.2: `nfsclient.Dial`, then `Do` under `nfsclient.AuthSys`, each
  `COMPOUND`'s arguments encoded and its `Reply.Body` decoded by `ops/v4`'s generated structs), with
  `core`'s refusals in NFSv4's tables from E3's T3.4, and an `AUTH_SYS` caller admitted by E7's
  T7.1: S4's namespace half over NFSv4.0, `PUTROOTFH`, `LOOKUP` of
  a share's path, `GETATTR`, and `LOOKUPP` back to the pseudo directory; RFC 21 §13's rows of §3's
  last table; R28's own check; each NFSv4.1 code this epic adds a row for, sent under NFSv4.0,
  answered `NFS4ERR_OP_ILLEGAL`, with well-formed NFSv4.1 arguments and, for `SECINFO_NO_NAME`
  (code 52), the one with arguments of its own, again with no argument bytes and a `GETATTR` after
  it. That case shows the version's refusal only: the style takes the `GETATTR`'s code, so it
  answers alike whichever of decode and version check comes first. The decode-order cases came
  with E1's T1.4 (§9, point 10): `SECINFO_NO_NAME` as the last member with no argument bytes, which
  a member decoded before its `Versions` is checked answers `NFS4ERR_BADXDR`, and
  `SECINFO_NO_NAME` with no argument bytes followed by a `GETATTR` of a three-word bitmap, which
  a walk that decodes every member before it checks any member's `Versions`, `core`'s before
  T1.4, answers `GARBAGE_ARGS` (the bitmap's length is read as `ACCESS`'s code, and the bytes left
  are trailing). Consumed by S4; E16 reruns none of them on the composed node, since
  no row asks for it (E16's §9, point 2).
- **Acceptance criteria:**
  - "§2.3 a compound's reply under the record cap"'s NFSv4.0 steps pass on a file of 2 MiB and one
    of 4 KiB, created through the service on `memory.New` before the test, since NFSv4 creates a
    regular file only through E9's `OPEN`, then written by `WRITE` under the all-zeros stateid, `adapter_reads_shortened_total` rising by
    one per short `READ`.
  - "§8 attributes"' single-node steps pass on a `posix` and a `windows` share.
  - On the 4 KiB file, `PUTFH, READ(1 MiB), GETATTR(type, size)` answers the `READ` short, the
    file's 4 KiB with `eof`, and the `GETATTR` whole, and `PUTFH, GETATTR` asking every attribute
    served is not refused (R71). On the 2 MiB file that reply fits whole; §2.3's steps shorten the
    `READ` there.
  - `PUTROOTFH, SECINFO_NO_NAME` over NFSv4.0, with no argument bytes and a `GETATTR` after it,
    answers `NFS4ERR_OP_ILLEGAL` with `OP_ILLEGAL` as the result's operation (R63); as the last
    member, and before a `GETATTR` of a three-word bitmap, it does so too, since E1's T1.4 checks
    a member's `Versions` before its decode.
  - "App. B directory link count *(1 node)*"'s NFSv4 steps pass, the file in it made by `CREATE`
    of a symlink, since a regular file needs E9's `OPEN`, the share's root reporting 2 plus its
    subdirectories.
  - R28: a write through an open made through the service as SMB, with its times suspended (the
    service's time mask carries the modify and access times only), moves `time_metadata` in an
    NFSv4 `GETATTR`.
  - "§9.2 change info": 64 parallel `CREATE`s in one directory each answer `atomic` false.
- **Tests:** the loopback cases above, in a test that starts with `adaptertest.CheckLeaks`, each
  failing on its assertion when the rule it guards is broken: a `READDIR` clamped like a `READ`
  (R49), a REQUIRED attribute dropped (R66), a count that moves on a symlink's create (R67), a
  ctime from `Modify` (R28), `atomic` true (R68), an NFSv4.1 code served under NFSv4.0 or decoded
  before its version is checked (R63), `GETATTR`'s `Bound` hook removed (R71),
  `LOOKUPP` from a share's root answering the root (R10). No test double: the scripted client
  speaks the wire and `memory.New` is the service.
- **Rules:** rule 5: every assertion on the bytes the scripted client decodes.

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 NFS test foundations in CI"]):::sync
  E4(["E4: T4.2 READ segment, T4.4 translate and server time, T4.6 linked lists, T4.8 access masks, T4.11 Fit"]):::sync
  E3(["E3: T3.2 scripted client, T3.4 core's refusals"]):::sync
  E7(["E7: T7.1 Claimed callers, T7.2 owner schemes"]):::sync
  CV(["E1: T1.4 core checks a member's Versions before its decode (§9, point 10)"]):::sync
  S2 --> T5_1["T5.1 File-handle operations, pseudo walk, SECINFO"]
  S2 --> T5_2["T5.2 The service's half, SECINFO_NO_NAME"]
  T5_1 -- "SECINFO_NO_NAME's row" --> T5_2
  S2 --> T5_3["T5.3 fattr4 in the generator"]
  T5_2 & T5_3 --> T5_4["T5.4 GETATTR and Appendix B"]
  E7 -. "T7.1, T7.2: owner rows" .-> T5_4
  T5_4 --> T5_5["T5.5 SETATTR, VERIFY, NVERIFY, ACCESS"]
  T5_1 -. "LOOKUP's TypeError case" .-> T5_5
  E4 -- "T4.4, T4.8" --> T5_5
  E7 -. "T7.2: owner rows" .-> T5_5
  T5_5 --> T5_6["T5.6 Name operations, change_info4"]
  T5_4 --> T5_7["T5.7 READDIR"]
  E4 -- "T4.4, T4.6, T4.11" --> T5_7
  T5_1 & T5_5 --> T5_8["T5.8 READ, WRITE, COMMIT, not-supported rows"]
  E4 -- "T4.2" --> T5_8
  T5_1 --> C1(["after T5.1: E9 can set the current filehandle"]):::sync
  T5_5 --> C2(["after T5.5: E6 can add ACL attributes"]):::sync
  T5_1 & T5_2 & T5_4 & T5_6 & T5_7 & T5_8 --> T5_9["T5.9 Loopback rows"]
  E3 -- "T3.2, T3.4" --> T5_9
  E7 -- "T7.1" --> T5_9
  CV -. "R63 decode-order cases" .-> T5_9
  T5_9 --> S4(["S4 namespace half"]):::sync
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

T5.1 goes first, the blocker of E9 and S4. T5.2's service change can start beside it;
`SECINFO_NO_NAME`'s row waits for T5.1's `secinfo.go`. T5.3's generator work then opens the attribute path, T5.4 to T5.6, which E6
waits on; T5.7 and T5.8 close the operations, and T5.9 runs them over loopback. The pieces taken
from E4 land on track B before this track reaches them, by the plan's order: T4.2 and T4.4 early,
T4.6 before `READDIR`, T4.8 and T4.11 (S2 + 22.75 and 31.75) by the time T5.5 and T5.7 start
(22.75 and 32). §9, point 3 says who writes them if track B slips. Checkpoints: after T5.1, E9's
`OPEN` can be written against the current filehandle; after T5.5, E6 can add its attributes to the
struct and the translation, and E9 can extend `stateid.go`; after T5.9, S4's namespace half holds.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T5.1 | 3 | — | the walk into a share, the blocker of E9 and S4 |
| 2 | T5.2 | 3.25 | PR 1, the RFC pull request of §9, point 7 | the service change, reviewed by the service's owners apart from the adapter, with the one row that waits on it, `SECINFO_NO_NAME` |
| 3 | T5.3, T5.4 | 6.5 | PR 2 | `fattr4` and its first consumer, `GETATTR`, with the allocation gate and the attribute table's golden file |
| 4 | T5.5, T5.6 | 5.75 | PR 3, E4's T4.4, and E4's T4.8 unless T5.5 writes the table first (§9, point 3) | the attribute translation, the stateid function, and the operations that set attributes and names |
| 5 | T5.7, T5.8, T5.9 | 8.75 | PR 1, PR 4, E4's T4.2 and T4.6, E4's T4.11 unless T5.7 writes `Fit` and the fixture first (§9, point 3), E3's T3.2 and T3.4, E7's T7.1, and for T5.9's R63 decode-order cases E1's T1.4 (§9, point 10) | listings and I/O, then every row over loopback |

A suggestion only: one pull request per subtask works as well. T5.2's service change can be
reviewed while PR 1 is open; PR 2 merges after it, for `SECINFO_NO_NAME`'s row.

## 9. Open points

1. **Settled: the service's half (E5's D12, T5.2).** E5's D12 is this document's, not the plan's
   D12. RFC 17 §4.9 and §5.10 have the service report a share root's mount crossing and answer
   NFSv4's `LOOKUPP` there, and RFC 21 §7.3 has `fs_charset_cap` follow the name rule, but
   `feat/storage-v2`'s service does neither and has no field for them. Decided (Lucian, 30 Nov
   2026): option (a), E5's D12: `FilesystemInfo.MountedOn` answered by `StatFS`,
   `Capabilities.UTF8Only`, a pseudo directory's capabilities, `LOOKUPP` and `SecInfo`'s two
   styles, built in T5.2, with RFC 17 §3.0 naming the fields and RFC 17 §4.9 and RFC 20 §4.10
   amended from "in the `File`" to `StatFS`, since `vfs.File` is the stored record, in point 7's
   pull request. It is closest to what RFC 17 §4.9 already said, costs a call only when the
   attribute is asked, and Linux's `ls -i` in a pseudo directory then shows the junction's number
   (from memory, knfsd reports `mounted_on_fileid` at its export roots). Not taken: (b) the
   pseudo-filesystem's own accessor, such as `MountedOn(ctx, c, h) (uint64, error)` on `Shares`,
   one more method every implementation of `vfs.Service` and its conformance suite would carry;
   (c) an RFC 21 §7.4 amendment reporting `mounted_on_fileid` equal to `fileid` everywhere and
   `LOOKUPP` at a share's root answering the root, as NFSv3's `..` does, which would have dropped
   R10's and R13's rows and about 1 man-day from T5.2. The node above a share's root is never
   another share's mount (RFC 16 §2.3.1), so D12 has no crossing into an enclosing share, and
   T5.2's figure prices none.
2. **Settled: `ErrInvalid` for `CREATE` and `RENAME` (E5's D14).** RFC 21 §11.5 answered a name
   `NFS4ERR_BADNAME`, but the service's one `ErrInvalid` cannot say whether a `CREATE`'s or a
   `RENAME`'s refusal was its name. Decided (Lucian, 30 Nov 2026): option (a), E5's D14,
   `NFS4ERR_INVAL` for both, which §7.3 allows, with RFC 21 §11.5's `ErrInvalid` row amended to say
   so in point 7's pull request; Linux turns both statuses into `EINVAL` (from memory), and no
   client is known to treat them apart. Not taken: (b) RFC 17 splitting `ErrInvalid` by cause, an
   `*InvalidError` naming the name, which T5.6 would map, about 0.5 man-days more and a change to
   the service's error set.
3. **What this epic takes from E3, E4 and E7, settled with their documents.**
   - E4: `Attach` and the `READ` reply segment (T4.2, consumed by T5.8); the `translate` package,
     its server-time choice and the `ShareID` fold (T4.4, consumed by T5.5 and T5.7); the
     `xdr:"list,max=N"` kind (T4.6, E4's D1, consumed by T5.7), which this epic no longer builds,
     its 1 man-day gone from the figure; the access-mask table (T4.8, E4's D8, consumed by T5.5);
     `translate.Fit` and the colliding-name fixture (T4.11, E4's D7, consumed by T5.7). T5.5's and
     T5.7's figures hold only their use of the table and of `Fit`; this epic's earlier draft
     priced a version of its own at 0.25 man-days each, which E4's fuller pieces replace. T4.8 and
     T4.11 land by the time T5.5 and T5.7 start (§7): if track B slips and T5.5 or T5.7 starts
     before its piece has landed, that subtask writes the piece in `translate` as E4's D8 or D7
     specifies, and the piece's own cost, about 0.5 or 0.75 man-days, moves from E4's figure to this
     one; §8's After column names the same choice.
   - E3: `nfsclient.Dial`, `Do`, `AuthSys` and the reply's `Body` (T3.2), and `core`'s refusals in
     NFSv4's tables (T3.4), for T5.9.
   - E7: a `Claimed` caller resolved (T7.1), without which `memory.New` refuses an `AUTH_SYS` call
     `ErrAccess`, for T5.4's `owner` on an `AUTH_SYS` call and all of T5.9; and `SchemeOwner` and
     `SchemeOwnerGroup` (T7.2), for T5.4's and T5.5's `name@domain` rows. Track B
     takes T7.1 first and this track takes T7.2 before T5.4 (the plan's D12). Until they land, the
     rows that need them wait and the rest of each subtask does not.
   - `Spell` answers `ErrUnknownPrincipal` for a principal with no owner spelling (E7's R32), which
     D4 writes `65534`.
4. **`ErrUnavailable` off a read stays the fault.** RFC 21 §11.5 maps `ErrUnavailable` only on a
   read, but E7's lookup and mint caps and its store errors answer it on any operation, and with no
   row it is `NFS4ERR_SERVERFAULT`. RFC 18 §4.1 requires a lookup error other than "not found" to
   reach the client as a server failure, so no row is added, as E4's §9, point 3 now recommends;
   `NFS4ERR_DELAY` would need an RFC 18 §4.1 amendment as well.
5. **Where the plan and the RFC's rows disagree, edited in the plan with this document.** The plan names RFC 21 §13's "§8.1 ctime" in this epic's done-when, but the row asserts
   an NFSv3 `GETATTR` after an SMB client's write, so it is E16's (T16.6), as E4's §1.2 also has it; this
   epic keeps the NFSv4 check as R28's. The plan gives delete pending and the read-only marker to
   E9, and §9.1 to E4, but this epic's operations meet `ErrDeletePending` and the read-only marker's
   `ErrAccess`, and serve NFSv4's `WRITE` and `COMMIT`, so their rows and stability mapping are here
   (R36, R42, R54 to R58) and E9 keeps the `OPEN` halves and the "§11.3 read-only marker" row. The
   plan's cookie-verifier decision reads the directory's `GetAttr` only when no entry carries a
   `File`; D9 reads it on every page, since a pseudo directory's entries carry other shares'. The
   plan's layout (§4.1) gives the linked lists to this epic; they are E4's T4.6 (point 3). The plan
   also gives every special stateid to E9; this epic serves the two that name no open (R51, D3),
   and E9's T9.3 extends the function. The plan's E5 and E9 sections, its D16 and §4.3 cookie
   verifier entries, its §7 row for §11.3 and E16's "done when" are edited to match. The plan's
   estimate line stays the figure this document is compared with.
6. **`SECINFO`'s current filehandle over NFSv4.0, settled.** RFC 7530 §16.31: "On success, the
   current filehandle retains its value", so over NFSv4.0 `SECINFO` keeps it, and over NFSv4.1 and
   NFSv4.2 it consumes it (D11); T5.1's test asserts both.
7. **Settled: which pull request carries which RFC amendment.** One RFC pull request against
   `develop`, merged before T5.2 starts, as E4's §9, point 10 recommends, carries this epic's texts,
   each written as the RFC's own normative text: RFC 17 §3.0's `FilesystemInfo.MountedOn` and
   `Capabilities.UTF8Only` (point 1; point 11's `SeesPseudoFS` is #5735's and #5736's); RFC 17
   §4.9's and RFC 20 §4.10's sentences naming `StatFS`, with RFC 21 §7.4's and Appendix B's
   `mounted_on_fileid` and `fs_charset_cap` to match and a snapshot's `MountedOn` defined (R13,
   R26), and Appendix D's `StatFS` and `Quota` for `GETATTR` and `READDIR`; RFC 17 §5.10's `..` at a share's
   root and at the pseudo-root, the node above a share's root never another share's mount (D12,
   R10); RFC 21 §11.5's `ErrInvalid` row (D14, point 2); RFC 21 §10's ruling on `NFS4ERR_WRONGSEC`,
   which §11.5's `ErrWrongSecurity` row cites (D23, point 8); RFC 17 §4.3's `TypeError` and RFC 21
   §11.5's `NFS4ERR_SYMLINK` and `NFS4ERR_WRONG_TYPE` rows (R73, point 9); RFC 21 §5.2's special
   stateids, matched by `other` and `seqid`, all ones anonymous for a `SETATTR` not setting `size`,
   with RFC 17 §3.4's row to match (R51, D3); RFC 21 §7.2's `NFS4ERR_BAD_COOKIE` (R72); and RFC 20
   §4.7's check of a member's `Versions` before its decode (point 10, E1's T1.4). E4's texts (its own §9, point 10) are
   its owner's to write: whichever of the two lands second adds its own beside the other's.
   The other epics' amendments
   touch other fields and rows: E4's RFC 17 §3.0 fields (`CreateArgs`, `ShareInfo`, `DirEntry`) and
   RFC 7 additions (`entity.Attrs`' server time, the entry row's number) and RFC 21 §11.5 and Appendix D texts, E6's ACL
   amendment (`GetACL`, `AttrChange`, `CreateArgs`), E7's RFC 18 schemes; none edits the
   `FilesystemInfo` or `Capabilities` lines this epic's does. E4's D10 and D17 here share one future
   field, a capacity on `FilesystemInfo`, which neither proposes now.
8. **Settled: `NFS4ERR_WRONGSEC` outside the operations RFC 8881 allows it on (D23).** R62 maps
   `ErrWrongSecurity` to `NFS4ERR_WRONGSEC`, and since `PUTFH` makes no call (RFC 20 §4.10) it
   surfaces on whatever operation follows, `GETATTR` or `READ` among them. RFC 8881
   §2.6.3.1.1.7 (read) has the put-filehandle operation answer a mismatch itself and forbids
   `NFS4ERR_WRONGSEC` on any operation but those, `LOOKUP`, `LOOKUPP` and `OPEN` by name (`LINK` and
   `RENAME` may, §2.6.3.1.2), and §2.6.3.1.1.5 from `SECINFO` and `SECINFO_NO_NAME`; RFC 21 was
   silent. `SECINFO`'s two styles are
   admitted without the minimums (T5.2), so they never meet it. Linux, checked in
   `fs/nfs/nfs4proc.c` at v6.12 (read): only `LOOKUP` and the root lookup renegotiate on
   `NFS4ERR_WRONGSEC` (`nfs4_proc_lookup_common` calls `nfs4_negotiate_security`); on any other
   operation `nfs4_map_errors` turns it into `EPERM` for the application. Decided (Lucian, 30 Nov
   2026): option (a), not the (c) this point recommended. `ErrWrongSecurity` stays
   `NFS4ERR_WRONGSEC` on whatever operation meets it; RFC 21 §10 rules that the departure from RFC
   8881 §2.6.3.1 follows from RFC 20 §4.10, §11.5's row cites the ruling, and the code carries a
   `decision:` marker at the row (D23). A client walking in by `LOOKUP` is refused at the `LOOKUP`
   into the share and renegotiates; only one presenting a handle it already holds meets the status
   on another operation, and reads `EPERM`. RFC 21 §13's `HostCall` row already expects
   `NFS4ERR_WRONGSEC` on a `LOCK`, which is not among RFC 8881's operations. Not taken: (b),
   **contrary to RFC 20 §4.10's "no gate at the point of entry", so never offered**: a flavour
   check at the put-filehandle operations, as RFC 8881 §2.6.3.1.1.7 has it, which would admit a
   handle at `PUTFH` where RFC 20 §4.10 has every later service call admit it; (c) `ErrWrongSecurity` answered
   `NFS4ERR_ACCESS` off the operations RFC 8881 allows `NFS4ERR_WRONGSEC` on, which keeps to RFC
   8881 and gives the application `EACCES` where (a) gives `EPERM`. (c) is not taken because it
   needs a row the members' table keys by operation and its own §11.5 text for no gain in what the
   application can do, it would turn §13's `LOCK` row into `NFS4ERR_ACCESS`, and the status would
   blame the file's permissions rather than the flavour, the diagnostic RFC 21 §10 keeps for NFSv3
   with `AUTH_TOOWEAK`. No change to any figure: R62's row already answered `NFS4ERR_WRONGSEC`.
9. **Settled: wrong-type statuses (R73).** RFC 21 §11.5 had no row for `NFS4ERR_SYMLINK` (a
   `LOOKUP` from a symlink, I/O on one) or `NFS4ERR_WRONG_TYPE` (I/O on a file that is not regular,
   NFSv4.1 on), and the service answers such a case `ErrNotDir`, `ErrIsDir` or `ErrInvalid`, which
   names no type, so the adapter could not tell a symlink without a branch on the file's type (rule
   13). Decided (Lucian, 30 Nov 2026): as this point recommended, an RFC 17 cause on those errors
   naming a symlink, RFC 17 §4.3's `TypeError{Err, Symlink}`, which the service returns whenever it
   refuses a call for the type of a file one of its handles names, at every such site (T5.2), and
   RFC 21 §11.5 rows mapping it, keyed by operation and minor version as RFC 8881 §15.2 and RFC 7530
   §13.2 list each operation's valid errors (R73), in point 7's pull request. The rows land in T5.5
   with their first cases, a `SETATTR` of `size` and a `LOOKUP`, after T5.2's service change;
   T5.6, T5.7 and T5.8 add their operations' cases, and the rows of operations outside this epic
   land with E9 and E12 (§1.2). Figures: T5.2 gains 1 man-day for `TypeError` at every site, with
   the store's not-a-directory refusal told from an entry's, net of the 0.25 man-days the
   nested-share case no longer takes (point 1), and T5.5's rows add 0.25 man-days.
10. **Settled: `core` decodes a member before checking its `Versions`.**
    `core`'s `members()` decodes every member with `op.Decode(rest, v)` before any runs
    (`internal/adapter/core/compound.go`), and `check()`, which answers `ErrVersion`, runs later,
    per member, at run time. E1's D6 has a code of a later minor version reach its row and be
    refused there by `Versions`, but a row with arguments of its own, `SECINFO_NO_NAME` here, is
    decoded first: under NFSv4.0 with too few bytes for its style, `Decode`
    fails and the member is answered `NFS4ERR_BADXDR`, not R63's `NFS4ERR_OP_ILLEGAL`. D13's
    not-supported rows are safe, since their argument type takes the rest of the compound.
    Decided (Lucian, 30 Nov 2026): as this point recommended, `members()` checks `op.Versions`
    against `v` before `Decode`, and treats a mismatch as E1's D5 treats `ILLEGAL`, the member
    taking the rest of the compound, refused with `core`'s version error, which the protocol's
    members' table answers (NFSv4's row: `NFS4ERR_OP_ILLEGAL`), so `core` names no NFS status;
    RFC 20 §4.7 says so in point 7's pull request. E1
    owns it, by an amendment to its D6, whose statement the change makes true, priced there as
    T1.4 (0.25 man-days, after E8's T8.3, whose `EXCHANGE_ID` its loopback case sends), outside
    this epic's figure; the alternative was RFC 20's plan, which owns
    `core`. T5.9's two decode-order cases came with T1.4: `SECINFO_NO_NAME` as the last member
    with no argument bytes (`NFS4ERR_BADXDR` before it) and followed by a `GETATTR` of a
    three-word bitmap (`GARBAGE_ARGS` before it); its other R63 cases did not wait for it.
11. **Settled: what `LOOKUPP` at a share's root reads.** RFC 17 §3.0 has no rule of the service
    read `Call.Protocol` (#5726), while §5.10's `Lookup` answered `..` at a share's root by
    protocol. Decided (Marco): neither a separate `Call` field nor dropping the walk up, but one
    more bit of the `Caps` set, `SeesPseudoFS`, set in `NFSv4Caps` only, read in one named place
    and tested per profile like the other bits; #5735 and #5736 add it to RFC 17 §3.0 and §5.10,
    #5734 to the code. The call answers the pseudo directory above a share's root, and
    `ErrNotFound` at the pseudo-root; T5.2 waits for those changes, at no change to its figure.