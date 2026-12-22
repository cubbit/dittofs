# Epic 1: SMB v2 surface

**Sources:** RFC 20 [§2.5](../docs/internals/rfcs/rfc-20-adapters.md) (the SMB packages), §2.2 (what an adapter may hold), §3.3 (the callbacks value), §4.7 (`Request.State`), §4.8 (one table for every dialect) and §4.9 (`Caps`). RFC 17 [§3.2](../docs/internals/rfcs/rfc-17-vfs.md) (`vfs.Callbacks`). RFC 22 [§5.1](../docs/internals/rfcs/rfc-22-smb.md) (share flags), §6.3 and §6.4.
**Track:** the team.
**Epic 1 estimate: 3 subtasks, 2.75 man-days.**
**Depends on:** RFC 20's S1, the core surface: `core.OpTable`, `core.Row`, `core.Request`, `core.ErrorTable`. RFC 20's SMB scaffold: `smb.New`, `smb/protocol` and `smb/wire`. Both are on `develop`.
**Blocks:** S1, and through it E2 to E16: every handler epic reads the request state, adds rows to the table and fills the callbacks value.

## 1. Goal

E1 fixes what several epics of SMB share before any of them is built: the request state handlers read, the handler set and its table, and the callbacks value. No SMB behaviour changes: a client is answered what it is answered before this epic.

**At the end of the epic:**

- `smb/protocol` declares the request state a handler reads through `core.Request.State`: the session, the tree, the connection's `Caps`, the session's `FileId` table and the chain's current open.
- `smb/ops` holds `Handlers` and the one operation table with its error table, and `smb.New` serves that table. The table has no row, so every command is answered `STATUS_NOT_SUPPORTED`.
- `smb` holds the per-client value that implements `vfs.Callbacks`.
- The branch builds, every new package has a test that can fail, and S1 holds.

### 1.1 In scope

- `smb/protocol`'s request state and the `Caps` it carries, with stub bodies on the `FileId` table.
- `smb/wire`'s `FileID` type, which the `FileId` table is keyed by.
- `smb/ops`: `Handlers`, `Table` and the error table that `smb.go` builds today.
- `smb/callbacks.go`.

### 1.2 Out of scope

- How the state is filled: `Caps` at `NEGOTIATE` (E3), the session and its registry and registering the callbacks value at `Connect` (E5), the tree at `TREE_CONNECT` (E6), the `FileId` table's bodies and the current open (E7).
- Every command row, its structs and its handler: each in its epic.
- The `ioctl/` package and the dispatch of `IOCTL` by control code: E3, whose `FSCTL_VALIDATE_NEGOTIATE_INFO` is the first control code (§4, D3).
- Callback bodies, and with them the rule that a callback returns within its context's deadline: `RecallGrant` and `Revoked` in E9, `LockWaitOver` and `Notify` in E11.
- That every `FileId` in the table can be resolved back to its open or is refused, and that a volatile half is not reissued while a held request names it (RFC 20 §2.2): E7, which writes the table's bodies.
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
- **S1**, the synchronisation point "SMB surface frozen", reached when E1 lands. What E1 exports does not change after it.

## 2. How the general rules apply

