# Epic 12: SMB adapter v2 security descriptors and quotas

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md)
[§11](../docs/internals/rfcs/rfc-22-smb.md#11.%20Security%20descriptors),
the principals by SID of [§16.3](../docs/internals/rfcs/rfc-22-smb.md#16.3%20Namespace),
the `SecD` row of Appendix D, the security, quota and `FsControl` rows of Appendix E, and the
`QUERY_INFO` and `SET_INFO` rows of Appendix G.
[RFC 19](../docs/internals/rfcs/rfc-19-authorization.md) §2, §3.4, §3.5, §4.4,
[§5.1](../docs/internals/rfcs/rfc-19-authorization.md#5.1%20One%20translation%2C%20two%20spellings),
[§5.2](../docs/internals/rfcs/rfc-19-authorization.md#5.2%20Principals%20on%20the%20wire) and §8,
[RFC 18 §4.4](../docs/internals/rfcs/rfc-18-identity.md#4.4%20SIDs),
[RFC 7 §2.6](../docs/internals/rfcs/rfc-7-namespace-metadata.md#2.6%20ACL%2C%20and%20how%20it%20agrees%20with%20the%20mode),
§7.4 and §11.1, and
[RFC 17 §4.6](../docs/internals/rfcs/rfc-17-vfs.md) for a call through an open.
The epic is [E12 of the SMB plan](rfc-22-smb-plan.md#epic-12---security-descriptors-and-quotas).

**Track:** B.

**Epic 12 estimate: 7 subtasks, 20.5 man-days.**

The SMB plan's outline has T12.4 as one subtask; it is split in three here. T12.4a is service and
store work that outline did not count: on `develop` a security query and a
security set through an open are decided against the file and not by the open's grant, a query
answers no owner or group, and the store does not fold the owner and group entries. T12.4b is the
two rows and T12.4c the descriptor of a `CREATE`.

**Depends on:** synchronisation point S2 (E2 except T2.4 and T2.5). Each other dependency holds one
part: E7's `CREATE` row (T7.5) for T12.4b's opens and for T12.4c, E8's `QUERY_INFO` and `SET_INFO`
rows (T8.3b, T8.4b) for T12.4b and T12.5, and S6a for the rows where a `Spell` or a `Find`
succeeds.

**Blocks:** E16.

---

## 1. Goal

A Windows client reads and changes a file's owner, group, access list and audit list as a security
descriptor, and the file keeps the one ACL that NFSv4 also reads.

At the end of the epic:

- A security query returns the parts it asked for and no other, and a security set changes the parts
  it named and no other, in one service call.
- Writing back what was read leaves every caller the same rights, within the limits R15 names, though
  the stored owner and group entries may differ.
- What the model cannot store is refused whole, with the status RFC 22 §11 gives it.
- A handle opened with a right keeps it for security queries and sets after the ACL changes.
- A client reads a principal's quota by its SID, and no client sets one over SMB.

### 1.1 In scope

- The descriptor codec: the self-relative form, SIDs, ACLs and every entry kind.
- `translate`'s `DescriptorFromACL` and `ACLFromDescriptor`, and the two methods of its `SIDNames`.
- The well-known SIDs of §16.3 and the deleted principal.
- In the service and the store: `GetACL` by `Target`, `ACLView`, security sets decided by the open's
  grant, the owner and group fold, and why a system-security right was refused.
- The security information of `QUERY_INFO` and `SET_INFO`, and `SecD` on `CREATE`.
- The quota information of `QUERY_INFO`, its refusal in `SET_INFO`, and `FileFsControlInformation`.
- The §18 rows of §11 on `memory.New`.

### 1.2 Out of scope

- The other information classes, and the rows themselves: E8.
- The decoding of the create contexts, `SecD`'s bytes included, and backup intent on `CREATE`: E7.
- Names by SID and the principal records behind `Spell` and `Find`: the RFC 18 plan.
- NFSv4's spelling of the same ACL: the RFC 21 plan. T12.4a changes only its `GetACL` call.
- Setting a quota: the API's. The quota's enforcement: the service's.
- Claims, central access policies, resource attributes and mandatory labels: not supported (§11).
- The same rows over real clients, and the NFSv4 half of the cross-protocol rows: E16.

### 1.3 Names used here

- **E1:** the service's interface and state types.
- **E2:** the SMB test foundations; its T2.1 is `smbharness` and its T2.2 the Samba captures.
- **E3:** the error table and the dispatch of a request.
- **E7:** opens and the data path.
- **E8:** file information, directories and names.
- **E12:** this epic.
- **E16:** the suites, the end-to-end rows and the benchmarks.
- **S2:** the SMB test foundations run in CI.
- **S6a:** `SignIn`, `Spell` and `Find` succeed for a local user, on `memory.New` first and on the
  composed node later.
- **S15**, **S28:** RFC 22 §17's invariants on the audit list and on requests through a handle, and
  not synchronisation points.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
|------|----------|-----|
| rule 1, Independent unit tests, under `-race` | all | The codec and the translation on vectors and a fake `SIDNames`; the store calls in the store conformance suite; the rows on `memory.New` through `smbharness`. |
| rule 2, Fuzz tests where relevant | T12.1, T12.2, T12.5 | Fuzz targets for the descriptor, for `ACLFromDescriptor` and for the quota query's SID list. T12.4b and T12.4c decode with T12.1's codec. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T12.2, T12.4b, T12.4c | The translation returns the refusal's reason and the counts of `Normalised`. No SID, name or path reaches a label, span or log line. §9's O6 names the series with no recorder yet. |
| rule 4, Leaks, allocations and profiles | T12.1, T12.4b, T12.4c, T12.5 | Every pipeline test ends with `adaptertest.CheckLeaks`. The codec's encode is registered with one allocation, the reply's bytes. |
| rule 5, Known failures shrink | T12.4b, T12.4c, T12.5 | A suite test that turns green leaves its `known.yaml` in the same change. |
| rule 6, v2 ignores v1 | all | Behaviour comes from RFC 22, RFC 19, MS-DTYP, MS-SMB2 and MS-FSCC. |
| rule 7, Real dependencies for properties of those dependencies | T12.1, T12.4a | Bytes checked against Samba captures. The store calls run on every metadata store the conformance suite runs on. |
| rule 8, Translate, never decide | all | The adapter states the parts and the open. The chokepoint decides who may read or change each. |
| rule 9, Code comment conventions | all | Every `decision:` marker of §4 sits at its code site. |
| rule 10, A test must be able to fail | all | Every test in §6 names the bug it catches. |
| rule 11, A symbol is exported only if an interface uses it | all | `translate` exports what `smb/ops` calls and nothing of the descriptor's inner forms. |
| rule 12, Each subtask creates only what it declares | all | `NullDACL`, the two SID methods and each class land with their first caller or test. |
| rule 13, Nothing deferred is lost | T12.2, T12.4a, T12.5 | §9 names what waits and its owner. |

## 3. Requirements and invariants

Sources are RFC 22 sections unless they name another document.

### 3.1 The descriptor and its translation

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A descriptor is read and written in the self-relative form. An offset or a size that leaves the buffer, a SID of revision other than 1 or of more than 15 sub-authorities, and an unknown descriptor or ACL revision are refused as `STATUS_INVALID_SECURITY_DESCR`, with no panic and no read past the end. | invariant | §11, §16 | T12.1 |
| R2 | Each entry flag is mapped by name between its Windows bit and the model's: object inherit, container inherit, no propagate, inherit only, inherited, successful access, failed access. | MUST | §11, RFC 19 §5.1 | T12.2 |
| R3 | Generic rights in an entry become the file rights §6.1 gives them before the entry is stored. A generic bit left after that is refused. | MUST | §11, §6.1 | T12.2 |
| R4 | A mask bit outside the fourteen entry rights, and an unknown entry flag, are cleared and counted. | MUST | RFC 19 §2.4, §2.5 | T12.2 |
| R5 | The order of the entries is kept: none is reordered, merged or deduplicated, but for R7's pair. | MUST NOT | §11, RFC 19 §2.7 | T12.2 |
| R6 | On a read an effective `OWNER@` or `GROUP@` entry is the owner's or the group's SID, an inherit-only one is `CREATOR OWNER` or `CREATOR GROUP`, and one that is both is two adjacent entries. Where no caller can match that owner or group, the effective entry is the null SID. | invariant | §11 | T12.2 |
| R7 | On a write the translation leaves out entries naming the null SID, and the set names `ACLFoldOwner`: the store then folds, in the set's transaction, against the owner and group the file has after the set. A pair alike in kind, mask and every flag but the inherit flags becomes one entry. Next, an allow entry with no inheritance flag that names that owner's SID becomes `OWNER@`, and likewise the group. Where one principal is both, such allows are taken in order: `OWNER@` while the list holds no effective `OWNER@` allow, then `GROUP@` while it holds none of those, then `OWNER@`. An owner or group no caller can match is never taken for `OWNER@` or `GROUP@`. A deny entry, and every other one, stays named. | invariant | §11, RFC 7 §2.6 | T12.2, T12.4a |
| R8 | The control bits carry protected, auto-inherited and defaulted for each list, both ways. | invariant | §11 | T12.2 |
| R9 | A null DACL is stored as one allow entry giving `EVERYONE@` every right, and counted. An empty DACL is stored empty, and a SACL present with no SACL is the empty audit list. A query answers every list it was asked for with its present bit set. | invariant | §11 | T12.2 |
| R10 | In a part the set names, an object or callback entry, a label, resource attribute or scoped policy entry, an unknown kind, an audit entry in the DACL, or an allow or deny entry in the SACL refuses the whole descriptor. So does a list the security information names whose present bit is clear. | MUST | §11, RFC 19 §2.8 | T12.2 |
| R11 | A list the set names that is over 128 entries, counted as the descriptor spells them and without those naming the null SID, or over 64 KiB, is refused whole, before any SID of it is looked up. | MUST | §11, RFC 19 §2.8 | T12.2 |
| R12 | In a list the set names, an entry, of any kind, naming a well-known principal with no row in RFC 18 §2.1's table is refused. One naming a principal of the table is stored, a deny for `SYSTEM` included. | MUST | §11, RFC 19 §2.8 | T12.2 |
| R13 | In a list the set names, an entry whose SID no principal holds refuses the set. An error of the lookup itself is passed on as it is and never read as an unknown principal. No SID of a part the set does not name is looked up. | MUST | §11, RFC 19 §2.8 | T12.2 |
| R14 | No entry is left out of a set, except one naming the null SID, which is left out and counted. | MUST NOT | RFC 19 §2.8, §5.2 | T12.2, T12.3 |
| R15 | Reading both lists of an ACL as a descriptor and writing them back leaves every caller the same rights on the file, the same accesses audited, and the files later created below it deciding the same, until the owner, group, mode or ACL next changes, within §11's four limits. The stored entries and `Mode` may differ. | MUST | §11, RFC 19 §5.1, Z8 | T12.4b |
| R16 | The translation is a set of stateless functions that import the standard library and `pkg/vfs` alone, do no lookup of their own and decide nothing about access. | MUST | RFC 19 §5.1, RFC 20 §2.3 | T12.1, T12.2 |

### 3.2 Principals by SID

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R17 | Each well-known principal has the SID of §16.3's table, root's `S-1-22-1-0` and its group's `S-1-22-2-0` included, and each maps back to the same principal. | invariant | §16.3 | T12.3 |
| R18 | Every principal an entry can name is spelled by a SID, and none is left out of a read. | MUST | RFC 19 §5.2 | T12.3 |
| R19 | A deleted principal, or a bare number, is shown as `S-1-0-0`. | invariant | RFC 19 §5.2, RFC 18 §4.4 | T12.3 |
| R20 | A SID is spelled and found through the service's `Spell` and `Find`, for the caller of the request, but for a quota query's lookups, which carry no identity (T12.5). | invariant | §16.3, Appendix E.1, RFC 19 §5.1 | T12.3, T12.5 |

### 3.3 Queries and sets

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R21 | A query returns only the parts its security information names. A label, attribute or scope part is never returned and does not fail the query: a query naming only those still asks read the ACL and answers a descriptor holding no part. A query naming no part asks no right, makes no `GetACL` and answers the same. A bit that names no part of any descriptor is ignored, on a query as on a set. | invariant | §11 | T12.4b |
| R22 | A set changes only the parts it names, all in one transaction with the mode the list implies. A set naming no part asks no right, changes nothing and succeeds, unless its bytes are no whole descriptor, which is refused first. | invariant | §11, RFC 7 §2.6 | T12.4a, T12.4b |
| R23 | The owner, group and DACL are read with the right to read the ACL: a query for the owner or the group alone names the access list in its `GetACL`, and leaves the list out of the answer. The owner is set with the right to change the owner, the group by the file's owner or with that right, and the DACL with the right to write the ACL. | invariant | §11 | T12.4a, T12.4b |
| R24 | The SACL is read or set only through the system-security right, which only an administrator holds, or a caller through an open that was granted it. A set also needs write the ACL in the call's ceiling. A query or a set of the SACL through a handle without the right is `STATUS_ACCESS_DENIED`, and the rest of the descriptor is not returned without a word about the SACL. A `CREATE` refused the right, one asking `ACCESS_SYSTEM_SECURITY` or carrying a `SecD` with a SACL from a caller who is no administrator, is `STATUS_PRIVILEGE_NOT_HELD`. | MUST | §11, RFC 19 §3.5, MS-SMB2 3.3.5.21.3, MS-FSA 2.1.5.14 and 2.1.5.17 | T12.4a, T12.4b, T12.4c |
| R25 | A request through a handle is decided by the grant of that handle's open, after the ACL changed too. | invariant | §11, §17, RFC 17 §4.6 | T12.4a, T12.4b |
| R26 | The adapter leaves `PrivilegeOnEveryCall` unset, so privilege counts only through an open made with backup intent. | invariant | §11, RFC 19 §3.5 | T12.4b |
| R27 | In a set naming the owner or the group, an owner SID no principal holds is `STATUS_INVALID_OWNER`, and such a group SID `STATUS_INVALID_PRIMARY_GROUP`. An owner or group the security information names and the descriptor does not carry is refused the same way. | invariant | §11 | T12.2, T12.4b |
| R28 | Setting an owner or a group the caller may not give is `STATUS_ACCESS_DENIED`. | invariant | §11, RFC 7 §7.4 | T12.4b |
| R29 | A set computes no inheritance: it stores the entries it was sent, inherited flags included, and adds none from a parent. A list keeps its auto-inherited flag only when the descriptor carries both that flag and the list's request bit. The request bit is never stored. | invariant | §11 | T12.2, T12.4b |
| R30 | A read naming neither list, a read naming `ACLFoldOwner`, and a set naming `ACLFoldOwner` with neither list are `ErrInvalid`. | invariant | RFC 7 §2.6 | T12.4a |
| R31 | A descriptor larger than the client's buffer is `STATUS_BUFFER_TOO_SMALL` with the size needed in the error data, and never a cut descriptor. | invariant | §11, §16.5 | T12.4b |
| R32 | A read returns every stored entry: a list over the limits is never truncated. | MUST NOT | RFC 19 §2.8 | T12.2, T12.4b |
| R33 | A request makes one mutating service call, the lookups of its SIDs apart (amendment A5 of the SMB plan). | invariant | RFC 20 §4.3 | T12.4b, T12.4c |

### 3.4 Create

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R34 | The parts of a `SecD` are those the descriptor holds, a list when its present bit is set. They are applied to the file the `CREATE` makes, in the create's transaction, and an existing file keeps its own. | invariant | §11, Appendix D | T12.4c |
| R35 | A `SecD` with no SACL keeps the audit list the file inherits, and one with a SACL needs the system-security right. | invariant | §11, RFC 19 §4.4 | T12.4c |
| R36 | A `SecD` the translation refuses creates nothing. | invariant | §11, RFC 19 §2.8 | T12.4c |

### 3.5 Quotas

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R37 | A quota query names at most 1,024 SIDs, and a longer list is `STATUS_INVALID_PARAMETER`. It answers them in order until the next entry does not fit the output buffer, or with `ReturnSingle` the first alone, and looks up no SID past the answered ones. Each lookup is made with a call that carries no identity, so it asks the store alone. A guest's session or a null one is `STATUS_ACCESS_DENIED`. An entry gives the use and limits `Quota` gives. No limit is -1. A SID no principal holds has an entry whose times and sizes are zero. One of a principal no quota can be given to has no use and no limit. A buffer too small for one entry is `STATUS_BUFFER_TOO_SMALL` with no error data. | invariant | Appendix E, MS-SMB2 3.3.5.20.4 | T12.5 |
| R38 | A quota set and an `FsControl` set are `STATUS_ACCESS_DENIED`, with no service call. | invariant | Appendix E.3 | T12.5 |
| R39 | `FileFsControlInformation` reports that quotas are enforced and no default limit. | invariant | Appendix E | T12.5 |

## 4. Decisions this epic takes

- **D1. The descriptor codec lives in `translate`.** RFC 19 §5.1 gives the two functions the
  descriptor's bytes. `translate` may import `pkg/vfs` alone, so it cannot use `pkg/auth/sid`'s
  codec: it reads and writes the bytes of a SID itself, over `vfs`'s types. The cost is a second
  SID codec of a few lines. A test outside the package compares the two on the same vectors.
- **D2. T12.1 decodes entries the model refuses.** The refusal is T12.2's, so it can name its reason.
  The codec refuses only bytes that are no descriptor.
- **D3. `GetACL` answers the owner and group with the list.** They come from the same read, so a
  descriptor never pairs one owner with another's list (#8836).
- **D4. The store folds the owner and group entries.** A set names `ACLFoldOwner`, so no row reads
  the owner before a set: that read would ask a right the handle need not hold, and a `chown` could
  commit between it and the set (RFC 7 §2.6, #8836).
- **D5. A quota query follows the service's rule on who may ask.** The code lets a caller who may
  read the file's attributes read any principal's quota, as its `decision:` says. The adapter adds one
  check (O1): a guest's session or a null one reads none (RFC 22 Appendix E.1).
- **D6. A quota query with no SID list, a start SID given or not, answers no entry.** The service
  has no call that lists quotas, so `STATUS_NO_MORE_ENTRIES` is answered with the `decision:` of
  RFC 22 Appendix E.1, until O2 settles.

## 5. Target tree

```text
internal/adapter/translate/
  descriptor.go            the self-relative codec, SID bytes [T12.1]
  descriptoracl.go         DescriptorFromACL, ACLFromDescriptor, the spelling [T12.2]
  names.go                 SIDNames: SID and PrincipalBySID [T12.2]
  nfsv4.go                 Normalised gains NullDACL, RefusedError gains Part [T12.2]
internal/adapter/smb/ops/
  names.go                 the call's SIDNames over Spell and Find [T12.3]
  queryinfo.go             security [T12.4b], quota and FsControl [T12.5]
  setinfo.go               security [T12.4b], the two refusals [T12.5]
  create.go                SecD [T12.4c]
internal/adapter/smb/wire/
  quota.go                 the quota query and its entries [T12.5]
pkg/metadata/              OpenGrant on ACL and SetAttrs, ACLView, ACLFoldOwner [T12.4a]
pkg/vfs/, internal/vfs/    GetACL by Target, sets by the grant, the refusal's cause [T12.4a]
pkg/vfs/vfstest/           Null, Faults and the mutation record for GetACL [T12.4a]
internal/adapter/nfs/ops/v4/acl.go   its GetACL call [T12.4a]
```

## 6. Subtasks

### T12.1 Descriptor codec

**Subtask T12.1 estimate: 2.5 man-days.**

- **Track:** B. **Depends on:** S2.
- **Covers:** R1, R16.
- **Deliverables:** in `translate`, unexported: the decode and encode of a self-relative
  `SECURITY_DESCRIPTOR`, its control bits, SIDs, ACLs, and every entry kind of MS-DTYP 2.4.4, the
  object, callback, label, resource attribute and scoped policy ones included, each kept with its
  kind and its bytes.
- **Acceptance criteria:**
  - A decoded descriptor encodes to a descriptor with the same meaning. The offsets may differ.
  - A missing SACL, an empty one and a null one are three results.
  - No size read from the bytes makes an allocation larger than the input.
- **Tests:**
  - Vectors from T2.2's Samba captures and MS-DTYP's layout, both ways. Catches a swapped offset, or
    a SID authority read in little endian.
  - The same SIDs through this codec and `pkg/auth/sid`, in a test package that may import both.
    Catches the two codecs drifting apart.
  - An owner offset past the end, an ACL size below its header, an entry size of zero, a SID of 16
    sub-authorities, a SID of revision 2, an entry count above the entries held: each refused.
    Catches a read past the end, or an endless loop on a zero size.
  - The DACL present bit with a zero offset, against a DACL of no entries. Catches a null DACL read
    as an empty one, which turns full access into none.
  - Fuzz the decoder; what decodes is encoded and decoded again to the same value. Catches a panic
    and an encoder that loses a field.
- **Rules:** 1, 2, 4, 6, 7, 8, 9, 10, 11, 12.

### T12.2 DescriptorFromACL and ACLFromDescriptor

**Subtask T12.2 estimate: 3.5 man-days.**

- **Track:** B. **Depends on:** T12.1, T12.4a for `ACLFoldOwner`.
- **Covers:** R2 to R14, R16, R27, R29, R32.
- **Deliverables:** the two functions of RFC 19 §5.1 with `DescriptorParts` and `DescriptorSet`,
  where `ACLFromDescriptor` takes no owner or group and its set names `ACLFoldOwner`; `SID` and
  `PrincipalBySID` on `SIDNames`; `NullDACL` and the null SID count on `Normalised`; `Part` and the
  reason `absent` on `RefusedError`. The
  interface is split in two, one per spelling: `Names` stays NFSv4's, so the NFS adapter compiles
  with no code it does not use.
- **Acceptance criteria:**
  - Every row of §11's refusal table gives its reason of RFC 19 §8, and the owner and the group are
    told apart by `Part`.
  - The auto-inherit request bit only decides whether its list keeps the auto-inherited flag.
  - NFSv4's translation and its tests are unchanged.
- **Tests:**
  - On a file whose owner or group no caller can match (a deleted principal, a group as owner), the
    effective `OWNER@` or `GROUP@` entry is spelled with the null SID. On a file Administrators
    owns it is the null SID too. Catches a grant shown that nobody has.
  - Each flag alone, in both directions, on fixed bytes. Catches flags copied byte for byte, which
    turns 0x10, inherited, into another flag.
  - An `OWNER@` entry that is effective and inheritable reads as two adjacent entries, the owner's
    SID and then `CREATOR OWNER` with the inherit flags. Catches the inheritable half lost.
  - A list the security information names whose descriptor clears its present bit, and a named owner
    or group the descriptor does not carry: refused with reason `absent`, the owner and the group
    with their `Part`. Catches an absent list read as the null one, which grants everyone
    everything.
  - A SACL present with a zero offset is an empty audit list. A list carrying the auto-inherited
    flag, with and without its request bit: kept only with both.
  - A null DACL, an empty one and an absent one. Catches the three read alike.
  - Each refused kind, an audit entry in the DACL, a list of 128 and of 129 entries, a well-known
    SID with no row in RFC 18 §2.1's table in an allow and in a deny: the reason of each. An
    `OWNER@` pair that takes the spelled list to 129 is refused. Catches the limit counted after the
    fold.
  - A list of 129 entries whose SIDs nobody has looked up: refused with no lookup made. One of 128
    entries and one naming the null SID: taken. Catches a list over the limit asked of the directory
    first, or the entry left out counted.
  - A set naming the DACL alone, of a descriptor whose SACL holds a callback entry and one for a
    SID no principal holds, and whose owner no principal holds: taken, and neither looked up. The
    same set with the SACL's bytes cut short: refused. Catches a part the set does not name refusing
    it, or not being checked for its form.
  - An entry with each of the four generic bits: stored with the file rights §6.1 gives it, and no
    generic bit left. Catches the bit cleared, or the set refused.
  - `PrincipalBySID` failing with an error other than `ErrUnknownPrincipal`: that error comes out.
    Catches an outage told to the client as a bad SID.
  - An entry naming `S-1-0-0` beside two others: two stored, one counted. Catches the set refused,
    or the entry dropped without a count.
  - A stored list whose descriptor form has more than 128 entries reads whole. Catches a truncated
    read.
  - A deny naming `SYSTEM`: stored and read back. Catches a table principal refused because it
    matches no caller.
  - Fuzz `ACLFromDescriptor`: no panic, and what it accepts passes `ACLSet.Check`.
    Catches a set the store refuses later with a status that hides the cause.
- **Rules:** 1, 2, 3, 6, 8, 9, 10, 11, 12, 13.

### T12.3 Principals by SID

**Subtask T12.3 estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T12.2, and S6a for the rows where a lookup succeeds.
- **Covers:** R14, R17 to R20.
- **Deliverables:** `smb/ops`'s `SIDNames`, bound to one call: `Service.Spell` and `Service.Find` with
  the SID scheme for every principal, the well-known ones included. The adapter keeps no table of
  its own (§16.1).
- **Acceptance criteria:**
  - A SID that occurs twice in one descriptor is looked up once.
- **Tests:**
  - Every row of §16.3's table on `memory.New`, both ways. Runs once S6a is met. Catches two
    principals sharing a SID, or `CREATOR OWNER` (`S-1-3-0`) taken for owner rights (`S-1-3-4`).
  - A user and a group on `memory.New`: spelled, then found as the same principal. Catches the wrong
    scheme. Runs once S6a is met.
  - A deleted principal, then a bare number: `S-1-0-0` for each. Catches a query that fails whole
    because one entry names a user who is gone, or a uid no user has.
  - `Spell` failing with a delay: the error is passed on. Catches an outage shown as `S-1-0-0`,
    which a client would write back and so delete the entry.
  - `Find` returning `ErrUnknownPrincipal`: passed on as it is. Catches a mapping to `EVERYONE@`.
- **Rules:** 1, 6, 8, 9, 10, 11, 12.

### T12.4a Security through an open in the service

**Subtask T12.4a estimate: 4.5 man-days.**

- **Track:** B. **Depends on:** S2.
- **Covers:** R7, R22 to R25, R30.
- **Deliverables:**
  - `GetACL` takes a `Target` and answers `ACLView`, in `pkg/vfs`, `internal/vfs` with its timed
    wrapper, and `vfstest`. The NFS adapter's one call passes a `Target` with no open and behaves as
    before.
  - The SMB harness's row for a security set makes a `Find` for each SID and then one `SetAttr`, in
    place of its `SetACL`.
  - The store's `ACL` and `SetAttrs` take an `OpenGrant`. The type is new in the code. T8.3c gives
    `Unlink` one too, and the first of the two to merge adds the type.
  - `GetACL`, and a `SetAttr` that carries an ACL, an owner or a group, through an open are decided
    by that open's grant, its privilege included.
  - `ACLFoldOwner`: the store folds the entries of a set or of a create against the owner and group
    the file has after it, in the same transaction.
  - `GetACL`, and such a `SetAttr`, take the open's grant from `Opens.OpenGrant`, which refuses an
    open that is gone, disconnected or of another file.
  - An `ErrAccess` with a cause of its own where a `CREATE` is refused the system-security right,
    one asking `ACCESS_SYSTEM_SECURITY` or naming the audit list, with its row in the error tables.
    NFS answers it as any `ErrAccess`.
- **Acceptance criteria:**
  - A call with no open decides as it does today, and every test of the NFS adapter passes with only
    its call changed.
  - A set of an ACL, an owner and a group is one transaction and moves the change time once.
  - The new store behaviour is in the conformance suite and passes on every metadata store.
- **Tests:**
  - Open with read and write the ACL, remove both from the caller's entry through another open, then
    query and set through the first: both succeed. The same with no open: `ErrAccess`. Catches the
    decision made afresh against the file.
  - An open granted only read data, by a caller whose ACL would allow a query: refused. Catches the
    file's ACL used to widen the open's grant.
  - An administrator's open with the system-security right reads the audit list. Another caller
    naming the audit list is refused, and so is a set of it by an administrator whose access
    admission narrowed to read. Catches the ceiling dropped once an open is named.
  - Privilege from an open with backup intent holds for a query through it, and not for one through
    another open of the same caller. Catches privilege read from the caller.
  - A pair of the owner's SID and `CREATOR OWNER`, inherit only: one `OWNER@` entry. The same pair
    with different masks stays two. The group alike. Catches a fold that widens a right.
  - Mode 0750 on a file whose owner and group are one user, written back: `OWNER@` then `GROUP@`,
    and 0750 again. Catches both allows stored as `OWNER@`, which drops the group bits.
  - An allow naming Administrators on a file Administrators owns: stored named, alone and before
    `CREATOR OWNER`. Catches the grant turned into an `OWNER@` nobody matches.
  - A deny naming the owner, in no pair, and an allow naming it with an inheritance flag: both stay
    named. Catches a deny that follows the file to its next owner.
  - A change that sets a new owner and names that principal in an allow entry: `OWNER@`, and the old
    owner named. Catches the fold made with the owner before the set.
  - A create with a list in a set-group-ID directory, naming the directory's group: `GROUP@`.
    Catches the fold made against the caller's group.
  - A query through an open that is gone, or of another file: refused. Catches a grant used past its
    open.
  - A `CREATE` refused the system-security right answers the cause, and one refused for its
    directory does not. Catches one status for both.
  - A change of owner racing a query: the view's owner and list belong to one version. Catches two
    reads.
  - A read naming neither list, a read naming `ACLFoldOwner`, and a set naming it with neither list:
    `ErrInvalid`. Catches a part ignored, or an owner answered with no right asked.
- **Rules:** 1, 6, 7, 8, 9, 10, 11, 12, 13.

### T12.4b Security QUERY_INFO and SET_INFO

**Subtask T12.4b estimate: 4 man-days.**

- **Track:** B. **Depends on:** T12.2, T12.3, T12.4a, E7's T7.5, E8's T8.3b and T8.4b, S6a for the
  rows that name a user.
- **Covers:** R15, R21 to R29, R31 to R33.
- **Deliverables:** the security information type in `ops/queryinfo.go` and `ops/setinfo.go`; the
  statuses of §11 and the error data of a buffer too small.
- **Acceptance criteria:**
  - A query is one `GetACL` and a set is one `SetAttr`, all through the open. A query or a set
    naming no part makes neither. A set makes no `GetACL` and no `GetAttr`.
  - A query or a set of the SACL refused by the open's grant is `STATUS_ACCESS_DENIED`: the row
    passes the service's refusal on and picks no status.
  - Every row of §11's refusal table reaches the client with its status.
- **Tests:**
  - Each security information bit alone, then all together with the label, attribute and scope bits:
    the parts returned. Catches a part returned unasked, or a query failed by the label bit.
  - The owner alone through a handle opened without read the ACL, by the file's owner:
    `STATUS_ACCESS_DENIED`. Catches a `GetACL` that names no access list.
  - Set the DACL alone on a file with an audit list, an owner and a group: only the DACL and the
    mode change. Catches a set that rewrites the whole descriptor.
  - Set the owner and the DACL in one request: one mutating call in the record. Catches two calls,
    of which the second can fail.
  - A caller who is no administrator asks for owner and SACL: `STATUS_ACCESS_DENIED` and no owner.
    Catches the SACL dropped from an answer that says success.
  - An administrator's handle opened without `ACCESS_SYSTEM_SECURITY` asks for the SACL:
    `STATUS_ACCESS_DENIED`. Catches the caller's flag used in place of the open's grant.
  - A query and a set naming no security information bit: success, no service call for the
    descriptor, nothing changed. The same set with its descriptor cut short:
    `STATUS_INVALID_SECURITY_DESCR`. Catches a right asked for nothing, and a set that names nothing
    answered before its bytes are checked.
  - Property test: a random ACL of the model whose descriptor form is within the limits, both lists,
    queried and written back. Every caller of a small fixed set (the owner, a member of the group,
    one holding the group deny-only, an administrator, a stranger, an anonymous one) is granted the
    same rights before and after, and so on a child created below. The owner and the group are drawn
    from a user, a group, one user as both, Administrators and a deleted principal. §11's limits
    are apart. Catches a lost flag, a reordered entry, or a rule that takes
    a grant away.
  - One fixed ACL for each form that comes back changed, with the entries expected: a named allow
    for the owner, `deny OWNER@`, an inherit-only `OWNER@`, a deny naming the owner before `CREATOR
    OWNER`, an `OWNER@` of a deleted owner, and the group alike. Catches the property test and the
    code sharing one wrong rule.
  - A directory that allows `OWNER@` everything and passes down only an entry of a deleted group,
    written back: the entry is left out, and a child created with mode 0644 takes that mode. Catches
    §11's limit on inheritable null SID entries changed without notice.
  - A file of a deleted owner, its owner and DACL written back: `STATUS_INVALID_OWNER` and nothing
    changed. Catches the rest of the set applied.
  - A DACL set with the auto-inherit request, under a directory with an inheritable entry: the
    entries read back as sent. Catches the parent's entries added at a set.
  - A buffer of zero bytes, then of the size the error gave: the second succeeds. In dialect 3.1.1
    the error data has its context header, below it four bytes alone. Catches a client that cannot
    grow its buffer.
  - An unknown owner SID, an unknown group SID, an unknown SID in an entry, and an owner the caller
    may not give: four statuses. Catches one status used for all.
  - A handle opened with write the ACL and not read the ACL sets the DACL. Catches a read of the
    owner made before the set.
  - On `memory.New`, a descriptor written, read, written back as read and read again: the two reads
    are equal. Catches a loss in the store, which the translation alone cannot show (RFC 19 §9).
  - A handle opened with write the ACL sets the DACL after an entry denies its caller. Catches a
    `Target` without its open.
  - A set and a query whose one bit is `BACKUP_SECURITY_INFORMATION`, through a handle opened with
    read attributes alone: success, with nothing changed, and a descriptor holding no part. Catches
    an ignored bit refused, or taken for a part.
  - A handle opened with backup intent, and one without, by the same principal: only the first has
    privilege. Catches `PrivilegeOnEveryCall` set.
  - `Find` failing with a delay during a set: the retry status, and no mutating call. Catches a set
    made with part of its entries.
  - A label, attribute or scope part in a set: refused as §11 and Appendix E.3 state, with nothing
    changed. Catches a label dropped while the set reports success.
- **Rules:** 1, 3, 4, 5, 6, 8, 9, 10, 11, 12.

### T12.4c SecD on CREATE

**Subtask T12.4c estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T12.2, T12.3, T12.4a, E7's T7.5, S6a for the rows that name a user.
- **Covers:** R24, R33 to R36.
- **Deliverables:** `SecD`'s bytes, which E7 decodes to a typed context, translated into
  `CreateArgs`'s `Attrs` and `ACL`. E7's refusal of a `CREATE` that carries one is removed.
- **Acceptance criteria:**
  - A `CREATE` with a `SecD` is one `Open`.
  - A `CREATE` refused the system-security right is `STATUS_PRIVILEGE_NOT_HELD`, from the service's
    cause, and any other refusal `STATUS_ACCESS_DENIED`. The row picks nothing.
  - The set names `ACLFoldOwner`: the store folds against the owner and group the new file gets, and
    the row reads neither.
- **Tests:**
  - A new file with a `SecD` of a DACL alone, in a directory with an audit list: the DACL as sent
    and the inherited audit list. Catches the audit list emptied.
  - `OPEN_IF` on a file that exists: its ACL is unchanged. Catches the descriptor applied to an
    open.
  - A `SecD` with a refused entry: `STATUS_INVALID_SECURITY_DESCR` and no file. Catches a file left
    with the inherited list.
  - A `SecD` with a SACL from a caller who is no administrator: `STATUS_PRIVILEGE_NOT_HELD` and no
    file. Catches the SACL dropped.
  - A `CREATE` asking `ACCESS_SYSTEM_SECURITY` from such a caller, with no `SecD`: the same status.
    Catches the plain access denied.
  - A `SecD` whose owner the caller may not give, one with an unknown owner SID and one with an
    unknown group SID: `STATUS_ACCESS_DENIED`, `STATUS_INVALID_OWNER` and
    `STATUS_INVALID_PRIMARY_GROUP`, and no file. Catches the owner dropped and the file made as the
    caller's.
  - A protected DACL in a directory with inheritable entries: none is added. Catches the control bit
    lost on the create path.
- **Rules:** 1, 3, 4, 5, 6, 8, 9, 10, 11, 12.

### T12.5 Quotas, FsControl and the §18 rows

**Subtask T12.5 estimate: 3 man-days.**

- **Track:** B. **Depends on:** T12.4b, T12.4c, E8's T8.3b and T8.4b, S6a, and #9091 for
  §18's `deny GROUP@` step.
- **Covers:** R20, R37 to R39.
- **Deliverables:** the quota query's input and entries in `smb/wire`; the quota class and
  `FileFsControlInformation` in `ops/queryinfo.go`; the refusal of both sets; the SMB half of the
  §18 rows of §11 and of Appendix E's quota on `memory.New`.
- **Acceptance criteria:**
  - One `Quota` call per answered SID that a principal holds, and none for a set.
  - A SID is looked up with a call that carries no identity, so `Find` neither asks the directory nor
    mints, and `Quota` is asked with the caller's own (RFC 22 Appendix E.1).
  - An entry is whole or absent: the reply never ends inside one.
- **Tests:**
  - A user with a hard and a soft limit, one with none, and an unknown SID, in one list: three
    entries in order, with the soft limit as the threshold and the hard one as the limit, with -1,
    and with zeros. Catches the two swapped, or no limit sent as zero, which a client shows as a full
    disk.
  - A buffer that holds one entry of two, one that holds none, and `ReturnSingle` with two SIDs.
    Catches an entry cut at the end of the buffer.
  - A long SID list and a buffer of one entry: one lookup and one `Quota` call. Catches every SID
    looked up for an answer that holds one.
  - A user's SID and an unknown one, queried by a signed-in user through a wrapper that records each
    call and passes it on: `Find` gets an empty `Identity` both times, and `Quota` the caller's.
    Identity's own tests hold that such a `Find` asks no directory and writes no record. Catches a
    lookup made with the caller's own call, and a `Quota` asked with none.
  - A SID list whose length passes the buffer, or whose next offset points back:
    `STATUS_INVALID_PARAMETER`. The list is fuzzed. Catches an endless loop.
  - No SID list, then a start SID in its place: `STATUS_NO_MORE_ENTRIES`. Catches an answer that
    says success with no entry.
  - A guest that lists a user, nobody and no one: `STATUS_ACCESS_DENIED`, no lookup and no call.
    Catches a guest answered as a user is.
  - A quota set and an `FsControl` set by an administrator: `STATUS_ACCESS_DENIED` and no call.
    Catches a set that reports success and stores nothing.
  - The SMB half of the §18 rows on `memory.New`; the NFS half and the real clients are T16.6's and
    T16.5's: §11 SACL, backup intent, owner entries over SMB, inheritance at set, owner SID, null
    DACL, absent list, malformed descriptor, descriptor size, query through the handle, and Appendix E's quota by SID.
    Catches a piece that works alone and not in the pipeline.
- **Rules:** 1, 2, 4, 5, 6, 8, 9, 10, 11, 12, 13.

## 7. Order of work

T12.1 and T12.4a start together: neither reads the other's code. T12.2 needs both, since its set
names T12.4a's `ACLFoldOwner`. T12.4b joins them with E8's rows.

```mermaid
flowchart LR
  S2{{"S2 test foundations"}}:::sync --> T1["T12.1 codec"]
  S2 --> T4a["T12.4a service"]
  T1 --> T2["T12.2 translation"]
  T4a --> T2
  T2 --> T3["T12.3 principals by SID"]
  S6a{{"S6a names answer"}}:::sync -.-> T3
  S6a -.-> T4b
  S6a -.-> T4c
  S6a -.-> T5
  T3 --> T4b["T12.4b QUERY_INFO, SET_INFO"]
  T4a --> T4b
  E7(["E7 CREATE row"]):::ext --> T4b
  E8(["E8 info rows"]):::ext --> T4b
  E8 --> T5
  T3 --> T4c["T12.4c SecD"]
  T4a --> T4c
  E7 --> T4c
  T4b --> T5["T12.5 quotas, rows"]
  T4c --> T5
  T5 --> E16(["E16"]):::ext
  classDef sync fill:#ffe9b3,stroke:#b07d00
  classDef ext fill:#eeeeee,stroke:#888888
```

## 8. Suggested pull requests

A suggestion only: one pull request per subtask works as well.

| PR | Subtasks | Man-days | After | Why together |
|----|----------|----------|-------|--------------|
| 1 | T12.4a | 4.5 | S2 | service and store, reviewed by other people |
| 2 | T12.1, T12.2 | 6 | PR 1 | the codec has no caller without the translation |
| 3 | T12.3, T12.4b | 5.5 | PR 2, T7.5, T8.3b, T8.4b | the first rows that use the names |
| 4 | T12.4c, T12.5 | 4.5 | PR 3 | the last callers and the epic's §18 rows |

## 9. Open points

- **O1.** Who may read whose quota. No RFC says. The code lets a caller who may read a file's
  attributes read any principal's use and limits, and D5 follows it. Owner: a ruling by the owners
  of RFC 17 and RFC 19, before T12.5 closes.
- **O2.** A quota query without a SID list asks for every quota of the volume, and RFC 17 has no
  call that lists them. D6 answers that there is none. Owner: unowned, as the SMB plan's deferral
  ledger (§6.5) says.
- **O3.** Settled: a set's lookups may mint before the set is authorised, by the `decision:` of
  RFC 18 §4.4, and a quota query's ask the store alone, by that of RFC 22 Appendix E.1.
- **O4.** Settled: RFC 22 §11 and §16.5 and RFC 17 §4.3 give the status of a refused
  system-security right and its cause. T12.4a adds the cause to the code
  and removes RFC 17's sentence on what the code answers today.
- **O5.** The service's `Quota` keeps no default per kind, while RFC 17's comment has it answer "p's
  own, else the share's default for its kind". `FsControl` reports no default meanwhile. Owner: the
  RFC 17 plan.
- **O6.** `acl_set_refused_total` and `acl_set_normalised_total` (RFC 19 §8) are counted by the
  adapter, and RFC 20 §10 has `core` record every metric. T12.4b and T12.4c hand over the reason and
  the counts, and the series land with the first epic whose code reaches RFC 20's recorder, as
  `adapter_translation_refused_total` does. Owner: E7, E8 and this epic, whichever comes first.
- **O7.** Settled in RFC 22 §11 and Appendix E: a security query through an open and its owner and
  group, the fold in the store, no inherited entry recomputed at a set, and the answers of a small
  buffer, an unknown quota SID and a quota set.
- **O8.** Settled: the SMB plan carries this document's figures.
- **O9.** Settled: a deny naming root is stored, as RFC 19 §2.8 has it, and the check matches root by
  the caller's principal, so what is read of a file of root's with a deny for `OWNER@` can be written
  back.
- **O10.** An audit entry selects no access event: the service selects them by the share's policy
  alone, by a `ponytail:` in `internal/vfs/authz/authz.go`, where RFC 19 §3.6 has the file's audit
  entries select them too. So T12.5 asserts §18's SACL row up to the list stored, and not the event.
  Owner: unowned.
