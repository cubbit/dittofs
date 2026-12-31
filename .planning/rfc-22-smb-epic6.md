# Epic 6: SMB adapter v2 trees, IPC$ and the RPC services

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md)
[§4.1](../docs/internals/rfcs/rfc-22-smb.md#4.1%20Signing%20in) (keyless sessions at tree connect),
[§5.1](../docs/internals/rfcs/rfc-22-smb.md#5.1%20Share%20flags),
[§5.2](../docs/internals/rfcs/rfc-22-smb.md#5.2%20IPC%24%20and%20the%20RPC%20services),
[§3.3](../docs/internals/rfcs/rfc-22-smb.md#3.3%20Sizes%20and%20credits) (the parked pipe `READ`),
[Appendix C](../docs/internals/rfcs/rfc-22-smb.md#Appendix%20C%20%E2%80%94%20flags%20every%20share%20reports),
and the tree, pipe and RPC rows of §16.5, §16.6, §17, §18, Appendix F and Appendix G.
[RFC 20](../docs/internals/rfcs/rfc-20-adapters.md)
[§3.1](../docs/internals/rfcs/rfc-20-adapters.md#3.1%20The%20adapter%27s%20states) (`IPC$`'s two seams),
[§4.3](../docs/internals/rfcs/rfc-20-adapters.md#4.3%20A%20handler%20makes%20at%20most%20one%20mutating%20call) and
[§4.10](../docs/internals/rfcs/rfc-20-adapters.md#4.10%20Reaching%20a%20share).
[RFC 18](../docs/internals/rfcs/rfc-18-identity.md)
[§4.4](../docs/internals/rfcs/rfc-18-identity.md#4.4%20SIDs) and
[§4.6](../docs/internals/rfcs/rfc-18-identity.md#4.6%20Names).
[RFC 17 §4.9](../docs/internals/rfcs/rfc-17-vfs.md#4.9%20Shares%2C%20mounts%20and%20trees).
[RFC 24 §5.1](../docs/internals/rfcs/rfc-24-resources.md#5.1%20No%20queue%20is%20unbounded).

**Track:** B.

**Epic 6 estimate: 8 subtasks, 25.5 man-days.**

The SMB plan gives this epic 5 subtasks and 18.5 man-days. T6.1 is split in four, because its parts
wait for different things: the flags for nothing, the closes for the open table, the signed rows for
a signed session. The 7.25 man-days more are the flags' management API and `dfsctl` surface, the
retried closes of a disconnect, the bounds on trees and pipes, the end of a session's pipes, and the
runner of an RPC table.

**Depends on:** synchronisation point S2, and two RFC changes: RFC 24's rows (O3) for T6.1b and T6.3,
and RFC 22 §5.2's list of lookups (O5) for T6.5. Each other dependency holds one part: E4's T4.2 for
the server's names in T6.4 and T6.5; E3's T3.2 for the connection's `Caps` in T6.1b, its T3.4 for
T6.1d and its T3.5 for the pipe control codes; E7's T7.2a for T6.1c, and its T7.2a, T7.2b, T7.5b, T7.6b
and T7.7 for T6.3, all pending #8826; E4's T4.3 before T6.5; S4 for T6.3's loopback rows, S4b for T6.1d, S6a for the lookups of
T6.5 that succeed.

**Blocks:** S4 (T6.1a, T6.1b); E4's T4.3, which follows T6.4; E5's T5.5 and E9, whose rows need a
tree; E11, whose `CancelLock` and `Unwatch` join T6.1c's closes; E8's T8.6a (T6.1a), and its T8.5 and
other loopback rows (T6.1b); E13's T13.3b and T13.5 (T6.1b); E14's T14.7 (T6.1b); E16.

---

## 1. Goal

A signed-in client connects to a share, learns its flags and its own rights there, and disconnects
with nothing left open. A Windows client lists the shares and sees names in the security tab, over
named pipes that reach no file.

At the end of the epic:

- A share connects by name, with its flags and the caller's maximal access; one that must not be
  reached is refused before the tree exists.
- A null session reaches `IPC$` alone, a guest also a share that allows guests and does not encrypt.
- `TREE_DISCONNECT` closes every open of its tree, in bounded time.
- `net view`, Explorer's share list and the security tab's lookups are answered over `IPC$`.
- A session's trees, its pipes and the bytes in them each have a bound.

### 1.1 In scope

- The guest and access-based enumeration flags, from the policy record to `ShareInfo`.
- `TREE_CONNECT` and `TREE_DISCONNECT`, and a session's table of trees.
- The DCE/RPC layer, the pipe endpoint and the three pipe control codes.
- srvsvc, wkssvc and lsarpc, with the calls RFC 22 §5.2 lists.
- The §16.6 and §18 rows of those, over `memory.New` and loopback.

### 1.2 Out of scope

- Enforcing encryption on a tree's later requests: E3's T3.4. This epic stores the flag it reads.
- The access-based filter of a listing: E8's T8.6a.
- The open table and the `CREATE`, `READ`, `WRITE`, `CLOSE` and `FLUSH` rows: E7.
- `CancelLock` and `Unwatch` before a disconnect's closes, and the `CANCEL` steps of the signing and
  encryption rows: E11's T11.3, T11.4 and T11.5.
- Ending the trees of a removed or moved share: E9.
- `smbtorture`'s `rpc.srvsvc`, `rpc.wkssvc` and credit tests: E16's T16.3.
- Witness **(cluster)**: it is RPC over TCP, not a pipe (RFC 22 §14).
- A share's comment. `ShareInfo` has the field and no record fills it, so the remark is empty.

### 1.3 Names used here

- **E1:** the request state's types. **E2:** the SMB test foundations. **E3:** the SMB 3.1.1 core:
  negotiation, signing, encryption, the error table and the `ioctl` table.
- **E4:** authentication mechanisms. **E5:** sessions and the scripted client. **E6:** this epic.
- **E7:** opens and the data path. **E8:** file information, directories and names. **E9:** leases,
  breaks and held requests. **E11:** locks and change notification. **E16:** the suites and the
  end-to-end rows.
- **S2:** the SMB test foundations run in CI. **S4:** a guest session over loopback. **S4b:** a signed
  session over loopback. **S6a:** `SignIn`, `Spell` and `Find` succeed for a local user.
- **S19:** RFC 22 §17's invariant on keyless sessions, not a synchronisation point.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
|------|----------|-----|
| rule 1, Independent unit tests, under `-race` | all | Handlers on `memory.New` through `smbharness`; the RPC layer on byte vectors, with no pipe ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | T6.1b, T6.2 to T6.5 | The `TREE_CONNECT` and `TREE_DISCONNECT` requests join `FuzzCodec`; the pipe control codes' inputs, the PDU and NDR decoders have targets, and every call's request is a seed. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T6.2, T6.3 | An RPC call runs inside its SMB request and records no series. No share name, SID or principal is logged. |
| rule 4, Leaks, allocations and profiles | T6.1b, T6.1c, T6.1d, T6.3 | Pipeline tests end with `adaptertest.CheckLeaks`. The tree table reports its mutex and block profiles. |
| rule 5, Known failures shrink | none | No suite runs here. |
| rule 6, v2 ignores v1 | all | Behaviour comes from RFC 22, MS-SMB2, MS-RPCE, MS-SRVS, MS-WKST and MS-LSAT. |
| rule 7, Real dependencies for properties of those dependencies | T6.1b, T6.1d, T6.2 to T6.5 | Bytes from Samba captures or written by hand from the specification; loopback rows over real TCP. |
| rule 8, Translate, never decide | all | Admission is `Root`'s. The keyless confinement is the one refusal RFC 22 §4.1 gives the adapter. |
| rule 9, Code comment conventions | all | The markers §4 names sit at their code sites ([Code comments](../CLAUDE.md#code-comments)). |
| rule 10, A test must be able to fail | all | Each test in §6 names its defect ([Verifying a change](../CLAUDE.md#verifying-a-change)). |
| rule 11, A symbol is exported only if an interface uses it | T6.1b, T6.2 | `protocol.Trees` for `ops` and the stages; `dcerpc` exports its endpoint, what an interface is declared with, and the NDR reader and writer its services use. |
| rule 12, Each subtask creates only what it declares | all | `smb/dcerpc` arrives with T6.2, each service's package with its calls. |
| rule 13, Nothing deferred is lost | all | §1.2 and §9 name each owner. |

## 3. Requirements and invariants

### 3.1 Trees

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R1 | A tree connect is `Root` with the share's name, then `StatFS` on its handle for the share's ID. One to `IPC$` makes no service call. | invariant | RFC 22 §5.1, App. G; RFC 20 §4.3 | T6.1b |
| R2 | For a session that reaches `Root`, a name no share has is `STATUS_BAD_NETWORK_NAME`. | invariant | RFC 22 §5.1 | T6.1b |
| R3 | A null session's tree connect to any share but `IPC$` is `STATUS_ACCESS_DENIED`, always. | MUST | RFC 22 §4.1, S19 | T6.1b, T6.1d |
| R4 | A guest session's tree connect is `STATUS_ACCESS_DENIED` unless the policy enables guest access, off by default, and the share does not encrypt. | MUST | RFC 22 §4.1, S19 | T6.1a, T6.1b, T6.1d |
| R5 | A share that encrypts reports it; a session that does not encrypt may connect, and its reply goes unencrypted. | MUST | RFC 22 §5.1 | T6.1b, T6.1d |
| R6 | A client that cannot encrypt at all is refused at an encrypting share with `STATUS_ACCESS_DENIED`: 2.1, 3.0 or 3.0.2 without the capability, 3.1.1 sharing no cipher. | invariant | RFC 22 §5.1 | T6.1b, T6.1d |
| R7 | Continuously available sets the availability and cluster capabilities from 3.0 on. The access-based enumeration flag is reported. Guest and hidden put nothing on the wire. | invariant | RFC 22 §5.1 | T6.1a, T6.1b |
| R8 | Every share reports manual caching, hash v2 off, and the DFS, scale-out and asymmetric capabilities clear. | invariant | RFC 22 App. C | T6.1b |
| R9 | The reply's maximal access is the one `Root` answered. | invariant | RFC 22 §5.1 | T6.1b |
| R10 | `Root` is called from the tree connect file alone, `ListShares` from the two srvsvc files alone. | invariant | RFC 20 §4.10 | T6.1b, T6.4 |
| R11 | A disconnect marks the tree gone under the lock that records new opens, then calls `Close` once per open, on one context of 30 s that the connection's close does not cancel but shortens to 30 s after it, or to a drain's deadline. It retries the errors §16.5 holds and succeeds whatever they answered. | invariant | RFC 20 §4.3; RFC 22 App. G | T6.1c |
| R12 | A disconnect of `IPC$` makes no service call. | invariant | RFC 22 App. G | T6.1b, T6.3 |
| R13 | A share whose policy does not admit the session's authentication is `STATUS_ACCESS_DENIED` at tree connect. | invariant | RFC 22 §16.5 | T6.1b |
| R14 | Every table that grows with load has a stated bound and a named refusal there. | MUST | RFC 24 §5.1 | T6.1b, T6.3 |
| R33 | A `TREE_CONNECT` related to the `SESSION_SETUP` of a session still in setup is refused and connects no tree. One related to a leg of a re-authentication runs as the identity the session already holds. | test row | RFC 22 §16.6 (§16.5) | T6.1b |

### 3.2 Pipes and RPC

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R15 | SMB handlers move bytes and know nothing of DCE/RPC; `smb/dcerpc/` imports no SMB package. | invariant | RFC 20 §3.1 | T6.2, T6.3 |
| R16 | Each RPC interface is an `OpTable` keyed by opnum. | invariant | RFC 20 §3.1 | T6.2 |
| R17 | `IPC$` serves pipes for exactly srvsvc, wkssvc and lsarpc; every call not in §5.2's table is `DCERPC_FAULT_OP_RNG_ERROR`. | invariant | RFC 22 §5.2 | T6.2, T6.3 |
| R18 | A `READ` of an empty pipe is parked with at most a small-class reply, and returns what fits as a short read with `STATUS_SUCCESS`, the rest left for the next `READ`. | invariant | RFC 22 §3.3 | T6.3 |
| R19 | Past 511 pending requests on a connection a new one is `STATUS_INSUFFICIENT_RESOURCES` at once, parked ones counted. | bound | RFC 22 §3.3, §18 | T6.3 |
| R20 | A transceive or a peek that leaves data behind answers `STATUS_BUFFER_OVERFLOW`, which is not a failure in a chain. | invariant | RFC 22 §16.5 | T6.3 |
| R29 | A session that ends has its trees removed, and with them its pipes. | MUST | RFC 22 §4.1 | T6.1b, T6.3 |
| R30 | A pipe wait never parks: the pipes served (R17) are always available, and any other name is not found. | invariant | RFC 22 §5.2; MS-SMB2 3.3.5.15.10 | T6.3 |
| R21 | The parked pipe `READ` row. | test row | RFC 22 §16.6 | T6.3 |

### 3.3 The services

| # | Requirement | Kind | Source | Subtasks |
|---|-------------|------|--------|----------|
| R22 | `NetShareEnumAll` is `ListShares`; `NetShareGetInfo`, at levels 0, 1, 2, 501 and 1005, is that list filtered by the name asked. | invariant | RFC 22 §5.2, App. G; RFC 17 §4.9 | T6.4 |
| R23 | A hidden share is absent from `NetShareEnumAll`. | test row | RFC 22 §18 | T6.4 |
| R24 | `NetSrvGetInfo`, and `NetWkstaGetInfo` at 100 and 101, answer the installation's name. | invariant | RFC 22 §5.2 | T6.4 |
| R25 | lsarpc serves the calls of §5.2 through `Spell` and `Find`, and keeps no map of its own. | invariant | RFC 22 §5.2, §16.1 | T6.5 |
| R26 | A local principal is spelled `<NetBIOS name>\<name>`, a directory one `<directory domain>\<name>`. | invariant | RFC 18 §4.6 | T6.5 |
| R27 | A lookup by an unauthenticated caller never mints. The service enforces it; the adapter passes the session's own identity. | invariant | RFC 18 §4.4 | T6.5 |
| R28 | A SID with no principal behind it is reported unmapped and fails no other in the request. | invariant | RFC 18 §4.4; MS-LSAT | T6.5 |
| R31 | A lookup is refused unless its policy handle was granted the right to look up names. | MUST | MS-LSAT 3.1.4.6, 3.1.4.10, 3.1.4.11 | T6.5 |
| R32 | A keyless session is refused share information at level 2, and the enumeration at 2 and 501. | invariant | D11 | T6.4 |
| R34 | A null session is never granted the lookup right, so it translates no name and no SID. A guest and a signed-in session may be. | invariant | D12 | T6.5 |

## 4. Decisions this epic takes

Samba's figures were read in its `master`:
[smbXsrv_tcon.c](https://github.com/samba-team/samba/blob/master/source3/smbd/smbXsrv_tcon.c),
[smb2_tcon.c](https://github.com/samba-team/samba/blob/master/source3/smbd/smb2_tcon.c),
[srv_lsa_nt.c](https://github.com/samba-team/samba/blob/master/source3/rpc_server/lsa/srv_lsa_nt.c);
ksmbd's in [ksmbd_ida.c](https://github.com/torvalds/linux/blob/master/fs/smb/server/mgmt/ksmbd_ida.c).

- **D1. Tree IDs count up from 1 in each session, are never reissued, and skip 0 and all-ones.** A
  related member sends all-ones for the tree of the one before it, and 0 is what a request with no
  tree carries. When they run out, `TREE_CONNECT` is `STATUS_INSUFFICIENT_RESOURCES`: signing in
  again is the way out, after 2^32 - 2 connects. Samba and ksmbd use the same range, 1 to
  0xFFFFFFFE; both reissue freed IDs, which here would let a late request reach another share.
  Marker: `decision:`. Overturned if a client is found that needs small or reused IDs.
- **D2. A session holds at most 1,024 trees, `IPC$` included; the next is
  `STATUS_INSUFFICIENT_RESOURCES`.** The number is RFC 24 §5.1's for a client's waiters and watches.
  Samba caps a session at 65,534 with the same status; ksmbd has no cap below its ID range. Marker:
  `decision:`. Overturned by a client that maps more shares in one session. RFC 24
  §5.1 has the row, and §4.5 what each tree is charged.
- **D3. The trees live in `protocol.Trees`, reached from `protocol.Session`.** Epic 1 lets this epic
  add a field to `Session`, and a re-authentication's new `Session` carries the same pointer. `Add`
  takes the ID, enters it with `AddTree` and publishes the tree under one lock, so no lookup finds a
  tree whose opens would be refused. `RemoveAll` is the one call that ends a session's trees: the
  registry's teardown (E5's T5.2) makes it, once, whether a `LOGOFF` (T5.4), a failed
  re-authentication (T5.5) or the last connection's end, a drain's included, ended the session.
  Marker: none.
- **D4. `protocol.Tree` may also hold `FileIDHigh`, `Fold` and `Names`, pending #8932.**
  `TREE_CONNECT` copies them from the one `StatFS` it already makes; they stay zero on `IPC$`. RFC 20
  §4.3 and §4.10, as #8932 changes them, let the tree keep the digest and the fold rule. RFC 20 §2.2
  forbids caching an answer that can change, and these are fixed for a share's life. The
  service's fields are E8's T8.3d and T8.4a. Each `Tree` field lands with whichever of T6.1b and that
  subtask merges second. Marker: none. Overturned if a share's fold rule can change while it is mounted.
- **D5. Guest and access-based enumeration are two more bits of `entity.SMBShareFlags`, off by
  default, added by T6.1a.** The record already stores the whole byte, so its format does not change.
  `pkg/vfs` exports a constant for every flag an adapter reads, since an adapter may not import
  `pkg/metadata`. Samba has the same two per share, `guest ok` and `access based share enum` (from
  memory). Marker: none.
- **D6. Refusals run from the cheapest, and the null session's comes before `Root`.** So a null
  session gets the same answer for a share that exists and one that does not. The guest's needs the
  policy, so it follows `Root`. Marker: `decision:`, RFC 22 §4.1's. Samba looks the share up first.
- **D7. The path's server name and the request's flags are ignored, and `IPC$` is matched without
  case.** A path that is not `\\server\share`, or names no share, is `STATUS_INVALID_PARAMETER`
  before any call ([MS-SMB2
  3.3.5.7](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-smb2/652e0c14-5014-4470-999d-b174d7b2da87)):
  an empty name would reach `Root` as the zero `ShareRef`, the pseudo-root. Samba's handler ignores
  the server name and the flags too. The `IPC$` reply is Samba's captured one: pipe type, no flag,
  maximal access 0x001F00A9. The 3.1.1 extension leaves the path where `PathOffset` says and its
  contexts are not read, as 3.3.5.7 has a server without the extension do; an offset at the extension
  itself fails the path check. Marker: `decision:` on the flags. Overturned when a remoted identity
  is to be served.
- **D8. A call runs inside the `WRITE` or transceive that completes its request.** The reply then
  waits in the pipe, and the call uses that request's own context and `vfs.Call`. The pipe's lock is
  not held across the service call: a `READ` meanwhile parks, and a second request waits its turn
  within its own deadline. No goroutine outlives a request. Marker: `ponytail:`: a slow lookup holds
  the `WRITE`. Overturned if that shows in a profile.
- **D9. Pipes are bounded for each pipe and for each connection.** Every byte a pipe holds is charged
  to the connection-state pool, from which new connections are also accepted (RFC 24 §2.3), and
  counts in its client address's quarter of it (RFC 24 §4.5). Past a
  bound the answer is `STATUS_INSUFFICIENT_RESOURCES`, but a share list ends with `ERROR_MORE_DATA`.

  | Bound | Figure | Why |
  | --- | --- | --- |
  | open pipes, a connection | 1,024 | [smbtorture's ceiling test](https://github.com/samba-team/samba/blob/master/source4/torture/smb2/credits.c) opens 514 |
  | one assembled request | 256 KiB | Samba allows 4 MiB (its `dcerpc.idl`) |
  | one pipe's unread reply | 1 MiB | four times the request |
  | all pipes of a connection | 2 MiB | one full request and reply, and 768 KiB over |
  | of these, those of keyless sessions | 128 KiB | below |

  On an 8 GiB node the pool is 512 MiB and one address holds at most 1,024 connections. Filled with
  keyless pipes, the bytes held take 128 MiB, a quarter of the pool; without the last row they would take 2
  GiB. 128 KiB holds smbtorture's 160-byte bind on all 514 pipes (81 KiB), or one reply of about
  1,900 shares with 12-character names at level 1, 68 bytes each. A signed-in client's pipes stop
  at its address's quarter too. A pipe counts on the connection that opened it. An open pipe is
  charged 1 KiB more, apart from these bounds, from its open to its close, and is refused where the
  pool or its address's quarter has no room. A reply is measured, then charged, then encoded. The
  enumerations one write completes share one `ListShares`, which nothing keeps after it. Marker:
  `decision:`. RFC 24 §5.1 has the rows.
- **D10. NDR is written by hand, 32-bit only, and a bind that asks for RPC authentication is
  refused.** The bind gets a `bind_nak` with the reason `authentication_type_not_recognized`, the
  alter-context a fault, as Samba's do. NDR's deferred pointers fit neither codec generator. A bind
  also offering NDR64 has that context rejected and the other accepted. The SMB session already
  authenticates the caller. Marker: `ponytail:`. Overturned by a supported client that offers NDR64
  alone or insists on RPC security.
- **D11. Share information shows what the service lists and nothing about the server's disk.** Level
  2's path is empty. A null or guest session gets `ERROR_ACCESS_DENIED` for the levels of R32, as
  [Samba's test](https://github.com/samba-team/samba/blob/master/source4/torture/rpc/srvsvc.c)
  expects of an anonymous caller; it has no guest case, and a guest here is as unproven. Levels 501
  and 1005 carry manual caching, no DFS bit, and the access-based enumeration bit from
  `ShareInfo.SMB`. `IPC$` is not listed (O4). An enumeration holds the smaller of the client's
  preferred length and what D9 leaves the pipe; past it the answer is `ERROR_MORE_DATA`, the resume
  handle being the last share's index. `NetShareEnumAll` serves levels 0, 1, 2 and 501, and
  `NetSrvGetInfo` 100 and 101. Marker: `decision:` on the empty path and on the guest. Overturned if a
  client is found that needs the path.
- **D12. A pipe has one policy handle and the access granted to it.** A guest or a signed-in session
  may be granted what Samba grants everyone: its read and execute rights, lookup among them. A null
  session may be granted the same without lookup, since a caller with no credentials must not learn the
  installation's accounts. Asking for zero is `STATUS_INVALID_PARAMETER` (MS-LSAD 3.1.4.4.1), for any
  right the session may not have `STATUS_ACCESS_DENIED`, and `MAXIMUM_ALLOWED` grants all it may. `OpenPolicy3` with a version
  other than 1 is `STATUS_NOT_SUPPORTED`; it answers version 1 and no feature. A second open adds its
  rights to the same handle, and `Close` leaves it to the other opens. A handle the pipe did not give
  faults with a context mismatch, as Samba's does. Windows refuses anonymous lookups by default too (from
  memory), and Explorer's security tab never runs as a null session. Markers: `decision:` on the null
  session, overturned if a supported client is found to look names up with one; `ponytail:` on the one
  handle, overturned when a served call needs more than the lookup right.
- **D13. A name with no domain is tried as the installation's, then as the directory's.** The names
  come from `ServerNames`, and each try is one `Find`.
  [MS-LSAT 2.2.16](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-lsat/9d1166cc-bcfd-4e22-a8ac-f55eae57c99f)
  gives `LsapLookupWksta` the same order: the server's own accounts, then the domain it is joined to.
  Marker: `decision:`.
- **D14. The lookups take the counts of MS-LSAT's IDL: 1,000 names, 20,480 SIDs; more faults.**
  ([Appendix
  A](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-lsat/23cd602f-e46c-430d-ab5d-a678b9044a7d).)
  D9's request bound is reached first: a domain account's SID takes 36 bytes, so 256 KiB holds about
  7,280, and a keyless session's 128 KiB half of that. Samba takes 20,480 SIDs and answers more with
  `STATUS_NONE_MAPPED`. A reply past its bound faults. A SID lookup at a level other than
  `LsapLookupWksta` is `STATUS_INVALID_PARAMETER`: MS-LSAT 3.1.4.10 keeps the others for domain
  controllers. T6.5 refuses a name's lookup at those levels too, on which 3.1.4.6 is silent, with a
  `decision:`. Marker: none.
- **D15. The two availability bits are sent where `Caps.Durable` says the connection serves durable
  v2.** Those opens exist from 3.0 on, as the bits do, so no handler compares a dialect and `Caps`
  needs no new field. MS-SMB2 2.2.10 calls the bits valid only for 3.x, and Samba leaves them out
  below it; a 2.1 client told of them could not use them, since only a v2 request asks for a
  persistent handle. Marker: `decision:`. E3 has to declare the constant so (O9).
- **D16. One session's lookups that find nobody are bounded: 1,024 at once, and a hundred a minute
  after.** They are counted in `protocol.Lookups`, reached from `protocol.Session` as `Trees` is and
  carried by a re-authentication, for lsarpc and for the descriptors of E12 alike. A lookup that finds
  a principal is counted only while it runs, and the null SID's, which nobody holds, not at all; a
  name with no domain is one lookup, whatever it is tried as. Past the bound a call is answered as an
  outage is, whole, with `STATUS_INTERNAL_ERROR`, and a request with a descriptor
  `STATUS_INSUFFICIENT_RESOURCES`. RFC 22 §5.2 has the figures. Marker: `decision:`. Overturned by a client refused in ordinary use.

## 5. Target tree

```text
pkg/metadata/entity/control.go         two flags [T6.1a]
pkg/vfs/types.go                       the flags' constants [T6.1a]
pkg/vfs/vfstest/memory/shares.go       a helper that sets a share's flags [T6.1a]
pkg/node/apiv1/, internal/node/api/    the two policy fields, openapi.json [T6.1a]
cmd/dfsctl/commands/share/policy.go    two flags; docs/guide/cli.md regenerated [T6.1a]
internal/adapter/smb/protocol/
  trees.go                             Trees: IDs, the cap, lookup, removal [T6.1b]
  state.go                             Session.Trees [T6.1b], Open's endpoint field [T6.3]
internal/adapter/smb/ops/
  tree_connect.go                      [T6.1b]
  tree_disconnect.go                   [T6.1b], its closes [T6.1c]
  pipe.go                              endpoint dispatch, parking [T6.3]
  ioctl/pipe.go                        the three control codes [T6.3]
internal/adapter/smb/dcerpc/
  pdu.go, ndr.go, endpoint.go          PDUs, NDR, binding and running a table [T6.2]
  srvsvc/, wkssvc/                     [T6.4]
  lsarpc/                              [T6.5]
```

## 6. Subtasks

### T6.1a The guest and access-based enumeration flags

**Subtask T6.1a estimate: 1 man-days.**

- **Track:** B. **Depends on:** none.
- **Covers:** R4, R7.
- **Deliverables:** the two bits; `pkg/vfs`'s constants for encrypt, continuously available, guest
  and access-based enumeration, read by T6.1b and E8's T8.6a; the two fields in the policy's API
  type, its conversions, `openapi.json`, `dfsctl` and the generated CLI page; a `memory` helper that
  sets a share's flags, for S4 and every row on a flagged share.
- **Acceptance criteria:**
  - Both are off on a new share and on a record written before them.
  - `Root` and `ListShares` answer both; `Hidden` still leaves the flags.
- **Tests:** a policy set through the API and read back from `Root`'s `ShareInfo` (catches a flag
  dropped in either conversion); each flag alone (catches two flags on one bit).

### T6.1b TREE_CONNECT and TREE_DISCONNECT

**Subtask T6.1b estimate: 4 man-days.**

- **Track:** B. **Depends on:** S2; T6.1a; E3's T3.2; RFC 24's rows (O3). `Root` already answers the
  maximal access, from E2's T2.4. It uses T3.8's error rows, or, merging first, adds those it needs:
  `ErrNotFound` and `ErrStale` for a share's name, and `ErrWrongSecurity`, with those of its own
  refusals.
- **Covers:** R1 to R10, R12 to R14, R29, R33.
- **Deliverables:** the tagged structs and rows of both commands; `protocol.Trees` with `Add`, `Get`,
  `Remove` and `RemoveAll`, which charge and release RFC 24 §4.5's tree cost, for E3's stages and E5's
  registry (E9's T9.3 adds the lookup by share its `Revoked` needs); the handler, which sets `Tree`
  and `TreeMade` after its last refusal; the
  disconnect, which clears `Tree`. The later of T6.1b and E5's T5.2 makes a new session's `Trees`.
  Until T7.2 lands no open exists, so the disconnect has none to close.
- **Acceptance criteria:**
  - `\\server\`, `\\server`, an empty path and an offset at the 3.1.1 extension are
    `STATUS_INVALID_PARAMETER`; the extension with a true offset connects.
  - The 1,025th tree is refused, and connects after one is disconnected. So is a tree the
    connection-state pool cannot charge, or that would take the address the session was set up
    from past its quarter of it, and a tree's cost is given back however it ends.
  - A session whose kind was never set is refused everywhere, `IPC$` included.
  - Of two disconnects of one tree, one succeeds and the other is `STATUS_NETWORK_NAME_DELETED`.
  - Every refusal leaves no tree, no ID in the `FileId` table and no `TreeMade`.
- **Tests:**
  - The Samba captures of both commands, `IPC$` and the unknown share (unit): catches a field at a
    wrong offset.
  - A table of session kind by share policy, `IPC$` and an unknown share included, on `memory.New`,
    and the recorded calls of a null session, none: catches a confinement read from the identity,
    which is the same for both kinds, and a share's existence shown to a null session.
  - The recorded calls of a signed-in session: none for `\\server\`, an `IPC$` connect or its
    disconnect. Catches an empty name that connects to the pseudo-root, or `IPC$` looked up as a
    share.
  - A caller with only read rights: the reply's maximal access is `Root`'s, and the tree's `Share` is
    the ID `StatFS` answers. Catches full access reported to everyone, and a tree with a zero share,
    which `Revoked` never finds.
  - Dialect by capability by cipher on an encrypting share: catches a session refused for not
    encrypting, or a client that cannot encrypt let in.
  - Each flag on the reply, at 2.1 and 3.1.1: catches a capability sent below 3.0.
  - A share asking for a Kerberos proof, connected with an NTLM identity: catches a missing
    error row, answered `STATUS_INTERNAL_ERROR`.
  - A pool with room for one tree: a second connect is refused, and connects after a disconnect, and
    after the session ends. Catches a tree nobody charges, or a charge kept past its tree.
    T9.3 checks a tree its share's removal ends.
  - The counter set just below its end: catches all-ones issued, or a wrap to 1.
  - A tree made before a re-authentication, used after it, in the later of T6.1b and E5's T5.5.
    Catches a new `Session` with an empty table.
  - `StatFS` failing after `Root` succeeded, through `vfstest.Faults`: the mapped status, no tree, no
    ID and no `TreeMade`. Catches a tree added before the last refusal.
  - A first `SESSION_SETUP` leg, then a related `TREE_CONNECT`: `STATUS_USER_SESSION_DELETED`, and no
    tree. The same after a leg of a re-authentication: connected. In the later of T6.1b and E5's T5.3.
    Catches a tree made for a session nobody signed in.
  - Connect, disconnect, connect: another ID. Catches a freed ID given again.
  - Connect, disconnect, then a related member that needs a tree: `STATUS_NETWORK_NAME_DELETED`.
    Catches a state that keeps its tree.
  - Concurrent `Add`, `Get`, `Remove` and `RemoveAll` under `-race`: catches an ID given twice, or a
    tree added to a session that ended.

### T6.2 The DCE/RPC layer

**Subtask T6.2 estimate: 5 man-days.**

- **Track:** B. **Depends on:** S2.
- **Covers:** R15 to R17.
- **Deliverables:** the bind, alter-context, request, response and fault PDUs with their
  acknowledgements; fragments both ways; the NDR reader and writer the services use; the endpoint,
  which takes bytes and a `vfs.Call`, runs a row of a `core.OpTable` and holds the reply's bytes,
  consumed by T6.3; the import test's case for `smb/dcerpc`.
- **Acceptance criteria:**
  - A request before a bind, or on a rejected context, faults and runs nothing.
  - No length or count read from the wire allocates more than the bytes that arrived.
  - A request past its bound (D9) is refused and its bytes dropped.
  - Requests on one pipe run one at a time, each with its own `vfs.Call`.
- **Tests:**
  - The captured Samba transceive, and a bind offering NDR, NDR64 and feature negotiation written by
    hand from MS-RPCE's layout: catches an answer that agrees only with our own encoder.
  - One request cut at every byte into two writes, and into fragments: catches a parser that needs a
    whole PDU in one write.
  - A request of 256 KiB, and one a byte longer: catches a bound off by one, or never checked.
  - An unknown opnum, then a known one on the same binding: catches a fault that ends the binding.
  - A bind and an alter-context asking for RPC authentication: the `bind_nak` with its reason, and the
    fault (D10). Catches a client told it is authenticated.
  - A call held in the service by a gate, with a read of the endpoint and a second request meanwhile:
    the read finds it empty at once, and the second reply follows the first. Catches a lock held
    across the call, and two replies mixed.
  - A reply longer than the client's fragment size: catches a wrong last-fragment flag.
  - Fuzz the PDU and NDR decoders: what decodes re-encodes to the same value, with no panic.
  - A seeded import of `smb/protocol` from `dcerpc`: the import test reports it.

### T6.4 srvsvc and wkssvc

**Subtask T6.4 estimate: 3.25 man-days.**

- **Track:** B. **Depends on:** T6.2; E4's T4.2. T4.3 waits for this subtask, which waits for no
  tree and no pipe.
- **Covers:** R10, R22 to R24, R32.
- **Deliverables:** the four calls as rows, each in its own file, with their NDR structs, over
  `ListShares` and `ServerNames` (O1); Samba captures of each level, added to the capture corpus.
- **Acceptance criteria:**
  - A level outside the list is `ERROR_INVALID_LEVEL`, a name not listed `NERR_NetNameNotFound`, and
    an empty one `ERROR_INVALID_PARAMETER`.
  - `ServerNames` or `ListShares` failing is `ERROR_INTERNAL_ERROR`; no name is made up.
  - A share's type is a disk; names are compared as `ListShares` spells them, without case.
- **Tests:** on `memory.New` through the endpoint:
  - A hidden, a refused and a listed share, by enumeration and by name: catches a hidden share
    disclosed by name.
  - Every level against bytes captured from Samba: catches a missing or misordered field, which
    Windows shows as an empty list.
  - Each level as a null, a guest and a signed-in session, a level of 3, and an empty name: catches
    level 2 open to a keyless caller, or closed to a user.
  - Levels 501 and 1005 of a share with access-based enumeration and of one without: catches flags
    always zero.
  - Shares past a small preferred length, and past D9's bound with no preferred length, then the
    resume handle: catches a list cut with success.
  - `identity.netbios_name` changed between two calls: catches a kept name.
  - `ListShares` failing with a delay: `ERROR_INTERNAL_ERROR`. Catches an outage shown as no shares.

### T6.1c Closing a tree's opens

**Subtask T6.1c estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T6.1b; E7's T7.2a.
- **Covers:** R11.
- **Deliverables:** the disconnect's closes: the tree's opens taken from the table in one step, one
  `Close` each, the retries on RFC 22 §6.3's backoff, and the one context, to which E11 adds its two
  calls.
- **Acceptance criteria:**
  - The disconnect succeeds whatever a `Close` answered, at most 30 s after it started.
  - An open whose `Close` failed stays with its session and ends with it.
- **Tests:** on `memory.New` with `vfstest.Faults`, in a `testing/synctest` bubble:
  - Three opens, the second answering a delay once: each closed, one after another. Catches a failure
    that skips the rest.
  - A `Close` that never succeeds: the reply at 30 s. Catches a context per open.
  - The connection closed in the middle: the closes go on. Catches a context the connection cancels.
  - A `CREATE` racing the disconnect: its open closed once, by one of them. Catches a leaked open.

### T6.3 Named pipes on IPC$

**Subtask T6.3 estimate: 5 man-days.**

- **Track:** B. **Depends on:** T6.1b, T6.1c, T6.2, T6.4; E3's T3.5; E7's T7.2a, T7.2b, T7.5b,
  T7.6b, T7.7; S4 for the loopback rows; RFC 24's rows (O3). A disconnect ends a tree's pipes through T6.1c.
- **Covers:** R12, R14, R15, R17 to R21, R29, R30.
- **Deliverables:** the endpoint field on `protocol.Open`, which is what tells a pipe; what E7's
  `CREATE`, `READ`, `WRITE`, `CLOSE` and `FLUSH` rows dispatch to, the branches written by whichever
  of the two merges second (O6); the parked `READ`; the three control codes; D9's bounds; the pipes
  ended by `Trees.RemoveAll`, and by a `TREE_DISCONNECT` through T6.1c's `closeAll`, `Trees.Remove`
  closing none. srvsvc and wkssvc are served; T6.5 adds lsarpc.
- **Acceptance criteria:**
  - The name of a pipe that is not served is `STATUS_OBJECT_NAME_NOT_FOUND`, in a
    `CREATE` and a pipe wait, as is a malformed one in a wait. A wait with a `FileId` other than
    all-ones is `STATUS_INVALID_PARAMETER`: E13's T13.1 owns that check for every such code, and T6.3 makes it for
    the wait only if it merges first.
  - A peek answers at once, on an empty pipe too: connected, the bytes waiting, no message count, and
    what fits of the bytes, which stay.
  - Parked `READ`s of one pipe are answered in the order they reached the pipe, which is the client's
    where it waits for one to be parked before it sends the next.
  - `CANCEL`, `CLOSE`, a disconnect, a `LOGOFF`, a failed re-authentication, the connection's end
    and a drain each end a parked `READ` once; the last two answer nothing (RFC 22 §16.5).
  - However a pipe ends, its bytes return to the pool and its place to the connection.
- **Tests:**
  - The §16.6 row over loopback (R21): catches an overflow status on a parked `READ`.
  - 514 pipes over loopback, a `READ` on each, as smbtorture does: 511 park and each one after is
    refused. Catches a pipe cap of 512, or a ceiling that skips parked requests.
  - A `WRITE` landing while a `READ` that found the pipe empty is being put off, forced by a gate on
    its interim: catches a `READ` nobody wakes. The look and the joining of those that wait are one
    step under the pipe's lock.
  - A `CANCEL` racing the reply, under `-race`: catches two answers, or reply bytes lost with the
    cancelled `READ`.
  - A transceive with an output buffer shorter than the reply, then a `READ` of the rest, and a
    related member after it: catches a tail dropped, or a chain ended by the overflow.
  - A pipe wait on each pipe served, with no timeout, on an unknown and a cut name,
    and with a real `FileId`: catches a wait that parks for ever.
  - A peek shorter than the reply, then a `READ` of all of it: the overflow and the full count.
    Catches a peek that takes bytes.
  - Fuzz the pipe wait's input: no panic, and no name read past the input.
  - `CREATE` to `CLOSE` with a wrapper recording service calls: `ListShares` alone. Catches a call
    made with the pipe's zero open.
  - `RemoveAll` on a session with two `IPC$` trees, a parked `READ` on one and an unread reply on the
    other, as a `LOGOFF` and as a closed connection: the pool back where it started. Catches a pipe
    that outlives its session.
  - The 1,025th pipe; a connection's bytes at 2 MiB; a guest's at 128 KiB beside a signed-in session,
    which is still served: each refused, and served after a close. Catches a bound kept for each
    session, which a client escapes by opening more.

### T6.5 lsarpc

**Subtask T6.5 estimate: 4.25 man-days.**

- **Track:** B. **Depends on:** T6.2; E4's T4.2; E4's T4.3, which has the earlier consumer; S6a for the
  lookups that succeed; the RFC 22 change of O5. The well-known names wait for O2.
- **Covers:** R25 to R28, R31, R34.
- **Deliverables:** lsarpc among the pipes `IPC$` serves; `Close`, `OpenPolicy`, `OpenPolicy2`,
  `OpenPolicy3`, `LookupSids`, `LookupSids2` and `LookupNames3` (opnums 0, 6, 44, 130, 15, 57 and 68),
  with the table of referenced domains; the bound on a session's lookups (D16).
- **Acceptance criteria:**
  - Some entries unmapped is `STATUS_SOME_NOT_MAPPED`, all of them `STATUS_NONE_MAPPED`, each entry
    in its place.
  - An error of `Find` or `Spell` other than an unknown principal is `STATUS_INTERNAL_ERROR` for the
    whole call.
  - A lookup on a handle without the lookup right is `STATUS_ACCESS_DENIED`.
  - A domain appears in the table once for each name and SID, the SID being its principals' less the
    last part.
  - An unmapped SID's entry is `SidTypeUnknown`, domain index -1 and the SID as text. MS-LSAT gives
    the domain's index where only the account is unknown; no service call answers a domain's SID, so
    that case is not told apart. Nor is it for a name whose domain alone is known (3.1.4.5).
  - A principal that has no name, as the directory's of a name the installation holds, is found by its
    qualified name, under the domain asked, and its SID is unmapped (RFC 18 §4.1).
  - A session's lookups past D16's bound fail their call and ask nothing; another session's do not.
- **Tests:** on `memory.New` through the endpoint:
  - Each call against bytes captured from Samba, or written by hand from MS-LSAT's IDL where no client
    sends it, which also seed the NDR fuzz target: catches a field misplaced on both sides alike.
  - An open for zero, for the lookup right, without it, for the most allowed and for a right to
    change the policy, each on its own pipe, then a lookup on each handle given: catches a grant
    never checked. `OpenPolicy3` at versions 1 and 2.
  - The same opens as a guest: as a signed-in session. As a null session: the lookup right refused with
    `STATUS_ACCESS_DENIED`, and a lookup on the handle `MAXIMUM_ALLOWED` gave it refused too, with no
    `Find` or `Spell` recorded. Catches the installation's accounts shown to a caller with no
    credentials.
  - A local and a directory user of one name: the bare name is the local one's, each qualified name
    its own, and a bare name only the directory has is found there. Then `identity.netbios_name`
    changed: the new spelling. Catches the order reversed, or a kept name.
  - A user, a group and an unknown SID in one call: catches a type swapped, or a shifted list.
  - The name just answered looked up again: the same SID. Catches two spellings.
  - `Find` failing with an outage, through `vfstest.Faults`: catches a real owner shown as unknown,
    which the security tab would keep.
  - A directory SID with no principal, asked by a guest session: unmapped, and none made. Catches a
    `Call` that claims more proof than the session has.
  - 1,000 names and 1,001; 1,001 SIDs, answered; and a handle of another pipe, which faults: catches
    the names' limit put on SIDs, and a handle never checked.
  - A session at D16's bound, on a pipe and by a `CREATE` with a descriptor, and another session
    beside it, over an in-memory directory that counts what it is asked. Catches a bound kept for each
    pipe, and a SID past it shown as unknown.

### T6.1d Signed and encrypted trees over loopback

**Subtask T6.1d estimate: 1.5 man-days.**

- **Track:** B. **Depends on:** T6.1b; E3's T3.4; S4b.
- **Covers:** R3 to R6.
- **Deliverables:** RFC 22 §18's §4.1 signing row, its tree connect steps, and the §4.1, §5.1
  encryption row, without their `CANCEL` steps, on E5's scripted client.
- **Acceptance criteria:** each step passes over real TCP; the reply that reports encryption goes in
  clear, and the next request in clear is refused.
- **Tests:** the rows. They catch an encryption flag stored and never read by the stage, a tree
  connect reply sealed before the client knows it must open it, and a guest let in after the share
  starts to encrypt.

## 7. Order of work

```mermaid
flowchart LR
  S2(["S2 test foundations"]) --> B["T6.1b tree connect"]
  A["T6.1a flags"] --> B
  S2 --> R["T6.2 DCE/RPC"]
  R --> V["T6.4 srvsvc, wkssvc"]
  T42(["E4 T4.2 server names"]) --> V
  V --> K(["E4 T4.3 may start"])
  B --> C["T6.1c closes"]
  T72(["E7 T7.2a, T7.2b open table"]) --> C
  B --> P["T6.3 pipes"]
  C --> P
  R --> P
  V --> P
  T72 --> P
  T75(["E7 T7.5b, T7.6b, T7.7 pipe rows"]) --> P
  T32(["E3 T3.2 Caps"]) --> B
  T35(["E3 T3.5 ioctl table"]) --> P
  O3(["RFC 24 rows, O3"]) --> B
  O3 --> P
  O5(["RFC 22 §5.2, O5"]) --> L
  S4(["S4 guest session"]) --> P
  R --> L["T6.5 lsarpc"]
  T42 --> L
  K --> L
  S6a(["S6a lookups"]) --> L
  B --> D["T6.1d signed rows"]
  T34(["E3 T3.4 encryption"]) --> D
  S4b(["S4b signed session"]) --> D
  classDef sync stroke:#888,stroke-width:2px
  class O3,O5,S2,T42,K,T72,T75,T35,T32,S4,S6a,T34,S4b sync
```

T6.1b goes before T6.2 because every file request needs a tree, and S4 needs it. T6.4 needs only
T6.2 and T4.2, so where T4.3 is the more urgent, or O3's rows are late, the two can go first.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T6.1a | 1 | none | the flags S4 and E8 wait for |
| 2 | T6.1b | 4 | PR 1, T3.2, O3 | a session reaches a share |
| 3 | T6.2, T6.4 | 8.25 | T4.2 | the RPC layer with its first calls |
| 4 | T6.1c | 1.5 | PR 2, T7.2a | a disconnect leaves nothing open |
| 5 | T6.3 | 5 | PR 3, PR 4, T3.5, T7.2b, T7.5b, T7.6b, T7.7, S4, O3 | shares listed over a real pipe |
| 6 | T6.5 | 4.25 | PR 3, T4.3, S6a, O5 | names in the security tab |
| 7 | T6.1d | 1.5 | PR 2, T3.4, S4b | the signing and encryption rows |

PR 3 runs beside PRs 1 and 2. A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **O1, the installation's name.** RFC 22 §5.2 answers `NetSrvGetInfo` and `NetWkstaGetInfo` from
  "the installation's name"; Appendix G gives them "none (adapter only)". The adapter has no name of
  its own: §4.1 reads it "through `vfs.Service`'s `ServerNames`" and keeps none. T6.4 calls
  `ServerNames`, and Appendix G's row now says so.
- **O2, well-known principals have no qualified name.** RFC 22 §16.1: "SIDs and names are spelled and
  parsed through `Service.Spell` and `Service.Find`; the adapter keeps no map of its own." RFC 18
  §4.6 gives the qualified scheme for "a local principal" and "a directory one" only, and `Spell`
  answers `ErrUnknownPrincipal` for the rest, so `Everyone` and `Administrators` would show as bare
  SIDs. Recommended: RFC 18 §4.6 gives each a qualified name, such as `BUILTIN\Administrators`, both
  ways, as Samba's table of well-known names does. It is a change to identity, not counted here.
- **O3, RFC 24 has no row for trees or pipes.** §5.1: "No component may add a queue without adding
  its row here, or to the RFC that owns it with a citation from here." D2 and D9 need rows: a
  session's trees, a connection's pipes, their bytes; and §2.3's pool has to name them. The RFC
  change comes before T6.1b and T6.3. Settled: RFC 24 §5.1 and RFC 22 §5.1 and §5.2 carry the bounds.
- **O4, §18's smbtorture row asks for more than §5.2 serves.** The row runs "smbtorture `rpc.srvsvc`,
  `rpc.wkssvc`"; §5.2 says "Every other call is answered `DCERPC_FAULT_OP_RNG_ERROR`". Read in
  Samba's `source4/torture/rpc/srvsvc.c`, the first also calls `NetConnEnum` and others, asks
  `NetShareGetInfo` for `IPC$` and for level 502, and `NetSrvGetInfo` for 102, 502 and 503.
  Recommended: §18 names the tests that must pass and lists the others as expected failures, before
  T16.3. If `NetShareGetInfo` of `IPC$` must pass, §5.2 has to add it, since `ListShares` has no such
  share.
- **O5, `LookupSids3` and `LookupNames4` should leave RFC 22 §5.2.** It lists both. MS-LSAT says of
  [each](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-lsat/678dd7ed-611b-4d94-8f5c-a06c76ae5c7e)
  [one](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-lsat/2c0e8a6d-df0f-4c77-bbeb-f7cd0f6b2361):
  "The RPC server MUST return STATUS_INVALID_SERVER_STATE in the return value if it is not a domain
  controller", and asks for Netlogon security or a domain controller's or computer's token. Its §2.1
  has clients send both over TCP. This server is no domain controller. Agreed in review (Marco). Settled: §5.2
  no longer lists them.
- **O6, what is taken from documents still in review.** From #8932: `Capabilities.Fold` and `Names`,
  `FilesystemInfo.FileIDHigh`, and D4. From #8826 (epic 7): the rows' dispatch on the endpoint field,
  a pipe's `CLOSE` and `FLUSH`, T7.2a's method that takes a tree's opens, T7.2b's second lookup of a
  pipe, and T7.6b's and T7.7's rows. If either changes, D4, T6.1c or T6.3 follows.
- **O7, how the stages find a tree.** Epic 3 has `Route` use "the lookup `Unwrap` resolves a tree
  with" and names none; epic 5's T5.2 builds the session and does not mention trees. Under D3 the
  lookup is `Session.Trees`, which T5.2 creates and carries across a re-authentication and ends with
  `RemoveAll`; if T5.2 lands before T6.1b, T6.1b adds it there. D9's count of pipes and bytes is a
  field of `protocol.Conn`, which epic 1 opens to epic 5 and not to this one. The three documents, or
  their issues, should say so.
- **O8, a parked pipe `READ` whose pipe closes.** RFC 22 §3.3 says it ends "only as ... the pipe
  does" and gives no status. T6.3 answers `STATUS_CANCELLED`, epic 11's reading of MS-SMB2 3.3.4.17.
  RFC 22 §16.5 names it.
- **O9, what `Caps.Durable` tells.** RFC 20 §4.9 declares the field and no document its values. D15
  needs E3's T3.2 to tell durable v2, from 3.0 on, from v1. If epic 3 does not, §4.9 needs a field for
  the 3.x share capabilities.
- **O10, settled in review (Marco):** the caps of D2, every figure of D9, the empty path of D11 and its
  refusal of a guest, D12's refusal of a null session's lookups, the domain order of D13, and the bits'
  condition of D15, provided O9 is answered.
- **O11, two forms of a name that `Find` does not know.** MS-LSAT 3.1.4.5, whose translation
  `LookupNames3` follows, says of a qualified name that "the domain name MUST match the Domain NetBIOS
  Name column or Domain DNS Name column", and that a user principal name SHOULD match too. The service
  compares the domain with NetBIOS names alone and searches the directory by account name, so
  `corp.example.com\alice` and `alice@corp.example.com` are both unmapped. Owner: RFC 18 §4.6, and
  `Find` after it; T6.5 passes the name on as sent and changes nothing.
- **O12, settled: an unsigned `TREE_CONNECT` at 3.1.1** is `STATUS_ACCESS_DENIED` and the connection
  stays open, as RFC 22 §4.1 has for any unsigned request. [MS-SMB2
  3.3.5.7](https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-smb2/652e0c14-5014-4470-999d-b174d7b2da87)
  has the server disconnect, but a session that requires signing, which every one with a key does here,
  is refused before that by 3.3.5.2.4. Samba's order is the same: `smbd_smb2_request_dispatch` checks
  a required signature first, so `require_signed_tcon` acts only where signing is optional.