The rules are those of [the SMB plan's §1.5](rfc-22-smb-plan.md#15-general-rules-for-each-epic), cited by number and title and not copied.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, Independent unit tests, under `-race` | T1.1, T1.2, T1.3 | Each subtask carries its own tests, with no other epic's code ([Writing tests](../CLAUDE.md#writing-tests)). |
| rule 2, Fuzz tests where relevant | none | E1 decodes no byte a peer sent. |
| rule 3, Observability follows RFC 25 and RFC 20 §10 | T1.2 | The table names its protocol `smb`; no recorder, span or log line is added. |
| rule 4, Leaks, allocations and profiles | T1.2 | The loopback tests of `smb.New` keep ending in `adaptertest.CheckLeaks`. No codec is written and the `FileId` table has stub bodies, so no allocation gate or profile applies. |
| rule 5, Known failures shrink | none | No SMB suite is turned on, so no listed failure turns green. |
| rule 6, v2 ignores v1 | T1.1, T1.2, T1.3 | Nothing is copied from v1. |
| rule 7, Real dependencies for properties of those dependencies | T1.2 | What a client is answered is read over real TCP, by the existing tests of `smb`. |
| rule 8, Translate, never decide | none | E1 adds no handler and no translation. |
| rule 9, Code comment conventions | T1.1, T1.2, T1.3 | The comment in `smb.go` on where the table is built moves with the table and is rewritten ([Code comments](../CLAUDE.md#code-comments)). |
| rule 10, A test must be able to fail | T1.1, T1.2, T1.3 | Each test below names the change that fails it; no test asserts a stub's answer ([Verifying a change](../CLAUDE.md#verifying-a-change)). |
| rule 11, A symbol is exported only if an interface uses it | T1.1, T1.2, T1.3 | Every exported symbol below names the package that reads it; the callbacks type is unexported. |
| rule 12, Each subtask creates only what it declares | T1.2, T1.3 | No `ioctl/` package and no row (D3). The five callback methods exist at once because `vfs.Callbacks` requires all five (D4). |
| rule 13, Nothing deferred is lost | T1.2 | The `ioctl/` dispatch goes to E3 (§1.2). |

## 3. Requirements and invariants

**What a handler reads**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `core.Request.State` is SMB's session, tree, `Caps`, `FileId` table and the chain's current open. `core` carries it and never reads it. | invariant | RFC 20 §4.7 | T1.1 |
| R2 | A handler asks its session's `Caps`, reached through `r.State`, and never compares a dialect number. `Caps` holds `Signing`, `Encryption`, `Leases`, `Durable`, `Multichannel` and `LargeMTU`. | invariant | RFC 20 §4.9 | T1.1 |
| R3 | An adapter MUST NOT hold a cache of anything the service returns beyond the request that read it. A tree keeps its root handle and the marks the adapter itself enforces, never the `vfs.ShareInfo`. | MUST NOT | RFC 20 §2.2, RFC 22 §5.1 | T1.1 |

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
- **R2:** the declaration: `State` carries `Caps` and no dialect number.
- **R3:** the declaration: `Tree` has no field for a `vfs.ShareInfo`.
- **R4:** `TestRouteGivesTheOneTableAtNoLevel`, which holds every command to one table.
- **R6:** `core.NewOpTable` takes the rows as arguments and there is no registry to append to.
- **R7:** `ops/table_test.go`, which does not compile if `Table` leaves `smb/ops`.
- **R8:** the declaration: `callbacks` holds a client ID and nothing about files.

## 4. Decisions this epic takes

- **D1, the state is one struct of pointers and values, and its `FileId` table is a concrete type.** `State` holds the session, the tree, `Caps`, the table and the current open. Handlers call methods on `*FileIDs`, with no interface: there is one implementation. NFS does the same with `nfs/protocol.State`. `decision:` none.
- **D2, the session and the tree hold only what `vfs.Call` does not.** Identity and `vfs.SessionRef` already reach a handler in `r.Call`, so `Session` holds the session ID alone. `Tree` holds its ID, the root handle `Root` answered, whether it is the `IPC$` pipe endpoint, whether every later request on it must be encrypted and whether the share is continuously available (RFC 22 §5.1, §6.3, §6.4). It keeps no `vfs.ShareInfo`: RFC 20 §2.2 forbids caching what the service returned, and a right taken from a user would stay in the tree. E5 and E6 add fields only through a change to this surface. `decision:` none.
- **D3, E1 creates no `ioctl/` package.** RFC 20 §2.5 places one file per control code under `ops/ioctl/`, and no RFC fixes the type of that dispatch. A package with no control code would be an empty package with no caller, which rule 12, Each subtask creates only what it declares, forbids, and the `IOCTL` row that dispatches comes with the first control code. E3 adds both. Prior art: the NFS packages landed with their first rows. `decision:` none.
- **D4, the callbacks value declares all five methods.** `vfs.Callbacks` is one interface, so the value cannot exist with fewer. `RecallGrant`, `Notify`, `Revoked` and `LockWaitOver` do nothing until E9 and E11; `RecallAny` returns nil, which is its final behaviour. NFS does the same in `internal/adapter/nfs/callbacks.go`. `decision:` none.
- **D5, `FileID` is declared in `smb/wire`.** It is what the `FileId` table is keyed by, with two halves, `Persistent` and `Volatile`, as MS-SMB2 2.2.14.1 names them (from memory). The codec generator takes a struct field only as a union's arm, so each command's struct declares the two halves as two `uint64` fields and its handler builds the `FileID`. `decision:` none.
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
    state.go          State, Session, Tree, Caps and its kinds, FileIDs        [T1.1]
    state_test.go                                                              [T1.1]
    stages.go         Route gives each request its own State                   [T1.1]
    stages_test.go    the routed request now carries a state                   [T1.1]
  ops/
    handlers.go       type Handlers                                            [T1.2]
    table.go          func Table                                               [T1.2]
    errors.go         the error table                                          [T1.2]
    table_test.go                                                              [T1.2]
```

## 6. Subtasks

### T1.1 The request state

**Subtask T1.1 estimate: 1.25 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R1, R2, R3.
- **Deliverables:**
  - `wire.FileID struct{ Persistent, Volatile uint64 }`, read by `protocol` and `ops`.
  - `protocol.State struct{ Session *Session; Tree *Tree; Caps Caps; Files *FileIDs; Current vfs.OpenRef }`, read by every handler epic. The router sets a new, empty `State` on every request it routes; E3 to E7 fill it. E7 makes the router give a related compound member the previous member's state (RFC 20 §4.7).
  - The comment on `Route` and `TestRouteGivesTheOneTableAtNoLevel`, which say a routed request has no state, rewritten.
  - `protocol.Session struct{ ID uint64 }` (E5 fills, handlers read).
  - `protocol.Tree struct{ ID uint32; Root vfs.Handle; Pipe bool; Encrypt bool; Available bool }` (E6 fills, E7 resolves paths from `Root`, E3's stage reads `Encrypt`, E9's `Revoked` and E10's `CREATE` read `Available`, a continuously available share).
  - `protocol.Caps` as RFC 20 §4.9 writes it, with `SigningAlg`, `Cipher`, `LeaseKind` and `DurableKind` declared; E3 adds their constants with the function that computes `Caps`.
  - `protocol.FileIDs`, with `Add(vfs.OpenRef) (wire.FileID, error)` (`vfs.EncodeFileID` can refuse a ref), `Get(wire.FileID) (vfs.OpenRef, bool)` and `Remove(wire.FileID)`: stub bodies, filled by E7.
- **Acceptance criteria:**
  - The package builds with the fields above, and `core` imports nothing of it.
  - A request the router routes today carries a non-nil `*State` on its connection, with no session, no tree and no open.
  - No constant of a `Caps` field's type is declared.
- **Tests:**
  - Route a message, set the current open on its state, route an unrelated second message: the second holds no current open. It fails if the router hands out one shared `*State`. Unit, on `protocol`'s own router, no double.
  - No test of `FileIDs`: its bodies are stubs.
- **Rules:** as §2.

### T1.2 The handler set and the operation table

**Subtask T1.2 estimate: 1 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R4 to R7.
- **Deliverables:**
  - `ops.Handlers struct{ VFS vfs.Service }`, built by `smb.New`, its methods added by each handler epic.
  - `ops.Table(h *Handlers) *core.OpTable`, the shape of `nfs/ops/v3.Table`: the error table `smb.go` builds today, `holds` false, `Protocol` `"smb"`, no row. `smb.New` serves it.
- **Acceptance criteria:**
  - `smb.go` builds no error table and names no operation.
  - A `NEGOTIATE` is answered `STATUS_NOT_SUPPORTED`, a malformed header `STATUS_INVALID_PARAMETER`, a `CANCEL` nothing.
  - E3 adds a command by adding its file and one `core.Row` line in `ops/table.go`.
- **Tests:**
  - `Table`'s errors map `core.ErrDecode` to `STATUS_INVALID_PARAMETER`, `core.ErrNotSupported` to `STATUS_NOT_SUPPORTED`, `protocol.ErrCancel` to no reply and an unknown error to `STATUS_INTERNAL_ERROR`. It fails if a row is lost in the move. Unit.
  - The existing loopback tests of `smb` pass unchanged: they fail if `New` stops serving the table.
- **Rules:** as §2.

### T1.3 The callbacks value

**Subtask T1.3 estimate: 0.5 man-days.**

- **Track:** the team. **Depends on:** none.
- **Covers:** R8, R9.
- **Deliverables:**
  - `type callbacks struct{ client vfs.ClientID }` in `smb/callbacks.go`, with `var _ vfs.Callbacks = (*callbacks)(nil)`. E5 constructs it and passes it to `Connect`; E9 and E11 fill its methods and add what they reach a session through.
  - `RecallGrant` returns not sent and no error; `Notify`, `Revoked` and `LockWaitOver` do nothing; `RecallAny` returns nil.
- **Acceptance criteria:**
  - The assertion that the type satisfies `vfs.Callbacks` compiles.
  - No constructor exists: it lands with its caller in E5.
- **Tests:**
  - `RecallAny` returns nil for any `keep`, on a value built with a client ID. It fails if the method is later written to refuse or to send. Unit.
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
| 1 | T1.1, T1.2, T1.3 | 2.75 | none | one review freezes the whole surface at S1 |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **Settled outside this document.** RFC 20 §3.3's example of `RecallGrant` takes the `Handle` argument RFC 17 §3.2 declares, and the SMB plan places `ioctl/` in E3. Both land before this document.
- **The total is under the SMB plan's 3 man-days**, since the `ioctl/` table moved to E3.
- **Two types named `Caps`.** RFC 20 §4.9's `protocol.Caps` is what a connection negotiated; `vfs.Caps` travels on a `vfs.Call`. Both names stay, as each RFC writes them.
