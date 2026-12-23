# Epic 1: SMB v2 surface

**Sources:** RFC 20 [§2.5](../docs/internals/rfcs/rfc-20-adapters.md) (the SMB packages), §2.2 (what an adapter may hold), §3.3 (the callbacks value), §4.7 (`Request.State`), §4.8 (one table for every dialect) and §4.9 (`Caps`). RFC 17 [§3.2](../docs/internals/rfcs/rfc-17-vfs.md) (`vfs.Callbacks`). RFC 22 [§5.1](../docs/internals/rfcs/rfc-22-smb.md) (share flags), §6.3 and §6.4.
**Track:** the team.
**Epic 1 estimate: 3 subtasks, 3 man-days.**
**Depends on:** RFC 20's S1, the core surface: `core.OpTable`, `core.Row`, `core.Request`, `core.ErrorTable`. RFC 20's SMB scaffold: `smb.New`, `smb/protocol` and `smb/wire`. Both are on `develop`.
**Blocks:** S1, and through it E2 to E16: every handler epic reads the request state, adds rows to the table and fills the callbacks value.

## 1. Goal

E1 fixes what several epics of SMB share before any of them is built: the request state handlers read, the handler set and its table, and the callbacks value. No SMB behaviour changes: a client is answered what it is answered before this epic.

**At the end of the epic:**

- `smb/protocol` declares the request state a handler reads through `core.Request.State`: the session, the tree, the connection's `Caps` and `ClientGuid`, the session's `FileId` table and the chain's current open.
- `smb/ops` holds `Handlers` and the one operation table with its error table, and `smb.New` serves that table. The table has no row, so every command is answered `STATUS_NOT_SUPPORTED`, except `CANCEL`, which is answered nothing.
- `smb` holds the per-client value that implements `vfs.Callbacks`.
- The branch builds, every new package has a test that can fail, and S1 holds.

### 1.1 In scope

- `smb/protocol`'s request state and its connection, which carries the `Caps`, with stub bodies on the `FileId` table.
- `smb/wire`'s `FileID` type, whose `Volatile` half keys the `FileId` table.
- `smb/ops`: `Handlers`, `Table` and the error table that `smb.go` builds today.
- `smb/callbacks.go`.

### 1.2 Out of scope

- How the state is filled: `Caps` and the `ClientGuid` at `NEGOTIATE` (E3), the session and its registry and registering the callbacks value at `Connect` (E5), the tree at `TREE_CONNECT` (E6), the `FileId` table's bodies and the current open (E7).
- Every command row, its structs and its handler: each in its epic.
- The `ioctl/` package and the dispatch of `IOCTL` by control code: E3, whose `FSCTL_VALIDATE_NEGOTIATE_INFO` is the first control code (§4, D3).
- Callback bodies, and with them the rule that a callback returns within its context's deadline: `RecallGrant` and `Revoked` in E9, `LockWaitOver` and `Notify` in E11.
- That every `FileId` in the table can be resolved back to its open or is refused, and that a volatile half is never reissued in its session (RFC 22 §6.1): E7, which writes the table's bodies.
- That a request acts only on an open of its own tree: E7 sets the open's tree, E10 on a reconnect, and E7 answers `STATUS_FILE_CLOSED` to a `FileId` used on another tree, with a test. The source of a copy or clone between shares is E13's (RFC 22 §10).
- That a tree's ID is never reissued within its session: E6.
- That `Add` refuses an open whose tree has been disconnected, checked under the table's lock: E7, with a test. What becomes of the service open it was given is settled with plan gap 36.
- The SMB handler harness and golden requests: E2.

### 1.3 Names used here

