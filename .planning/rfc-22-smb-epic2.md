# Epic 2: SMB adapter v2 test foundations

**Sources:** [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §4.3 (one mutating call), §5.4 (golden vectors), §7.2
(handlers against a verified service); [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §12.1 and §12.3;
[RFC 7](../docs/internals/rfcs/rfc-7-namespace-metadata.md) §3.8; [RFC 14](../docs/internals/rfcs/rfc-14-open-state.md) §9.4;
[RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §3.0 and §5.4; [RFC 19](../docs/internals/rfcs/rfc-19-authorization.md) §3.4 and §3.5.
**Track:** the team; T2.4 and T2.5 in B.
**Epic 2 estimate: 4 subtasks, 7.75 man-days.**
**Depends on:** sync point **S1, SMB surface frozen** (E1: the request state T2.1 builds);
RFC 20's sync point S2 and its T6.1, both already on `develop`; for T2.5 only, **S2b**. This
document merges after #8653, the pull request behind S2b.
**Blocks:** E3, E4, E6, E7, E12, E13 and E14 through **S2, SMB test foundations in CI** (T2.1 and
T2.2); T6.1, T8.1 and T8.5 (T2.4); T9.2's directory row and T10.1's directory case (T2.5). The
stream rows of T7.5, T8.4, T8.5 and T8.8 wait for T2.5 and for the store's named streams (§9, point
3).

---

## 1. Goal

Epic 2 gives every SMB handler test the harness it runs on and the reference bytes it compares
with, and gives the service the behaviour the SMB amendments ask of it before the SMB rows that
rely on it.

**At the end of the epic:**

- a handler test runs golden SMB2 request bytes through its row against `memory.New`, compares
  the reply bytes, and fails on a second mutating call;
- `test/pcap-corpus/smb` holds Samba's captures, and the golden files cut from them are in
  `internal/adapter/smb/wire/testdata/golden/`;
- a name an NFS call gives on a `windows` share is stored in the spelling SMB shows;
- open state refuses a rename through a named stream's open, and, once S2b lands, a directory
  is granted no caching grant and no durability, and an open naming a stream is never answered
  with the file.

### 1.1 In scope

SMB's handler harness over the protocol-neutral runner in `internal/adapter/adaptertest`; Samba
reference captures and their golden files; the service's half of the private-use spelling; open
state's refusal of a stream's rename; the tests the maximal-access rules still lack; the changes to
`pkg/vfs` and the service that S2b settles.

### 1.2 Out of scope

- The handler runner, the record of mutating calls with each call's reference and answer, the
  capture cut script and the import test's entry call sites and file sizes: built by RFC 21's
  epic 2, already on `develop` and reused. Two changes are made here: the runner's reply carries
  the row's role (D2), and the runner knows the `Close` calls SMB makes outside the one-call rule
  (D5).
- The SMB2 header codec and its fuzz target: RFC 20's epic 6.
- The request state, handler set and operation table: E1.
- The scripted SMB client: E5.
- What SMB shows of a name (RFC 22 §12.3) and what it answers to a stream's rename or delete:
  E8 (T8.1, T8.5); `TREE_CONNECT`'s `MaximalAccess`: E6 (T6.1).
- The RFC text behind S2b: #8653, not this epic.

### 1.3 Names used here

- **E1**, epic 1, SMB surface: the request state, the handler set and its tables and the
  callbacks value, with stub bodies.
- **E2**, epic 2: this epic.
- **E3**, negotiation and the connection's stages; **E4**, authentication mechanisms; **E5**,
  sessions; **E6**, trees and the RPC services; **E7**, the data path; **E8**, file information and
  names; **E9**, leases and breaks; **E10**, durable handles and replay; **E11**, byte-range locks
  and change notification; **E12**, security descriptors; **E13**, control codes; **E14**, wire
  tests against Samba.
- **S1**, SMB surface frozen: E1's exported symbols no longer change.
- **S2**, SMB test foundations in CI: the harness runs a row on `memory.New`, the golden files
  cut from the corpus load, and the import test reports its seeded violations. **S2b**, the stream
  and directory RFC changes: the RFCs say a directory is granted no caching grant and no
  durability, and `OpenRequest` carries a stream's name.
- **S9**, RFC 22's invariant that SMB keeps nothing durable but the `Adapter` bytes.
- **A2, A5, A6, A7, A8, A15**: amendments and invariants of RFC 20 and of RFC 22's adapter
  contract, named where a rule or a requirement uses them: which calls are outside the one-call
  rule, a handler deciding nothing, the refusal of a stream's rename, the private-use spelling,
  bounded allocation, preconditions held by the pipeline.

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
    functions. What E1 exports is frozen at S1. A symbol `core` lacks is added to RFC 20 §4.7 first,
    by a pull request to the RFC.
12. **Each subtask creates only what it declares.** No empty package and no stub without a caller:
    no `ops/` row, `ioctl/` code, `dcerpc` interface, `translate` function or callbacks method
    before the subtask that fills it and calls it. A package, a stage or a test helper lands with
    its first consumer.
13. **Nothing deferred is lost.** A subtask that leaves out part of an RFC 22 obligation, or of a
    row of RFC 20's deferral ledger it took over, names it in its epic document with the owner that
    brings it back.

### 2.1 How the rules apply

| Rule | Subtasks | How |
| --- | --- | --- |
| 1 Unit tests | all | every requirement has a test that can fail; service behaviour on `memory.New` or `pkg/openstate` |
| 2 Fuzz | T2.4 | no decoder is added: the harness reads bytes through `smb/wire`, already fuzzed; the spelling runs on the raw name, before `entity.ValidateName`, so T2.4 runs `FuzzNames` on a `windows` share too; its totality is a table test |
| 3 Observability | none | no metric, span or log key is added |
| 4 Leaks and allocations | T2.1, T2.4 | the runner's `CheckLeaks` covers every harness test; the spelling allocates only for a name that needs it, held by a `TestAllocs` test on a lowercase name on a `windows` share (T2.4) |
| 5 Known failures | none | no red suite is registered; every test lands green with its subtask |
| 6 v2 ignores v1 | T2.1, T2.2 | nothing is taken from the first adapter; the captures are of Samba, never of it |
| 7 Real dependencies | T2.1, T2.2 | the real filesystem over memory stores; Samba's own bytes, never vectors the codec under test made |
| 8 Translate, never decide | T2.1, T2.4 | the harness enforces the one-call rule; the spelling and the refusals are the service's, never an adapter's |
| 9 Comments | T2.4, T2.5 | the `decision:` marker of D4 at its site; the `NamesWindows` and `ReservedDevice` comments rewritten |
| 10 A test must be able to fail | all | each subtask names the change its tests catch |
| 11 Exports | T2.1, T2.4 | `smbharness` exports only what a handler test calls; `entity.ReservedDevice` is called by `internal/vfs` |
| 12 Declares what it creates | T2.1 | the harness lands with a row the test declares; no `ops/` row is added |
| 13 Nothing deferred is lost | T2.4, T2.5 | §9 names what is left and who brings it back |

## 3. Requirements and invariants

Every requirement these sections place on this epic. "Kept" marks a rule already on `develop`:
the epic adds only the tests it lacks.

**Handler tests and vectors**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | A handler is tested against `memory.New`, errors through `vfstest`'s fault wrapper | invariant | RFC 20 §7.2 | T2.1 |
| R2 | The encoded reply is the expected bytes or golden fields, for a success and for each injected error | invariant | §7.2 | T2.1 |
| R3 | The state the service holds afterwards is what the request asked for, and unchanged where it should have changed nothing | invariant | §7.2 | T2.1 |
| R4 | A test fails when a request leaves more than one mutating call in the record | invariant | §4.3, §7.2 | T2.1 |
| R5 | A call outside that rule is exempted by the request's context, never by its operation; read-only calls are not asserted | invariant | §4.3, §7.2 | T2.1 |
| R6 | A vector comes from a specification's example or a capture of the reference server, never only from the codec under test | invariant | §5.4 | T2.2 |

**Names (A7)**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R7 | On a `windows` share, in a name given by a call that states `SpellsReservedNames`, each reserved character and each character of a trailing run of spaces or dots is stored as its private-use code point | invariant | RFC 7 §3.8 | T2.4 |
| R8 | The spelling applies before the name is keyed, wherever it is looked up or stored (create, link, rename target, lookup), after `.` and `..` are resolved; `MaxNameBytes` is judged on the stored name | invariant | §3.8 | T2.4 |
| R9 | From a call that does not state it, a create of such a name fails `ErrInvalid` | invariant (kept) | §3.8 | T2.4 |
| R10 | The device check runs first, with trailing spaces and dots ignored, and refuses from every protocol: `CON`, `PRN`, `AUX`, `NUL`, `CONIN$`, `CONOUT$`, `COM0` to `COM9`, `COM¹` to `COM³`, `LPT0` to `LPT9`, `LPT¹` to `LPT³`, alone or followed by spaces, a dot and anything | invariant | §3.8 | T2.4 |
| R11 | A create of either spelling while the other exists is `ErrExist`, and a lookup of either finds the one entry | invariant | §3.8 | T2.4 |
| R12 | U+F001 to U+F07F given in a name are stored and listed as themselves | invariant (kept) | §3.8, RFC 22 §12.3 | T2.4 |
| R13 | A `posix` share stores every name its boundary accepts, unchanged | invariant (kept) | §3.8 | T2.4 |

**Maximal access and streams**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R14 | A maximal request is granted `G`, and refused `ErrAccess` when `G` is empty or a right asked by name is outside it | MUST (kept) | RFC 19 §3.4 | T2.4 |
| R15 | For a call that does not state `PrivilegeOnEveryCall`, an open's grant counts privilege only on a backup or restore intent; a `MaximalAccess` answer never does | invariant (kept) | §3.5, RFC 17 §3.0 | T2.4 |
| R16 | A rename through a named stream's open is `ErrInvalid` when the open holds delete access, and nothing is renamed; without it, `ErrAccess` from the service's check of the grant | invariant | RFC 14 §9.4, RFC 22 §12.1 | T2.4 (open state half; §9, point 3) |
| R17 | `renameAt` refuses such a rename before it looks up either name | invariant | RFC 17 §5.4 | with the store's streams (§9, point 3) |

**After S2b**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R18 | The service asks open state for no caching grant on a directory, so its open is granted none and records no key | MUST | RFC 14 §2.4 (§9, point 2), RFC 22 §6.2 | T2.5 |
| R19 | An open naming a stream is never answered with the file itself | invariant | RFC 17 §3.0 (§9, point 3), RFC 22 §12.1, RFC 14 §11.3 | T2.5 |
| R20 | The service asks open state for no durability on a directory, so a disconnect closes its open and no reconnect finds it | MUST | RFC 14 §8.1 (§9, point 6), RFC 22 §6.4 | T2.5 |

## 4. Decisions this epic takes

- **D1, one runner, SMB's harness over it.** `internal/adapter/adaptertest/smbharness` builds the
  `*core.Request`, `smb/protocol`'s state included, decodes and encodes the SMB2 header with
  `smb/wire`, and calls `adaptertest.Runner`; it holds no copy of the one-call rule. RFC 20 §2.5's
  layout named only NFS's harness (§9, point 1). No marker.
- **D2, `Role` is evaluated by the runner.** An SMB row may compute its role from the request (a
  `LOCK` whose elements only unlock), and only the runner holds the decoded arguments, so
  `Runner.Run` evaluates the row's role and returns it in its reply, unchanged behaviour for a row
  that states none. No marker.
- **D3, captures per command area, signed and not encrypted.** The areas are the epics that read
  them: session setup and negotiate (E3, E4, E5), tree and RPC (E6), create, read, write and close
  (E7), information and directory (E8), leases and breaks (E9), durable handles, reconnect, replay
  and app instance (E10), locks and notify (E11), security descriptors (E12), control codes (E13).
  The reference is the Samba member server of `test/fsfuzz/fixture/smb` against the AD domain
  controller. The client requires signing and never encryption, since an encrypted message cannot be
  cut. For E10's area the script also sets `kernel share modes = no` and `posix locking = no`, which
  Samba's manual requires for durable handles; the fixture sets only `kernel oplocks = no`. No
  marker: the corpus README records it.
- **D4, the spelling lives in `internal/vfs`.** It runs on the name a `Call` carries, before the
  metadata store's `entity.ValidateName`, which takes no protocol and never rewrites a name. The
  device check runs there too, on the NFS name before the spelling, or `CON.` would be stored as
  `CON` U+F029; it uses `entity`'s device list, which T2.4 exports as `ReservedDevice`, so there
  is one copy. `.` and `..` are never spelled. A name is spelled once, on entry to each operation
  that takes one, so the store, open state's record of a rename, the change events and the name
  an open records all hold the same spelling. A `decision:` marker at the site names RFC 7 §3.8
  and what would overturn it: NFS clients found to need the bytes they wrote, served by the
  `posix` rule.
- **D5, SMB's `Close` calls outside the one-call rule are the runner's to judge.** NFS has none, so
  the runner counted every `Close`. A test names the opens of the tree its `TREE_DISCONNECT` ends,
  or says that its `CREATE`'s tree was disconnected while it ran, and the record keeps the open an
  `Open` answered, so the `CREATE`'s own is told from another. Each of those opens must be closed,
  and a `Close` is repeated only after one that failed (RFC 20 §4.3). A `decision:` marker in the
  runner: it allows a repeat after any failure, since which ones SMB holds is its error table's to
  say.

## 5. Target tree

```text
internal/adapter/adaptertest/
  handler.go                     T2.1  Role in the runner's reply; SMB's Close calls
  smbharness/                    T2.1  SMB's request, header and reply bytes
test/pcap-corpus/
  README.md                      T2.2  SMB captures: signed, not encrypted
  smb-record.sh                  T2.2  records Samba per command area
  smb/<area>/                    T2.2  capture, skeleton, CAPTURE.md
internal/adapter/smb/wire/       T2.2  testdata/golden/samba-<area>-*.hex; test that every one decodes
internal/vfs/                    T2.4  private-use spelling at every name; T2.5 no grant on a directory, stream opens refused
pkg/metadata/entity/names.go     T2.4  device names, ReservedDevice exported, comments
pkg/openstate/                   T2.4  refusal of a stream's rename
pkg/vfs/open.go                  T2.5  stream name in OpenRequest
pkg/vfs/vfstest/mutations.go     T2.1  the open an Open answered
```

## 6. Subtasks

### T2.1 SMB handler harness

**Subtask T2.1 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** S1 (E1's request state).
- **Covers:** R1, R2, R3, R4, R5.
- **Deliverables:** `adaptertest/smbharness`: from golden request bytes, `smb/wire` decodes the
  header, the harness builds the request with the state its test sets up (session, tree, `FileId`
  table), runs the row through `adaptertest.Runner` with the expectation the test states, and lays
  out the SMB2 reply header and body to compare with golden bytes; `Runner` returns the row's
  role (D2) and judges SMB's `Close` calls (D5).
- **Acceptance criteria:**
  - A row on `memory.New` answers its golden reply; an injected `vfs` error answers the status the
    table maps it to.
  - The reply's bytes are compared except the fields a captured reply and `memory.New` cannot
    share (such as the signature, the `FileId`, the times, the session ID, the server GUID, the
    security blob and the allocation size), each named by the test that
    leaves it out; a wrong byte in any other field fails.
  - The state `memory.New` holds afterwards is what the request asked for, and unchanged after a
    refused request.
  - A second mutating call, a wrong reply byte, a `FreeState` with no revoked answer before it, a
    `Connect` on a leg that does not complete the setup and a `Find` in a `READ` each fail.
  - A session setup's `SignIn` and `Connect`, one `Find` per SID before one `SetAttr`, and the
    `Close` calls of a `TREE_DISCONNECT` and of a `CREATE` whose tree was disconnected while it
    ran, pass.
  - The role of a row that computes it from the request is reported.
- **Tests:** the harness's own tests over rows the test declares: a wrong byte (catches a harness
  that compares nothing), a wrong byte beside an excluded field (catches an exclusion that hides
  more than its field), the state after a success and after a refused request (catches a right
  reply over a wrong or unwanted change), a second call and each exemption misapplied through the
  SMB request (catches a request whose expectation is dropped on the way to the runner), a
  success and an injected error (catches a status taken from somewhere else than the table), a
  `Role` that differs by argument (catches a role read from the row, not the request). The double
  is `vfstest.Faults`, for an error the service answers (kind 3, fault injection).
- **Rules:** rule 7: the real filesystem over memory. Rule 11: exports only what a handler test
  calls. Rule 12: the harness lands with the rows its own tests declare.

### T2.2 Samba reference captures

**Subtask T2.2 estimate: 2 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R6.
- **Deliverables:** `test/pcap-corpus/smb-record.sh`, run by hand on a throwaway host, recording
  each area of D3 from the fixture's Samba member; per area `reference.pcap`, its skeleton and
  `CAPTURE.md` as the corpus README lays out, naming the Samba version and the fixture's committed
  credentials, the only ones a capture may use; a README line saying the SMB captures are signed
  and never encrypted; golden `.hex` files cut with
  `cut-golden.sh`'s `smb2` framing into `internal/adapter/smb/wire/testdata/golden/`, named
  `samba-<area>-*.hex`; a test that decodes the header of every `samba-*.hex` file with
  `smb/wire`.
- **Acceptance criteria:**
  - Every area of D3 has a capture, a recipe and at least one request and reply golden file, or its
    `CAPTURE.md` names what could not be recorded.
  - Each `.hex` header names its capture, frame and `tshark` command.
  - The script refuses to run on a host not marked throwaway.
  - The test fails on a `samba-*.hex` file that is not an SMB2 message, on an empty set of them,
    on an area of D3 without both a request and a reply, and on one with no signed message. An
    area the test lists as not recorded is skipped, and fails if it has a file.
- **Tests:** the golden-file decode test (catches a file cut with the wrong framing, or from
  another protocol, an area or the whole set left uncut, an area with requests alone, a capture
  recorded without signing, and a stale not-recorded entry). The recording itself needs a domain
  controller and root and runs in no suite; its files are committed. No test double.
- **Rules:** rule 2: the captures seed the fuzz targets of the epics that decode them. Rule 7:
  Samba's bytes.

### T2.4 The amendments below the adapter

**Subtask T2.4 estimate: 2.75 man-days.**

- **Track:** B. **Depends on:** none.
- **Covers:** R7, R8, R9, R10, R11, R12, R13, R14, R15, R16.
- **Deliverables:** the private-use spelling in `internal/vfs`, applied once on entry to each
  operation that takes a name: lookup, create, link, unlink, rmdir, rename (source and target) and
  open by name (D4), for calls stating `SpellsReservedNames`; `reservedDevice`, exported as
  `ReservedDevice`, with the added names and trailing spaces, compared without a copy of the name,
  and the `NamesWindows` comment and `names_test.go` with it; open state's `CheckChange` refusing
  a rename through a named stream's open with `ErrInvalid`; the maximal-access tests not on
  `develop` yet (`opens_test.go` covers a delete-on-close open asking a right outside `G` and a
  backup open's `MaximalAccess`, `capabilities_test.go` a privileged admin's `Root`; the empty `G`
  is missing).
- **Acceptance criteria:**
  - On a `windows` share an NFS create of `a:b` lists as `a` U+F022 `b`; `a..` is stored with both
    dots spelled; both spellings find one entry, and creating one beside the other is `ErrExist`.
  - An SMB create of `a:b` is `ErrInvalid`; `CON`, `CON.`, `CON .txt`, `CONIN$` and `LPT¹` are
    `ErrInvalid` from both protocols; `conın$`, with a dotless i, is no device and is accepted.
  - A lookup of `..` from NFS finds the parent; `.` and `..` are never spelled, and a create,
    link or rename to either is `ErrInvalid`; a `posix` share stores every name unchanged.
  - A link, unlink, rmdir, rename and open by name from NFS of a name holding a reserved
    character reach the entry stored in its spelling; an SMB open of a file that NFS then renames
    to such a name still removes it by delete on close.
  - U+F001, U+F022 and U+F07F given by NFS and by SMB are stored and listed as themselves.
  - 254 `x` and a `:` from NFS, 255 bytes given and 257 stored, is refused `ErrNameTooLong`;
    252 `x` and a `:`, 255 stored, is accepted.
  - A rename through a named stream's open holding delete access is `ErrInvalid` and nothing
    moves.
  - A maximal open with `G` empty, or naming a right outside `G`, is `ErrAccess`; an admin's
    maximal open from SMB with no backup intent, the DACL granting `READ`, is granted `READ` alone.
- **Tests:** on `memory.New`, the RFC 7 §3.8 row from NFS and SMB callers (catches a spelling before
  `..` is resolved, one at create but not lookup or rename target, and a device check after the
  spelling); `names_test.go` over every added device name and over `conın$` (catches `CON .txt`
  accepted, and `conın$` refused because `strings.ToUpper` turns it into `CONIN$`); a table test
  over every reserved character and trailing run (catches one left unspelled); U+F001, U+F022 and
  U+F07F from both callers (catches one refused, or turned back into the character it stands for);
  stored names of 255 bytes, accepted, and of 257, refused (catches `MaxNameBytes` judged on the
  name as given); an allocation test named `TestAllocs…`, as `unit/vfs-allocs` runs only those, on a
  lowercase name longer than 32 bytes on a `windows` share (catches a copy made for every name; a
  shorter name would hide `string(name)`, which Go then keeps on the stack, and an uppercase one the
  copy `strings.ToUpper` makes); `FuzzNames` on a `windows` share too, with the identity fold so
  that its seed `Seed` does not meet `seed`, seeds holding a reserved character and a trailing dot,
  and the expected spelling worked out by the test, never by the function under test (catches an
  invalid byte turned into a valid one); each of link, unlink, rmdir, rename and open by name, and
  the delete on close after an NFS rename (catches a name spelled at the store call alone); in
  `pkg/openstate`, RFC 14's L36 rename step (catches a stream's rename taken as its base file's); in
  `internal/vfs`, the two maximal refusals and the unprivileged, privileged and no-intent maximal
  opens (catches a grant computed with privilege that no backup intent asked for). No test double.
- **Rules:** rule 8: the service decides, never an adapter. Rule 9: D4's `decision:` marker.

### T2.5 Directory grants and stream opens

**Subtask T2.5 estimate: 1 man-days.**

- **Track:** B. **Depends on:** S2b.
- **Covers:** R18, R19, R20.
- **Deliverables:** the service asks open state for no caching grant and no durability on a
  directory; `pkg/vfs`'s `OpenRequest` carries a stream's name, and the service refuses an open
  that names one with `ErrInvalid`, before it reconnects, creates or truncates anything.
- **Acceptance criteria:**
  - A caching grant asked on a directory is granted none, and no key is recorded.
  - A persistent open asked on a directory succeeds, its session's disconnect closes it, and its
    reconnect is refused, with the lease key and without.
  - An open naming a stream is `ErrInvalid`, never answered with the base file, and creates and
    truncates nothing; so is a reconnect naming one, and the base file's durable open stays
    detached.
- **Tests:** on `memory.New`, each criterion (catch a stream name ignored, a refusal that comes
  after the create, the truncate or `Open`'s branch to `reconnect`, a grant, a key or durability
  given to a directory). No test double.
- **Left out:** passing the stream to open state, the service's half of R16, and R17. All need an
  open of a named stream: open state takes the stream's `FileID`, and the store neither lists nor
  creates a stream to have one. They come back with the store's streams (§9, point 3; the row #8653
  adds to RFC 22's plan, §6.5): `renameAt` refusing before either name lookup, and `SetAttr` and
  `Rename` through a stream's open.

## 7. Order of work

```mermaid
flowchart LR
  s1(["S1 surface frozen"]) --> t21["T2.1 harness"]
  t22["T2.2 captures"] --> s2(["S2 foundations in CI"])
  t21 --> s2
  t24["T2.4 amendments"]
  s2b(["S2b RFC changes"]) --> t25["T2.5 directory and stream"]
  classDef t fill:none,stroke:#4f7cff,stroke-width:2px
  class t21,t22,t24,t25 t
  classDef c fill:none,stroke:#999,stroke-width:2px
  class s1,s2,s2b c
```

## 8. Suggested pull requests

Only a suggestion: the owner groups subtasks as they see fit.

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T2.2 | 2 | nothing | the corpus and its decode test, no product code |
| 2 | T2.1 | 2 | E1 | the harness, unblocking every handler epic |
| 3 | T2.4 | 2.75 | nothing | the service's behaviour, on its own review |
| 4 | T2.5 | 1 | S2b | waits for the RFC text |

## 9. Open points

1. **Where SMB's harness lives.** RFC 20 §2.5's layout named only NFS's handler harness. #8653,
   the documentation pull request behind S2b, names `smbharness/` beside it.
2. **A lease on a directory.** RFC 22 §6.2 grants a lease request on a directory none, and no rule
   said who refuses it. #8653 has RFC 14 §2.4 make the service ask for none.
3. **Named streams.** RFC 17 §3.0's `OpenRequest` had no field for the stream RFC 14 §11.3 opens;
   #8653 adds it. The store neither lists nor creates a stream, and no RFC names the call that
   creates one. So passing the stream to open state, the service's half of R16, and R17 are not
   built here: they come with the store's streams. Listing them is RFC 17's plan's, §5 point 3
   (`Files.Streams`); creating one has no owner. #8653 also adds that row to RFC 22's plan, §6.5,
   and takes `renameAt`'s branch and the `SetAttr` and `Rename` stream tests out of the plan's
   T2.5.
4. **T2.3, the import test's entry call sites and file sizes**, is not a subtask here: it is on
   `develop`, built by RFC 21's epic 2 for both adapters.
5. **Rule 5 names `feat/storage-v2`.** The branch is no longer a base; the rule reads for
   `develop`.
6. **A durable handle on a directory.** RFC 22 §6.4 let a directory's open be persistent, and with
   R18 no reconnect sending a lease key could match it. #8653 settles it: a directory's open is
   granted no durability (RFC 14 §8.1, RFC 22 §6.4). T2.5 makes the service's half (R20), and RFC
   22's plan's T10.1 the response's.
