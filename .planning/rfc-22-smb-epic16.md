# Epic 16: SMB adapter v2 E2E green

**Sources:** [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §18: its release goal, "Where each check runs", "What must not stand in" and suites paragraphs, and the rows that need the composed node, a restart, a real client or both adapters, listed one by one in §3; §2's workload; §16.6's rows "§16.4 NLM against an SMB byte-range lock", "§16.4 SMB deny-write against an NFS write open" and "§16.4 persistent state". [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §6.10's pipeline and end-to-end benchmarks for SMB, §7.4, and §7.5's SMB halves. [RFC 19](../docs/internals/rfcs/rfc-19-authorization.md) §9's rows through both adapters. From the RFC 21 implementation plan's deferral ledger, the rows it gives this plan: its epic 16's T16.6, T16.9, T16.10 and T16.11. From the RFC 23 implementation plan's, epic 8's e2e rows over SMB ([RFC 23](../docs/internals/rfcs/rfc-23-control-plane.md) §12) and v1's deleted SMB and cross-protocol e2e tests.
Cited, not owned: RFC 22 §18's "Tests expected to fail" (the burn-down, §1.1); RFC 18 §10's SMB rows on the composed node, the RFC 18 implementation plan's epic 9's; [RFC 29](../docs/internals/rfcs/rfc-29-test-harness.md) §4.10.

**Track:** the team.

**Epic 16 estimate: 19 subtasks, 62.5 man-days.**

The SMB plan's figure is 22.5 for seven subtasks. §9, point 1, says where the difference comes from.

**Depends on:**

- **S5**, the composed node in a test, `internal/node/nodetest`, with `Faults`, `Seam`, `KV`, `Crash` and `Harness.Clock`. They exist, built for NFS's rows.
- **S6a**, sign-in against the local directory, and epic 5's layers of the stack, whose T5.3 is the first `SESSION_SETUP` that succeeds. Nothing here starts before it.
- **S6b**, sign-in against a domain, for the Kerberos and domain rows (T16.1c, T16.4b, T16.6a, T16.6c, T16.6d).
- The handlers: epics 6 to 13, each subtask naming those it needs.
- **S7** and **E15**, `dfs` serving SMB and the SMB suites turned on, for T16.3, T16.4, T16.5, the kernel mounts of T16.6 and the nightly runs of T16.7.

**Blocks:** RFC 22's release, with E15.

## 1. Goal

Epic 16 runs every row of RFC 22 that no lower layer can show, and brings every suite that speaks SMB to green.

At the end of the epic:

- on the composed node, a write that finds no room is held and then answered by its cause, a stable write survives a crash, a lost one fails the next `FLUSH`, and a persistent open survives a restart where a durable one does not;
- a file reached over SMB and over NFS has one set of locks, deny modes, grants, names, times and access rules;
- a Linux kernel client extracts a tree across a restart, and Windows, macOS and Linux run their workloads over a mount;
- a domain user signs in with Kerberos and with NTLM, and a wrong password is never a guest;
- SMB's allocations per request are gated on every change, and its throughput, latency and small operations are compared with Samba every night;
- a soak under a real mount ends with nothing leaked;
- SMB's authorization gates are pinned, so that removing one shows in review;
- `smbtorture`, `smbtorture/kerberos`, `wpts`, `clients` with its options and `fs-fuzz` pass every test outside RFC 22 §18's "Tests expected to fail".

### 1.1 In scope

The rows of §3. The pipeline micro-benchmark, the nightly runs and the soak. The pins.

**T16.3, the burn-down** of `smbtorture`, `smbtorture/kerberos`, `wpts` and `fs-fuzz`, keeps the number the plan gave it, which other documents cite. It is planned after E15 and not counted here: what fails is known only once E15 turns the suites on (D8). It starts from what the other documents hand it:

- `smb2.lock`, `smb2.notify`, `smb2.compound`, `smb2.lease`, `smb2.oplock`, `smb2.durable-open`, `smb2.durable-v2-open`, `smb2.replay` and `smb2.ioctl`, the smbtorture halves of §18's rows;
- `smb2.session` and the Kerberos option for re-authentication and an expired session (epic 5's R46 and R47);
- `rpc.srvsvc`, `rpc.wkssvc` and the credit tests (epic 6), `rpc.witness` staying a (cluster) row;
- `smb2.getinfo`, `smb2.setinfo`, `smb2.dir` and `smb2.streams` (epic 8);
- the anonymous session's encryption case, which shows whether RFC 22 §4.1's keyless null session holds (epic 5's §9, point 9);
- the smbtorture tests of the snapshots and control codes epic 13 hands it.

### 1.2 Out of scope

| Item | Owner |
| --- | --- |
| Turning the suites on: `smbtorture`, `wpts`, `clients`, `fs-fuzz`, the SMB scenarios of `e2e/system` and the SMB half of `perf-night` | E15 |
| Every step that needs a second node (RFC 22 §18's list) and Witness | the cluster stage |
| The move steps of "§6.3, §16.5 freeze" and "§9.4 loss reaches `FLUSH`" | RFC 27's plan (a row of the SMB plan's §6.5 deferral ledger) |
| "§16.5 remote outage on reads", and the steps of "§16.5 full journal", "§16.5 delay causes" and "§16.5 end of file" that need a store out of reach, or one that refuses a put, on the composed node | that ledger's row "T16.1's remote outage on reads", which names these steps too |
| "§2 profile containers" through a Windows client with FSLogix in a domain, its sign-in storm and its hour of overwrites with a node failed in the middle | that ledger's row "The profile-container run"; T16.2c and T16.7c run its I/O without Windows |
| v1's deleted SMB and cross-protocol e2e tests, test by test | nobody: each behaviour is a row of RFC 19, 20, 22 or 23, and §3 runs the rows |
| §18's §15 rows, Previous Versions | that ledger's row "T13.4" |
| Wire tests against Samba and Windows | E14; RFC 20 Appendix C |
| RFC 18 §10's SMB rows: re-authentication, expiry, "disable takes effect" for one adapter alone | the RFC 18 implementation plan's epic 9 |
| RFC 19 §9's rows with no step over a mount: "§2.3 deny-only", "§2.4 generic rights", "§2.8 no partial set", "§2.8 lookup failure", "§3.1 `via`", "§3.3 walk and maximal access", "§3.4 maximal access" | the walk's own tests in `pkg/metadata` and `internal/vfs`, E12 for the descriptors, E14 for the answers of a Windows server |
| Fixing a defect a row finds | the epic that owns the command |

### 1.3 Names used here

- **E4:** authentication. **E5:** sessions and the scripted client, `adaptertest/smbclient`. **E6:** trees, `IPC$` and the RPC services. **E7:** opens and the data path. **E8:** names, attributes and information classes. **E9:** leases, breaks and held requests. **E10:** durable handles and replay. **E11:** locks and change notification. **E12:** security descriptors and quotas. **E13:** control codes and copies. **E14:** the wire tests. **E15:** the integration with the node.
- **S5:** the composed node in a test. **S6a:** sign-in against the local directory. **S6b:** sign-in against a domain. **S7:** `dfs` serves SMB.
- **S1:** in a quoted RFC row, the primary node of the example.
- **`memory.New`:** the real service over content and metadata kept in memory, which the adapter's own tests use.
- **NFS's epic 16:** `.planning/rfc-21-nfs-epic16.md`, whose rows on the composed node are the model here.
- **ditto**, **bench:** the two dedicated hosts.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | T16.1a to T16.2c, T16.6a, T16.6b | These rows run in `unit` under `-race`, on the composed node. The large steps run in a cell without it ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | none | Nothing here decodes a peer's bytes. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T16.1a to T16.1c, T16.5a, T16.7c | No series is added. Rows read the series the RFC's row names. |
| rule 4, Leaks, allocations and profiles | T16.1a to T16.2c, T16.6a, T16.6b, T16.7a, T16.7c | Every row on the composed node ends with `adaptertest.CheckLeaks`. T16.7a is the allocation gate. |
| rule 5, Known failures shrink | T16.3, T16.5a, T16.5b | A test that turns green leaves its `known.yaml` in the same change. |
| rule 6, v2 ignores v1 | all | The rows come from the RFCs. |
| rule 7, Real dependencies for properties of those dependencies | all | Badger and the journal on a real disk for durability; Linux's, Windows's and macOS's own clients; Samba's domain controller for sign-in. |
| rule 8, Translate, never decide | none | No handler is written here. |
| rule 9, Code comment conventions | T16.1a, T16.4a, T16.7b, T16.7c | §4 names each marker ([Code comments](../CLAUDE.md#code-comments)). |
| rule 10, A test must be able to fail | all | D1 drops a row that a cheaper layer already holds ([Verifying a change](../CLAUDE.md#verifying-a-change)). |
| rule 11, A symbol is exported only if an interface uses it | T16.7b | `bench/ditto/smbops` is a program. The rest is test files and scripts. |
| rule 12, Each subtask creates only what it declares | all | A helper lands with the first row that needs it. |
| rule 13, Nothing deferred is lost | all | §1.2 names each owner; T16.3 is D8. |

## 3. Requirements

A row marked "test row" is one of the RFC's own; its steps are the RFC's and are not repeated here. Where only part of a row is this epic's, the requirement says which part.

### 3.1 Requests held for want of room, and answered by cause

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | "§16.5 full journal", its steps on a node with no remote store: a `WRITE` that finds the journal full, or its share at the share's journal limit, is `STATUS_PENDING` and succeeds once room returns, past `recall_timeout` too; past `pending_timeout` it is `STATUS_DISK_FULL`; a quota exceeded (user, project or share) is `STATUS_DISK_FULL` at once | test row | RFC 22 §18, §16.5 | T16.1a |
| R2 | "§6.3, §16.5 freeze", its first step: a `WRITE` to a frozen share is `STATUS_PENDING` past `recall_timeout` and succeeds when the freeze ends (D3) | test row | RFC 22 §18 | T16.1a |
| R3 | "§16.5 delay causes": a hold by a freeze, a clone, a full journal and a store stall end `STATUS_FILE_NOT_AVAILABLE`, `STATUS_FILE_LOCK_CONFLICT`, `STATUS_DISK_FULL` and `STATUS_IO_DEVICE_ERROR`; a clone whose own batches meet a store stall holds a write past `recall_timeout` and ends it `STATUS_IO_DEVICE_ERROR` at `pending_timeout` | test row | RFC 22 §18 | T16.1a |
| R4 | "§6.3, §16.5 grace": during a restarted node's grace, a `CREATE` for a file nobody held is `STATUS_PENDING` past `recall_timeout` and succeeds once grace ends, and is never `STATUS_FILE_NOT_AVAILABLE` before grace's end plus 35 s | test row | RFC 22 §18 | T16.1b |
| R5 | "§3.3 credits under a hold", both halves: behind a store stall, with the hold pool filled by a second connection, where past 256 held requests or 32 MiB a further write is `STATUS_INSUFFICIENT_RESOURCES` at once and `adapter_hold_refusals_total{protocol="smb"}` rises, and behind a clone with 511 requests pending, where an interim withholds the credits the client's balance can spare | test row | RFC 22 §18, §3.3 | T16.1b |
| R6 | "§3.3 multi-session host through a freeze *(1 node)*": 40 sessions of one connection, their writes held through a freeze of 20 s and a store stall of 30 s, all succeed, `adapter_held_requests` past 256 and `adapter_hold_refusals_total{protocol="smb"}` unchanged | test row | RFC 22 §18 | T16.1b |
| R7 | "§16.5 share cap on a profile share *(1 node)*": the same host alone on its share, past three quarters of the receive pool: no `STATUS_INSUFFICIENT_RESOURCES`, `memory_pool_refusals_total{reason="share_cap"}` unchanged | test row | RFC 22 §18 | T16.1b |
| R8 | "§16.5 share removal": a share removed under a tree, a pending `CHANGE_NOTIFY`, a waiting lock and a held write: `STATUS_NOTIFY_CLEANUP`, `STATUS_NETWORK_NAME_DELETED` for the others, and another share's tree on that connection unaffected. The share is removed through the API, the step E11's own row can't take | test row | RFC 22 §18 | T16.1b |

### 3.2 Answers that turn on the node's own state

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R9 | "§6.3 fence and budget": after a break times out, no lease is offered for 90 s and one is after; at the grant budget no lease is offered, every lease held is kept, and one is offered again once the count falls. The client lets the break time out: one that always answers can't fail the row | test row | RFC 22 §18, §6.3 | T16.1c |
| R10 | "§13, §9.5 through the handle", its refused deferred unlink: the `CLOSE` succeeds, the file stays, `vfs_deferred_unlink_refusals_total` rises by one | test row | RFC 22 §18 | T16.1c |
| R11 | "§4.1 ticket addresses" | test row | RFC 22 §18 | T16.1c |
| R51 | RFC 19 §9's "§3.4 what an open holds", which is SMB's alone: an NFS mount has no handle whose rights a caller chose | test row | RFC 19 §9 | T16.1c |
| R12 | "§10 FSCTLs", its running copies: a write into the source of a running 512 MiB duplicate-extents gets an interim `STATUS_PENDING` and succeeds only after the clone, which equals the source before the write; one byte over `clone_max_len` is `STATUS_INVALID_PARAMETER`; under a copychunk of 4 GiB no write to the source waits longer than one chunk | test row | RFC 22 §18, §10 | T16.1d |

### 3.3 Durability and state across a restart

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R13 | "§9.4 stability": write-through appends are all answered with the metadata store stalled; a write-through overwrite of committed bytes, and an unstable one followed by `FLUSH`, get no success before the write's existence commits | test row | RFC 22 §18, §9.4 | T16.2a |
| R14 | "§9.4 loss reaches `FLUSH`", its steps before the move: the next `FLUSH` on each of two opens is `STATUS_IO_DEVICE_ERROR` and the one after succeeds; an open reconnected before it flushed still fails once | test row | RFC 22 §18, §9.4 | T16.2a |
| R15 | "§6.4 durable across primary loss": after a crash the reconnect of a durable open is `STATUS_OBJECT_NAME_NOT_FOUND`; after a lost connection alone it succeeds and every write reads back | test row | RFC 22 §18, §6.4; RFC 20 §7.5 ("§3.2 reconnect") | T16.2a |
| R16 | "§6.4, §9.4 stable on persistent": on a continuously available share, 10^4 random 64 KiB writes without write-through on a persistent open, a crash at a random moment, and every acknowledged write reads back; the mode reads write-through before and after a `SET_INFO` that clears it | test row | RFC 22 §18, §9.4 | T16.2a |
| R17 | A durability test never flushes before the crash: the writes that count are the ones not flushed | MUST NOT | RFC 22 §18 ("What must not stand in") | T16.2a, T16.2c |
| R18 | "§4.3 session after a restart *(1 node)*", on the node's own epoch; T10.5 runs the row on `memory.New` | test row | RFC 22 §18, §4.3 | T16.2b |
| R19 | "§16.4 persistent state": a restart under a persistent open with a lease and locks, and the open, lease and locks as left; a delete-on-close open whose client is revoked is released and its delete runs | test row | RFC 22 §16.6; RFC 20 §7.5 ("§3.2 reconnect") | T16.2b |
| R20 | "§6.5 replay", its lock step: on a persistent open a `LOCK` with a lock sequence, the node lost before the reply, the replay succeeds and one lock is held | test row | RFC 22 §18, §6.5 | T16.2b |
| R21 | "§6.4 client and name", its byte-range lock step and its `SET_INFO` and `QUERY_INFO` `Mode` steps; and "§16.4 granted access"' last step, `FileAccessInformation` through a reconnected open as the `CREATE` granted it | test row | RFC 22 §18, §6.4, §16.4 | T16.2b |
| R22 | "§2 profile containers", its I/O without Windows: random 64 KiB overwrites of a container through one leased, persistent handle, a crash in the middle, every acknowledged write read back; a connection lost for 10 s and the handle taken back; then a truncate by 20 % through that handle, read back cold and equal to the expected prefix | test row | RFC 22 §18, §2 | T16.2c |

### 3.4 Real clients

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R23 | RFC 20 §7.5 "§3.1 drain", its SMB half: a source tree extracted onto an SMB 3.1.1 mount across a drain and a restart equals a local extraction | test row | RFC 20 §7.5 | T16.4a |
| R24 | RFC 20 §7.5 "§6.1 slow client": A reads 1 GiB over SMB and stops reading its socket; B's `GETATTR` p99 stays within 2 times its unloaded p99; A's connection closes after the write deadline | test row | RFC 20 §7.5 | T16.4a |
| R25 | "§3.2 create admits nobody", "§3.5 grants"' admission half and "§5.1 roles grant nothing" over SMB, by NTLM and by Kerberos, the bootstrap administrator's own mount among them | test row | RFC 23 §12 | T16.4a, T16.4b |
| R26 | "§6.1 generic rights", its `mount.cifs` steps | test row | RFC 22 §18, §6.1 | T16.4a |
| R27 | RFC 20 §7.5 "§4.4 Kerberos and AD", its SMB steps: a domain user with no local account signs in with Kerberos and with NTLM, each session's principal and SIDs as expected, the SIDs shown by a file only one of the user's domain groups may read; a wrong password is a logon failure, never a guest session; after the keytab is rotated a new sign-in succeeds while the first session stays | test row | RFC 20 §7.5 | T16.4b |
| R28 | The drain check runs after every merge, the rest of RFC 20 §7.5 nightly | MUST | RFC 20 §7.5 | T16.4a, T16.4b |
| R29 | The platform clients, Linux at 3.1.1 and at 2.1, macOS and Windows, run their workloads over a mount, and pass, but for macOS's `xattr.sh` while the store creates no named stream (D10) | MUST | RFC 22 §18 (release goal) | T16.5a |
| R30 | §18's rows that need Windows itself: a persistent handle asked on a continuously available share ("§3.1 capabilities"); Explorer and `robocopy /COPY:DT /IS` overwriting another member's file ("§6.1 times through an open"); a delete and a rename by a group member ("§6.1 delete through the parent"); `robocopy /B /SECFIX` ("§11 backup intent"); a copy between namespaces ("§10 FSCTLs"); a large copy finished though the node was killed and started again in the middle ("§4.3, §6.4 reconnect") | test row | RFC 22 §18 | T16.5a |
| R31 | The SMB scenarios of `e2e/system`, the profile container among them, pass at their registered sizes | MUST | RFC 22 §18 (suites) | T16.5b |
| R32 | A run that lacks what it needs fails: it is never counted as passed | MUST | RFC 29 §2 (R10) | T16.4a, T16.4b, T16.5a, T16.6c, T16.6d |

### 3.5 One file over SMB and NFS

R33 to R41 name the RFC 21 implementation plan's epic 16's row where it wrote one: that document states the row's NFS side, and this epic writes the whole test (D4).

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R33 | An NLM lock and an SMB byte-range lock over one range, in each order: the second refused; an SMB write into the NLM range admitted, an NFSv3 write into the SMB range refused; NFSv4's `LOCK` and `LOCKT` name an SMB holder as client 0 with an empty owner | test row | RFC 22 §16.6; RFC 21 §13; NFS's epic 16 R43, R46, R47 | T16.6a |
| R34 | Deny modes both ways: an SMB open sharing only read against an NFSv4 open for write, an NFSv3 `WRITE` and an NLM share; an NFSv4 deny-write open against an SMB `CREATE` for write | test row | RFC 22 §16.6; RFC 20 §7.4; NFS's epic 16 R44, R46, R48 | T16.6a |
| R35 | An NFS open or lock that conflicts with an SMB grant breaks it first, handle caching before a denial, and is answered retry meanwhile | test row | RFC 22 §18 ("§6.3 handle before sharing, NFS", "§6.2, §6.3 leases"); RFC 20 §7.4; NFS's epic 16 R45, R48 | T16.6a |
| R36 | A rename over NFS of a directory marked delete on close over SMB is refused as the service refuses it, and the read-only marker set over SMB holds against NFS until SMB clears it | test row | RFC 20 §7.4; RFC 21 §13; NFS's epic 16 R48, R50 | T16.6a |
| R37 | A quiesced share and a netgroup-restricted one are refused at `TREE_CONNECT`, as on every NFS entry path. The quiesced one gets no interim: it is answered once, `STATUS_FILE_NOT_AVAILABLE` at `pending_timeout`, or served if the share is resumed before | test row | RFC 20 §7.4, §4.10; RFC 22 §16.5 | T16.6a |
| R38 | "Disable takes effect" on both adapters: one user with an SMB session and an NFS context, both over Kerberos, served before the `State` is applied and refused after, while another user as old is still served | test row | RFC 18 §10; NFS's epic 16 R67 | T16.6a |
| R39 | "§8 notify", its NFS steps: a change made over NFS reaches an SMB watch, with the name as a listing spells it, but for a regular file's attributes or data changed through no open made by name; the watched directory removed by an NFS `RMDIR`, or by an NFS rename over it, completes the request `STATUS_DELETE_PENDING` | test row | RFC 22 §18, §8 | T16.6b |
| R40 | Names, both ways: "§12.3 names" and "§12.4 symlink targets", their NFS steps, and "§13 rename", a directory renamed with a file below it open over NFS | test row | RFC 22 §18 | T16.6b |
| R41 | Attributes, both ways: "§9.3 timestamps" (`ctime` moves after an SMB client sets all four times to -1), "§9.3 allocation" (`space_used` unchanged), "§9.1 file ids" (no 8 bytes of the NFSv3 handle's `FileID` appear in an SMB file id), "§16.3 attributes at a create" (an NFSv4 `OPEN` that truncates a hidden file), "§6.1 times through an open" and "§6.1 delete through the parent", its rename too, their NFS steps | test row | RFC 22 §18; NFS's epic 16 R49 | T16.6b |
| R42 | "§11 SACL" and "§11 owner entries", their NFSv4 halves | test row | RFC 22 §18, §11 | T16.6c |
| R43 | RFC 19 §9's rows on modes and ACLs, through an NFS and an SMB mount of one share: "§2.3 well-known matching", "§2.3 kinds", "§2.7 stored order", "§2.8 server-built lists", "§2.8 count", "§4.1 what a mode bit grants", "§4.1 shown is evaluated", "§4.2 the two identities", "§4.2, §4.3 the group bits are a mask", "§4.3 the merge raises no allow a deny follows", "§4.2 everyone-like principals", "§4.4 inheritance", "§4.4 create-time ACL", "§5.2, Z8 round trip", "RFC 22 §11 fold", "§5.2 deleted principal", "Z1, §2.4 masks", "Z9", "Z11" | test row | RFC 19 §9; NFS's epic 16 R51 | T16.6c |
| R44 | A round trip goes through the store between the write and the read, never through the translation alone, and a check on the mode-only path stands in for none on the ACL path, nor the reverse | MUST NOT | RFC 19 §9 ("What must not stand in"); NFS's epic 16 R53 | T16.6c |
| R45 | RFC 19 §9's rows on evaluation, through both mounts: "§3.2 ceiling", "§3.1 read-only cause", "§3.1 through an open", "§3.1 creating open", "§3.1 order", "§3.1 sticky", "§3.1 traverse", "§3.4 privilege in access queries", "§3.5 system security", "§3.6 audit selection", "§3.7 access-based enumeration" | test row | RFC 19 §9; NFS's epic 16 R52 | T16.6d |

### 3.6 Benchmarks, soak and pins

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R46 | SMB's whole pipeline over loopback against a null service, on a signed 3.1.1 session: allocations per request, and per record for a chain, equal a checked-in number that may only fall; at trace ratio 0.01, with `Deps.TraceIDs` returning only IDs the ratio rule rejects, they equal tracing off's; ns per request are reported on every change and gate nothing; each record starts one goroutine and leaves none | bound | RFC 20 §6.10 | T16.7a |
| R47 | Every night on a dedicated host, against Samba: `QUERY_INFO` per second on one connection and on the node, by the scripted client; 1 MiB sequential reads and writes on one connection and on four, by the kernel client, four mounts until T5.6 gives one mount four; 4 KiB writes per second at half the request budget and the p99 of one beside them, in order and at random offsets. Tracked, never gated | MUST | RFC 20 §6.10 | T16.7b |
| R48 | The same night measures what the SMB plan's simple choices wait on: opens per second, alone and in a chain with `QUERY_INFO`; a listing of 10^4 entries; the profile container's shape on a sealed session, with its truncate; one conflicting `CREATE` against 1, 16 and 64 lease holders; 8 MiB transfers at 512 credits; many connections at full credits against the hold pool | SHOULD (adopted) | the SMB plan's T16.7; RFC 22 §3.3 (credits, the hold pool); RFC 20 §5.5 (the sealed session) | T16.7b |
| R49 | Under a real mount's traffic no error is unmapped and no handler panics; once it ends, the pools hold nothing and the goroutines are back at their start | invariant | RFC 20 §9 (A7, A18) | T16.7c |
| R50 | SMB's authorization gates, and the tests of RFC 22 §18's rows that stand for RFC 20's (its §4.4, §4.6 and §4.7), are named in `test/required-tests.json`, and every SMB allocation gate runs in `unit/adapter-allocs` | MUST | RFC 20 §6.10; the RFC 20 implementation plan's deferral ledger | T16.8 |

## 4. Decisions this epic takes

**D1. A row runs on the composed node only where the node decides its answer.** The journal, the store on disk, a restart, a setting reaching the adapter, a domain: these need the node. A row whose answer is the service's alone runs over the scripted client on `memory.New`, which is the same service, in `internal/adapter/smb`; one that E6 to E13 already run there is not run again. "§16.3 read-only attribute" is dropped for that reason: T8.8 runs all its steps, and nothing beneath the service changes one. "§16.5 setting up without an interim" is E5's `TestASlowSetupIsAnsweredOnce` (its R63, T5.8), "§5.1 access-based enumeration" E8's T8.6, and cancel and order E11's and E9's loopback rows. Prior art: NFS's epic 16 leaves its handlers' `memory.New` halves where they are. No marker: the test's package says it.

**D2. A row whose checks are statuses on the wire runs in process; a kernel client runs where the row checks what the client does.** So RFC 20 §7.5's reconnect runs in process, and its cancel and order do already (D1). A Linux mount never shows the status it got, and can't send a `CANCEL` on demand. Prior art: NFS's epic 16's D1, which RFC 21 §13 now states. RFC 20 §7.5's opening sentence says "Kernel clients"; §9, point 2, proposes the sentence that allows this.

**D3. The freeze is a quiesced share.** The node has no move yet, so nothing else freezes a share. An administrator's quiesce answers the same `Delay` with the cause "frozen", through the same hold, until `:resume`. Its bound is another: a move's freeze names its end, and a request is held to that end plus 35 s, while a quiesce names none, and a request still held at `pending_timeout` is `STATUS_FILE_NOT_AVAILABLE` (RFC 22 §16.5). The bound that follows a freeze's end is T9.5's row. *Marker:* `decision:` in `smb_holds_test.go`, withdrawn when RFC 27's move can hold a share for real.

**D4. A row through both adapters is one test, and this epic writes it whole.** NFS's epic 16 agreed that the first of the two epics to reach a row writes both sides, and then handed its share over because the node served no SMB. Its scripted clients and helpers in `internal/node` are used as they are.

**D5. The container is 1 GB here, on every change; its 30 GB run is a scenario.** What a crash or a truncate loses does not depend on the size, and the seed moves the crash. `92-smb-fslogix-container`, at 30 GB over a mount, is the one large run of the night (T16.5b). A second one here would run the same shape twice a night on the same host.

**D6. SMB's night is a cell of its own, `smb-night`** (pending Q1). It has the shape of `nfs-night`: one share from DittoFS and one from Samba, in an order swapped by date, `night.sh`'s own start and mount, and `score.py` scoring it apart from the other figures. The plan put these runs in a step of `night.sh`. Since then NFS's runs met the same choice and took a cell, because a step that overruns fails the whole night. The run on an encrypted session needs encryption allowed, which `night.sh` turns off for its own figures. *Marker:* `decision:` at the script's depth of requests in flight, as `nfs_night.sh` has.

**D7. The slow client's bound has a floor.** On loopback an unloaded p99 is tens of microseconds, where the scheduler alone doubles it. The test takes the larger of twice the unloaded p99 and 10 ms: a worker blocked on A's socket holds B for seconds. *Marker:* `ponytail:` at the floor; drop it if the test moves to a quiet host.

**D8. The burn-down is planned after E15.** Its size is the number of failures in four suites that don't run yet. Prior art: NFS's epic 16's D7.

**D9. The soak is a test under the `stress` tag**, `TestStressSMBSoak`, beside `TestStressNFSSoak`: an SMB 3.1.1 mount under `fio` and untars for 20 minutes, then idle, with a second scripted client that keeps a container open, breaks a lease and reconnects a handle now and then, since a mount does none of the three. It reads the node's own metrics. *Marker:* `ponytail:` at its length, as NFS's has.

**D10. macOS's `xattr.sh` stays a known failure until the store creates named streams.** `mount_smbfs` keeps an extended attribute in a named stream of the file where the volume reports `NAMED_STREAMS`, as RFC 22 Appendix E.2 has it, and the store neither lists nor creates one: the first row of the SMB plan's §6.5 ledger. So the test fails at its first `xattr -w`. Its entry is `fix: planned` and names the issue of that row, which T16.5a files if none is open by then; `files.sh` passes on macOS without it. Clearing the flag until then would have the client write `._` files, which a later server shows as files of their own.

## 5. Target tree

```text
internal/adapter/smb/
  service_rows_test.go            T16.1c  the refused unlink, the grant budget (D1)
  pipeline_bench_test.go          T16.7a  the pipeline benchmark and its gates
  testdata/pipeline-allocs.txt    T16.7a  the checked-in counts
internal/node/
  smb_node_test.go                T16.1a  the node with SMB on, a signed session, an open
  smb_holds_test.go               T16.1a, T16.1b  holds, causes, grace, credits, share removal
  smb_fence_test.go               T16.1c  the 90 s fence
  smb_addresses_test.go           T16.1c  ticket addresses
  smb_copies_test.go              T16.1d  running clones and copies
  smb_durability_test.go          T16.2a  stability, loss, durable and persistent opens
  smb_restart_test.go             T16.2b  session, state, locks and mode across a restart
  smb_container_test.go           T16.2c  the container at 1 GB (D5)
  crossproto_test.go              T16.6a  locks, deny modes, grants, share entry, disable (D4)
  crossproto_names_test.go        T16.6b  notify, names and attributes
test/e2e/
  smb_kernel_test.go              T16.4a  drain, slow client, generic rights
  smb_kerberos_test.go            T16.4b  a Kerberos mount across a keytab's rotation
  admission_smb_test.go           T16.4a, T16.4b  RFC 23's admission rows
  crossprotocol_acl_test.go       T16.6c  RFC 19 §9, modes and ACLs
  crossprotocol_eval_test.go      T16.6d  RFC 19 §9, evaluation
  stress_smb_test.go              T16.7c  the soak (D9)
  helpers/mount.go                T16.4a  MountSMB beside MountNFS
test/integration/ad-dc/
  smb_signin_test.go              T16.4b  a domain user over SMB, by Kerberos and by NTLM
test/clients/
  windows.ps1                     T16.5a  the rows that need Windows itself
bench/ditto/
  smb_night.sh, smbops/main.go    T16.7b  the night and its scripted client (D6)
  score.py                        T16.7b  smb-night scored apart
test/suites.yaml                  each subtask registers the cell it adds
test/required-tests.json          T16.8   SMB's gates, and T16.6a's refusals
```

## 6. Subtasks

### T16.1a Holds by cause on the composed node

**Subtask T16.1a estimate: 4 man-days.**

- **Track:** the team. **Depends on:** S5, S6a; T5.8, T7.6, T9.5 and, for the clone's step, T13.2b.
- **Covers:** R1, R2, R3.
- **Deliverables:** `smb_node_test.go`: a `nodetest` node with SMB on, a session signed in with a local user's password, a tree and an open, over E5's scripted client. Every later row in `internal/node` uses it. `smb_holds_test.go`: the rows, with the journal filled, limited and freed as NFS's rows do it, a quiesce for the freeze (D3) and `KV()` for the store's stall.
- **Acceptance criteria:**
  - Each hold sends one interim `STATUS_PENDING`, outlives `recall_timeout`, and ends with success or with the status R3 gives its cause.
  - No hold by a freeze is ever `STATUS_DISK_FULL`.
  - A quota is answered at once, with no interim.
- **Tests:** at the reply the client reads: the full journal and the share's limit, freed before and after `recall_timeout` (catches a deadline chosen by operation and not by cause); each of the four causes past its hold (catches a cause lost between the engine and the error table); each quota (catches a quota held as a full journal is). The faults are fault wrappers around the real store and journal.

### T16.1b Grace, credits, a multi-session host and share removal

**Subtask T16.1b estimate: 4.5 man-days.**

- **Track:** the team. **Depends on:** T16.1a; T9.5, T10.2, T11.3, T11.4, and T13.2b for the credits behind a clone.
- **Covers:** R4, R5, R6, R7, R8.
- **Deliverables:** the rest of `smb_holds_test.go`. The 40 sessions are one fixture and one test for R6 and R7. They write sparse files of 4 GiB, so the row costs the bytes it writes, not their size.
- **Acceptance criteria:**
  - Through a hold every request the client may send is answered, its balance never reaches zero, and the credits are granted once, in the interim or in the final reply.
  - The other tree and the other connection keep working through each hold.
- **Tests:** grace with a persistent open as the state to reclaim (catches a pending open failed at `recall_timeout`); the hold pool filled by another connection, and one write more than the 256 held or the 32 MiB (catches held requests outside the bound, and one refused with no count); 511 writes behind a clone, each interim's credits and the last credit's own request read (catches credits withheld until the client can send nothing, or granted twice); the multi-session host through a freeze and a stall (catches a cap per connection that fails a host's writes); the share cap with one share active (catches a cap that binds with nobody to share with); a share removed through the API under all four waiters (catches a waiter left behind).

### T16.1c The fence, the budget, a refused unlink and ticket addresses

**Subtask T16.1c estimate: 2.75 man-days.**

- **Track:** the team. **Depends on:** T16.1a; T4.3, T8.3, T8.5, T9.2, T9.4, T12.4, and S6b for the ticket addresses.
- **Covers:** R9, R10, R11, R51.
- **Deliverables:** `smb_fence_test.go` and `smb_addresses_test.go` on the node, `service_rows_test.go` on `memory.New` (D1).
- **Acceptance criteria:**
  - The fence lasts 90 s on the node's clock, and only for the client that let a break lapse.
  - A ticket with another machine's address is refused, and one with none, or a NetBIOS address only, is accepted.
- **Tests:** a lapsed break, then a `CREATE` before and after 90 s (catches a fence lost on the node, or tied to a lease period SMB doesn't have); the grant budget filled and emptied (catches a budget that takes back a lease in use); the close with the directory made immutable (catches a refused unlink lost silently); a write, a DACL and a rename through a handle opened for read data alone, by a caller the ACL gives everything, and an administrator's DACL and owner through a backup handle with and without those rights (catches a handle judged by its caller's rights, not by what it was opened with); the four tickets, issued by the test's own KDC (catches addresses ignored).

### T16.1d Copies and clones that run

**Subtask T16.1d estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** T16.1a; T13.2a, T13.2b.
- **Covers:** R12.
- **Deliverables:** `smb_copies_test.go`. Its large steps are `TestSMBCloneLarge`, in `unit/node-clone`, the nightly cell NFS's use: its `-run` becomes `^Test(NFS|SMB)CloneLarge`. The two run one after the other and each removes its files, so the cell's disk need stays. A small size runs on every change.
- **Acceptance criteria:**
  - The clone's destination equals the source before the held write, and the write succeeds after the clone.
  - No write to the source of the 4 GiB copy waits longer than one chunk takes.
- **Tests:** a write held by a running clone, the clone stopped at its commit through `KV()` (catches a clone reading a source that changes); one byte over the limit (catches the setting not reaching the check); a writer beside the copy (catches a copy that freezes its whole source).

### T16.2a Stability, loss and opens across a crash

**Subtask T16.2a estimate: 4 man-days.**

- **Track:** the team. **Depends on:** T16.1a; T7.6, T7.7, T8.4, T10.2.
- **Covers:** R13, R14, R15, R16, R17.
- **Deliverables:** `smb_durability_test.go`, on a `Faults` node: `Crash` for the primary's loss, a failed sync window for the loss, held commits for the stalled store.
- **Acceptance criteria:**
  - No acknowledged stable write is missing after a crash, and no success comes before what it promises.
  - A loss reaches each open once, a reconnected one too.
  - No test flushes before its crash.
- **Tests:** appends with the store stalled (catches an append that waits for a metadata transaction); overwrites with it stalled (catches a stable answer before the existence commit); a failed window under two opens (catches a loss told to one, or told forever); the crash under a durable open and under a persistent one (catches a durable open given back over lost writes, or a persistent write answered before the sync); the crash again after a connection lost and taken back (catches a loss of the network answered as a loss of the node); the mode read before and after a `SET_INFO` that clears it (catches a persistent open that stops writing through).

### T16.2b Sessions, locks and modes across a restart

**Subtask T16.2b estimate: 3 man-days.**

- **Track:** the team. **Depends on:** T16.2a; T8.3, T8.4, T10.2, T10.3, T11.2.
- **Covers:** R18, R19, R20, R21.
- **Deliverables:** `smb_restart_test.go`.
- **Acceptance criteria:**
  - After a restart the persistent open has its lease, its locks and its mode, and its timeout doesn't start because a new session has the old one's number.
  - A replayed `LOCK` leaves one lock.
- **Tests:** a new session with the old number, then its connection cut (catches an open named by a session ID a new process reuses); the lease and two locks read back by a second client's conflicts (catches state kept in memory only); the reply to a `LOCK` lost with the node (catches a lock sequence held only in memory); the mode set, cleared and read across a reconnect (catches a mode kept on the session's side); the byte-range lock moved to a new `ClientGuid` (catches a move that leaves the lock with the old owner); a DACL narrowed under an open, its granted access read after the reconnect (catches the caller's rights of now given for the open's); a client revoked with a delete-on-close open (catches a file left behind when nobody closes it).

### T16.2c The profile container's I/O

**Subtask T16.2c estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** T16.2a; T9.2, T10.1.
- **Covers:** R17, R22.
- **Deliverables:** `smb_container_test.go`: one test, at 1 GB in `unit` (D5). The writer keeps a map of the last acknowledged pattern of each 64 KiB piece, which is what the read back is checked against.
- **Acceptance criteria:**
  - Every acknowledged piece reads back after the crash, and a piece written twice holds the later write.
  - A connection lost for 10 s costs no acknowledged piece and no new open.
  - After the truncate, a read with no cached block equals the expected prefix.
- **Tests:** the run with its crash at a random piece, the seed printed (catches an acknowledged write lost, or an old one returned); the connection cut and the handle taken back (catches a reconnect that loses the lease or the bytes in flight); the truncate through the handle, read back after a restart (catches stale bytes past the new end, or lost ones before it).

### T16.6a Locks, deny modes and grants over both adapters

**Subtask T16.6a estimate: 4.5 man-days.**

- **Track:** the team. **Depends on:** T16.1a; T8.4, T9.2, T11.2; S6b for "disable takes effect".
- **Covers:** R33, R34, R35, R36, R37, R38.
- **Deliverables:** `crossproto_test.go`, with E5's scripted client and NFS's (`nfsclient`, and the peers, lock managers and entry node already in `internal/node`), on one share of one node (D4).
- **Acceptance criteria:**
  - Each side's status is the one its row gives, and undoing the first side's step lets the refused one succeed.
- **Tests:** at each reply: the two lock orders and the writes across them (catches a conflict decided within one protocol, or advisory locks made mandatory); deny modes both ways, NLM's shares among them; an RWH lease broken before an NFS open, `WRITE` and `LOCK` are answered (catches a refusal by a deny only a cached handle held); the rename of a marked directory; the marker set and cleared; a quiesced share and a netgroup-restricted one at `TREE_CONNECT`, as `TestShareEntryMNTIsRefused` does for `MNT` (catches an entry path that skips the share's own state, and an interim where a client expects none); bob disabled and carol not (catches a caller that outlives its disable on one side).

### T16.6b Names, changes and attributes over both adapters

**Subtask T16.6b estimate: 4 man-days.**

- **Track:** the team. **Depends on:** T16.6a; T7.5a, T8.1, T8.3, T8.5, T8.6, T8.7, T11.4, T13.3b.
- **Covers:** R39, R40, R41.
- **Deliverables:** `crossproto_names_test.go`.
- **Acceptance criteria:**
  - A name, a time and a size made on one side read on the other as RFC 22 §9 and §12 say, and no SMB file id holds 8 bytes of the store's own.
- **Tests:** files made, renamed and removed over NFS under an SMB watch (catches a change made without an open that no watcher sees, or a name spelled in two ways), and the watched directory itself removed and renamed over (catches a watch left waiting on a directory that is gone); a directory renamed over SMB under a file open over NFS; a name SMB can't spell, both ways; an absolute and a relative link target; `ctime` after four times of -1 (catches SMB's suspension freezing NFS's `ctime`); `space_used` after an allocation set over SMB (catches a reservation shown as space used); the four SMB forms of a file's id against its NFSv3 handle (catches the store's id on the wire); a hidden file truncated by an NFSv4 `OPEN` (catches an attribute lost to a client that doesn't know it); `touch -d` by a member and by the owner; a delete and a rename through a 0775 and a 0755 directory.

### T16.7a The pipeline micro-benchmark

**Subtask T16.7a estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** T3.3, T5.8, T7.5, T7.6, T7.7, T8.3.
- **Covers:** R46.
- **Deliverables:** `pipeline_bench_test.go` with `vfstest.Null` as the service: a `QUERY_INFO`, a 64 KiB `READ` and `WRITE`, and a chain of `CREATE`, `QUERY_INFO` and `CLOSE`, on a signed 3.1.1 session. Each request is encoded and signed once per run into one buffer, since a message ID can't be used twice. `unit/adapter-allocs` gains the package, and `unit` a cell `smb-pipeline-bench` beside NFS's, which reports ns per request on every change.
- **Acceptance criteria:**
  - The counts equal the checked-in ones, tracing off and at ratio 0.01.
  - Each record starts one goroutine, and none is left.
- **Tests:** in `unit/adapter-allocs`: one allocation added to a request's path fails the gate, and one removed fails it until the file is lowered. The client's own allocations are left out by measuring them against a server that answers a constant, as NFS's gate does.

### T16.4a Linux kernel client

**Subtask T16.4a estimate: 4 man-days.**

- **Track:** the team. **Depends on:** E15, S7.
- **Covers:** R23, R24, R25, R26, R28, R32.
- **Deliverables:** `helpers.MountSMB`, and `smb_kernel_test.go`: the drain, `TestSMBRestartDrain`, in `e2e/restart-drain` beside NFS's, after every merge, the option's `-run` and the `-skip` of `e2e/restart` naming both; the slow client and the generic rights in the plain cell. The slow client is the scripted one: a mount always reads its socket. `admission_smb_test.go`: the SMB columns of the admission table epic 8 of RFC 23's plan wrote for NFS, by NTLM.
- **Acceptance criteria:**
  - The extracted tree equals a local one, with the node stopped and started in the middle.
  - A's connection is closed by the server, and B is served all along (D7).
  - A new share mounts for nobody, a grant admits its holder, and no API role admits anyone.
- **Tests:** the drain (catches in-flight requests dropped, or answered with a final error); the slow client (catches a worker blocked on a socket); a group member's open, hide and delete of a 0664 file from the mount (catches minor rights given to the owner only, and a temporary name left behind); the admission table, the bootstrap administrator's mount in it (catches an open default, and an API role that reaches files).

### T16.4b Kerberos and a domain

**Subtask T16.4b estimate: 3.5 man-days.**

- **Track:** the team. **Depends on:** T16.4a; T4.3, S6b.
- **Covers:** R25, R27, R28, R32.
- **Deliverables:** `smb_signin_test.go` in `integration/ad-dc`, where RFC 20 §8.5 puts the pass-through's end-to-end half: `smbclient`, which the cell has, against the node `TestNodeSignIn` joins to the domain, by Kerberos and by NTLM. `smb_kerberos_test.go` in `e2e/kerberos`: a kernel mount across a rotation, and the admission table by Kerberos.
- **Acceptance criteria:**
  - Each session acts as the domain user's principal, with its groups, though no local account exists.
  - A wrong password never yields a session, on a share with the guest flag too.
- **Tests:** a file made by each session, its owner read back through the API (catches a session admitted under another principal); a file only a domain group may read (catches a session that carries the user's SID and not its groups'); the wrong password on both kinds of share (catches a failed handshake that becomes a guest); the keytab replaced under a mount (catches a key read once at start).

### T16.5a Windows, macOS and Linux clients

**Subtask T16.5a estimate: 3.5 man-days.**

- **Track:** the team. **Depends on:** E15.
- **Covers:** R29, R30, R32.
- **Deliverables:** `test/clients/windows.ps1`, run by `clients/windows`: R30's rows, with `robocopy` and the shell's own copy (`Shell.Application`) where a row names Explorer. `known.yaml` of `clients` and its options emptied, but for `xattr.sh` on macOS (D10).
- **Acceptance criteria:**
  - Every cell of `clients` is green with no entry outside RFC 22 §18's list but `xattr.sh`'s.
- **Tests:** the rows themselves: the node killed and started again under a large copy, `openstate_reclaims_total{kind="persistent"}` then up by its accepted reclaim, since no series counts a persistent handle granted (catches a share whose clients fall back to durable handles, and a copy that fails with the node); a member's overwrite keeping the times Windows set; the restore of owners, groups and DACLs (catches privilege that stops at the `CREATE`); a group member's delete and rename of another's file in a 0775 directory, refused in a 0755 one (catches `DELETE` decided on the file alone); a copy between namespaces that completes.
- **Estimate:** the rows and the scripts. What the four clients turn up when they first run is not in the figure (§9, point 3).

### T16.5b The SMB scenarios

**Subtask T16.5b estimate: 2.5 man-days.**

- **Track:** the team. **Depends on:** E15.
- **Covers:** R31.
- **Deliverables:** `test/scenarios`' SMB scenarios green in `e2e/system`, their entries out of its known failures, and the two selections that leave them out today removed with E15's.
- **Acceptance criteria:**
  - The merge tier runs the short ones and the nightly tier the long ones, `92-smb-fslogix-container` at 30 GB among them. `90`, `91` and `92` don't fit the 90 minutes of `e2e/system` together, so this subtask gives them the time or a cell of their own.
- **Tests:** the scenarios are the tests. Where a scenario and a Go test of this epic check the same step, the scenario stays: `docs/internals/testing-end-to-end.md` keeps a Go test for what bash can't check.
- **Estimate:** as for T16.5a.

### T16.6c RFC 19's mode and ACL rows with real tools

**Subtask T16.6c estimate: 4 man-days.**

- **Track:** the team. **Depends on:** T16.4a; T12.4; S6b for the rows that need an administrator.
- **Covers:** R32, R42, R43, R44.
- **Deliverables:** `crossprotocol_acl_test.go`: one NFS and one SMB mount of one share, users and groups made through the API, driven with `chmod`, `nfs4_setfacl`, `nfs4_getfacl` and `smbcacls`. `e2e` gains `smbclient` among its needs, for `smbcacls`. Every test is named `…CrossProtocol…`, which the option's `-run` picks, and one that needs an administrator `…Kerberos…` too: over `AUTH_SYS` nobody is one. `e2e/cross-protocol`'s `paths:` gain the files. T16.6d uses its fixture.
- **Acceptance criteria:**
  - What one tool wrote and the other wrote back unchanged is byte-equal in the first tool's reading, as RFC 19 §9 says for each list.
- **Tests:** the round trips (catches an entry left out); `chmod` to a file's own mode (catches a merge that raises an allow); 64 and 65 owner entries; the audit list with and without the right; one file with a stored ACL and one without for each row on what a mode grants (catches a check that only the mode's path passes).

### T16.6d RFC 19's evaluation rows with real tools

**Subtask T16.6d estimate: 3.25 man-days.**

- **Track:** the team. **Depends on:** T16.6c; S6b for the rows that need an administrator.
- **Covers:** R32, R45.
- **Deliverables:** `crossprotocol_eval_test.go`, the share's grant, policy and audit settings changed through the API, the audit events read from the node.
- **Acceptance criteria:**
  - Each refusal happens on both mounts where the row says both.
- **Tests:** the grant's ceiling as the file's owner; a write through an open after the grant is gone (catches authorization at open only); the sticky and traverse removals; one audit event for each refused write; the enumeration that hides over SMB and shows over NFS.

### T16.7b SMB's night

**Subtask T16.7b estimate: 4.5 man-days.**

- **Track:** the team. **Depends on:** E15, T16.7a.
- **Covers:** R47, R48.
- **Deliverables:** `smb_night.sh` and the program `smbops`, which drives E5's scripted client at fixed depths; `score.py` with `smb-night` as a comparison of its own; the cell in `test/suites.yaml` (D6). A run's length is set so that the cell fits its timeout.
- **Acceptance criteria:**
  - A night gives every point of R47 and R48 for both servers, and flags one below its 7-day median by more than its band.
  - No figure of `perf-night` or `nfs-night` moves.
- **Tests:** in `score_test.py`: a night scored apart; a night missing a point marked incomplete; every step the script writes known to the scorer. The figures gate nothing.

### T16.7c The soak

**Subtask T16.7c estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T16.4a.
- **Covers:** R49.
- **Deliverables:** `stress_smb_test.go`, and an option of `e2e` for it, `stress-smb`, as `stress-scenarios` is one (D9). `stress` keeps its line: it runs `^TestStressNFS` alone, and its 45 minutes hold one soak.
- **Acceptance criteria:**
  - It ends with no unmapped error, no panic, empty pools and the goroutines it started with. A series that is missing fails it.
- **Tests:** the assertions after the traffic (each catches a leak that one request doesn't show).

### T16.8 Pins

**Subtask T16.8 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** T16.1b, T16.1c, T16.6a, T16.7a; T4.4, T5.3, T5.5, T6.3, T8.8, T10.5, T11.5, T12.5, whose tests it names; S6b for the ticket-only share.
- **Covers:** R50.
- **Deliverables:** `test/required-tests.json` with one test for each gate: a request on no session; an unsigned request on a signed one; a plain request where encryption is required; the guest and the null session at a data share; an altered mechanism list; a failed re-authentication; an expired session; another user's durable open; the DACL, owner and SACL rights; backup intent without the grant; the audit list; a share that asks for a ticket; and T16.6a's refusals. Then the tests of the rows that stand for RFC 20's: signing, re-authentication, the expired session and ticket addresses; credits under a hold, the pending ceiling, the multi-session host, the share cap, delay causes, freeze, grace and the full journal; chains, the parked pipe `READ`, waiting locks and notification.
- **Acceptance criteria:**
  - `test/required-tests.sh` passes, and fails when a named test is renamed.
- **Tests:** none of its own: the check exists, and `allocs_cell_test.go` already fails when a package with a gate is missing from its cell.

## 7. Order of work

```mermaid
flowchart TD
  T53(["E5: a session signs in"]):::sync --> A["T16.1a Holds by cause"]
  A --> B["T16.1b Grace, credits, removal"]
  A --> C["T16.1c Fence, budget, addresses"]
  A --> D["T16.1d Running copies"]
  A --> E["T16.2a Stability and loss"]
  E --> F["T16.2b State across a restart"]
  E --> G["T16.2c The container's I/O"]
  A --> H["T16.6a Locks, denies, grants"]
  H --> I["T16.6b Names, changes, attributes"]
  HD(["E7, E8: the handlers it drives"]):::sync --> J["T16.7a Pipeline benchmark"]
  T53 --> J
  S6b(["S6b domain sign-in"]):::sync -.-> C & H & L & O
  B & C & D & F & G & I & J --> C1(["every in-process row green"]):::sync
  E15(["E15: the suites run"]):::sync --> K["T16.4a Linux kernel client"]
  K --> L["T16.4b Kerberos and a domain"]
  E15 --> M["T16.5a Windows, macOS, Linux"]
  E15 --> N["T16.5b Scenarios"]
  K --> O["T16.6c RFC 19 modes and ACLs"] --> P["T16.6d RFC 19 evaluation"]
  E15 --> Q["T16.7b SMB's night"]
  J --> Q
  K --> R["T16.7c Soak"]
  B & C & H & J --> T["T16.8 Pins"]
  E15 --> U["T16.3 Burn-down (D8)"]
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

The first half, up to the first checkpoint, waits only for a session that signs in and for each row's handlers. It needs neither `dfs` nor E15. T16.7a needs no node: it waits for signing, the scripted client and the five commands it drives.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T16.1a, T16.1b | 8.5 | none | the fixture and the held requests |
| 2 | T16.1c, T16.1d | 5.25 | PR 1 | short rows on the same fixture |
| 3 | T16.2a, T16.2b, T16.2c | 9.5 | PR 1 | what survives a crash |
| 4 | T16.6a, T16.6b | 8.5 | PR 1 | both scripted clients on one file |
| 5 | T16.7a, T16.8 | 4 | PR 2, PR 4 | the gates that run on every change |
| 6 | T16.4a, T16.4b, T16.7c | 9 | E15 | everything on a Linux mount |
| 7 | T16.5a, T16.5b | 6 | E15 | the other clients and the scenarios |
| 8 | T16.6c, T16.6d | 7.25 | PR 6 | RFC 19's rows on one fixture |
| 9 | T16.7b | 4.5 | E15, PR 5 | the night |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

**Q1. Where SMB's nightly runs go (D6), pending Lucian's answer.**

- (a) **Recommended, written in place:** a cell of its own, `smb-night`, shaped like `nfs-night`. It can overrun or fail without taking the other figures with it. It needs up to an hour of a dedicated host each night, and ditto's night is full: `perf-night` takes three to five hours, `journal-bench-data` up to 245 minutes on its nights, `nfs-night` 45 minutes. So it shares a slot with `nfs-night` on alternate nights, or goes on bench, where nothing runs on a schedule today and a nightly runner comes first.
- (b) A step inside `night.sh`, as the plan has it, held to 60 minutes. No new cell, but the SMB comparison comes back into a night that already takes three to five of its six hours, and a step cut short fails the whole of it.

Not questions:

1. **The figure is 62.5 man-days against the plan's 22.5.** The plan counted the seven headings it had. About 15 come from RFC 19 §9's rows and the rows over both adapters, which NFS's epic 16 handed over with its T16.6, T16.9 and T16.10 (11.5 there). About 9 come from rows other SMB epics left here since: credits, the fence, the lock and mode steps, the running copies. RFC 23's plan handed over its admission rows. The rest is the night's extra runs and the split of durability from restart. The plan's figure changes only if asked.
2. **Two sentences of the RFCs put these rows elsewhere.** RFC 20 §7.5 says "Kernel clients against one composed node", and RFC 22 §18's suites paragraph puts in `unit` only the rows that inject a fault below the server, and those reaching one file over SMB and NFS in `e2e/cross-protocol`. D2 and D4 run in `unit` what is answered on the wire. Proposed for both, with this epic's first pull request: "A row whose checks are statuses on the wire runs in `unit` on the composed node, driven by the scripted client." RFC 21 §13 has that sentence already. RFC 20 §8.5 also lists what no suite runs yet, the end-to-end benchmark over SMB and the wrong password among them: T16.4b and T16.7b strike each as they land.
3. **T16.5a and T16.5b are estimated without what they will find.** The clients and the scenarios have not run against v2. A defect goes to the epic that owns the command.
4. **T16.3 joins by a pull request** once E15 has run the four suites (D8).