- **E1**, epic 1, this document: the SMB surface.
- **E2**, epic 2, test foundations: the SMB handler harness and Samba captures.
- **E3**, epic 3, negotiation and the connection's stages: `NEGOTIATE`, `Caps`, signing, encryption, credits.
- **E4**, epic 4, authentication mechanisms, in `gss`.
- **E5**, epic 5, sessions: `SESSION_SETUP`, `LOGOFF`, the session registry, the client record.
- **E6**, epic 6, trees, `IPC$` and the RPC services.
- **E7**, epic 7, opens and the data path: `CREATE`, `CLOSE`, `READ`, `WRITE`, `FLUSH`, `FileId`.
- **E8**, epic 8, file information, directories and names.
- **E9**, epic 9, leases, breaks and held requests.
- **E10**, epic 10, durable and persistent handles, and replay.
- **E11**, epic 11, byte-range locks and change notification.
- **E12**, epic 12, security descriptors and quotas.
- **E13**, epic 13, control codes and Previous Versions.
- **E14**, epic 14, wire tests against Samba.
- **E15**, epic 15, integration with the node.
- **E16**, epic 16, end to end suites green.
- **S1**, the synchronisation point "SMB surface frozen", reached when E1 lands. What E1 exports keeps its names and types after it; the epic that owns a type may add fields and methods, and so may an epic §6 names for one, as E6 for a pipe's field of `Open`.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | T1.1, T1.2, T1.3 | Each subtask carries its own tests, with no other epic's code ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | none | E1 decodes no byte a peer sent. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T1.2 | The table names its protocol `smb`; no recorder, span or log line is added. |
| rule 4, Leaks, allocations and profiles | T1.1, T1.2 | The loopback tests of `smb.New` keep ending in `adaptertest.CheckLeaks`. T1.1's test holds routing to one allocation. No codec is written and the `FileId` table has stub bodies, so no codec gate or profile applies. |
| rule 5, Known failures shrink | none | No SMB suite is turned on, so no listed failure turns green. |
| rule 6, v2 ignores v1 | T1.1, T1.2, T1.3 | Nothing is copied from v1. |
| rule 7, Real dependencies for properties of those dependencies | T1.2 | What a client is answered is read over real TCP, by the existing tests of `smb`. |
| rule 8, Translate, never decide | none | E1 adds no handler and no translation. |
| rule 9, Code comment conventions | T1.1, T1.2, T1.3 | The comment in `smb.go` on where the table is built moves with the table and is rewritten ([Code comments](../CLAUDE.md#code-comments)). |
| rule 10, A test must be able to fail | T1.1, T1.2, T1.3 | Each test below names the change that fails it; no test asserts a stub's answer ([Verifying a change](../CLAUDE.md#verifying-a-change)). |
| rule 11, A symbol is exported only if an interface uses it | T1.1, T1.2, T1.3 | Every exported symbol below names the package that reads it; the callbacks type is unexported. |
| rule 12, Each subtask creates only what it declares | T1.1, T1.2, T1.3 | The `FileId` table's methods are declared with stub bodies and no caller, the one exception to the rule, since E5 to E7 build on their signatures. No `ioctl/` package and no row (D3). The five callback methods exist at once because `vfs.Callbacks` requires all five (D4). |
| rule 13, Nothing deferred is lost | T1.1, T1.2, T1.3 | Each deferral of §1.2 names the epic that takes it. |

## 3. Requirements and invariants

**What a handler reads**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `core.Request.State` is SMB's connection, with its `Caps`, and its session, tree, `FileId` table, the chain's current open and whether the chain made its tree. `core` carries it and never reads it. | invariant | RFC 20 §4.7 | T1.1 |
| R2 | A handler asks its connection's `Caps`, reached through `r.State`, and never compares a dialect number. `Caps` holds `Signing`, `Encryption`, `Leases`, `Durable`, `Multichannel` and `LargeMTU`. | invariant | RFC 20 §4.9 | T1.1 |
| R3 | An adapter MUST NOT hold a cache of anything the service returns beyond the request that read it. A tree keeps its share's ID, its root handle and the marks the adapter itself enforces, never the `vfs.ShareInfo`. | MUST NOT | RFC 20 §2.2, RFC 22 §5.1 | T1.1 |

**The handler set and its table**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R4 | SMB has one operation table for every dialect. | invariant | RFC 20 §4.8 | T1.2 |
| R5 | `New` builds every table its protocol has, whatever the settings say. | invariant | RFC 20 §4.8 | T1.2 |
| R6 | No `init()` appends to a global table: the table's row list is its table of contents, one `core.Row` line per operation. | invariant | RFC 20 §4.8 | T1.2 |
| R7 | The handler set and the table live in `smb/ops`, beside `errors`. | invariant | RFC 20 §2.5 | T1.2 |

**The callbacks value**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R8 | SMB implements `vfs.Callbacks` on a small per-client value that knows the client's connections and nothing about files. | invariant | RFC 20 §3.3 | T1.3 |
| R9 | `RecallAny` is nil and makes no call for SMB. | invariant | RFC 17 §3.2 | T1.3 |

What enforces the requirements no E1 test can fail on:

- **R1:** `core`'s import test, which keeps SMB out of `core`, and T1.1's router test, which reads the state.
- **R2:** the declaration: `State` reaches `Caps` through its `Conn` and carries no dialect number.
- **R3:** the declaration: `Tree` has no field for a `vfs.ShareInfo`.
- **R4:** `TestRouteGivesTheOneTableAtNoLevel`, which holds every command to one table.
- **R5:** the declaration: `ops.Table` takes no setting.
- **R6:** `core.NewOpTable` takes the rows as arguments and there is no registry to append to.
- **R7:** `ops/table_test.go`, which does not compile if `Table` leaves `smb/ops`.
- **R8:** the declaration: `callbacks` holds a client ID and nothing about files.

## 4. Decisions this epic takes

- **D1, the state is one struct of pointers and values, and its `FileId` table is a concrete type.** `State` holds the connection's `Conn`, the session, the tree, the table, the current open, `Slot`, where that open is kept, and `TreeMade`, which marks a tree the chain made. Handlers call methods on `*FileIDs`, with no interface: there is one implementation. NFS does the same with `nfs/protocol.State`. `decision:` none.
- **D2, the session and the tree hold only what `vfs.Call` does not.** Identity and `vfs.SessionRef` already reach a handler in `r.Call`, so `Session` holds the session ID and its kind: a guest and a null session carry the same identity (RFC 22 §16.1), and RFC 22 §4.1 treats them differently at `TREE_CONNECT`. `Tree` holds its ID, its share's ID, the root handle `Root` answered, whether it is the `IPC$` pipe endpoint, whether every later request on it must be encrypted and whether the share is continuously available (RFC 22 §5.1, §6.3, §6.4). It keeps no `vfs.ShareInfo`: RFC 20 §2.2 forbids caching what the service returned, and a right taken from a user would stay in the tree. E5 and E6 add fields as S1 allows (§1.3). `decision:` none.
- **D3, E1 creates no `ioctl/` package.** RFC 20 §2.5 places one file per control code under `ops/ioctl/`, and no RFC fixes the type of that dispatch. A package with no control code would be an empty package with no caller, which rule 12, Each subtask creates only what it declares, forbids, and the `IOCTL` row that dispatches comes with the first control code. E3 adds both. Prior art: the NFS packages landed with their first rows. `decision:` none.
- **D4, the callbacks value declares all five methods.** `vfs.Callbacks` is one interface, so the value cannot exist with fewer. Until E9 and E11, `RecallGrant` answers not sent, `Revoked` does nothing, and `Notify` and `LockWaitOver` return an error, so the service never takes a change as delivered or a grant as accepted; `RecallAny` returns nil, which is its final behaviour. NFS declares all five in `internal/adapter/nfs/callbacks.go`. `decision:` none.
- **D5, `FileID` is declared in `smb/wire`.** It has two halves, `Persistent` and `Volatile`, as MS-SMB2 2.2.14.1 names them (from memory), and the `FileId` table is keyed by the `Volatile` half (RFC 20 §2.2). The codec generator takes a struct field only as a union's arm, so each command's struct declares the two halves as two `uint64` fields and its handler builds the `FileID`. `decision:` none.
- **D6, the empty operation table moves although an empty `ioctl/` is not created.** `smb.New` serves the operation table from the day it lands, so `smb/ops` has a caller. `ioctl/` would have none (D3). The comment in `smb.go` that waits for the first row is rewritten with the move. `decision:` none.

## 5. Target tree

```text
internal/adapter/smb/
  smb.go              New serves ops.Table; the error table leaves this file   [T1.2]
  callbacks.go        type callbacks, vfs.Callbacks for one client             [T1.3]
  callbacks_test.go                                                            [T1.3]
  wire/
    fileid.go         type FileID                                              [T1.1]
  protocol/
    state.go          State, Conn, Negotiated, Session, Tree, Open, Caps, FileIDs          [T1.1]
    state_test.go                                                              [T1.1]
    stages.go         Route sets each request's State                          [T1.1]
    stages_test.go    the routed request now carries a state                   [T1.1]
  ops/
    handlers.go       type Handlers                                            [T1.2]
    table.go          func Table                                               [T1.2]
    errors.go         the error table                                          [T1.2]
    table_test.go                                                              [T1.2]
```

## 6. Subtasks

### T1.1 The request state

**Subtask T1.1 estimate: 1.5 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R1, R2, R3.
- **Deliverables:**
  - `wire.FileID struct{ Persistent, Volatile uint64 }`, read by `protocol` and `ops`.
  - `protocol.State struct{ Conn *Conn; Session *Session; Tree *Tree; Files *FileIDs; Current *Open; Slot Open; TreeMade bool }`, read by every handler epic. `Current` is nil where the chain has no open. E7 sets it, by copying the open into `Slot` and pointing `Current` there, so setting it allocates nothing, and clears it when a member of the chain removes that open. Only its own chain clears it, and another request can close a pipe in the middle of a chain with no service open to refuse the next member, so E7 looks a pipe up again with `Get`. The router gives a related compound member the state of `prev`, and every other request a new, empty one, a related member with a nil `prev`, as after a `CANCEL`, included (RFC 20 §4.7); E3 to E7 fill it. A related member is refused if its state's session or tree, by `ID`, is not the one its signature and encryption were checked against, answered `STATUS_ACCESS_DENIED`. A tree that a `TREE_CONNECT` earlier in the chain made is the exception: the member is accepted if the record met that tree's encryption requirement, the record being encrypted or the tree having no `Encrypt`, and is otherwise refused `STATUS_ACCESS_DENIED`. `Route` makes this check for a member that names the new tree's ID too. `TreeMade` tells that tree from any other mismatch, which `prev`, only the member just before, cannot: E6's `TREE_CONNECT` sets it with the `Tree` it makes, and the related members after it read it in the same state. A member that uses `Current` is also refused, with `STATUS_FILE_CLOSED`, where `Current.Tree` is not its state's tree. E3 owns the first two, in `Route`, which has both, and E7 the check on `Current`, each with a test. E6 clears `Tree` when a member of the chain disconnects it. A tree another request disconnects in the middle of a chain is not a mismatch either: `Route`, which finds it gone by the lookup `Unwrap` resolves a tree with, clears it from the state, so the next related member that needs a tree is `STATUS_NETWORK_NAME_DELETED`, as after a disconnect in its own chain (this document's choice; E3, with a test). `Route` fills a state with no `Session`, as after a `CANCEL`, with the session, its `FileId` table and the tree `Unwrap` checked, before it compares. A state with a `Session` and no `Tree`, as after a disconnect, keeps none, and is not a mismatch: `core`'s check answers `ErrNoTree` where the row needs a tree, which is `STATUS_NETWORK_NAME_DELETED` (RFC 22 §16.5), and E6 tests that status on a related member after the disconnect. A new state is allocated in one struct with its request, as NFS's `compoundRequest` is.
  - `protocol.Conn struct{ Negotiated atomic.Pointer[Negotiated] }` and `protocol.Negotiated struct{ Caps Caps; ClientGuid [16]byte }`, one `Conn` per connection: the router sets the same one on every state of its connection. `Negotiated` is nil until E3 stores it at the SMB2 `NEGOTIATE`, whole, with `CompareAndSwap` from nil: of two pipelined `NEGOTIATE`s only one stores, and the other is a second `NEGOTIATE`, which closes the connection (RFC 22 §4.1). An SMB1 `NEGOTIATE` that names an SMB2 dialect, answered with the SMB2 multi-protocol response (RFC 22 §3.1), stores nothing, so the SMB2 one that follows is not a second. `Negotiated` never changes after, since the connection's other requests run each on its own goroutine (RFC 20 §6.9). E5 adds a field for the connection's session table (RFC 22 §16.5).
  - The comment on `Route` and `TestRouteGivesTheOneTableAtNoLevel`, which say a routed request has no state, rewritten, and the test's `prev` given a state.
  - `protocol.Session struct{ ID uint64; Kind SessionKind }` (E5 fills, handlers read), with `SessionKind` declared with its authenticated, guest and null constants; its zero value is none of the three and is refused at `TREE_CONNECT` (E6). A `Session` never changes once a state holds it: a successful re-authentication (E5) publishes a new one and keeps the session's `FileId` table, trees and keys (RFC 22 §4.1). E5's `SESSION_SETUP` handler also points its own request's `State.Session` at the new `Session`, so a related member after it reads the new `Session`, with a test of a related `TREE_CONNECT` after the re-authentication of an expired session, which runs. That test runs with E6 if E6 lands later.
  - `protocol.Tree struct{ ID uint32; Share vfs.ShareID; Root vfs.Handle; Pipe bool; Encrypt bool; Available bool }` (E6 fills, reading `Share` with `StatFS` on the root, one call beside `Root`, since `vfs.ShareInfo` carries no share ID; E9's `Revoked` finds a share's trees by `Share`, E7 resolves paths from `Root`, E3's stage reads `Encrypt`, E9's `Revoked` and E10's `CREATE` read `Available`, a continuously available share). A `Tree` never changes once a state holds it.
  - `protocol.Caps` as RFC 20 §4.9 writes it, with `SigningAlg`, `Cipher`, `LeaseKind` and `DurableKind` declared; E3 adds their constants with the function that computes `Caps`.
  - `protocol.Open struct{ ID wire.FileID; Tree uint32; Ref vfs.OpenRef; WriteThrough bool }`, one entry of the table. `Tree` is the ID of the tree it was made on, or reconnected on (E10), and `TREE_DISCONNECT` (E6) finds by it the opens it closes (§9). `ID`, which `Add` stores in the entry and answers, is what a related `CLOSE` removes, and `WriteThrough` records `FILE_WRITE_THROUGH`, which makes every `WRITE` on the open stable (RFC 22 §9.4). A named pipe on `IPC$` has no service open: its `Ref` is zero, and E6 adds the endpoint's field, which is what tells a pipe: a file open with a zero `Ref` is a bug.
  - `protocol.FileIDs`, one per session and safe for concurrent use (RFC 20 §4.7), with `Add(Open) (wire.FileID, error)`, `Get(tree uint32, id wire.FileID) (Open, bool)`, which answers false for an open of another tree, `GetAcrossTrees(wire.FileID) (Open, bool)`, only for the source of a copy or clone (E13), which answers false for a pipe, `Remove(wire.FileID)` and `AddTree(tree uint32)`: stub bodies, filled by E7, which adds the method that lists a tree's opens. `Get`, `GetAcrossTrees` and `Remove` compare both halves. `Remove` takes no tree, so `CLOSE` calls `Get` first. `GetAcrossTrees` serves both copies: a duplicate-extents request names its source by `FileId` (MS-FSCC, from memory), and copychunk by a resume key, which E13 resolves to the source's `FileId`. `Add` takes the persistent half from `vfs.EncodeFileID`, which can refuse a ref. For a pipe, told by E6's endpoint field and not by its zero `Ref`, `Add` does not call it, since it refuses a zero `Ref`, and answers a zero persistent half, which names no service open. `Add` never issues 0 or all-ones as a volatile half: a pipe's persistent half is 0, so with a volatile half of 0 an all-zero `FileId` would name a pipe, and a related member sends all-ones for the file of the one before it (MS-SMB2 3.2.4.1.4, from memory). `Add` can fail after the service's open succeeded, and E7 owns that case. One such failure is a tree disconnected while the open was being made. The table holds the set of connected trees, not of disconnected ones, which would have no bound since a tree's ID is never reissued: E6's `TREE_CONNECT` enters its tree with `AddTree`, after its last refusal and before `Revoked` can find the tree. E7's method that lists a tree's opens drops the tree and removes those opens in the same hold of the lock, so of `TREE_DISCONNECT` and `Revoked` (E9, which calls it too for a tree it ends) only one gets each open. `Add` refuses an open of a tree not in the set with `core.ErrNoTree`, which is `STATUS_NETWORK_NAME_DELETED` (RFC 22 §16.5), with a test.
- **Acceptance criteria:**
  - The package builds with the fields above, and `core` imports nothing of it.
  - A request the router routes today carries a non-nil `*State` on its connection, with no session, no tree and no open.
  - Two requests of one connection reach the same `Conn`, and two connections reach different ones.
  - No constant of a `Caps` field's type is declared.
- **Tests:**
  - On a router from `Protocol.NewConn`, route a message, set the current open on its state, route an unrelated second message: the second holds no current open and the same `Conn`, and a message routed on a second router from the same `Protocol` holds another. It fails if the router hands out one shared `*State`, a `Conn` per request or one `Conn` for every connection. Unit, no double.
  - Route a related message with the first as `prev`: it holds the first's current open. With a nil `prev` it holds none. It fails if the router ignores `prev`. Unit.
  - Routing a message allocates once, as NFS's `TestHeaderStageAllocs` asserts, skipped under the race detector. It fails if the state is allocated apart from its request. Unit.
  - No test of `FileIDs`: its bodies are stubs.
- **Rules:** as §2.

### T1.2 The handler set and the operation table

**Subtask T1.2 estimate: 1 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R4 to R7.
- **Deliverables:**
  - `ops.Handlers struct{ VFS vfs.Service }`, built by `smb.New`, its fields and methods added by each handler epic.
  - `ops.Table(h *Handlers) *core.OpTable`, the shape of `nfs/ops/v3.Table`: the error table `smb.go` builds today, `holds` false, `Protocol` `"smb"`, no row. `smb.New` serves it.
- **Acceptance criteria:**
  - `smb.go` builds no error table and names no operation.
  - A `NEGOTIATE` is answered `STATUS_NOT_SUPPORTED`, a malformed header `STATUS_INVALID_PARAMETER`, a `CANCEL` nothing.
  - E3 adds a command by adding its file and one `core.Row` line in `ops/table.go`.
- **Tests:**
  - `Table`'s errors map `core.ErrDecode` to `STATUS_INVALID_PARAMETER`, `core.ErrNotSupported` to `STATUS_NOT_SUPPORTED`, `protocol.ErrCancel` to no reply and an unknown error to `STATUS_INTERNAL_ERROR`. It fails if a row is lost in the move. Unit.
  - The existing loopback tests of `smb` pass unchanged: they fail if a client is answered differently. They do not show that the table moved; the test above and the first acceptance criterion do.
- **Rules:** as §2.

### T1.3 The callbacks value

**Subtask T1.3 estimate: 0.5 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R8, R9.
- **Deliverables:**
  - `type callbacks struct{ client atomic.Uint64 }` in `smb/callbacks.go`, with `var _ vfs.Callbacks = (*callbacks)(nil)`. E5 constructs it, passes it to `Connect` and stores in `client` the `vfs.ClientID` `Connect` answers. A callback the service sends before that reads zero, no client; E9 and E11 fill its methods and add what they reach a session through.
  - `RecallGrant` returns not sent and no error; `Notify` and `LockWaitOver` return an error; `Revoked` does nothing; `RecallAny` returns nil.
  - An entry in `test/deadcode/baseline.txt` for each of the four methods no caller or test reaches, all but `RecallAny`. The epic that first reaches one removes its entry.
- **Acceptance criteria:**
  - The assertion that the type satisfies `vfs.Callbacks` compiles.
  - No constructor exists: it lands with its caller in E5.
- **Tests:**
  - `RecallAny` returns nil for any `keep`, on a value built with a client ID. It fails if the method is later written to refuse. Unit.
  - No test of the other four: their bodies are stubs.
- **Rules:** as §2.

## 7. Order of work

```mermaid
graph LR
  T11["T1.1 request state"] --> S(["S1: SMB surface frozen"])
  T12["T1.2 handlers and table"] --> S
  T13["T1.3 callbacks value"] --> S
  classDef default fill:none,stroke:#888
```

The three subtasks do not depend on each other and can be done at once.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T1.1, T1.2, T1.3 | 3 | none | one review freezes the whole surface at S1 |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **Settled outside this document.** RFC 20 §3.3's example of `RecallGrant` takes the `Handle` argument RFC 17 §3.2 declares, and the SMB plan places `ioctl/` in E3. Both land before this document.
- **Two types named `Caps`.** RFC 20 §4.9's `protocol.Caps` is what a connection negotiated; `vfs.Caps` travels on a `vfs.Call`. Both names stay, as each RFC writes them.
- **`TREE_CONNECT` makes a second read.** After `Root`, E6 also calls `StatFS`, for the share's ID. #8656 writes it in RFC 17 §4.9, RFC 20 §4.3 and §4.10, RFC 22 §5.1 and Appendix G, and the SMB plan's T6.1.
- **Write-through after a durable reconnect.** E10 builds a new entry of the table, but `vfs.OpenResult` does not answer `FILE_WRITE_THROUGH` and the record's `Adapter` bytes are empty (RFC 22 §16.4). E10 settles where the flag is kept, before T10.2: without it, later writes are no longer stable, against RFC 22 §9.4.
- **`TREE_DISCONNECT` closes its tree's opens.** RFC 22 Appendix G says it closes every open of the tree, and that no service call does it (plan gap 36, with how a `CREATE` closes its open when the table refuses it); closing them one `Close` at a time is more than the one state-changing call RFC 20 §4.3 allows a handler. A docs pull request settles, before E6 or T7.2 starts, whichever is first, whether RFC 20 exempts it or the service gets one call for it. A pipe has no service open, so it only leaves the table.
