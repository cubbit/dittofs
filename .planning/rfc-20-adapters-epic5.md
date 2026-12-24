# Epic 5: adapters v2 dispatch

**Sources:** [RFC 20](../docs/internals/rfcs/rfc-20-adapters.md) §3.1's drain filter, §4.1 (one pipeline), §4.2
(the operation table), §4.3's compound runner and reply budget, §4.5 (error tables: the type and
its mapping), §4.6 (held requests), §4.7's pipeline, runner, middleware, `Park` and `HoldCodec`,
§4.8's table selection, §6.3 (the cap of 64, the reply reservation), §6.4's request deadline,
§6.5's client cancel, §6.6, §6.9's request rows, §6.10's pipeline row, §10, and §9's A4, A6,
A7, A15, A16 and A17; [RFC 24](../docs/internals/rfcs/rfc-24-resources.md) §3.3, §3.4, §4.3 and §6.1's rule on held
requests; [RFC 17](../docs/internals/rfcs/rfc-17-vfs.md) §5.9's `WithHold`. Cited, not owned: RFC 20 §4.4's
expired-credential check, §5.3, §5.5's note on the reader and §6.8 (who holds a buffer), §6.1;
RFC 17 §4.3 (errors and their kinds); [RFC 25](../docs/internals/rfcs/rfc-25-observability.md) §8.2 (the
registry's calls); [RFC 22](../docs/internals/rfcs/rfc-22-smb.md) §6.3 (the re-run backoff).
**Track:** A.
**Epic 5 estimate: 17 subtasks, 26.5 man-days.**
**Depends on:** **S2, `testproto` and the import test in CI**: E1's frozen surface of `core`,
E2's `testproto` with its stateful half, `adaptertest.CheckLeaks`, the `adapter-conformance`
suite and its end-to-end specification, the `unit/adapter-allocs` cell. **E3**: the bodies of
`pkg/resources`, which every subtask that reserves needs. **E4**: `NewServer`'s body, for
T5.9's resolution and refusals (#4536); and `Server`, accept, the reader and the writer of
`Conn`, for the two subtasks that need a socket, T5.1c and T5.10; every other subtask is
tested at the pipeline's seam (D2, §7).
**Blocks:** E4's writer, which must pass the suite of `out` that T5.1a lands (D1); E4's drain,
close and cancellation tests, which run this pipeline; S3, which for this epic is T5.1c, and
through it E6's `New`; RFC 17's clone wait, which reads `vfs.WithHold`.

---

## 1. Goal

Epic 5 gives `core` its request path: one pipeline that takes a framed record from a connection
and hands the writer a reply, the operation and error tables it reads, the compound runner, the
requests it holds and parks, the middleware around every handler, and the metrics, spans and
logs of all of it.

**At the end of the epic:**

- `Request.Park` and `Conn.Send` have their bodies, `NewErrorTable` and `NewOpTable`, whose
  bodies #4194 gave with `ErrorTable.Map`'s, have every check RFC 20 §4.7 names, and `core` has
  its pipeline, runner, hold table and middleware chain, all unexported;
- with E4, a `testproto` request over loopback is framed, checked, run against `memory.New` and
  answered, and `TestConformanceEchoEndToEnd` is gone from `test/adapter/known.yaml`, which is
  then empty of this epic's entries;
- every chained, compound, held, parked, cancelled and draining case `testproto`'s stateful
  half scripts is asserted at the pipeline's seam, and what a socket decides over loopback,
  each test ending with `adaptertest.CheckLeaks`;
- `pkg/metrics` resolves a series once, `core` records RFC 20 §10.1's series the request path
  produces, and the pipeline's allocations per request are gated in `unit/adapter-allocs`;
- `pkg/vfs` has `WithHold`, and `*resources.Buf` can move its charge to the hold budget.

### 1.1 In scope

The bodies of `Park` and `Conn.Send`, and the checks `NewErrorTable` and `NewOpTable` still
lack (#4194 gave them and `Map` their bodies); `pipeline.go`,
`compound.go`, `middleware.go` and `metrics.go` in `internal/adapter/core`, and the hold table
in `hold.go`; `Stages.Errors`, `Stages.Protocol`, `OpTable.Protocol`, `Op.MaxMembers`,
`ErrReplyTooBig` (`ErrDecode` and `ErrCancelled` having landed with #4229), as RFC 20 states
them since this pull
request, and `OpTable.Versions` and `Protocol.Tables`, as #4440 declares them; the three
registry calls in `pkg/metrics`; `Buf.Recharge`, `Buf.Charge`,
`BufPool.TryGet`, `BufPool.Ceiling` and `ErrTooLarge` in `pkg/resources`; `WithHold` and its
reader in `pkg/vfs`, with D16's
line in RFC 17 §5.9, the one RFC sentence §4's decisions leave to a subtask; the suite of `out`
and the recorder that passes it (D2); the record walk's fuzz target; the pipeline benchmark and
its gate; the edits to the program's deferral ledger and coverage table that §9 lists.

Thirteen changes to `testproto`, each made by the subtask whose tests need it:

1. `Stages.Errors` set on both stage sets, and `Route` returning its table with its refusal
   where it has chosen one (T5.1a, D6).
2. `Decode` of a header returning the header with its error when its fixed fields decoded and
   its `next` is bad (T5.1a, D6).
3. Each table's `Protocol` set to `testproto` (T5.9, D18); its two tables built in `Tables()`,
   at `NewServer`, not at the first `Route`, with their `Versions` set to {1, 1} and {2, 2}
   (T5.9, D18; RFC 20 §4.7 and §10.1, as #4440 amends them).
4. The compound row's `MaxMembers` set to 8 (T5.4, D10).
5. `Create`'s row given a `resolve` that refuses with `ErrNoSession` once its session has
   ended (T5.5b).
6. The hold row's bound read from a value a test sets on the `Protocol`, `HoldFor` its default
   (T5.5b).
7. `Park`'s reply carrying its name, its encoder refusing a name that does not fit the buffer
   it is handed with an error a new row maps; its handler reading the current filehandle
   before `Park`, so a request can hold on the service's delay and park on its re-drive (R74),
   and again after it, the wait a cancel or a drain ends, then creating a regular file of the
   name, unless the park was cancelled meanwhile, as `done`'s answer (T5.11, D26).
8. A row for `ErrDecode`, with a status of its own, in every table (T5.7, D7); the row that
   names `context.Canceled` naming `ErrCancelled` instead (T5.2a, D17), both landed with #4229;
   a row for
   `ErrReplyTooBig`, with a status of its own, naming neither `Ops` nor `Versions` (T5.3,
   D11); a typed row for
   `&vfs.Delay{Cause: vfs.DelayResources}`, its status `StatusDelay` and no `Hold`, in both
   tables, with the `decision:` on `errorRows` saying so (T5.2a, D17).
9. `Unwrap` returning its header with its error on a bad checksum, so the refusal is answered
   and the connection kept (a related member with none before it still returns none, which
   closes the connection), with RFC 20 §5.5's verdict in that header: its session, the key to
   sign the answer under, or 0 for none, and a flag (32) for an answer signed but not sealed,
   which `Encode` copies to the reply and under which `Wrap` checksums the reply under its
   session and leaves its arguments clear. A bad checksum keeps the session it resolved and
   sets the flag, since the check that failed is the seal's: `testproto`'s stand-in for
   RPCSEC_GSS's failed privacy check, answered `GARBAGE_ARGS` signed under its context and not
   sealed. A message flagged clear (16, which `Msg.Clear` sets) under a session, which it
   refuses as a bad checksum, gets 0, so its refusal goes out neither signed nor sealed: the
   stand-in for an SMB2 request neither signed nor encrypted where signing is required. The
   client checks a reply flagged 32 by its checksum alone, and `Reply` carries the session and
   the flag it came under (T5.1a, D6).
10. A router built by `NewConn(nil)`, as `testproto`'s own tests build it, negotiating up to
    version 2 without calling `Conn.Settings`, whose body is E4's: the seam has no `Conn`
    (T5.1a, D2).
11. `Session` calling `Conn.Established`, and `Conn.Keep` on `Msg.Keep`, only on a non-nil
    `r.Conn`, as change 10 does for `Settings`: both bodies are E4's, and at the seam every
    `Request.Conn` is nil (T5.2b, D2).
12. A `NotFailure` row in both tables, for an error of its own that only `Echo` returns, when
    its payload asks, with a status of its own, so a member answered it is no failure; and a
    `vfs.ErrIO` row in both tables, with a status of its own, and an `Echo` payload,
    `JoinedIO`, whose call returns `errors.Join` of the `NotFailure` row's error and
    `vfs.ErrIO`, for T5.4's compound test of a joined error (T5.4; RFC 20 §4.7's
    `ErrorRow.NotFailure`, as #4583 declares it).
13. A `Read` row in both tables whose `Bound` hook clamps its count to the room it is
    handed, never lowered below one byte, and reports `ok` false where the room cannot hold
    one byte. It reads the file its `PutFH` named through the service and replies its bytes
    and `eof` (T5.4, D11; RFC 20 §4.7's `Invocation.Bound`, as #4583 declares it).
    The row sets its hook, as every `READ` row must (RFC 20 §4.3, as #4583 amends it).

T5.1a's `HeaderCodec.Args` and `ReplyLen` and `Framer.Frame` on `testproto`'s stages are
T5.1a's deliverable, not a change of this list.

### 1.2 Out of scope

- `Server`, listeners, accept and its limits, the reader, the writer and its queue, the read,
  write, idle and handshake deadlines, `Conn`'s fields, `Established`, `Keep` and `Settings`,
  the drain's deadline, asking the service for a draining request's move target: E4. D1 is the
  seam between the two epics.
- **`Conn.Close`'s body: E4.** It orders the context's cancelling, the reader's stop, the
  pipeline's close, `OnClose` and the writer's stop, and all but one of those are E4's. The
  pipeline's close that it calls is T5.1a's, which T5.5b and T5.11 extend to holds and parks
  (§9).
- `adapter_connections`, `adapter_connection_closes_total` and `adapter_bytes_total`: E4, whose
  accept, reader and writer count them, as the plan's epic 4 section and its coverage row for
  RFC 20 §10 say; `adapter_connections` brings back v1's
  `dittofs_client_connections_active{protocol}`, whose ledger row leaves (§9).
- The export ledger's `Map` returning `(s Status, reply, notFailure bool)` and
  `internal/adapter/core/errors.go`'s `ErrDecode` comment, which says the pipeline wraps every
  header `Decode` error: both predate `CloseAfter` and are changed by the core code under
  #7088, not by this plan's text.
- Each protocol's error-table rows, its totality test and the helper that test calls (D5): the
  ledger's row "each protocol's error-table rows and its totality test (RFC 20 §7.3), with the
  helper it calls".
- An NFSv4.1 session's reply budget (`ca_maxresponsesize`, RFC 20 §4.3): the `READ` hook's
  session cap and the per-operation check, RFC 20 §4.3 as #4583 amends it; and the
  bound by a quarter of the slots on calls waiting under `WithHold` (D11, D16): the ledger's row
  "RPCSEC_GSS context table and window; NFSv4.1 slots and reply cache", which now names both.
- `vfs.WithRequestID`: the ledger's row "`vfs.WithRequestID` (RFC 17 §4.7), set from the
  protocol's retry identity". A single node sets no request ID.
- `adapter_translation_refused_total`, `adapter_record_decode_failures_total` and
  `adapter_record_replays_total`: the ledger's new row of that name, owners the RFC 21 and
  RFC 22 plans. The conditions and alert rules of RFC 20 §10.1: E7.
- Checking a `Spec`'s name and labels against RFC 25 §2: the ledger's row "`metrics.Registry`
  an alias of `pkg/metrics`' `Metrics`".
- The one-call rule read per handler and handler tests: the ledger's row "handler tests on
  `memory.New` and `vfstest.Faults` (§7.2)". Codecs: the row "operation codecs, their golden
  vectors". Turns at the reply budget: the row "RFC 24's turns, `Reclaim`, `ShareCap`,
  `Detect`, `Split`".
- Fuzzing the codecs: `testproto`'s frame and header are E2's, the frame cut is E4's, each
  protocol's codecs are its plan's (the ledger's row "operation codecs, their golden
  vectors"). The record walk `core` does itself, by each header's `Next` and each member's
  byte counts, is fuzzed here (T5.4, R93).

### 1.3 Names used here

- **E1**, epic 1, delete v1 and fix the surface: `core`'s exported types with stub bodies.
- **E2**, epic 2, test foundations: `testproto`, the import test, the leak check, the
  `adapter-conformance` suite and the `unit/adapter-allocs` cell.
- **E3**, epic 3, budgets and buffers: the bodies of `pkg/resources`.
- **E4**, epic 4, connections and lifecycle: `Server`, accept, `Conn`'s reader and writer,
  drain, `Reconfigure`. Track B. It has no breakdown document yet.
- **E5**, this epic.
- **E6**, epic 6, protocol scaffolds: `wire/`, `protocol/` and `New` for NFS and SMB.
- **E7**, epic 7, integration with the node.
- **S1**, surface frozen: after E1, `core`'s exported surface changes only with an amendment
  of RFC 20 §4.7.
- **S2**, `testproto` and the import test in CI: after E2.
- **S3**, `core` serves `testproto` end to end: after E4 and this epic's T5.1c, the one
  subtask this document means wherever it says S3. T5.10's gate comes after it.
- **Track A, B, C**: the three lines of work through the middle epics. This epic is track
  A's. The program's split lets track C, while it waits for S3, take three of this epic's
  subtasks that need only E1's types and `testproto`: T5.6, T5.7 and T5.9, whose resolution at
  `NewServer` also needs E4's `NewServer` (#4536). Each says so.
- **The deferral ledger**: the list of everything RFC 20 or develop's v1 provides that the
  branch does not serve yet, each row naming the owner that brings it back.
- **The RFC 21 plan, the RFC 22 plan**: the implementation plans of the NFS and SMB protocol
  RFCs, which own the rows the ledger gives them.
- **Seam test**: a test in `package core_test` that builds a pipeline through `hooks_test.go`
  with a `link` whose `out` is the recorder (D1, D2), hands records to `serve` as the reader
  would, reads the replies with `testproto.Client`, and ends with `CheckLeaks`.
- **Loopback test**: a test in `package core_test` that starts a `core` server on `testproto`
  over `127.0.0.1:0`, drives it with `testproto.Client`, and ends with `CheckLeaks`.
- **Needs E4**: a field each subtask of §6 carries beside **Depends on**, since E4 has no
  subtask ids to name yet: what of E4 must have landed before the subtask can.

## 2. How the general rules apply

Each of the program's ten general rules for an epic
([`rfc-20-adapters-plan.md` §1.5](rfc-20-adapters-plan.md#15-general-rules-for-each-epic)),
cited by number and title, and how it applies here or why it does not.

| Rule | Subtasks | How |
| --- | --- | --- |
| rule 1, independent unit tests, under `-race` ([`CLAUDE.md`, Writing tests](../CLAUDE.md#writing-tests); [Verifying a change](../CLAUDE.md#verifying-a-change)) | all | every test is in `package core_test` and imports no protocol but `testproto`. Each part is tested once, at the pipeline's seam: a record handed to `serve`, its replies read from a recorder in `out`'s place that passes the suite E4's writer must pass too, a verified implementation and not a stand-in (D1, D2). What a socket decides is asserted by T5.1c's loopback tests, on E4's real `Conn`. Errors, delays and holds come from `vfstest.Faults` over `memory.New`. Time is an input (D24): no test sleeps |
| rule 2, fuzz tests where relevant | T5.4 | the record walk `core` does itself reads a peer's bytes: each chain member's offset is the `Next` of the header before it, and each compound member's the byte counts `ReadOp` and `Decode` returned. `FuzzRecordWalk` holds R93 over arbitrary records. The frame and the codecs are E2's and the protocols' (§1.2) |
| rule 3, observability follows RFC 25 and RFC 20 §10 | T5.9, T5.6, T5.1b, T5.4, T5.5b | T5.9 resolves every series once per server and table; each later subtask records its own through it and reads it back in its tests; spans are T5.1b's (request) and T5.6's (operation), a held request's attempts T5.5b's; the stages of `adapter_wire_seconds` are T5.1b's for a request, around T5.6's hinge at the call, T5.4's for each member and T5.5b's for each attempt, per RFC 20 §10.1 (R97); `testproto` records nothing |
| rule 4, leaks and allocations | all seam and loopback tests, T5.10 | every seam and loopback test ends with `adaptertest.CheckLeaks` over all four budgets; T5.10 checks in the pipeline's allocations per record sent, which `unit/adapter-allocs` gates |
| rule 5, v2 ignores v1 | all | nothing is lifted: RFC 20 Appendix B marks none of v1's dispatch keep |
| rule 6, nothing deferred is lost | T5.7, T5.4, T5.5b, T5.9 | the ledger rows §1.2 cites, each as §9's list of edits to the ledger leaves it |
| rule 7, code comment conventions ([`CLAUDE.md`, Code comments](../CLAUDE.md#code-comments)) | all | each decision of §4 leaves the marker it names at its code site; RFC 20's notes go at theirs. As `decision:`: parked requests off the hold floor, `Pends` asked only for an error the service returned, a call in the service pending past the ceiling and the floor, context and attribute reads served while draining, a drain's refusal answered by an interim with no final, the expired credential running only releases, a status's wait for its buffer closing its connection at 30 s (D9), the panic line written once a minute per table operation and the frame that panicked, so a peer that can trigger a panic takes that minute's stack line (R80), a chain member refused after its chain gave its place back waiting for the one status wait in no place, which only the receive pool bounds (D9). As `ponytail:`: the cancel record's 5 s, `unwrap` on the reader (in `serve`, D8), a chain split per member under contention (D8), the cap of 64, one goroutine per request, one reply reservation of a compound's summed bounds and its `ReplyLen(h)` (D11) |
| rule 8, a test must be able to fail ([`CLAUDE.md`, Writing tests](../CLAUDE.md#writing-tests)) | all | each test in §6 names the change that fails it; the end-to-end specification fails today and passes only on E4's and this epic's bodies |
| rule 9, a symbol is exported only if RFC 20's interface uses it | T5.7, T5.2a, T5.3, T5.1a, T5.1b, T5.4, T5.5a, T5.9 | `core` gains five exported fields, `Stages.Errors` (D6), `Stages.Protocol`, `OpTable.Protocol` and `OpTable.Versions` (D18) and `Op.MaxMembers` (D10), a method, `Protocol.Tables` (D18), and three errors, `ErrDecode` (D7), `ErrCancelled` (D17) and `ErrReplyTooBig` (D11); `pkg/adapter` gains `Deps.SampleRatio`, `Deps.TraceIDs`, `StartRequestSpan` and `TraceIDFromContext` (T5.1b), as #4440 declares them in RFC 20 §3.4 and §10.2; `core` also gains `HeaderCodec.Args` and `ReplyLen` and `Framer.Frame` (T5.1a) and `OpTable.EncodeResult` and `Invocation.EncodeHead` (T5.4), as #4478 declares them, and `ErrorRow.NotFailure` with `Map`'s third result (T5.4), as #4583 declares them; `Bind`'s `bound` and `Invocation.Bound` taking the request and the room and reporting whether it fits, `func(r *Request, req *Req, room int) (n int, ok bool)` and `func(r *Request, room int) (n int, ok bool)` (T5.4), as #4583 declares them, a changed signature rather than a new symbol; `Row`, `Decoder`, `Encoder` and `Hooks` (T5.1a), as #4562 declares them, which `feat/storage-v2`'s RFC 20 gained with #4751; `pkg/resources` gains `Buf.Recharge`, `Buf.Charge`, `BufPool.TryGet` and `BufPool.Ceiling` (T5.3, T5.5a, landed), and `BufPool.Charge` and `Join` (T5.4) (D8, D9, D11), each with its RFC amendment and its golden file in `testdata/surface`; everything else in `core` is unexported. `pkg/vfs` and `pkg/metrics` are outside RFC 20's surface: their additions are RFC 17 §5.9's and RFC 25 §8.2's |
| rule 10, each subtask creates only what it declares | all | no totality helper (D5), no session reply budget (D11), no request ID, no series this epic does not record; a part built before the pipeline names the subtask that wires it |

## 3. Requirements and invariants

`Source` cites RFC 20 unless it names another RFC.

**The pipeline**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | Every request passes the stages in §4.1's order: decode header, unwrap, admit, replay check, decode args, resolve IDs, the call, map error, encode, wrap, send. There is one implementation, parameterized per protocol by its stages; no protocol writes its own | MUST NOT | §4.1, §4.7, §9 A4 | T5.1a |
| R2 | A request refused before the call reaches no service operation; where its arguments decoded, its `Encode` still runs, handed no reply, and encodes the status alone | invariant | §4.1, §4.7 | T5.1a, T5.2b |
| R3 | A header or arguments that do not decode are answered with the protocol's own answer for them, and the request does not run (D6 says what a header must have decoded to be answered, D7 how the answer is forced to exist) | MUST | §4.1 | T5.7, T5.1a |
| R4 | A message `Unwrap` refuses is answered as the connection's table maps the refusal, a `NoReply` row included, and the connection is kept; where the protocol closes it instead (a message that fails decryption), it is closed through `Conn.Close` and answered nothing (D6 says how `Unwrap` says so) | MUST | §4.1, §4.7 | T5.1a |
| R5 | A reply `Lookup` returns is wrapped and sent, and nothing runs; an error it returns is mapped by the table; `nil, nil` runs the request. The encoded reply of a row marked `Cacheable` is handed to `Store` before `Wrap` | MUST | §4.1, §4.7 | T5.1a, T5.4 |
| R6 | A nil stage takes its default, filled once at accept so the pipeline never checks for nil: `Security` passes messages unchanged, `Replay` checks nothing, `Flow` is the fixed cap of 64 | MUST | §4.7 | T5.1a, T5.3 |
| R7 | `Hold` is required where a table holds and nil elsewhere: a nil one cancels nothing, and a table that holds is never run without it (D25) | MUST | §4.7 | T5.1a |
| R8 | The table is chosen by `Route` from the decoded header, before any argument is decoded; a version or dialect selects a table or a row, never a branch in a handler | invariant | §4.8, §4.7, §9 A17 | T5.1a, T5.2b |
| R9 | Requests decoded on one connection run concurrently, and their replies are sent as each completes, in any order; nothing serializes them beyond the members of one compound | MUST NOT | §6.1, §6.6 | T5.4 |
| R10 | Each admitted request runs on a goroutine of its own, with no worker pool; the reader blocks in `Admit` | invariant | §6.9, §6.6 | T5.1a |
| R11 | A request's goroutine never waits on a client: it hands its reply to the connection's writer and ends | MUST NOT | §6.1 | T5.1c |
| R12 | No lock of the adapter is held across the service call: the table the pipeline keeps per connection is locked for the lookup only | invariant | §6.6, §6.9 | T5.5b |
| R13 | The pipeline reaches the service only through the `Deps.VFS` its server was built with; nothing looks the service up while serving | invariant | §9 A16, §4.7 | T5.4 |
| R14 | Every pipeline test ends with every budget's reserved bytes at zero | test row | RFC 24 §9 (R3); §6.8 | T5.1a, T5.2b, T5.4, T5.8, T5.5b, T5.5c, T5.11, T5.1c |

**Tables and row checks**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R15 | `NewOpTable` builds a table and checks it: codes unique, ranges well formed, and no `ErrorRow.Hold` unless the table holds | MUST | §4.7 | T5.2a |
| R16 | An operation the table lacks is answered `ErrNotSupported` by the pipeline, before argument decoding | MUST | §4.2, §4.7 | T5.2b |
| R17 | An operation the operator switched off by name is answered as one the table lacks; no handler checks the setting | MUST | §4.2 | T5.2b |
| R18 | An operation outside its row's `Versions` is answered `ErrVersion`; the handler does not run | MUST | §4.2, §4.7 | T5.2b |
| R19 | A row's `Needs` is checked against the request's `Level` before the handler runs: the ordered precondition answers `ErrNotNegotiated`, `ErrNoSession` or `ErrNoTree`, a missing current filehandle `ErrNoFH`. No handler checks a precondition its row carries | MUST | §4.2, §4.7, §9 A15 | T5.2b |
| R20 | A request whose `Evidence` has expired is refused `ErrExpired` after `Resolve`, unless its row is marked `Op.Expired` or its role is `RoleRelease`. `RoleFlush` does not exempt a request from the expiry check, although the drain filter serves it | MUST | §4.4, §4.7 | T5.2b |
| R21 | Outside R46's judgment of a compound while draining, which calls it before `Resolve`, `Invocation.Role` is called only while draining or on an expired credential, after `Resolve`; where it is nil `Op.Role` decides | MUST | §4.7 | T5.2b, T5.1a |

**Admission and the reply reservation**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R22 | Where a protocol supplies no `Flow`, a connection has at most 64 requests in flight, counted at admit; at the cap it is not read until a request completes | bound | §6.3, §6.9; RFC 24 §3.4 | T5.3, T5.1a, T5.1c |
| R23 | Once its arguments are decoded, a request reserves its reply bound and its header's `ReplyLen(h)` from the reply pool before the service is called | MUST | RFC 24 §3.3; §4.2, §6.3 | T5.3, T5.1a |
| R24 | A reply reservation waits under its attempt's deadline (R81), and its wait's end there is an `ErrDelay` naming `DelayResources`, which the adapter builds itself and the table answers at once: its status's buffer waits at most 30 s, and past that its connection closes (D9) | MUST | RFC 24 §3.3, amended (D9); §6.3, §4.1, §6.4 | T5.3, T5.8, T5.11 |
| R25 | A reply's reservation is released on every path: with the reply once the writer has sent or discarded it, and at once where no reply goes out | MUST | RFC 24 §3.3; §4.7 | T5.1a |

**Error tables**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R26 | `Map` takes the most specific row that matches, in a total order: a row whose `Err` is a typed value before one whose `Err` is a sentinel; then a row naming `Ops` and `Versions`, `Ops` alone, `Versions` alone, neither | MUST | §4.7, §4.5 | T5.7 |
| R27 | A row's `Err` is matched with `errors.Is`: a sentinel matches its whole class, a typed value its own kind only | MUST | §4.5, §4.7; RFC 17 §4.3 | T5.7 |
| R28 | `NewErrorTable` refuses two rows equal in that order that can match the same error, operation and version | MUST | §4.7 | T5.7 |
| R29 | An error with no row is answered the protocol's server-fault status, logged at error and counted in `adapter_unmapped_errors_total` | MUST | §4.5, §9 A7, §10.1 | T5.7, T5.1b |
| R30 | A `NoReply` row sends no final reply and frees the reply reservation; in a table that holds, an interim grants the request's credits, holds nothing and counts toward neither the pending ceiling nor the hold floor | MUST | §4.7, §4.6, §3.1 | T5.7, T5.1a |
| R31 | Expected refusals are logged at debug, unexpected errors at error | MUST | §4.5, §10.3 | T5.1b |

**The drain filter**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R32 | While draining, what a request does to state decides whether it runs: `RoleContext`, `RoleFlush` and `RoleRelease` are served, `RoleNone` gets the drain's error, `ErrMoved` or `ErrDraining`, decided per request (which of the two: E4, D23) | MUST | §3.1, §4.7 | T5.1a |
| R33 | A request already handed to the service when the drain begins runs to its answer, and its reply is sent | MUST | §3.1 | T5.4 |
| R34 | A request whose context was cancelled by a closed connection or the drain's deadline is never answered: its reply is dropped, and no error is encoded for it. The two exceptions are a call whose service had already returned its own result on a `Cacheable` row, whose reply the replay cache keeps so a retransmission does not run it twice (§6.5), and an NFSv4.1 compound whose `SEQUENCE` marked its slot, which RFC 21 epic 8's `core` change handles: the slot must hold a reply, so the cancelled member's status is stored with no member past it run | MUST NOT | §3.1, §6.5; RFC 21 §3.1 (epic 8's slot rule, its R73) | T5.8 |

**The compound runner**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R35 | A compound runs as a sequence of handlers, one per operation, each its own service call; the runner keeps nothing between them but the compound state in the `Request`, and holds no lock across two | invariant | §4.3, §9 A6 | T5.4 |
| R36 | A compound past its protocol's operation cap is refused `ErrTooLong` before any of its operations is decoded or run | MUST | §4.3, §4.7 | T5.4 |
| R37 | The runner decodes exactly `Count` members, each's code read with `ReadOp`, its arguments walked inside the compound's one `HeaderCodec.Args` slice and decoded by that row's `Decode`, moving on by the bytes each returned; bytes left after the last are the compound's decode error, before any member runs | MUST | §4.7 | T5.4 |
| R38 | Outside a drain, a member that does not decode, or names a code its table lacks, is answered with that error once the members before it have run; the runner stops at the first failure, a `NotFailure` row's status being none, and the reply ends there | MUST | §4.3, §4.7, as #4583 amends them | T5.4 |
| R39 | Each operation's reply bound is reserved before it runs, not after, and a single-reply compound's one reservation, or a chain's held reservations with its next member's, never passes a quarter of the reply pool's ceiling, though one member's own charge may (D8, D11; one operation's own bound is its protocol's to cap; a session's own reply budget: the RFC 21 plan) | MUST | §4.3, amended (D11); RFC 24 §3.3 | T5.4 |
| R40 | A chain's members come from one record, each with its header at its own offset; `Decode`, `Unwrap`, `Admit` and `Lookup` run per member, and so does everything from the row checks to the encoding. The chain keeps the place of the member before until the next is admitted; where the next member's first try would wait, it gives the place back and tries once more, and splits and waits only where that try would wait too; a member `Admit` refuses on its first try waits for its status in the kept place (D8) | MUST | §4.7, amended (D8, §9), as #4583 amends it | T5.4 |
| R41 | `Unwrap` and `Route` are handed the member before a related one, so the IDs it inherits are resolved before its check and its handles carry over | MUST | §4.7 | T5.4 |
| R42 | A related member after one that failed, a `NotFailure` row's status being none, is answered with the same status and reaches no service call | MUST | §4.3, as #4583 amends it | T5.4 |
| R43 | A chain's replies are joined with `HeaderCodec.Chain`, and `Wrap` is called once on the joined record; a member `Unwrap` or `Decode` refused is not in it, and goes out in a record of its own (D6); the replies before a member that would wait in `Admit`, or whose reply buffer does not fit at once, while its chain holds reply reservations, or whose reservation would take them past a quarter of the reply pool's ceiling, or whose reservation's bytes would take the record they join, as `Frame` states it (the replies as encoded, `Chain`'s padding between them and `ReplyLen` of the first), past the protocol's record cap, `Framer.MaxRecord`'s bytes, go out as a record of their own before it waits; each split is counted by its reason (D8) | MUST | §4.7, amended (D6, D8, §9), as #4583 amends it | T5.4 |
| R44 | A chain member whose row is `NoReply` stops the chain: the members after it do not run; those before it stay applied and are answered, chained with the refused member's interim, and no final reply follows | MUST | §4.7 | T5.4 |
| R45 | That interim is handed the headers of the members after it, the only part of them decoded, in a slice taken from a `sync.Pool`; a later header that does not decode ends the list there | MUST | §4.7 | T5.4 |
| R46 | While draining, a single-reply compound is judged whole before any operation runs: each operation's role is `Op.Role`, or `Invocation.Role` over its decoded arguments, called before `Resolve`; an operation that does not decode counts as refused | MUST | §4.7, §3.1 | T5.4 |
| R47 | If any operation of it would be refused with a `NoReply` row, the compound runs nothing, answers nothing, and nothing is handed to `Store`, so a retransmission runs | MUST | §4.7 | T5.4 |
| R48 | The runner reads whether it is draining once per single-reply compound, once its reply is reserved and before its first operation; a compound that began while serving runs whole | MUST | §4.7 | T5.4 |
| R49 | The drain error of a compound's refused members is decided once, from every filehandle its members' `Invocation.Handle` name, handed over together (the asking of `MoveTarget`: E4, D23) | MUST | §4.7, §3.1 | T5.4 |
| R93 | Every step of a record's walk moves strictly forward and stays inside the record: a chain member's `Next` lies past the offset of the header that names it and inside the record, a compound member's code takes at least one byte, and its code and arguments take no more than the bytes left. A step that does not is refused as a decode error (R3), nothing past it is read, and the connection closes once the records before it are sent | MUST | §5.2, §4.7 | T5.4 |
| R94 | A chain member whose row is a compound row is refused `ErrNotSupported` | MUST | §4.7, as #4478 amends it | T5.4 |
| R95 | A chain member's replay hit is first looked up under an ended context, the replies before it sent on its `DelayResources` and the hit then looked up again under the member's deadline; its copy, reserved under no client's key, is copied into a buffer of the chain's own taken with `BufPool.TryGet`, the replies before it sent first when that try fails; each such split counts `reply_pool` | MUST | §4.7, as #4478 amends it | T5.4 |
| R96 | A chain member answered with a status alone takes its status's buffer with `BufPool.TryGet` first; refused, the replies before it go out as a record of their own, counted `reply_pool`, and only then does it take the connection's one status wait and wait for its buffer, holding no reply reservation, as D9 states for every chain member | MUST | §4.7, as #4478 and #4583 amend it; RFC 24 §3.3, as #4583 amends it | T5.4 |
| R98 | Before each member of a single-reply compound runs, its `Bound` is handed its room: what is left of the protocol's record cap, `Framer.MaxRecord`'s bytes, after the compound's `ReplyLen(h)`, the replies before it and the bounds of the members that follow it. A member whose hook reports that room below one byte refuses the compound with `ErrReplyTooBig`. The runner makes this check before the first member runs, counting the replies at their bounds, and refuses there, in every version, a compound that check fails, or one with no `READ` whose bounds pass the cap. `core` never reads a count | MUST | §4.3, §4.7, as #4583 amends them; RFC 21 §2.3 | T5.4 |
| R99 | `NewErrorTable` refuses a `NotFailure` row that names no `Ops`, whose `Status` is zero or the fault, that sets `NoReply` or `Hold`, or whose `Err` matches, by `errors.Is`, any value of `vfs.Errors()` or `core.Errors()` | MUST | §4.7, as #4583 amends it | T5.4 |
| R100 | Each protocol's totality test pins its table's `NotFailure` rows, as their `Ops` and `Status`, to the pairs its protocol RFC lists, none for NFS | test row | §7.3, as #4583 amends it | none here: the RFC 21 and RFC 22 plans' totality tests (D5's ledger row) |

**Held requests**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R50 | A held request is a record and a timer: it holds no worker, no goroutine and no admission between attempts; its place under `Flow` is released as the goroutine that began the hold ends, and a re-drive, which starts at `Resolve`, is not admitted again | MUST NOT | §4.6, §6.9; RFC 24 §6.1 | T5.5b |
| R51 | A held request keeps its receive buffer from frame until its final answer, across every re-drive (D12) | invariant | §5.3, §6.8, §4.7 | T5.5b |
| R52 | A call carries `vfs.WithHold` unless its table holds and maps no clone wait. In a table that holds, its `max` is the time from now to the deadline the row that maps `ErrDelay` of `DelayClone` returns, evaluated at arrival with the hold's start at now, so a re-drive's is that deadline less its own start, and none where no row maps it; elsewhere it is the time left to the request's deadline (D16) | MUST | §4.6; RFC 17 §5.9 | T5.5d, T5.5b |
| R53 | A request still unanswered a short interval after it reached the service, or answered an error whose row has a `Hold`, gets its interim from the adapter's own timer. `DelayResources`, which `core` builds for R24, R58 and R70, is mapped by a row with no `Hold`, so none of the three starts a hold, and neither does the service's own `DelayResources` (D17) | MUST | §4.6, §6.3 | T5.5b |
| R54 | The interim of a hold is handed no headers; only a `NoReply` row's interim is | MUST | §4.7 | T5.5b |
| R55 | Each attempt re-runs the held `Invocation`'s `Resolve`, the expiry check of R20 and R21, and `Call`, with the same decoded arguments, under a fresh 30 s attempt deadline inside the hold's bound | MUST | §4.6, §6.4, §4.4 | T5.5b |
| R56 | How long a request is held is its row's `Hold`, evaluated on each attempt's error from the hold's start: a deadline at or before the attempt's time answers `Status` now, and a row without `Hold` is answered at once. The closure is called afresh on each attempt, so a held request follows the live settings | MUST | §4.6, §4.7 | T5.5b |
| R57 | Held requests are counted per connection against a floor of 256 requests and 32 MiB of receive charge, a parked request not among them; past the floor a hold reserves the call's whole receive charge from the hold pool and only then releases the receive reservation | MUST | §4.6; RFC 24 §4.3 | T5.5a, T5.5b |
| R58 | A request neither the floor nor the hold pool can take, whose hold starts on an error the service returned, is answered at once, holds nothing and is counted in `adapter_hold_refusals_total` | MUST | §4.6, §6.3, §10.1 | T5.5b |
| R59 | Every request pending on a connection, held past its interim or parked, counts toward `Stages.MaxPending`; it is checked when a hold starts on an error the service returned and in `Park` for a request not yet pending, and past it the request is answered `ErrTooManyPending` at once | MUST | §4.6, §4.7, as #4744 amends them | T5.5b, T5.11 |
| R60 | A call the interim timer finds still in the service is not refused while it is there: it goes pending past the ceiling, and past the floor with the hold pool full keeping its receive reservation; its interim then withholds its credits and its final reply grants the rest; where its call then returns an error whose row holds, it is held, checked as any hold that starts on an error the service returned, with no second interim | MUST | §4.6, §4.7, as #4744 amends them; RFC 24 §4.3 | T5.5b |
| R61 | Every request of a table that holds is keyed by `HoldCodec.Key`; its interim passes `Security.Wrap`, and its final reply goes out under `Final`'s header | MUST | §4.7 | T5.5b |
| R62 | A held call holds no reply reservation between attempts; each re-run takes one as a new call would | MUST | RFC 24 §4.3 | T5.5b |
| R63 | `Cancels` is asked after `Unwrap`, so an unverified cancel ends no hold; a cancel gets no reply | MUST | §4.7, §6.5 | T5.5b |
| R64 | A client's cancel ends a hold between attempts, and the request is answered: the connection is live, so a final response is always sent. A running attempt is not cancelled: it finishes and answers with its own result | MUST | §6.5, §4.6 | T5.5b |
| R65 | A cancel that finds no hold or park with its key is remembered, and the first request with that key that holds or parks meanwhile ends as cancelled and uses the cancel up | MUST | §4.7, as #4744 amends it | T5.5b |
| R66 | A cancel is remembered for at most 5 s, and at most `MaxPending` of them per connection, the oldest dropped first | bound | §4.7 | T5.5b |
| R67 | A held request keeps its request span across its re-drives, with one child per attempt | MUST | §10.2 | T5.5b |
| R68 | A chain member before the last, answered an error whose row holds, is answered as `Pends` says: pending, the replies before it and its interim going out as one chain and the members after it running once it has answered; or at once, the runner replacing the error with `ErrNotLast` before the table maps it, and the chain goes on. `Pends` is asked only for an error the service returned | MUST | §4.7 | T5.5c |
| R69 | The credits of chain members answered before a pending one ride on its interim and are granted in full | MUST | §4.6, §4.7 | T5.5c |

**Parked requests**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R70 | `Park` refuses a member before the last of a chain with `ErrNotLast`, a request not yet pending on a connection at `Stages.MaxPending` with `ErrTooManyPending`, a draining connection with the drain's error, and, when the request's own reply reservation is larger than the small class, a reply pool that cannot take a small-class one with `ErrDelay` of `DelayResources`; nothing is sent | MUST | §4.7, as #4744 amends it; RFC 24 §3.3 | T5.11 |
| R71 | Otherwise `Park` sends the interim at once and keeps a small-class reply reservation, and no more, while the request waits, its receive reservation released once the handler returns `ErrParked`: it holds no worker, no admission and no write data | MUST | §4.7, §4.6; RFC 24 §3.3 | T5.11 |
| R72 | A parked request's reply that would not fit that reservation is answered as its protocol answers an overflow (D26) | MUST | §4.7 | T5.11 |
| R73 | A parked request has no request deadline: it waits until `done`, a cancel, a drain or a close | MUST | §6.4, §4.7 | T5.11 |
| R74 | A request already pending past its interim gets no second one when it parks: its slot moves from held to parked | MUST | §4.7 | T5.11 |
| R75 | On `done` the reply is encoded, wrapped and sent under `Final`'s header | MUST | §4.7 | T5.11 |
| R76 | A client's cancel calls `cancel` first, and `done`'s error goes out as the protocol's cancel status; a `done(nil)` is answered success. A mutation applied after the cancel is never reported as not applied | MUST NOT | §4.7, §6.5 | T5.11 |
| R77 | The start of a drain calls `cancel` on every parked request, so none waits for the deadline; `done`'s error is replaced by the drain's and answered as its table maps it, and a `done(nil)` is answered success | MUST | §3.1, §4.7 | T5.11 |
| R78 | A connection that is closed or closes, `Close` included, ends every hold and park: `cancel` is called, the adapter stops waiting, and the reply is dropped | MUST | §4.7, §6.5, §4.6 | T5.5b, T5.11, T5.1c |

**Middleware and the request context**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R79 | The cross-cutting work is one chain, built once by `core` in one fixed order: recovery, trace span, metrics, deadline; a test pins the order | MUST | §4.7, §4.2 | T5.6 |
| R80 | A handler that panics is answered the protocol's server-fault status, logged at error with the operation and the stack, at most once a minute per table operation and the frame that panicked, the frame read with a bounded `runtime.Callers`, the next line carrying the count held back and the full stack captured only for a line that is written, counted in `adapter_handler_panics_total`, and does not take down the connection's other requests | MUST | §4.2, as #4583 amends it; §10.1; RFC 25 §5.2 | T5.6, T5.1a |
| R81 | Each attempt of every service call carries a deadline of 30 s from the attempt's start, or the hold's deadline where that comes first (R55; RFC 20 §6.4's "inside it"), which the pipeline keeps in the context before the attempt's reply reservation: the first attempt's start is the request's arrival, when `serve` takes its record; a later chain member's is its own admission (D8), so the members after a pending one do not start on a spent deadline; and a re-drive's is its own (R55). The reservation waits until that deadline (R24), and the chain's deadline stage sets it for the call (R79) | MUST | §6.4, as #4583 amends it; RFC 17 §4.3; RFC 24 §3.3 | T5.6, T5.8 |
| R82 | A request has one context, derived from its connection's, so closing the connection cancels it | MUST | §6.9, §6.5 | T5.8 |
| R83 | The service's answer at the deadline is mapped as any other | MUST | §6.4 | T5.8 |

**Observability**

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R84 | Every metric, span and log key of the request path is recorded by `core`; a protocol supplies only names, through its tables and its stages (D18) | MUST | §10 | T5.9 |
| R85 | The request path produces `adapter_requests_in_flight`, `adapter_refusals_total` by stage, `reply_too_big` among them (D11), `adapter_replay_hits_total`, `adapter_wire_seconds` by stage in the `request` bucket set, `adapter_handler_panics_total` by operation, `adapter_unmapped_errors_total`, `adapter_status_mapped_total` by error, `adapter_held_requests`, `adapter_held_bytes`, `adapter_hold_pool_bytes`, `adapter_hold_refusals_total`, `adapter_chain_splits_total` by reason and `adapter_reads_shortened_total` (D11), each labeled by `protocol` but the hold pool's, before `Route` by the stages' and from it by the table's (D18) | MUST | §10.1, amended (D8, D18), and as #4583 amends it | T5.9, T5.1b, T5.6, T5.5b, T5.4 |
| R86 | No series carries a client, principal, share or path label | MUST NOT | §10.1 | T5.9 |
| R87 | Every series a request can touch is resolved once per server: a table's at `NewServer`, for every table its protocols' `Tables` list and each compound row's `Members`, under its `OpTable.Protocol`, and what a request records before `Route` under its stages' `Protocol`; recording on the request path is then an atomic add or a histogram observe, with no label lookup and no allocation (D18) | bound | §10.1, §6.9, as #4440 amends them | T5.9, T5.10 |
| R88 | Each request draws a trace ID from `Deps.TraceIDs` (nil: `math/rand/v2`'s global source), never from wire data or a counter, and is sampled once, before any span opens, by the ratio rule (the ID's low eight bytes, big-endian, shifted right by one, below `Deps.SampleRatio` × 2⁶³); only a sampled request opens its request span, through `adapter.StartRequestSpan`, so an unsampled one calls no tracer and its context carries no span. The span opens as `adapter.<protocol>`, under the stages' label, when a record is framed, or for each member of an SMB chain when its header is read; it is renamed at `Route` to `adapter.<protocol>.<operation>`, the name its table gives the code, and one refused before `Route`, or whose code its table lacks, keeps its first name (an NFSv4 request so refused is `adapter.nfs3`); it ends when its reply is handed to the writer, or when it is dropped | MUST | §10.2, as #4440 amends it | T5.1b |
| R89 | An NFSv4 compound has one child span per operation, named `adapter.<protocol>.<operation>` and opened by the trace middleware under a sampled request's span; each member of an SMB chain is a request with its own request span, not a child; a single-operation request has none, and a handler opens no span | MUST | §10.2, §4.2, as #4440 amends it | T5.6, T5.4 |
| R90 | A span's attributes are the closed-set fields: protocol, version or dialect, operation, status, the neutral result, request and reply bytes, the stage that refused; never a path, a name, a principal or a client address | MUST NOT | §10.2 | T5.1b, T5.6 |
| R91 | The adapter's request-scoped log lines carry the request's trace ID, sampled or not, kept with the request and added as a line is written, never through a per-request `Logger.With`; a line is built only once `Logger.Enabled` reports its level on, since a trace ID boxed into an `any` allocates whether the line is written or not; no context the request hands on carries the ID, so a line below the adapter carries it only for a sampled request, from its span; a misbehaving client is logged once per connection, not once per request | MUST | §10.3, as #4440 amends it; RFC 25 §5.3 | T5.1b |
| R92 | The whole pipeline over loopback against a null service has its allocations per request asserted with `testing.AllocsPerRun` at or under a checked-in number that may only fall, with tracing off, in a non-race cell; at ratio 0.01, with `Deps.TraceIDs` returning only IDs the ratio rule rejects (bit 63 of the low eight bytes set), warm-up included, `AllocsPerRun(N, …)` equals tracing off's, so an unsampled request costs tracing no allocation beyond drawing its trace ID; `testproto`'s `Create`, whose handler returns a zero-size reply on either answer, refused one `ErrDelay` of `DelayResources` on every call by a wrapper around the null service, declared in the test and arming nothing per call, which both of `testproto`'s tables map to `StatusDelay` at once, an expected refusal logged at debug, allocates at a level that drops every line exactly what its own successful run does; ns per request reported, with no gate until a baseline is checked in | bound | §6.10, §10.2, §10.3, §6.9, as #4440 amends them | T5.10, T5.1b |
| R97 | Every stage `adapter_wire_seconds` observes, from `decode_header` to `send` but `call_service`, is timed by the pipeline from the end of the step before it, and observed once per request, a stage run more than once observed once with its runs summed: a request runs each stage it reaches once, each member of a chain being a request, and the chain's members share `wrap` and `send`, observed once per record sent; a compound runs the stages before its first member once, `route`, `resolve_ids`, `map_error` and `encode` once per member, each run adding to its sum, then `wrap` and `send` once; a stage the connection's `Stages` leave nil (`unwrap`, `admit`, `replay_check`) is neither timed nor observed; the metrics middleware only marks the call's start, which ends `resolve_ids`, and its end, from which `map_error` is timed, or, for a request refused before its call, from the stage that refused it, and for a parked request from `done`; each attempt of a held request times its own stages from the attempt's start, adding to its sums | MUST | §10.1, as #4440 amends it | T5.1b, T5.6, T5.4, T5.5b, T5.11 |

What already holds, and is not numbered again here: `Bind` returns the row's `Decode` (E1's
test); a row sees the error, the operation and the version and nothing else (`Map`'s
signature); `Errors()` lists `core`'s refusals (E1). What other epics own of these sections:
the frame stage, the receive reservation and the writer's send (E4); which drain error a
refused request gets, the drain's deadline and the cancelling at it (E4); the connection,
close and byte series (E4); every protocol row, its statuses, which errors hold and for how
long, and that an `ErrDelay` is mapped by its cause (the RFC 21 and RFC 22 plans); that every
service error has a row (those plans, D5); the one-call rule (§1.2).

## 4. Decisions this epic takes

- **D1, the seam with E4.** RFC 20 §4.7 puts no interface between a connection and the
  pipeline, and names neither side. A `Conn` holds one `*pipeline`, and the pipeline is handed
  everything it reads of its connection, so it reads no field of `Conn`. `decision:` on
  `pipeline`. What changing it costs once both epics build on it: signatures in one package
  both own. No prior art sought: it is the split of one package between two owners. The
  architect agreed it on #4184, with two conditions: the points below go into epic 4's issue,
  and `close()` never blocks, with a test (T5.1a's `TestCloseNeverBlocks`, and T5.1c's on E4's
  `Conn`).

  **This epic owns:**
  - `withDefaults(st Stages) (Stages, error)`: R6's and D25's defaults, called at accept on
    what `NewConn` returned; the error refuses stages that lack `Header`, `Router`, `Errors`
    (D6) or `Protocol` (D18), and accept then closes the connection before it reads.
  - `newShared(d adapter.Deps, reply *resources.BufPool) *shared`, once per `Server`: the
    series by table (D18), the reply pool, the hold budget, the clock (D24).
  - `newPipeline(sh *shared, st Stages, l link) *pipeline`, once per connection at accept.
    `link` is what the pipeline reads of its connection: `ctx`, the connection's context;
    `remote netip.Addr`, the budgets' key; `set settings.Settings`, the snapshot loaded at
    accept (D22); `out func(msg *resources.Buf, lo, hi, before uint64) error`, the writer's
    enqueue of a buffer that holds the reply's body alone, which the writer frames with
    `Framer.Frame` (the RFC 20 amendment, #4478), `lo` and `hi` the least and greatest
    `HoldCodec` key of the replies it carries (equal for a reply alone, 0 for none), and a
    non-zero `before` going ahead of the first queued message whose span holds it;
    `maxRecord int`, the bytes half of `Framer.MaxRecord()`, which #4541 has landed in
    `core`'s `Framer` and `testproto`'s, and D8's early send and R98 compare;
    `close func(err error)`, `Conn.Close`; and
    `idle func()`, which the pipeline calls each time nothing runs, is held, is parked or
    waits for a status's buffer any more, the moment `wait` returns, for the idle timeout:
    E4's T4.7a adds it to `link`, an edit to `pipeline.go` it owns (the epic 4 document's D8).
  - `(p *pipeline) serve(rec *resources.Buf)`, called by the reader only, one record at a
    time.
  - `(p *pipeline) drain()`, `(p *pipeline) wait(ctx context.Context) error`, which returns
    nil once nothing runs, is held, is parked or waits for a status's buffer (D9), and
    `(p *pipeline) close()`.
  - The bodies of `Conn.Send`, which wraps the message and hands it to `out` with its
    `before` (T5.1c), and of `Request.Park`.
  - The suite `out` must pass, and the recorder that passes it (T5.1a, D2).

  **E4 owns:**
  - `Server`, accept, the reader, the writer, and every field of `Conn`.
  - The bodies of `Conn.Close`, `Established`, `Keep` and `Settings`.
  - The calls: `withDefaults`, `newShared`, `newPipeline` with the connection's `link`, the
    writer's enqueue as its `out` and `Conn.Close` as its `close`, `serve`, `drain`, `wait`,
    `close`.
  - A writer that passes the suite of `out`.

  **The points**, fixed in code by the suite of `out` T5.1a lands. The architect agreed the
  record, `out`, the close order, `close()`, `OnClose`, `drain()` and the reply pool (#4184,
  13 Nov). The link, the queue's bound and `Conn.Settings` and `Conn.Established` needed only
  from T5.1c came after his answer, for the seam tests D2 allows, and wait for his
  confirmation (§9):
  - **The record.** `serve` owns `rec`'s one reference and releases it exactly once, on every
    path; it blocks only in `Admit`.
  - **The link.** What the pipeline reads of its connection is handed to `newPipeline`, never
    read from `Conn`: the context every request's context derives from, the remote address as
    a `netip.Addr`, the settings snapshot, `out`, and `Conn.Close`, which the pipeline calls
    where D6, D18 and D25 close the connection; E4's T4.11 gives each of those closes, at
    decode, unwrap, the walk and the wiring, an error its close reason tells apart (RFC 20
    §10.1), an edit to `pipeline.go` it owns; `idle` (above) is E4's T4.7a's.
  - **`out` never blocks its caller.** It takes `msg`'s reference whatever it returns, `msg`
    already wrapped, and fails only once the connection is closed. `lo` and `hi` are the least
    and greatest `HoldCodec.Key` of the replies `msg` carries in a table that holds, else 0;
    `before` is `Conn.Send`'s, else 0; a message handed with `before` goes out ahead of the
    first queued message whose span holds it, so a chain's record counts as each member's
    reply (RFC 20 §6.2).
  - **The queue behind `out` is bounded** (RFC 20 §6.2), by messages and by bytes, and the
    bound counts every message `out` takes: replies, interims and `Conn.Send`'s alike. At the
    bound the reader stops reading the connection until the queue drains below it (RFC 20
    §6.1). `out` still takes what it is handed past the bound: the replies and interims of
    requests already admitted or pending, at most one of each per request, and `Conn.Send`'s
    callbacks, which recall caching grants the open-state pool bounds (RFC 24 §2.3, §5.1),
    until the write deadline closes the connection (RFC 20 §6.4).
  - **Close order**, idempotent: the connection's context is cancelled, then the reader
    stops (a read deadline in the past), so that a reader re-arming its deadline, which checks
    the context once it has armed, either sees the ended context or has its new deadline
    overwritten by the stop, never the reverse (the epic 4 document's D2, #4496); `close()` is
    called, E4 calls `wait()`, then `OnClose`, then stops the writer.
  - **`close()` never blocks**: it starts the teardown (every hold and park ended, their
    replies dropped) and returns. So `Conn.Close` may be entered from a handler's own
    goroutine, and from the reader when `Unwrap`, which runs there (D8), says close (D6);
    neither waits on itself. What waits is E4's teardown, off both goroutines.
  - **`OnClose`** is called by E4 only after `wait()` has returned, so it never drops state a
    running handler still uses.
  - **`drain()`** is called by E4 on every connection's pipeline as draining begins, and on a
    pipeline built after that before its first `serve`; it sets that pipeline's draining
    state and cancels its parks. At the drain's deadline E4 closes each connection; there is
    no separate call to abandon.
  - **`Conn.Settings()` and `Conn.Established()`** have their bodies before T5.1c:
    `testproto`'s router calls the first on a `Negotiate`, and its `Session` the second, over a
    real `Conn`. At the seam neither is called (§1.1's changes 10 and 11). `Keep` is called only
    on `Msg.Keep`, which no test of this epic sets.
  - **The reply pool**: `Server` builds one `BufPool` over the reply budget (RFC 20 §6.8) and
    hands it to `newShared`.
- **D2, each part is tested once, at the pipeline's seam; what a socket decides is tested on
  E4's `Conn`.** With D1's `link`, a test builds a pipeline through `hooks_test.go`, hands
  `serve` the records a reader would, and reads the replies from a recorder in `out`'s place,
  with the clock injected (D24) and no socket. The recorder is a verified implementation, not
  a stand-in: T5.1a lands the suite of `out` first (it never blocks, also past its bound; it
  takes the message's reference whatever it returns; it fails only once closed; a message
  handed with `before` goes out ahead of the reply of that key), the recorder passes it, and
  E4's writer must pass it too, which fixes D1 in code. The recorder queues what it takes and
  writes it, in order, to one end of a `net.Pipe`, from which `testproto.Client` reads, so a
  test reads statuses, checksums and balances as a client does. The four behaviors only a
  socket decides are T5.1c's, on E4's real `Conn`: admission pausing reads, `Send`'s `before`
  against a queued reply, a slow or closed client, and the end-to-end specification; the
  pipeline benchmark, which RFC 20 §6.10 runs over loopback, is T5.10's. `decision:` at the
  head of `hooks_test.go`. Prior art: the standard library's `export_test.go` files; the name
  differs because `exports_test.go` here is the surface test.
- **D3, a table that fails its checks panics at build.** `NewOpTable` and `NewErrorTable`
  return no error, and a table is program text. The panic names the row. `decision:` at each.
  Prior art: `http.ServeMux.Handle` panics on a conflicting pattern and
  `regexp.MustCompile` on a bad expression.
- **D4, a typed row is one whose `Err` has an `Is` method.** RFC 17's typed values implement
  `Is(error) bool` to match their sentinel and their kind; a sentinel is a plain value. Two
  rows can match the same error when either's `Err` matches the other's under `errors.Is`.
  Rows are sorted once at build and `Map` scans them: errors are the slow path. A nil `op`
  matches only rows that name no operation. `decision:` at the sort. No prior art found for
  ranking error matchers.
- **D5, no totality helper here.** A helper that checks a table against `vfs.Errors()` and
  `core.Errors()` has no caller in this epic or in E6: `testproto`'s tables are not total by
  E2's decision, and E6's scaffolds answer every operation not supported, their other rows
  being the protocols'. **It is built with the first protocol table that must be total**, as
  the architect agreed. What this epic settles for it: an unmapped error is observable from
  outside `core`, since a table built over the same rows with a fault status no row uses
  answers that status from `Map`. No marker: nothing is written. No prior art sought: the
  question is which epic has the first caller.
- **D6, an error raised before a table is chosen is mapped by `Stages.Errors`, and `Unwrap`
  can say close.** `Unwrap`, `Admit` and `Lookup` can fail before `Route` runs, `Route` can
  refuse without a table, and `Map` needs a table. Four conventions on bodies and one
  additive field, no signature changed:
  - **`Route` returns its table together with its error whenever it has chosen one**, and
    the pipeline maps the error through that table, with no operation.
  - **`HeaderCodec.Decode` returns a non-nil `Header` with its error when enough decoded to
    address a reply.** With a nil `Header` nothing can be answered: the connection is closed
    and the close counted.
  - **`Security.Unwrap` says close the same way, with a nil `Header` and its error.** The
    pipeline answers nothing and closes the connection through `Conn.Close` with that error.
    That is a message that fails decryption: MS-SMB2 3.3.5.2.1.1 disconnects, and RFC 20 §4.1
    and RFC 22 §4.1 already close the connection for it, and an encrypted message whose inner
    header did not decrypt has no message ID to answer on. With a `Header` and its error the
    refusal is answered and the connection kept: SMB's bad signature, and a request neither
    signed nor encrypted on a session that requires signing, `STATUS_ACCESS_DENIED` (MS-SMB2
    3.3.5.2.4); RPCSEC_GSS's failed verifier, `RPCSEC_GSS_CREDPROBLEM` (RFC 2203 §5.3.3.3,
    §5.3.3.4.2), and failed integrity check (§5.3.3.4.2) or privacy check (§5.3.3.4.3),
    `GARBAGE_ARGS`, in RFC 5531's reply formats; a sequence number below the window or already
    seen, dropped through a `NoReply` row (RFC 2203 §5.3.3.1, RFC 21 §10).
  - **`Stages.Errors *ErrorTable` answers `Unwrap`, `Admit`, `Lookup`, a header returned with
    its error, and a `Route` with no table.** A `NoReply` row there drops the message. **The
    field is required, as `Header` and `Router` are**: `withDefaults` refuses stages without
    it, before the connection reads (D1). Of the two ways to keep R4, this is the simpler: no
    second amendment of §4.1, whose refusal table already says which `Unwrap` refusals close.
  - **`Route` is never called after an earlier stage refused**, so no unverified header
    reaches it.
  - **An `Unwrap` refusal is passed to `Wrap` under the header `Unwrap` returned with it;
    the refusal of a header that failed `Decode` is not passed to `Wrap`.** Nothing proved
    the session a header that failed `Decode` names, so signing its refusal under that
    session would hand a peer a valid checksum under a key it does not hold (the architect,
    on #4184). The header `Unwrap` returns carries RFC 20 §5.5's verdict, two facts: the key
    to sign the answer under, or none, and whether the answer may be sealed, since a failed
    privacy check forbids sealing while its context's key still signs the answer
    (RPCSEC_GSS's `GARBAGE_ARGS`). Both are the protocol's, in its own header, which its own
    `Wrap` reads: RFC 20 §4.7's `Header` names no session or key, so `core` gains no type for
    them. §5.5 states the rule once, and RFC 20 §4.1 and §4.7 point at it. RFC 20 §4.7 gives
    `Wrap` "sign or encrypt, in place" under `h`, and §5.5 keys each transform by the session
    or context; neither said what `h` is for a refusal, so this is an addition to both, listed
    in §9. A refusal after `Unwrap` succeeded (`Admit`, `Lookup`, `Route`) is wrapped under
    the header `Unwrap` returned.
  - **In a chain, a member that fails `Decode` or `Unwrap` splits its replies.** The replies
    of the members before it are joined and wrapped once (R43) and go out first; its refusal
    goes out after them in a record of its own, with the replies of the related members after
    it, each answered its status with no call (R42); the next unrelated member starts a new
    record, joined and wrapped once with those after it, and the chain runs on when the
    refused header's `next` is a valid step; a bad one ends the chain: nothing past it is read,
    and once the refusal's record and those before it are sent the connection closes (R93; the
    architect, on #4184). An `Unwrap`
    refusal's record is wrapped once under its own header as RFC 20 §5.5 says; the record of
    a header that failed `Decode` is not passed to `Wrap`, so the carve-out holds per record
    (the architect, on #4184). No inner header of an encrypted SMB record fails `Decode`
    with an answer: in a record `Unwrap` has proved whole, a header that can address a reply
    decodes with no error, and `Unwrap` refuses it with `ErrDecode`, so its record is wrapped
    (RFC 20 §4.7's `Decode`, §5.5). `testproto` has no record-wide transform, so T5.4 stands
    for SMB's check with a `Security` declared in the test.
    Every member the walk reaches is answered, so its credits are granted and no
    message ID waits out the client's timeout (RFC 22 §4.1). MS-SMB2 3.3.5.2.7.1 has each
    unrelated member handled on its own and lets their replies go out separately;
    3.3.5.2.7.2 compounds a related chain's replies as a SHOULD. A single `Wrap` of a joined
    record runs under one header, and the refused member may name another session than the
    first member's; in a record of its own, with only its related members' replies, an `Unwrap`
    refusal is wrapped under its own header, and a `Decode` refusal is not wrapped. With a nil
    `Header` the connection closes and
    nothing more is sent.

  RFC 20 §4.7 (the `Stages` struct, the comments on `Decode`, `Unwrap`, `Route` and `Wrap`,
  the pipeline sketch, and the chain's split), §4.1 (its refusal table, and the stages' own
  table) and §5.5 (the one statement of how a refusal at `Unwrap` is signed and sealed and
  that the refusal of a header that failed `Decode` is not passed to `Wrap`, and `Unwrap`'s
  nil header closing the connection) say so, as this pull request amends them, and
  `core.golden` takes `Stages.Errors` with T5.1a. `decision:` in `serve`, and in the runner
  for the chain. No prior art sought: the gap is in this surface's own
  order of stages.
- **D7, a decode error is wrapped in `ErrDecode`, and every table must map it.** RFC 20 §4.1
  answers it "the protocol's garbage-args or invalid-parameter answer", and a row nothing
  demands would let any client's garbage be answered as a fault and raise
  `adapter_unmapped_errors_total`, which RFC 20 §10.1 alerts on as a bug. **The pipeline wraps
  the error of a row's `Decode`, of a compound member's and of a
  step R93 refuses in `ErrDecode`, a new member of `Errors()`, once with `%w`, its cause
  formatted with `%v`; `NewErrorTable` refuses, at build (D3), a table with no row that maps it
  for every operation and version, a row naming neither `Ops` nor `Versions` that replies at
  once with a status other than the fault or success, and one with a row for it, whatever its
  `Ops` or `Versions`, that holds, sends no reply or answers the fault or success, since `Map`
  takes a narrower row first.** A second `%w` would let a row for the cause answer the error
  (a `decision:` on `core`'s refusals). The header's `Decode` error is wrapped the same way,
  except when a row of `Stages.Errors` that sets `CloseAfter`, answers a status other than the
  fault or success, and that `Map` matches for it with no operation, at the header's version,
  names it with `errors.Is`: a typed refusal reaches that row unwrapped (RFC 20 §4.7, its
  `Decode` contract). A chain member's header error is always wrapped, and so is a nil
  header's. Only a header
  shape the protocol names returns one, so a client's garbage still gets the wrap. `decision:` at
  `serve`, the check that passes it on; overturned if a protocol needs a typed refusal that a
  client's garbage can also
  produce. A header's decode error is mapped with no operation (D6),
  which a row naming `Ops` never matches, and a row naming `Versions` misses outside its range,
  so either would still let a client reach the fault status. A table cannot be built without
  the row, so no totality helper is needed for it, and the protocols' totality tests demand
  it as well. It lives in `core`'s `errors.go` because the pipeline is what wraps and every
  table of every protocol must name it; a protocol's own value could not be demanded by
  `core`. A protocol that wants two answers names its own value in a typed row, which wins
  (R26). RFC 20 §4.7 (`Errors()`, `NewErrorTable`, the decode comments) and §4.1's refusal
  table say so, as this pull request amends them, and `core.golden` takes `ErrDecode` with
  T5.7. `decision:` at the check. No prior art sought: the choice is between a row nothing
  demands and one a build demands.
- **D8, the reader runs a record's first message as far as `Admit`.** `serve` decodes the
  first header, unwraps it, asks `Cancels` and blocks in `Admit` on the reader, so a
  connection at its bound is not read; everything after runs on the request's goroutine, the
  later members of a chain included, each admitted there (a refusal whose row sets `CloseAfter`
  keeps its status wait on the reader, D9). One record is one goroutine: a
  chain's members are serialized by the protocol. **The chain keeps the place the member
  before was admitted to until the next member is admitted. The member is first tried under an
  ended context, which tries once and does not wait (RFC 20 §4.7's `Admit`); where that try
  would wait, the chain gives the kept place back and tries once more, since at a full bound
  the place it gave back may be the only one free; only where that try too would wait do the
  replies the chain holds go out as a record of their own, as below, before the member waits
  in `Admit`.** So a chain splits only where it would wait anyway, and never waits at flow
  control holding a place or a reply reservation: the place its predecessor freed may have
  gone to a request queued on the reply pool behind the chain's bytes, and a wait at flow
  control while holding a reply reservation is the cycle RFC 24 §2.6 forbids. It holds one
  place at a time, however long it is, two only between a try's grant and the kept place's
  return, so a chain longer than the cap of 64 (nothing caps a chain's length but its record's)
  never waits on its own members under a context with no deadline. A member `Admit` refuses on
  its first try holds no admission of its own and waits for its status in the kept place; one
  refused after the chain gave that place back holds none (D9). RFC 20 §4.7 says so as #4583
  amends it. **Its reply reservations are kept longer**: each member's is held until the
  chain's joined record goes out (R25, R43). **A member whose reply buffer does not fit at once
  while its chain holds reply reservations (tried once with `BufPool.TryGet`, RFC 24 §2.5), or
  whose reservation would take the chain's held reservations past a quarter of the reply pool's
  ceiling (D11), or whose reservation's bytes, `Bound + ReplyLen(h)`, would take the record it
  joins, as `Frame` states it (the replies held as encoded, `Chain`'s padding between them and
  `ReplyLen` of the first member), past the protocol's record cap, `Framer.MaxRecord`'s bytes
  (RFC 20 §4.7, as #4583 amends it, whose `decision:` keeps that count in `core`),
  first sends the replies before it as a record of
  their own, wrapped once, as D6's split does, and only then reserves under its deadline**:
  a chain never waits on the reply pool while holding it (RFC 24 §2.6), so neither one chain
  nor two that each hold part of the pool wait out their deadlines at the head of its queue,
  which nothing passes, with every connection's replies behind them. Not a refusal: the
  refused member's status would itself need a reply buffer from the pool its chain fills (D9).
  The quarter keeps a chain to D11's bound, compared by reservation as D11 compares: four
  1 MiB-class `READ` replies would otherwise hold more than a quarter of the 16 MiB floor
  through the fourth's call. One member's own reservation past the quarter, an 8 MiB SMB
  `READ`'s, is its protocol's to cap (RFC 20 §4.3). The record cap keeps a joined record
  within what one `Frame` header can state: SMB's Direct TCP length is 3 bytes, and a
  quarter of a large node's reply pool can pass it (RFC 22 §3.3). **A member answered with a
  status alone takes its status's buffer the same way, `TryGet` first, the replies before it
  sent on a refusal, and only then takes the connection's one status wait, as D9 states
  (R96); a member's
  replay hit takes its copy's buffer so too (R95); and a member whose row is a compound row is
  refused `ErrNotSupported` (R94).** Each split is counted in
  `adapter_chain_splits_total{protocol, reason}`, `reason` `unwrap` and `decode` for D6's,
  `flow`, `reply_pool`, `quarter` and `record` for this one's.
  RFC 20 §4.7's chain paragraph and §10.1, and RFC 24 §2.6, say so, as this document's pull
  request amended them, and #4478 for the record cap, its `record` count, `Join` and the three
  rules on a member (RFC 20 §4.7, §10.1; RFC 24 §2.5). A single-reply compound past the cap
  has each `READ`'s count clamped by its row's `Bound` hook to the room the runner hands it,
  and is refused `ErrReplyTooBig` where a `READ` would be left less than one byte (RFC 20
  §4.3, as #4583 amends it; D11, R98). `decision:` in `serve`, beside RFC 20 §5.5's
  `ponytail:` for `unwrap` on the reader, and in the runner at the try. `ponytail:` at the
  try: `TryGet` grants only when nothing waits (the budget's fast path in
  `pkg/resources/budget.go`),
  so under any contention a chain goes out one record per member, each wrapped and written
  apart, which the `reply_pool` count shows; split only when waiting could stall on the
  chain's own bytes, once the pool reports what it holds outside one request. Prior art: the
  standard library's `net/http` server reads on the connection's goroutine and runs HTTP/2
  handlers on their own (from memory).
- **D9, every reply buffer is taken from the reply pool, the small class included.**
  `BufPool` hands out no buffer without a reservation, and RFC 24 §3.3, as this pull request
  amends it, has every reply reserved from the reply pool, the receive reservation's overhead
  being the request's own. **The pipeline calls `Get` on the reply pool for every reply, of
  `Bound + ReplyLen(h)`**, `ReplyLen` being the most the reply's header, a status-only body,
  `Chain`'s padding and `Wrap`'s transform add (the RFC 20 amendment, #4478).
  A small request is then charged 12 KiB twice while it runs.
  **A reply that carries a status alone and holds no reservation yet (a refusal before the
  reply was reserved, or R24's delay once a reservation's wait ends) waits for its buffer
  within one 30 s, counted from when it starts waiting, holding no reply reservation (D8), and
  one that takes the connection's one status wait (below) waits for that first, within the
  same 30 s; past that its connection is closed, counted `status_wait` while it still waits
  for the one status wait, else `reply_wait`**, so no queue behind the one status wait
  outlasts 30 s (RFC 24 §2.6 and §3.3, RFC 20 §10.1's closes, as this pull request amends
  them, and the one 30 s and `status_wait` as #4583 amends RFC 20 §6.4 and §10.1 and
  RFC 24 §3.3). Under the attempt's deadline, which may have
  passed, `Reserve` refuses unless the pool has room at once, and the status would never go
  out; under the request's context alone it would wait with no end while parks, which have no
  deadline (R73), hold the pool full, keeping its place under `Flow`, so that 64 such waits
  stop the reader before the connection's own cancels. A refusal the reader answers (a
  header or `Unwrap` refused, D8) tries `BufPool.TryGet` and, only when that fails, takes the
  connection's one status wait and waits on a goroutine of its own, so the reader does not
  wait on the reply pool for it, except a refusal whose row sets `CloseAfter` (D7), whose
  status waits on the reader of a stream connection, within RFC 20 §6.4's bound, which reads no
  further record meanwhile, so no later record's close, nor a failed read, comes before the
  status (RFC 20 §4.7's `ErrorRow`, §6.9). The goroutine of any other request keeps the request's record, and so its receive
  charge, until the status goes out, so the receive pool bounds such waits as it bounds
  admitted requests (RFC 24 §6.1, as this pull request amends it). **A connection runs one
  such wait at a time: a second refusal that needs one waits for it on the reader, which reads
  nothing more of that connection meanwhile** (RFC 24 §3.3, as #4583 amends it), so a
  client that sends bad headers while the reply pool is full holds two records, the one
  waiting and the one on the reader, not the receive pool's per-address share (RFC 24's R7),
  for 30 s at a time. **Which statuses take the one status wait, stated once** (RFC 20 §4.7
  and RFC 24 §3.3, as #4583 amends them): a refusal the reader answers, which holds no
  place; and every chain member answered a status alone, whether its chain holds a place or
  not, once the replies its chain held have gone out, waiting for it in the place the chain
  holds, its own or the kept one, or in none where the chain gave its place back or admitted
  no member before it, which only the receive pool then bounds. A status whose request was
  admitted outside a chain takes no status wait: it waits for its buffer in its own place
  under `Flow`. So a chain member holding a place can queue behind a refusal the reader
  made, within its one 30 s (R96). **The
  wait runs under the connection's context**, so a close ends it and releases the record at
  once, and `wait()` counts it beside what runs, is held or is parked. The close is asked for
  by `link.close` with one of two errors, which E4's close count records as `status_wait`
  when the 30 s ran out before the one status wait was taken, else `reply_wait` (RFC 20
  §6.4, §10.1, as #4583 amends them). A park's refusal needs no wait: `Park` keeps the
  request's own reply
  reservation when it is of the small class, and otherwise takes a small one with `TryGet`
  before it releases the request's, so a refusal goes out at once in the buffer the request
  still holds (RFC 24 §3.3). That small class is the parked reply's, which RFC 20 §4.7's
  `Park` and RFC 24 §3.3 size so; a status alone is sized `ReplyLen(h)` (T5.1a). The try is on the
  pool, not the budget: the status, the chain's member and `Park` each need a `*Buf`, which a
  `Reservation` cannot become, so `WaitBudget`'s own try and ceiling stay unexported (RFC 24 §2.5).
  `decision:` at the wait, its 30 s a constant against RFC 20 §6.4's timeouts as settings until a
  status is seen waiting past it, and naming the ceiling: a pool held full for 30 s
  by parks across connections closes the connection whose status waited, not those whose
  parks fill the pool, so an SMB client there loses its non-durable opens, and a status can
  arrive up to its 30 s past its own deadline; until RFC 24 §4.1's turns bound each client's
  share, or the ledger's row for a per-key cap on parks' reply reservations, whichever comes
  first. `ponytail:` at the call: at 64 requests in flight a connection
  over-reserves 768 KiB; give `BufPool` an unreserved small buffer, or set one aside per
  connection at accept for its statuses, when the reply budget is shown to bind before the
  receive budget does. RFC 24 §4.2's small reply, which rode the receive charge, is amended
  in the same pull request. No prior art sought: the question is which budget one buffer is
  charged to.
- **D10, the compound cap is a column of the compound row.** RFC 20 §4.7 has the runner
  refuse a count past the cap, and no field of the frozen surface carries the cap.
  **`Op` gains `MaxMembers int`, read by the runner, which refuses a `Count` past it with
  `ErrTooLong` before it decodes any member, as §4.7 words it; `NewOpTable` refuses a row
  with `Members` and no `MaxMembers`.** A cap checked in each compound row's `Decode` is a
  check a protocol can forget, the drift R1 forbids. RFC 20 §4.7 (`Op`, `NewOpTable`, the
  runner) and §4.3 say so, as this pull request amends them, and `core.golden` takes
  `Op.MaxMembers` with T5.4. `decision:` at the field. No prior art sought: the cap joins the
  row's other columns.
- **D11, the runner reserves the reply; it does not know a session's reply budget.** Every
  member of a single-reply compound is decoded before any runs (R37), so every bound is known:
  **the runner takes one reply buffer of the members' bounds summed plus the compound's
  `ReplyLen(h)`, before the first member runs**, which meets "before each operation, not after". **A buffer whose charge passes a quarter of the
  reply pool's ceiling is answered `ErrReplyTooBig`, a new member of `Errors()`, at once**,
  the compound refused whole before any member runs, as a count past its cap is. **Before
  each member runs, its `Bound` is handed its room, what is left of `link`'s `maxRecord`
  after the compound's `ReplyLen(h)`, the replies before it and the bounds of the members
  that follow it. A `READ`'s hook lowers its count to fit, never below one byte, and a room below one byte refuses the
  compound `ErrReplyTooBig`. The runner makes that check before the first member runs, with
  the replies counted at their bounds, and reserves what the clamps leave** (R98; RFC 20 §4.3
  and §4.7, as #4583 amends them). D8 splits only a chain, and on a large node a
  compound past the transfer class draws the 8 MiB class inside the quarter. Two 1 MiB
  NFSv4.0 `READ`s, which no `ca_maxresponsesize` bounds, would make one reply of about 2 MiB,
  past an RPC record's 1 MiB and 4 KiB (RFC 21 §2.3). The first `READ` is answered short,
  `eof` false, which the client continues (RFC 8881 §18.22), and the second whole; three are
  refused. The runner counts each member its room or the session's budget lowered in `adapter_reads_shortened_total`.
  Which rows clamp is the protocol's: `READ` and `READ_PLUS`, not `READDIR` or `LISTXATTRS`
  (RFC 21 §2.3's `decision:`), so in this epic only `testproto`'s `Read` row does (change 13).
  The reservation is held whole across every member's call, and the pool grants in arrival order with nothing passing
  its head (`pkg/resources/budget.go`'s `ponytail:`), so a sum the whole ceiling could hold
  would let one request stall every reply on the node until it ends. A quarter is 4 MiB at the
  floor, against RFC 21 §2.3's 1 MiB of data per read and per NFSv4.1 reply. At the floor, an
  NFS compound never reaches the quarter past the transfer class: its record cap is that
  class's capacity, 1 MiB and its 4 KiB of header room, so R98 clamps its `READ`s to fit, or
  refuses it, before it reserves. A read compound (`SEQUENCE`, `PUTFH`, a 1 MiB `READ` and a
  `GETATTR`) is answered within the transfer class, its `READ` short where the `GETATTR`'s
  bound passes the header room. `decision:` at the comparison, naming the ceiling: a compound
  in which a member's own bound leaves a `READ` no byte, or which has no `READ` and bounds
  past the cap, is refused. Charge the exact size past the transfer class, as RFC 24 §3.1
  charges one past the largest, when such a compound is seen refused, which
  `adapter_refusals_total`'s stage `reply_too_big` shows (R85). RFC 21 §2.3 now advertises
  that capacity as `ca_maxresponsesize`. The runner reads
  the ceiling through `BufPool.Ceiling() int64`, which RFC 24 §2.5 now declares and T5.3
  built with `resources.golden`. The quarter compares `BufPool.Charge` of the summed bounds
  and the header, not the bare bounds: their class's capacity plus `BufPool`'s 8 KiB, or past
  the largest class the bytes themselves plus 8 KiB (`chargeOf`), which a large node's quarter
  can reach. T5.4 adds `BufPool.Charge`, as #4478 declares it in RFC 24 §2.5. A chain is
  held to the same quarter by D8's early send.
  `WaitBudget.Reserve` refuses a single charge past its ceiling at once, under any context,
  with an error that matches no context error (its `decision:` on the branch), so it never
  waits out its deadline; `reserveReply` answers that refusal, which wraps
  `resources.ErrTooLarge`, `ErrReplyTooBig` (T5.3), rather
  than leave it to the fault status and the unmapped-error alert. Not `ErrTooLong`: RFC 20 §4.7 defines it as the compound cap, and
  RFC 21 §11.5 maps it to `NFS4ERR_TOO_MANY_OPS`, which would answer a compound within its
  operation cap. The ceiling is the reply pool's, a sixteenth of the node budget and 16 MiB
  at the floor (RFC 24 §2.3). E5's runner hands each member its room against `maxRecord`
  alone. RFC 20 §4.3, as #4583 amends it, has the NFS `READ` row's hook also cap its
  count at what is left of the session's `ca_maxresponsesize`, read from `r.State` after the
  compound's own `SEQUENCE` resolved the session. `core` never reads that budget. The
  per-operation `NFS4ERR_REP_TOO_BIG` check names that `SEQUENCE` as its source. Both come
  with the slots, under the ledger's row for NFSv4.1's slots (§1.2); RFC 20 §4.3 and §4.7's
  `Errors()` now
  say the refusal of a compound whose charge passes a quarter of the reply pool's ceiling, as
  this pull request amends them, and `core.golden` takes `ErrReplyTooBig` with T5.3. Which status each protocol answers it with is its table's row.
  **`NewOpTable` refuses a table with a compound row (`Members`) whose error table has no row
  for `ErrReplyTooBig`, or none for `ErrTooLong`, naming neither `Ops` nor `Versions`** (D3), as
  D7 does for `ErrDecode`
  and D17 for `ErrCancelled`: without it the refusal is answered the fault, and
  `adapter_unmapped_errors_total`, which RFC 20 §10.1 alerts on as a bug, rises on a healthy
  node (the architect, on #4184). The check is `NewOpTable`'s, not `NewErrorTable`'s,
  because only a compound row raises the error: one request's charge stays below the reply
  pool's ceiling, since each protocol caps its bounds (RFC 24 §3.1's largest class is 8 MiB,
  the ceiling at least 16 MiB); an SMB chain sends early rather than refuse (D8); and a
  stages' table maps only refusals before `Route`. A demand on every error table would force
  a row with no status that fits it on NFSv3, MOUNT, NLM, NSM, SMB and every stages' table.
  RFC 21 §11.5 maps it, as this pull request amends it: `NFS4ERR_REP_TOO_BIG` (RFC 8881
  §15.1.3.6) in a row naming no version, and `NFS4ERR_RESOURCE` (RFC 7530 §13.1.3.4) for
  NFSv4.0, which has no reply-size status, in a row naming it that wins there. `ponytail:` in
  the runner: one reservation of the
  summed bounds, refused past a quarter of the reply pool's ceiling and otherwise held whole
  while it runs, so four such compounds still fill the pool until RFC 24 §4.1's turns bound
  each client's share; reserve per member as it runs, and add the session's
  `ca_maxresponsesize` term, in the `READ` hook and the per-operation check, when the slots
  bring that limit. No prior art sought: the
  limit is one protocol's.
- **D12, every held request keeps its record; only a park releases it.** RFC 20 §4.6 has a held
  request without write data copy its arguments out and release its receive reservation, and
  §4.7 declines the release hook that would let `core` do so: `core` cannot tell which
  arguments point into the record. **A request held between attempts keeps its record's `Buf`
  until its final answer; a parked request releases it once its handler returns `ErrParked`,
  having copied what it needs.** RFC 20 §4.6's first bullet and `Park`'s comment in §4.7 are
  amended to say so. `decision:` on the hold record. No prior art sought: the two RFC
  sentences conflict, and one must give.
- **D13, a held request counts its receive charge toward the floor's bytes.** RFC 24 §4.3
  counted "the write's bytes", which `core` does not read; RFC 24 §4.3 and RFC 20 §4.6 now count
  the request's receive charge, its record's class and the per-request overhead, which
  `Buf.Charge` gives (T5.5a), as this pull request amends them: 256 held records of 70 KiB keep
  about 259 MiB of the receive pool, which their lengths would count as 17.5 MiB. The floor's two
  figures are fields of `shared`, 256 and 32 MiB, which a test lowers per server through
  `hooks_test.go`: on `testproto` the pending ceiling of 8 is reached long before either.
  `decision:` at the count. No prior art sought: the charge is what the receive pool holds.
- **D14, the interim interval is 1 s, fixed.** RFC 20 §4.6 says "a short interval". The timer
  is armed only in a table that holds, one per call. `ponytail:` at the constant: one timer per
  call; a sweep per connection if T5.10's figure shows it, and RFC 22's figure when it sets
  one. No prior art checked: what other servers use was not looked up.
- **D15, a held request is re-driven on a backoff of 10 ms doubling to 1 s**, RFC 22 §6.3's,
  never past its hold's deadline, each attempt on the timer's goroutine. `ponytail:` at the
  backoff: the service signals nothing when a delay's cause ends; re-drive on that signal when
  it has one. Prior art: RFC 22 §6.3.
- **D16, what `WithHold` carries, and who reads it.**
  - A table that holds passes the time from now to the deadline its clone-wait row's `Hold`
    returns, and nothing where no row maps the clone wait.
  - A table that does not hold passes the time left to the request's deadline, RFC 20 §4.6's rule
    for NFSv3, NFSv4.0 and NLM. NFSv4.1's bound by a quarter of its slots comes with the
    slots (§1.2); until then an NFSv4.1 call waits its whole deadline.
  - T5.5d adds `vfs.Hold(ctx) (max time.Duration, ok bool)` beside `WithHold`, the reader
    RFC 17 §5.9 does not name, with that line in RFC 17.

  The branch's service does not wait behind a clone yet, so the hold is asserted through a
  fault the test injects in its place, which waits for what `vfs.Hold` reports and then
  answers `ErrDelay` of `DelayClone`, the reply's time on the clock showing the hold. The test
  at the consumer is RFC 17's V30, a write
  into a cloning extent held under `WithHold(10s)` until the clone ends and answered
  `DelayClone` at once under `WithHold(0)`, and V29's clone case beside it. They are the RFC 17
  plan's piece 13, the held wait behind a clone (#4239): piece 11 merged (#4157) answering
  `DelayClone` at once with no held wait, which `pkg/engine/clone.go`'s `decision:`
  leaves to the filesystem service. A ledger row points there (§9). `decision:` at the call. Prior art:
  `context.WithDeadline` and `Deadline`.
- **D17, the hold table's two refusals: one reuses a mapped class, one gets a named error.**
  A request the floor and the hold pool cannot take is answered `ErrDelay` of
  `DelayResources`, which RFC 20 §6.3 calls one class with the reply reservation's refusal
  and `vfs.Errors()` already lists, and which the error table answers at once and never holds
  (RFC 20 §6.3): a typed row for it with no `Hold` wins over a holding `ErrDelay` row (R26), so
  neither this refusal, nor R24's, nor `Park`'s (R70) starts a hold, and `testproto` gains
  that row (§1.1's change 8). **`NewOpTable` refuses a table that holds whose error table has no
  such row naming neither `Ops` nor `Versions` that replies at once with a status other than the
  fault or success, or has a typed row for `&vfs.Delay{Cause: vfs.DelayResources}`, whatever its
  `Ops` or `Versions`, that holds, sends no reply or answers the fault or success** (D3). The
  check reads typed rows only: the value also matches the holding `vfs.ErrDelay` row, which
  every typed row outranks (R26). It is a row a protocol can forget, as D7 says of `ErrDecode`,
  and without it the
  hold pool's refusal would start a hold while the totality test, which sees the error
  mapped, passes; a row with a `Hold` naming an operation or versions would win over it there
  (R26) and start one. A hold or a park ended by its client's cancel is
  answered **`ErrCancelled`, a new member of `Errors()`**, which RFC 20 §6.5's cancelled
  status maps from; **`NewOpTable` refuses a table that holds whose error table has no row
  for it naming neither `Ops` nor `Versions` that replies at once with a status other than the
  fault or success, or has a row for it, whatever its `Ops` or `Versions`, that holds, sends no
  reply or answers the fault or success** (D3), as #4229 builds it, for the
  reasons D7 gives: a cancel ends a hold of any operation and version, and the request whose
  hold it ended is answered at once, where a row with a `Hold` would hold it again until its
  bound, and one with no reply, the fault or success would leave it unanswered or misanswered,
  as RFC 20 §4.6 holds a request for as long as its row's `Hold` says (the architect,
  on #4184). It lives in `core`'s `errors.go`, with `core`'s other
  refusals; `ErrParked` stays in `hold.go`. RFC 20 §4.7 (`Errors()`, `NewOpTable`'s two checks,
  `Park`), §4.6 and §6.3 say so, as this pull request amends them, and `core.golden` takes
  `ErrCancelled` with T5.2a. `decision:` at each. No prior art sought: both are choices among
  this surface's own errors.
- **D18, the `protocol` label is a field of the table and of the stages, and a server
  resolves each series once.** RFC 20 §10.1 labels every series `nfs3`, `nfs4` or `smb`;
  `NewOpTable` is given neither a name nor a registry, and `core` first sees a table when
  `Route` returns it, while a request's admission, its replay check, and the refusals of its
  header, `Unwrap`, `Admit` and a `Route` that finds no table (D6) come before (the architect,
  on #4184). **`OpTable` gains
  `Protocol string`, set after `NewOpTable` as `ReadOp` is, the label of what a request
  records from `Route` on; `Stages` gains `Protocol string`, set by `NewConn`, the label of
  what it records before. A request's in-flight count moves from its stages' label to its
  table's at `Route`.** An NFS connection's stages name `nfs3`, as NFS's auxiliary services
  do, since a header that fails to decode names no version; its tables name `nfs3` and
  `nfs4`, so its counts from `Route` on stay by version, while an NFSv4 request's replay hit
  or `Unwrap` refusal counts under `nfs3`. RFC 20 §10.1's `ponytail:` names that cost: read
  the label from the decoded header's version when the two must be told apart. RFC 20 §4.7, §6.9 and §10.1 say so,
  as this pull request amends them, and `core.golden` takes both fields with T5.9. **A server
  resolves every table's series once, at `NewServer`, for each table its protocols'
  `Tables()` list and each compound row's `Members` with it, and a stages label's once, at
  the first accept that names it**: `core.Protocol` gains `Tables() []*OpTable`, and
  `NewServer` fills `shared`'s map from table to series before any listener accepts, so no
  request writes it and every request indexes it with no lock and no label lookup; the
  labels' map stays copy-on-write, filled under `shared`'s mutex. A table `Route` returns
  that the map lacks, one no listener's `Tables` listed, or one returned for a header whose
  `Version` its `OpTable.Versions` does not hold, is a wiring fault that closes the
  connection as `wiring` (RFC 20 §10.1). The once is per server and table, not a `sync.Once`
  in the table: two servers can share a table (one `testproto.Protocol`, or it and its
  `Bare`, handed to both), and the series are registered once in the one registry their
  node holds, a second server's resolution taking the vectors already there (#4444); a table
  several listeners list is one table, known by its pointer, and resolved once. `NewServer`
  refuses, so `New` fails at configured: a listed table whose `Protocol` is empty, naming
  it; one whose `OpTable.Versions` has `First` past `Last`; and two listed tables of one
  `OpTable.Protocol` that both hold a row name, unless both set `OpTable.Versions` and the
  two do not overlap, a compound row's `Members` sharing names with their table alone
  (RFC 20 §10.1's `op` and its `decision:` on comparing tables). `OpTable` gains
  `Versions *Range` beside `Protocol`, both set after `NewOpTable`, `Versions` nil for every
  version as `ErrorRow.Versions` is; a compound row's `Members` take their parent's
  `Protocol` and `Versions`.
  `NewOpTable` refuses two names that are one once lower-cased, and a name that, lower-cased,
  has a character past lower-case letters, digits and underscores. `testproto` builds its two
  tables in `Tables()`, at `NewServer`, not at the first `Route` (its `decision:` on building
  at the first `Route` is withdrawn), and sets their `Versions` to {1, 1} and {2, 2}; NFS and
  SMB set none. Stages whose `Protocol` is empty are refused by `withDefaults` (D1). Nothing
  is written into the table after `NewServer`. RFC 20 §4.7 and §10.1 say so as #4440
  amends them, and T5.9 builds it. `decision:` at the fields and at the maps. No
  prior art sought: the constraint is this surface's.
- **D19, `pkg/metrics` gains RFC 25 §8.2's three calls and no more.** `Spec`, `Buckets` with
  `None` and `Request`, and `Counter`, `Gauge` and `Histogram` on the registry, returning the
  client library's vectors as RFC 25 §8.2 has them. `core` may not import the client library,
  so it holds each resolved child through a one-method interface of its own (`Add`, `Set`,
  `Observe`). A nil `Deps.Metrics` resolves children that record nothing. `ponytail:` at
  `Spec`: unchecked; RFC 25's registry refuses a bad name. Prior art: RFC 25 §8.2.
- **D20, error level is for what no row maps and for a panic.** RFC 20 §4.5 logs expected
  refusals at debug, naming `ErrNotFound`, `ErrExist`, `ErrAccess` "and the like", and
  unexpected ones at error, with no closed set of either. A mapped error is logged at debug;
  the service logs its own faults. `decision:` at the log. No prior art sought: the RFC
  gives examples, not a set to compare with.
- **D21, a recovered panic is answered the fault status without `Map`.** The recovery
  middleware returns an unexported error; the pipeline answers it with the table's fault
  status directly, so a panic is not also counted as an unmapped error. `decision:` at the
  branch. Prior art: `net/http`'s server recovers a handler's panic and logs the stack.
- **D22, a switched-off operation is matched by `Op.Name` in the connection's snapshot.** The
  names are read once per connection, from the snapshot `link` carries (D1), into a set.
  `decision:` at the set. No prior art sought: the setting's shape is E1's.
- **D23, which drain error is E4's, behind one function.** The pipeline decides that a request
  is refused; `drainErr(ctx, handles)` says with what. This epic writes it answering
  `ErrDraining`, the service's answer while no topology names a target; E4 makes it ask.
  `decision:` at the function. No prior art sought: it is a split of work.
- **D24, time is an input.** The pipeline reads the time and arms every timer (interim,
  re-drive, hold deadline, attempt deadline) through one unexported clock in `shared`, set per
  server from `hooks_test.go`. A remembered cancel arms no timer: once its 5 s have passed
  on that clock, it is dropped as the connection's list of cancels is next read. The attempt
  deadline is a context of `core`'s own, whose `Deadline`, `Done` and `Err` follow that clock:
  a `context.WithDeadline` would fire on the runtime's time, which a seam test cannot move. That
  context implements `AfterFunc(func()) func() bool`, the method the standard library looks
  for on a parent that is not its own: without it every `context.WithCancel` or `WithTimeout`
  the service derives from a request starts a goroutine to watch the parent. A seam or
  loopback test advances the clock once an event it can wait on has happened (a reply
  received, a `Hold` reached); a part with no pipeline around it runs in a `testing/synctest`
  bubble.
  `decision:` at the clock.
  Prior art: RFC 29 §4.11's first kind of double.
- **D25, a nil `Hold` is a stage that cancels nothing, and a table that holds needs a real
  one.** RFC 20 §4.7's sketch asks `Cancels` of every message, and has `Hold` "required where
  a table Holds". `withDefaults` fills a nil `Hold` with one whose `Cancels` answers no. A
  table that holds, returned by `Route` on a connection whose `Hold` was nil, is a fault of
  the protocol's wiring: the connection is closed with an error naming it. `decision:` at the
  check. No prior art sought: the rule is the surface's own.
- **D26, a parked reply that does not fit is refused by its encoder.** RFC 20 §4.7 answers it
  "as its protocol answers an overflow". `Encode` is handed the small-class buffer; an
  encoder with more to write returns its protocol's error, which the table maps, and the
  status goes out alone. A reply that outgrew the buffer with no error is the fault status,
  logged at error. `decision:` where `done` encodes. No prior art sought: the answer is the
  protocol's, by the RFC's own words.
- **D27, a cancel finds its target by the protocol's key alone, within its connection.** The
  hold table is per connection and keyed by `HoldCodec.Key`, and `Cancels` names a key; both
  are the protocol's. `Cancels` is asked after `Unwrap` (R63), so a cancel is verified under
  the session it names, but `core` does not compare that session with its target's: on one
  connection, a request of session B can cancel a request of session A when the protocol's
  key lets it. A protocol that must stop that puts the verified session into `Key` and into
  what `Cancels` returns. SMB's `CANCEL` names its target by message ID or async ID on its
  connection (MS-SMB2 3.3.5.16), which RFC 22 keys. `decision:` at the hold table's lookup.
  No prior art sought: the key is the protocol's by RFC 20 §4.7.

## 5. Target tree

```text
internal/adapter/core/
  errors.go              T5.3: ErrReplyTooBig (NewErrorTable, Map, ErrDecode and
                         ErrCancelled have landed); T5.4: ErrorRow.NotFailure, Map's third
                         result, NewErrorTable's NotFailure refusals
  dispatch.go            T5.2a: NewOpTable; T5.1a: Row, Decoder, Encoder, Hooks; T5.4:
                         Op.MaxMembers, Bind's bound and Invocation.Bound with the room,
                         OpTable.EncodeResult, Invocation.EncodeHead;
                         T5.9: OpTable.Protocol, OpTable.Versions; T5.11: Request.Park
  protocol.go            T5.1a: Stages.Errors, HeaderCodec.Args and ReplyLen, Framer.Frame;
                         T5.9: Stages.Protocol, Protocol.Tables
  metrics.go             T5.9: the series, resolved once per server and table or label
  middleware.go          T5.6: the chain and its four, the clock's context
  pipeline.go            T5.3: the cap, the reply reservation; T5.1a: link, shared, pipeline,
                         serve; T5.1b: the request's span, logs and counts; T5.2b: the row
                         checks; T5.8: the request context
  compound.go            T5.4: decoding, judging, the walk's checks and the runner
  chain.go               T5.4: the chain runner, its walk's checks and its splits, the
                         record cap's among them; T5.5c: pending members
  hold.go                T5.5b: the hold table, timers, cancel and its records; T5.5c:
                         Pends asked and ErrNotLast; T5.11: parks
  conn.go                E4's, but for T5.1c: Conn.Send's body
  hooks_test.go          T5.9 on: package core; the hooks of D2 and D24
  out_test.go            T5.1a: the suite of out and the recorder that passes it (D2)
  errors_test.go  dispatch_test.go  metrics_test.go  middleware_test.go
  pipeline_test.go  compound_test.go  hold_test.go  conn_test.go  bench_test.go
  testdata/fuzz/FuzzRecordWalk/       T5.4: the crashers, kept as seeds
  testdata/surface/core.golden        T5.3: ErrReplyTooBig;
                                      T5.4: Op.MaxMembers, OpTable.EncodeResult,
                                      Invocation.EncodeHead, ErrorRow.NotFailure, Map's
                                      third result, Bind's and Invocation.Bound's room;
                                      T5.1a: Stages.Errors, HeaderCodec.Args and ReplyLen,
                                      Framer.Frame, Row, Decoder, Encoder, Hooks;
                                      T5.9: OpTable.Protocol, OpTable.Versions,
                                      Stages.Protocol, Protocol.Tables
  testdata/surface/resources.golden   T5.5a: Buf.Recharge, Buf.Charge; T5.3: BufPool.TryGet,
                                      BufPool.Ceiling; T5.4: BufPool.Charge, Join
  testdata/surface/adapter.golden     T5.1b: Deps.TraceIDs, StartRequestSpan (Deps.SampleRatio
                                      and TraceIDFromContext have landed)
  testdata/allocs                     T5.10: the checked-in number
pkg/adapter/deps.go                   T5.1b: Deps.TraceIDs (Deps.SampleRatio has landed)
pkg/adapter/traceid.go                T5.1b: StartRequestSpan (TraceIDFromContext has landed)
pkg/metrics/registry.go               T5.9: Spec, Buckets, Counter, Gauge, Histogram
pkg/resources/buf.go                  T5.5a: Buf.Recharge, Buf.Charge; T5.3: BufPool.TryGet,
                                      BufPool.Ceiling; T5.4: BufPool.Charge, over chargeOf, and Join
pkg/resources/budget.go               T5.3: the unexported try and ceiling they call
pkg/vfs/hold.go                       T5.5d: WithHold, Hold
internal/adapter/adaptertest/testproto/   the thirteen changes of §1.1, each by its subtask
test/adapter/known.yaml  the end-to-end entry: removed by E4's T4.2a, not here
docs/internals/rfcs/rfc-20-adapters.md   this pull request: §4.1, §4.3, §4.6, §4.7, §5.5,
                                         §6.3, §6.8 (D6, D7, D10, D12, D13, D17, Recharge),
                                         §6.4, §6.9, §10.1 (D8, D9, D11, D18)
docs/internals/rfcs/rfc-24-resources.md  this pull request: §2.5, §2.6, §3.3, §3.5, §4.2,
                                         §6.1, R4 (D8, D9, D11), §4.3 (Recharge, D13)
docs/internals/rfcs/rfc-17-vfs.md        T5.5d: §5.9 Hold (D16)
```

Exported symbols added: `Stages.Errors *ErrorTable`; `OpTable.Protocol string`;
`OpTable.Versions *Range`; `Protocol.Tables() []*OpTable`; in `pkg/adapter`,
`Deps.SampleRatio float64`, `Deps.TraceIDs func() trace.TraceID`,
`func StartRequestSpan(ctx context.Context, t trace.Tracer, id trace.TraceID, name string) (context.Context, trace.Span)`
and `func TraceIDFromContext(ctx context.Context) (trace.TraceID, bool)` (T5.1b);
`Op.MaxMembers int`; `ErrReplyTooBig`, in `Errors()`;
`Stages.Protocol string`; `func (b *Buf) Recharge(to *Budget) error` and
`func (b *Buf) Charge() int64`; `resources.ErrTooLarge`;
`func (p *BufPool) TryGet(key netip.Addr, n int) (*Buf, bool)` and
`func (p *BufPool) Ceiling() int64`; `func (p *BufPool) Charge(n int) int64` and
`func Join(n int, bufs ...*Buf) *Buf` (T5.4); in `core`, `HeaderCodec.Args(rec *Buf, h Header)
[]byte`, `HeaderCodec.ReplyLen(h Header) int` and `Framer.Frame(dst []byte, body int) []byte`
(T5.1a), and `OpTable.EncodeResult` and `Invocation.EncodeHead` (T5.4), as #4478 declares them;
`Row`, `Decoder`, `Encoder` and `Hooks` (T5.1a), as RFC 20 §4.7 declares them since #4751;
`ErrorRow.NotFailure`, and `Map` returning `(s Status, reply, notFailure bool)` (T5.4), as
#4583 declares them; `Bind`'s `bound` and `Invocation.Bound` taking the request and the
room, `func(r *Request, req *Req, room int) (n int, ok bool)` and
`func(r *Request, room int) (n int, ok bool)` (T5.4), as #4583 declares them, a changed
signature rather than a new symbol;
`vfs.WithHold(ctx context.Context, max time.Duration) context.Context` and
`vfs.Hold(ctx context.Context) (max time.Duration, ok bool)`; in `pkg/metrics`, `Spec`,
`Buckets`, `None`, `Request`, and `Counter(Spec)`, `Gauge(Spec)`, `Histogram(Spec)` on the
registry. Nothing else is exported.

## 6. Subtasks

### T5.7 Error tables

**Subtask T5.7 estimate: 0 man-days.**

- **Track:** A; one of the three the program's split lets track C take. **Depends on:** S2.
- **Needs E4:** nothing.
- **Covers:** R26, R27, R28, the mapping half of R29 and R30, and what forces R3's answer
  to exist (D7).
- **Deliverables:** none left. In `errors.go`, the bodies of `NewErrorTable` and `Map`, rows
  ranked and sorted at build (D4), equal rows that overlap refused (D3), and the unexported
  `mapped(err, op, v) (Status, bool, bool)` that T5.1b calls; `ErrDecode` in `Errors()` with
  D7's check, `testproto`'s row for it and `core.golden`'s line. The criteria and tests below
  are what landed, kept as the record later subtasks keep passing.
- **Landed:** whole. #4194 gave `NewErrorTable`, `Map` and `mapped` their bodies, with the tests
  of the first five criteria below; #4229 gave `ErrDecode`, its check, its row and its golden
  line, and #4266 widened the check to a row answering success.
- **Consumers:** T5.2a (the check on `Hold`), T5.1a, T5.1b, `testproto`'s tables.
- **Acceptance criteria:**
  - A row naming `&vfs.Delay{Cause: vfs.DelayRecall}` wins over a row naming `vfs.ErrDelay`,
    in either order of declaration, and does not match a `Delay` of another cause.
  - Among rows of one `Err`, the one naming the operation and the version wins, then the
    operation, then the version, then neither; with a nil operation only rows naming none
    match.
  - A wrapped error is matched as its cause is.
  - Two rows of one rank that can both match one error, operation and version panic at build,
    naming both; two typed rows of different kinds do not.
  - An error no row matches answers the fault status with `reply` true.
  - A table with no row for `ErrDecode`, one whose only `ErrDecode` row names an operation or
    a range of versions, and one with a row for it, whatever it names, that holds, sends no
    reply or answers the fault or success, each panic at build, naming it; a wrapped `ErrDecode`
    maps to its row.
  - `ErrDecode` is in `Errors()`, so `TestErrorsListsEverySentinelOnce` in `errors_test.go`,
    which counts `core`'s declared refusals against `Errors()`, still passes.
- **Tests:** in `errors_test.go`, through the exported surface. The typed and sentinel rows in
  both orders (catches a `Map` that takes the first declared). The four ranks on one error
  (catches a rank compared the wrong way). The nil operation against a row naming operations
  (catches an operation row answering a refusal that has no operation). A wrapped `Delay`
  (catches `==` in place of `errors.Is`). A `Delay` of another cause against a typed row
  (catches a typed row matching its class). The overlapping rows, and the pair that does not
  overlap by version (catches a build that accepts an ambiguity, and one that refuses
  disjoint ranges). The unmapped error (catches a zero status in place of the fault). The table
  without `ErrDecode`'s row, and the tables whose only `ErrDecode` row names an operation or
  versions (catch a build that lets a client's garbage reach the fault status: a header's
  decode error has no operation, and a row naming one never matches it).
  `TestErrorsListsEverySentinelOnce` (catches `ErrDecode` declared and left out of
  `Errors()`). No test double.
- **Rules:** rule 9: `mapped` is unexported; `ErrDecode`'s amendment precedes it.

### T5.2a `NewOpTable`

**Subtask T5.2a estimate: 0 man-days.**

- **Track:** A. **Depends on:** S2.
- **Needs E4:** nothing.
- **Covers:** R15.
- **Deliverables:** none left. In `dispatch.go`, D17's check for `&vfs.Delay{Cause: vfs.DelayResources}` in
  a table that holds, reading typed rows only, a panic naming the row as the others are (D3,
  D17). `testproto`'s typed `DelayResources` row of §1.1's change 8, so its holding table
  builds, with `TestErrorRows` rewritten for it: each error checked against the first row that
  matches it in `NewErrorTable`'s order, the typed row with no `Hold` in both tables, and the
  `decision:` on `errorRows` no longer calling `ErrDelay` the protocol's only delay; the
  holding tables `dispatch_test.go` builds gain the typed row, or they panic.
- **Landed:** #4194 gave `NewOpTable` its body and its first three checks, and moved
  the end-to-end entry's message in `test/adapter/known.yaml` to `core: new server`, where the
  specification now stops, with `TestNewOpTableChecksItsRows` and `testproto`'s
  `TestTablesBuild`; #4229 gave `ErrCancelled`, its two checks, its row and its golden line,
  #4266 widened them to a row answering success, and #4426 added D17's `DelayResources` check
  and `testproto`'s typed row. T5.2a is delivered.
- **Consumers:** T5.9, T5.4, T5.1a; T5.5b and T5.11, which answer `ErrCancelled`;
  `testproto`, whose tables build from here on.
- **Acceptance criteria:** a holding table with no typed `DelayResources` row naming neither,
  one whose only such row holds, sends no reply, answers the fault or success, names an
  operation or names a range of versions, and one with that row beside an operation's own
  typed `DelayResources` row that holds, each panic with the row's name; a sentinel `ErrDelay`
  row that holds is accepted beside the typed one; `testproto`'s two tables and its members'
  table build.
- **Tests:** in `dispatch_test.go`, beside #4229's cases for the faults and `ErrCancelled`.
  The holding table with no
  typed `DelayResources` row, and the ones whose only such row holds, names an
  operation or names a range of versions (catch a table that lets the hold pool's refusal
  start a hold, for any operation or version). The holding table whose typed row sits beside a
  sentinel `ErrDelay` row that holds (catches a check that reads sentinel rows too, which would
  refuse every holding table). The holding table with that row and an
  operation's own `DelayResources` row with a `Hold` (catches a check that demands only the
  row naming neither, which the operation's own row outranks there, R26). `testproto`'s
  `TestTablesBuild`,
  which builds both versions' tables directly (catches a check that refuses a valid table).

### T5.9 Series and the registry's calls

**Subtask T5.9 estimate: 1 man-days.**

- **Track:** A; one of the three the program's split lets track C take.
  **Depends on:** T5.2a.
- **Needs E4:** `NewServer`'s body (#4536): the resolution and the refusals D18 lists run inside
  it, and the refusals' test calls it.
- **Covers:** R84, R85 (resolution), R86, R87.
- **Landed:** all but the case of two registries, with #4444: D19's `Spec`, `Buckets` and the
  registry's three calls in `pkg/metrics`; R85's series in `metrics.go`, one struct per table
  and one per stages label, `adapter_chain_splits_total` among them, each child held through
  `core`'s one-method interfaces and a nil registry recording nothing; `shared`'s
  copy-on-write maps, filled under its mutex; the empty `Protocol`'s refusal; `OpTable.Protocol`
  and `Stages.Protocol` with `core.golden`, set to `testproto` by its tables and stages; and
  every test below but that case (`TestSeriesResolvedOncePerServer`,
  `TestSeriesTwoFirstResolutionsAtOnce`, `TestSeriesTwoServersOnOneRegistry`,
  `TestSeriesRecordAllocatesNothing` and `TestSeriesRecordLooksNothingUp` among them). The
  criteria and tests below are the record later subtasks keep passing. #4440 then moved the
  resolution from the first `Route` to `NewServer`, which is left too, and with the table
  map's mutex it removes `TestSeriesTwoFirstResolutionsAtOnce`, not rewritten: every table is
  resolved before any accept, so no two first resolutions are left to race.
- **Deliverables:** left: the case of two servers sharing one table on two registries
  and on none, in `metrics_test.go`; and, as #4440 amends RFC 20 §4.7 and §10.1,
  `Protocol.Tables() []*OpTable` and `OpTable.Versions *Range`, with `core.golden`, every
  table its listeners' protocols' `Tables()` list resolved at `NewServer` with its compound
  rows' `Members`, before any listener accepts, and `NewServer` refusing what D18 lists, the
  first-`Route` resolution and its mutex on the table map removed, a table `Route` returns
  that was not resolved, or for a header whose `Version` its `OpTable.Versions` does not
  hold, closing the connection as `wiring`; `NewOpTable` refusing two names one once
  lower-cased; and `testproto`'s change 3, its tables built in `Tables()`. In
  `pkg/metrics/registry.go`, D19's types and three calls. In
  `metrics.go`, the series of R85 as one struct per table, its per-operation and per-error parts
  indexed, each child held through `core`'s own one-method interface, a nil registry giving children
  that record nothing, and one struct per stages label for what a request records before
  `Route` (D18), `adapter_chain_splits_total` among the label's, since a chain splits before
  `Route` too; `shared`'s map from table to that struct, filled at `NewServer`, once per
  server and table, under its `Protocol` (D18), and its copy-on-write map from label to the
  other, filled under `shared`'s mutex, both read with no lock; the record methods the later
  subtasks call, each an atomic add or an observe.
  `OpTable.Protocol` and `Stages.Protocol`, as RFC 20 §4.7 now declares them (D18), with
  `core.golden`; `testproto`'s tables and stages set them to `testproto`.
- **Consumers:** T5.6 (panics, the wire seconds' hinge), T5.1b (in flight, refusals, replay
  hits, unmapped errors, statuses mapped, wire seconds), T5.4 and T5.5b (wire seconds of a
  member and of an attempt), T5.5b (held requests, held bytes, hold pool, hold refusals),
  T5.10 (the gate).
- **Acceptance criteria:**
  - Resolving one table twice on one server registers each series once, and so does
    `NewServer` given two listeners that list one table; two tables under one label share
    their per-protocol series; `NewServer` refuses a listed table with an empty `Protocol`,
    one whose `OpTable.Versions` has `First` past `Last`, as {2, 1}, and two of one
    `OpTable.Protocol` that both hold a row name unless both set `OpTable.Versions` and the
    two do not overlap, a compound row's `Members` among them, which may share a row name
    with their table alone, and accepts `testproto`'s `Tables()`, whose version 1 table's
    compound row has `Members` that take its {1, 1} and hold its names;
    two servers on the node's one registry share its series, the second resolving the vectors
    already there (#4444); two servers sharing one table, each on a registry of its own, each
    record into their own, and a third with no registry records nothing.
  - A table whose `Protocol` is empty is refused, naming it, and registers nothing.
  - A stages label resolves its own series once per server, beside each table's, and a label
    shared by stages and a table registers each series once.
  - Every series carries only the labels R85 gives it.
  - A record method on a resolved series allocates nothing, with a registry and with none.
- **Tests:** in `pkg/metrics`, each call registers a vector a scrape of the registry's handler
  shows, with the `request` buckets on the histogram (catches a vector built and not
  registered, and default buckets). In `metrics_test.go`, through `hooks_test.go`, on the
  tables `testproto`'s router returns: each record method scraped (catches a method wired to
  another series); the label names of every series compared with R85's (catches a client,
  share or operation label added where it does not belong); the double resolution (catches a
  duplicate registration, which panics in the client library); one table listed by two
  listeners (catches a table resolved per listener, which registers twice and panics); the
  name checks over two tables (catch a check that compares a compound's `Members` with their
  own table, leaves them without their table's `Versions`, or compares two tables of disjoint
  `Versions`, each of which refuses `testproto`; one that skips a table whose `Versions` is
  nil, which lets an NLM `NULL` without its prefix share NFSv3's series; and one that skips
  a compound's `Members`, which lets a member share a name with another table of its
  versions); the inverted `Versions` (catches a range left unchecked, which holds no
  version);
  the empty `Protocol` (catches series registered with an empty label); a stages label resolved
  beside a table of the same label (catches a series registered twice under one name); two
  servers on one registry, sharing one table (catches a second registration of the same
  vector, which panics, in place of resolving the one already there;
  `TestSeriesTwoServersOnOneRegistry`); two servers sharing one table on two registries, and
  one on none (catches series kept in the table, which sends the second server's counts to the
  first's registry, and the third's too, where one registry hides it);
  the allocation count of each record method at 0, skipped under the race detector, and a
  registry declared in the test counting each `WithLabelValues` call, none per record (catches
  a label lookup per call, which allocates nothing on an existing child).
- **Rules:** rule 3: nothing outside `core` records; rule 9: the amendment precedes the field.

### T5.6 The middleware chain

**Subtask T5.6 estimate: 1.75 man-days.**

- **Track:** A; one of the three the program's split lets track C take.
  **Depends on:** T5.9.
- **Needs E4:** nothing. That a panic leaves the connection's other requests unharmed is
  T5.1a's seam test.
- **Covers:** R79, R80 (recovery, log, count), R81 (the deadline set), R85 (panics, wire
  seconds), R89, R90, R97 (the hinge).
- **Landed:** #4456, all of it as RFC 20 then stood, the panic line once a minute per protocol
  and operation and the hinge observing `resolve_ids`. Left, as #4583 and #4440
  amend RFC 20 since: the line's key gains the frame that panicked, read with a bounded
  `runtime.Callers`, the full stack captured only for a line that is written; and the hinge
  observes nothing, only marking the call's start and end. The criteria and tests below hold
  both.
- **Deliverables:** in `middleware.go`, the chain, built once per row from one ordered list
  of four `Middleware`: recovery (the panic logged at error with the operation and the stack,
  at most once a minute per table operation and the frame that panicked on D24's clock, the
  frame read with a bounded `runtime.Callers`, the next line carrying the count held back and
  the full stack captured only for a line that is written, RFC 20 §4.2 as #4583 amends
  it and RFC 25 §5.2; counted, returned as D21's error), trace span (a child per operation
  of an NFSv4 compound, under a sampled request's span only, none for a single operation, its
  attributes R90's, ended in a deferred call), metrics (the stage clock's hinge: the call's
  start and end marked, nothing observed, which T5.1b's stage clock reads to end
  `resolve_ids` and time `map_error`, per RFC 20 §10.1 as #4440 amends it), deadline
  (D24's context, 30 s from the attempt's start or at the hold's deadline if sooner, which the
  pipeline keeps in the context: the request's arrival or a re-drive's start, R81; with no start in the context, the clock's now,
  until T5.8 stores the arrival; T5.8 runs `reserveReply` under the same deadline).
- **Consumers:** T5.1a, which runs every `Invocation.Call` through it; T5.5b, whose every
  attempt passes it again.
- **Acceptance criteria:**
  - A `Call` that panics returns D21's error; one Error record names the operation and holds
    the stack; the counter of that operation rises by one. A second panic of that operation
    within the minute writes no line and still counts; the first line once the clock has moved
    a minute on carries a count held back of 1; a panic of another operation, or of the same one
    at another frame, in that minute writes its own line, and a third panic at either frame
    writes none; and a panic whose line is held back allocates, read with
    `testing.AllocsPerRun`, as much from a handler 200 frames deep as from one at depth one.
  - The `Call` sees a context whose `Deadline` is 30 s from the attempt's start the context
    carries, or the hold's deadline it carries where that is sooner, not from the clock at the
    call, whose `Err` turns
    to `context.DeadlineExceeded` when the clock passes it, and from which a
    `context.WithCancel` child is derived without a goroutine, and inside a compound a recording
    span of its own; outside one, the request's span.
  - On a panic the span is ended with the fault recorded and the call's end is marked.
- **Tests:** in `middleware_test.go`, through `hooks_test.go`, on a probe `Call`, a recording
  tracer the test supplies as `Deps.Tracer` and a `slog` handler it supplies as `Deps.Logger`.
  The panic (catches a chain without recovery, a log without the stack, a count on another
  operation). The panics within the minute, on D24's clock (catch a stack line per request,
  which a client that can trigger a panic turns into a flood, a held-back count lost, one limit
  shared by every operation or frame, which hides one FSCTL's panic behind another's, and a
  stack captured for a line not written, whose buffer grows with the stack's depth). The order:
  the probe panics, and the span is found
  ended and the call's start and end marked (catches a span or a clock closed without a
  deferred call, a hinge that marks neither boundary, and recovery placed inside either, which then
  never sees the panic pass); the probe's context is done at 30 s on the
  clock while the span is still open (catches the deadline placed outside the span); a start
  set 10 s before the clock gives a deadline 20 s ahead (catches a deadline counted from the
  call, not from the attempt's start). The
  clock's context in a `synctest` bubble (catches a deadline on the runtime's time); a child
  derived from it there, with the goroutines counted before and after (catches a context
  without `AfterFunc`). The
  span's attribute keys against R90's set (catches an attribute outside it). The recording
  tracer and handler are sinks, not doubles.

### T5.5d `vfs.WithHold`

**Subtask T5.5d estimate: 0 man-days.**

- **Track:** A. **Depends on:** S2.
- **Needs E4:** nothing; nor E3, which is why it is apart from T5.5a.
- **Covers:** the call R52 is built on.
- **Deliverables:** in `pkg/vfs/hold.go`, `WithHold` and `Hold` (D16), with RFC 17 §5.9's
  line.
- **Landed:** whole, with #4441; the criteria and tests below are the record.
- **Consumers:** T5.5b; RFC 17's clone wait (`Hold`), which can start once this has landed.
- **Acceptance criteria:** `Hold` returns what `WithHold` set, the innermost one, and `false`
  on a bare context.
- **Tests:** in `pkg/vfs`: the round trip, nesting and the bare context (catches a reader of
  another key, and an outer hold winning).

### T5.3 Admission: the cap of 64 and the reply reservation

**Subtask T5.3 estimate: 0 man-days.**

- **Track:** A. **Depends on:** S2 and E3.
- **Needs E4:** nothing. That the cap is wired is T5.1a's seam test, and that a connection at
  it is not read is T5.1c's loopback test.
- **Covers:** R22 (the count), R23 (the reservation), R24, and `Flow`'s default in R6; D11's
  ceiling.
- **Deliverables:** none left; `BufPool.Charge` moved to T5.4. In `pipeline.go`, the default
  `FlowControl`, a counting semaphore of 64
  whose `Admit` waits under its context, tries once under one already ended (RFC 20 §4.7), and
  whose release is idempotent, with RFC 20 §6.3's `ponytail:`; `reserveReply(ctx, pool, key,
  bound) (*resources.Buf, error)`, a `Get` on the reply
  pool it is handed, until T5.1a's shared state owns the pool (D9), that turns the wait's end at
  the context's deadline into
  `&vfs.Delay{Cause: vfs.DelayResources}`, leaves a cancellation as it is, answers
  `ErrReplyTooBig` for `resources.ErrTooLarge`, which `WaitBudget.Reserve` wraps when it refuses
  at once, under any context, a charge past the reply pool's ceiling (D11), and passes any
  other error on as it is; `ErrTooLarge` in `pkg/resources`, with `resources.golden`'s line, the
  sentinel #4221 left to this subtask;
  `reserveStatus(ctx, pool, key, close func(error)) *resources.Buf`, a status's buffer (D9),
  nil once its wait ended: a `TryGet` first,
  then a wait under `ctx`, the connection's, so a close ends it at once, of at most 30 s from
  when it starts, past which it calls `close` with D9's error, which E4's close count records
  as `reply_wait`; T5.1a passes `link`'s context and `close`, so T5.3 declares neither; its
  caller keeps the request's record, and so its receive charge, until the status goes out or
  the wait ends (RFC 24 §6.1).
  `ErrReplyTooBig`, added to `Errors()` as RFC 20 §4.7 now lists it, with `core.golden`, and
  `testproto`'s row for it (§1.1's change 8), with its own status. In
  `pkg/resources`, `BufPool.TryGet(key, n) (*Buf, bool)` and `BufPool.Ceiling() int64`, as
  RFC 24 §2.5 declares them, over a try and a ceiling on `WaitBudget` that stay unexported;
  T5.4's try and quarter, and T5.11's park, read them (D8, D9, D11), with `resources.golden`.
- **Landed:** #4443 gave all of it: the cap, `reserveReply`, `reserveStatus`, `ErrReplyTooBig`
  with its row, `ErrTooLarge`, `TryGet` and `Ceiling`. The criteria and tests below are what
  landed, kept as the record later subtasks keep passing.
- **Consumers:** T5.1a (`withDefaults`, the call before every handler), T5.4, T5.5b (each
  re-run), T5.11.
- **Acceptance criteria:**
  - 64 `Admit` calls return; the 65th returns only after a release; a second call of one
    release frees no second place; under an ended context, `Admit` takes a free place and
    otherwise returns the context's error at once.
  - With the reply budget full, `reserveReply` returns the `Delay` when its context's deadline
    passes, with nothing reserved; when the context is cancelled it returns the context's
    error; when room frees first it returns the buffer.
  - A bound past the reply pool's ceiling returns `ErrReplyTooBig` at once, under a context
    with no deadline, with nothing reserved.
  - With the reply budget full, `reserveStatus` returns the buffer once room frees; when the
    clock passes 30 s from its start it calls `close` with D9's error; when its context ends
    first it returns at once; each with nothing left reserved.
  - `TryGet` returns a buffer charged as `Get` charges it when the charge fits with no
    waiter, refuses one with a waiter ahead or past what is left, and allocates nothing on a
    refusal; `Ceiling` reads the budget's ceiling.
  - `ErrReplyTooBig` is in `Errors()`.
- **Tests:** in `pipeline_test.go`, each in a `synctest` bubble, whose clock the 30 s reads,
  with a `close` the test records. The
  65th `Admit` still blocked after `synctest.Wait`, then returning on a release (catches a cap
  of 65 and a semaphore that never blocks). The double release (catches a counter that
  drifts). The three ends of a waiting reservation, the budget read after each (catches a
  deadline surfaced as the context's error, which no table maps, and a reservation kept on the
  error path). The bound past the ceiling, `synctest.Wait` showing `reserveReply` returned
  (catches the refusal passed on as it is, which no table maps and the unmapped-error alert
  then counts, and a sum that waits on a budget that can never grant it). The status's wait
  against a budget the test holds full, its three ends (catch a status wait under the request's
  context, which never ends while parks hold the pool, and one under the attempt's passed
  deadline, which refuses at once and sends nothing). In `pkg/resources`, `TryGet`'s
  answers with and without a waiter queued, the budget read after each, and its allocation
  count at 0 on a refusal (catch a try that passes the queue's head, a charge other than
  `Get`'s, and an error built per refusal).
  `TestErrorsListsEverySentinelOnce` (catches `ErrReplyTooBig` left out of `Errors()`). No
  test double.

### T5.5a `Buf.Recharge`

**Subtask T5.5a estimate: 0 man-days.**

- **Track:** A. **Depends on:** E3.
- **Needs E4:** nothing.
- **Covers:** the call R57 is built on.
- **Landed:** whole, with #4443; the criteria and tests below are the record.
- **Deliverables:** none left. In `pkg/resources/buf.go`, `Recharge(to *Budget) error`: reserve the
  buffer's whole charge from `to`, and only on success release its reservation and keep the
  new one; on refusal nothing changes, as RFC 24 §4.3 and RFC 20 §6.8 say since this pull
  request; and `Charge() int64`, that whole charge, which the hold floor counts (D13);
  `resources.golden` takes both lines.
- **Consumers:** T5.5b.
- **Acceptance criteria:**
  - After a `Recharge` that fits, the receive budget is lower and the hold budget higher by
    the buffer's whole charge, class and overhead, and the last `Release` returns it to the
    hold budget.
  - A `Recharge` that does not fit returns an error and both budgets read as before.
  - At no point between the two reads is the charge in neither budget.
- **Tests:** in `pkg/resources`: the two outcomes, both budgets read after each, then the
  release (catches a charge of the length in place of the class, a release to the old budget,
  and a refusal that drops the reservation); the order, read by a `Recharge` into a full hold
  budget that must leave the receive charge in place (catches release before reserve).

### T5.1a The pipeline, at its seam

**Subtask T5.1a estimate: 2.75 man-days.**

- **Track:** A. **Depends on:** T5.2a, T5.9, T5.6, T5.3.
- **Needs E4:** nothing: every test is a seam test (D2). The drain cases call `drain` through
  `hooks_test.go`, as E4's drain will.
- **Covers:** R1, R2, R3, R4, R5 (the miss), R6, R7, R8, R10, R14, R21, R22, R23, R25, R30,
  R32, R80.
- **Landed:** #4487, all of it but `core.Row`. Its resolution of a table's series at the first
  `Route` gives way to T5.9's at `NewServer` (D18, #4440).
- **Deliverables:** first, in `out_test.go`, the suite of `out` (D2): a function that takes a
  constructor of a `link`'s `out` and `close` and checks that `out` never blocks, also past
  its queue's bound, takes the message's reference whatever it returns, fails only once
  closed, and sends a message handed with `before` ahead of the reply of that key; and the
  recorder that passes it, which frames each record it passes with `Framer.Frame`, and which
  E4's tests reach through `hooks_test.go` to run the suite on E4's writer. Then, in
  `pipeline.go`, `link`, `shared`, `pipeline` and D1's functions:
  `withDefaults` (R6, D6, D25), `serve` as D8 splits it, one request from `Route` to `out` in
  RFC 20 §4.7's order, a message's arguments read from `HeaderCodec.Args` (the RFC 20
  amendment, #4478), D6's paths (an error before a table, an `Unwrap` refusal
  wrapped under the header it returned and that of a header that failed `Decode` not passed
  to `Wrap`, as
  RFC 20 §5.5 says, `Unwrap`'s nil header closing the connection), decode errors wrapped in
  `ErrDecode` (D7), a table `Route` returns that `NewServer` did not resolve closing the
  connection as `wiring` (D18),
  the role asked only while draining or expired, the drain filter for a request outside a
  compound with D23's `drainErr`, `mapped`'s status sent (D21), the `NoReply` branch with its
  interim where the table holds, `Lookup` and `Store`, `wait`, and `close`, which never
  blocks, for a pipeline that holds nothing yet. `Stages.Errors` (D6), as RFC 20 §4.1,
  §4.7 and §5.5 say since this pull request, and `core.golden`; `testproto`'s changes 1, 2,
  9 and 10 of §1.1. `HeaderCodec.Args` and `ReplyLen` and `Framer.Frame` added to `core`'s
  interfaces as the RFC 20 amendment (#4478) states them, to `testproto`'s stages and to
  `core.golden`: this subtask owns all three, and `ReplyLen`'s coverage of a compound's head
  and one result's head is T5.4's. `reserveStatus` takes the status's size, `reserveStatus(ctx,
  pool, key, n, close)`, `n` being `ReplyLen(h)` (RFC 20 §4.7's `HeaderCodec.ReplyLen`, which the pipeline
  reserves alone for a reply carrying a status alone), in place of the small class T5.3's form
  took. Every reply buffer from the reply pool (D9), as RFC 24 §3.3 says since this pull
  request. `core.Row`, beside `Bind`, as RFC 20 §4.7 declares it since #4751, with its
  `Decoder` and `Encoder` constraints and `Hooks`: it wraps `Bind`, takes `dec` and `enc` from
  the request's and reply's `DecodeWire` and `EncodeWire`, the methods epic 6's generated
  codecs write (its T6.5 and T6.6), and returns the `Op` with `Code`, `Name` and `Needs` set,
  with `core.golden`'s lines; epic 6's T6.3b and T6.4b build their test-only rows with it.
  `Hooks.Bound` takes the room as `Bind`'s `bound` does (T5.4), #4751 having carried #4583's
  signature into `Hooks`; a nil one, the codec's largest encoding, ignores the room and reports
  `ok`, so every `READ` and `READ_PLUS` row sets its hook (RFC 20 §4.3, as #4583 amends
  it): `core` cannot tell a `READ` row, so that is checked in review and by each protocol
  plan's row tests.
- **Consumers:** every later subtask; E4, whose writer must pass the suite of `out`, and
  whose accept and reader call D1's functions.
- **Acceptance criteria:**
  - The recorder passes the suite of `out`.
  - A row built with `core.Row` over a request and a reply declared in the test, their
    `DecodeWire` and `EncodeWire` written by hand as the generated codec's stand-in, answers
    as the row `Bind` builds over the same functions: the same reply bytes, and `ErrDecode`'s
    status for a request its `DecodeWire` refuses.
  - An `Echo` handed to `serve` over `Bare` and over the full protocol is answered its
    payload.
  - An `Echo` with no role byte is answered `testproto`'s status for `ErrDecode`, on its own
    message ID, the connection kept; a header whose `next` is bad is answered the same, and
    the connection then closes (R93); `adapter_unmapped_errors_total` moves for neither.
  - With the reply pool held full, a second bad header waits on the reader for the first one's
    status wait, and a third message is read only once the first one's status goes out (D9); a
    close during that wait releases both records' receive charges, and `wait()` returns only
    after.
  - A message with a bad checksum, one that overdraws its credits and a version the router
    refuses are each answered a status on their own message ID, the connection kept. A record
    too short for a header closes the connection.
  - Each refusal goes out as RFC 20 §5.5 says, one case per distinct verdict: a bad checksum
    under session A is answered signed under A and not sealed, since the check that failed is
    the seal's (`testproto`'s stand-in for RPCSEC_GSS's failed privacy check); a message sent
    clear under A is answered neither signed nor sealed, the connection kept (the stand-in for
    an SMB2 request neither signed nor encrypted where signing is required, and for RPCSEC_GSS's
    denied reply to a failed verifier); a message under A that overdraws its credits, refused
    after `Unwrap` succeeded, is answered signed and sealed under A, as any reply is; and a
    header whose `next` is bad under A is answered with its checksum 0 and its arguments clear,
    since the refusal of a header that failed `Decode` is not passed to `Wrap`.
  - A message whose `Unwrap` returns no header with its error closes the connection with that
    error, and nothing reaches `out`.
  - Stages without `Errors`, and stages without `Protocol`, are refused by `withDefaults`, with
    an error naming the field.
  - While draining, an `Echo` whose argument says none gets nothing over version 1 and an
    interim granting its credits over version 2; one that says context, flush or release is
    answered.
  - A `Panic` is answered the fault status, and an `Echo` after it on the same connection is
    answered.
  - On `Bare` with the reply budget full, of 65 `Echo` handed to `serve`, 64 are admitted and
    the 65th `serve` returns only after one has completed; all 65 are answered once room is
    freed.
  - Version 2 on stages with no `Hold` closes the connection; `Bare`, whose `Hold` is nil,
    serves version 1. A table `Route` returns that `NewServer` did not resolve, or for a
    header whose `Version` its `OpTable.Versions` does not hold, closes the connection as
    `wiring`, naming it (T5.9's change, D18).
  - `close()` never blocks: with an `Echo` waiting for its reply reservation, it returns at
    once when called from the test, from a handler's own call and from `Unwrap` on the
    reader, and `wait()` returns only once that `Echo` has ended (`TestCloseNeverBlocks`).
  - With the reply budget full, a header refused on the reader waits for its status's buffer
    on its own goroutine, keeping its record's receive charge: `serve` returns, a `Cancel`
    handed to `serve` next on the same connection returns too, and the receive budget reads
    the record's charge until the status goes out once room is freed.
- **Tests:** seam tests in `pipeline_test.go`. The `Row` against `Bind` comparison (catches a
  `Row` that drops the bytes `DecodeWire` consumed, or encodes through a path of its own). The
  suite on the recorder (catches a recorder that would hide a writer's fault: an `out` that
  blocks, keeps a reference, fails before the close, or ignores `before`). The echo on both stage
  sets (catches a nil stage called, and a default left out). The order of stages, read from
  `testproto`'s own effects: a bad checksum is refused before credits are charged and before the
  replay cache is asked (catches two stages swapped). The two decode errors (catch a garbage request
  answered as a fault, the unmapped counter raised by a client, and a header with its error dropped
  unanswered). The three other refusals and the short record (catch a refusal that closes, and a record
  with no header answered). The four cases, each read on the reply's session, flag and checksum
  (catch a refusal left unsigned though the server holds the key; a bad checksum's refusal
  sealed, or a clear message's signed, against the verdict `Unwrap` returned; a refusal after
  `Unwrap` left unsealed; and a bad `next`'s reply passed to `Wrap`, which signs it under a
  session nothing proved). `testproto`'s `TestUnwrapRefusesAChangedByte` also reads the header
  returned with the refusal, its session and its flag 32, and the session 0 in the one
  returned for a message sent clear (catches a bad checksum that closes the connection, as
  D6's nil header does, and a verdict lost). `Unwrap`'s nil header, through a protocol declared in the test that returns
  `testproto`'s stages with an `Unwrap` that answers none, an input and not a double (catches
  a refusal answered that the protocol must not answer, as SMB's failed decryption, and a
  connection kept after it). The stages without `Errors`, through that test protocol (catches
  a connection served with nothing to answer its refusals). The drain cases, by role (catch
  a filter on `Op.Role` alone); with `testproto`'s tables wrapped by the test protocol so
  each `Invocation.Role` blocks until the test ends, a fault injected, every `Echo` is still
  answered while serving (catches a role asked of every request, which then never answers). The
  panic, then an echo (catches a recovered
  goroutine that closes the connection). The 65 requests, read from one ordered stream of
  admissions and completions that a hook set per server delivers: the 65th admission comes
  after the first completion (catches `withDefaults` leaving `Flow` without the cap). The
  stripped `Hold`, a table no listener listed, and a table returned for a version outside
  its `OpTable.Versions`, through the test protocol (catch a holding table run with nothing
  to key it, a table served with no series, and one served for a version it does not hold).
  `TestCloseNeverBlocks`,
  in a `synctest` bubble, the handler's call and `Unwrap` reaching `close()` through
  `hooks_test.go` (catches a `close` that waits for the requests it ends, which deadlocks the
  bubble when called from a handler or from the reader, and a `wait` that returns while a
  request still runs). Each test ends with `CheckLeaks` (catches a reply reservation kept on
  a `NoReply` path). The header with a bad `next` against a reply budget the test holds
  full, then a `Cancel` on the same connection, in a `synctest` bubble: `synctest.Wait` shows
  both `serve` calls returned with the status still waiting and the receive budget holding
  the record's charge, and the status is sent once the test frees room, the charge released
  with it (catches a reader that waits on the reply pool for a refused header, which stops
  the connection's cancels behind it, a case T5.3's two ends of the wait do not see, and a
  wait that releases its record first, which no pool then bounds).
  What needs a service call (out of order, the replay hit, a request in
  the service as the drain begins, two servers) is T5.4's: `testproto` reaches the service
  only from a chain or a compound, since `Create` needs the filehandle a `PutFH` before it
  set.
- **Rules:** rule 1: no in-package test of `serve`; the recorder is a verified implementation
  of `out`, held to the suite E4's writer passes (D2); rule 9: `Row`, `Decoder`, `Encoder` and
  `Hooks` exported as RFC 20 §4.7 declares them.

### T5.1b The request's span, logs and counts

**Subtask T5.1b estimate: 1.75 man-days.**

- **Track:** A. **Depends on:** T5.1a.
- **Needs E4:** nothing.
- **Covers:** R29 (answered, logged, counted), R31, R85 (in flight, refusals, replay hits,
  unmapped errors, statuses mapped, wire seconds), R88, R90, R91, R92 (`Deps.TraceIDs`, which
  T5.10's gate runs at ratio 0.01), R97 (a single request's stages).
- **Deliverables:** in `pipeline.go`: the trace ID drawn for every request from
  `Deps.TraceIDs`, the ratio rule's decision before any span, and, for a sampled request
  only, the request span through `adapter.StartRequestSpan`, opened as `serve` takes the
  record, renamed at `Route` and ended as the reply goes to `out` or is dropped, its
  attributes R90's (R88); in `pkg/adapter/traceid.go`, `StartRequestSpan` and
  `TraceIDFromContext`, and `Deps.SampleRatio` and `Deps.TraceIDs` in `deps.go`;
  `mapped`'s counts and its log at D20's levels; the in-flight gauge, the refusals by stage,
  the replay hits, the statuses mapped; the adapter's log lines with the request's trace ID,
  each built only once `Logger.Enabled` reports its level on (R91), and the one line per
  connection for a misbehaving client. The stage clock, read through D24's clock: each
  stage `adapter_wire_seconds` observes, from `decode_header` to `send` but `call_service`,
  timed from the end of the step before it and observed once per request, a stage's runs
  summed, per RFC 20 §10.1 as #4440 amends it; `resolve_ids` ended by the call's start
  T5.6's hinge marks, and `map_error` timed from the call's end it marks or, for a request
  refused before its call, from the stage that refused it (R97).
- **Landed:** #4521, all but two parts, which stay this subtask's, though T5.4 has merged
  (#4522, #4566): the stage clock, of which #4521 times only
  `reply_wait` and, through #4456's hinge, `resolve_ids` (the last two criteria below and
  their tests); and #4440's later trace-ID surface, `Deps.TraceIDs` and `StartRequestSpan` in
  place of #4521's `ContextWithTraceID`, on which T5.10's gate runs at ratio 0.01.
- **Consumers:** T5.4 (the request span its children hang from), T5.5b, T5.10.
- **Acceptance criteria:**
  - A message that overdraws its credits, whose error no row maps, is answered the fault
    status, logged once at error, and counted in `adapter_unmapped_errors_total`.
  - Each refusal of T5.1a raises `adapter_refusals_total` under its own stage, and each
    mapped error `adapter_status_mapped_total` under its error.
  - `adapter_requests_in_flight` reads 64 when the 64th of T5.1a's 65 requests has been
    admitted, and zero when all are answered.
  - On stages and a table with different labels (D18), a header the codec refuses and a
    replay hit are counted under the stages' label, and a routed request's in-flight count
    moves to its table's label at `Route`, the stages' label back at zero once it does.
  - Each request has one span, ended, with R90's attributes and no other; a refused one
    names the stage that refused.
  - Each line the adapter logs for a request carries its trace ID, sampled or not, and a
    sampled request's span ID; a second refused checksum on one connection logs nothing more;
    a mapped refusal logs at debug, and at a level that drops it allocates nothing for it.
  - An `Echo` over the full protocol observes once each stage of `metrics.go`'s `timed` list,
    RFC 20 §10.1's, and nothing under `frame` or `call_service`; a message refused at `route`
    observes the stages up to `route` and those from `map_error` to `send`, and no other.
  - A `FlowControl` declared in the test that holds `Admit` until the test, once `Admit` is
    reached, has moved D24's clock 1 s on puts 1 s under `admit` and 0 under every other stage;
    a router declared in the test that refuses once the test has moved the clock 1 s on puts
    1 s under `route` and 0 under `map_error`.
- **Tests:** seam tests. The overdraw (catches an unmapped error answered silently). The
  counters after each refusal (catch a stage label on the wrong refusal, and a mapped status
  not counted). The gauge on T5.1a's stream of admissions (catches a gauge not wired, and one
  never lowered). The two labels (catch a refusal dropped for want of a table, and an
  in-flight count left under the stages' label). The spans through a recording tracer (catch a span left open on a refusal,
  and an attribute outside the set). The log lines through a handler the
  test installs
  (catch a line without its trace ID, one line per request, and a client's refusal at
  error). The stage list, read from `timed` so a stage added there is checked too (catches a
  stage left untimed, which the test names, and one recorded under its neighbor's label). The
  two clock moves, no test sleeping (D24) (catch a stage timed from the request's start rather
  than from the step before it, a clock read from the runtime, which the test cannot move,
  and `map_error` timed from the refused stage's start, which would count the refusal's work
  twice). The tracer and handler are sinks, not doubles.

### T5.2b Row checks and the expired credential

**Subtask T5.2b estimate: 0 man-days.**

- **Track:** A. **Depends on:** T5.1a.
- **Needs E4:** nothing.
- **Covers:** R2, R8, R14, R16, R17, R18, R19, R20, R21.
- **Deliverables:** in `pipeline.go`, the checks between `Route` and `Decode`, in this order:
  the row absent or switched off (D22), `Versions`, `Needs` against `Level` from the lowest
  precondition up, then the filehandle; after `Resolve`, the expired-credential check.
  `testproto`'s change 11 of §1.1, without which `Session` panics at the seam and no session
  or tree can be set up before E4.
- **Landed:** whole, with #4521; the criteria and tests below are the record.
- **Consumers:** T5.4, which runs the same checks per member.
- **Acceptance criteria:**
  - An unknown code, and `Echo` on a pipeline whose `link` carries settings that switch it off
    by name, are answered not supported, their arguments never decoded; `Negotiate` on that
    pipeline runs.
  - `Park` in version 1 is answered the version status.
  - `Tree` before a session, `PutFH` before a tree and `Create` with a tree and no filehandle
    are answered the session, tree and filehandle statuses.
  - On an expired session `Tree` is answered the expired status, `Logoff` and `Session` run,
    and an `Echo` runs only when its argument says release.
- **Tests:** seam tests. Each check alone (catches a check dropped). The unknown code
  with arguments that do not decode, still answered not supported (catches decoding before
  the check). `Create` with no session answered the session status, not the filehandle's
  (catches the order). The switched-off `Echo` beside a served `Negotiate` (catches a setting
  that is not read, and one that switches every operation off). The expired cases, with an
  `Echo` that says flush refused (catches the drain's wider set used for expiry) and `Tree`
  refused (catches no check at all); `Session` answered success (catches change 11 left out:
  the handler then panics on the nil `Conn` and is answered the fault status).

### T5.4 The compound runner

**Subtask T5.4 estimate: 6.75 man-days.**

- **Track:** A. **Depends on:** T5.1b, T5.2b.
- **Needs E4:** nothing.
- **Covers:** R5 (the hit), R9, R13, R14, R33, R35, R36, R37, R38, R39, R40, R41, R42, R43
  (the record as `Frame` states it), R44, R45, R46, R47, R48, R49, R85 (chain splits,
  `adapter_reads_shortened_total`), R89, R93, R94, R95, R96, R97 (each member's stages), R98,
  R99; D9's one 30 s; D11's ceiling.
- **Landed:** the compound with #4522, the chain with #4566, and the chain's record cap and
  three of its fixes with #4722; left: #4583's `NotFailure` and `Bound`'s room with R98's
  clamp, in #4723, D9's one 30 s, and each member's stages (R97).
- **Deliverables:** in `compound.go`, the walk, the judgment and the runner; in `chain.go`, a
  chain's walk and runner.
  `members(row *Op, inv Invocation, rest []byte, v Version)` refuses a `Count` past the row's
  `MaxMembers` with `ErrTooLong` before it reads a member (D10), decodes up to `Count`
  members with their rows, walking each member's arguments inside the compound's one
  `HeaderCodec.Args` slice, returns those
  that decoded with the index and error of the first
  that did not or has no row, and returns none, with the compound's decode error, when bytes
  are left after the last; a chain's walk takes each header at the `Next` of the one before;
  every step of both is checked as R93 says. `judge(ms, r)` takes each member's role from
  `Op.Role` or its `Invocation.Role`, counts a member that did not decode as refused,
  collects every `Invocation.Handle`, and answers whether the compound runs whole. The runner,
  for a compound row: the members decoded, each member's `Bound` handed, before the first
  member runs and again before it runs, its room, what is left of `link`'s `maxRecord` after
  the compound's `ReplyLen(h)`, the replies before it (at their bounds before any runs, as
  written once they have) and the bounds of the members after it; the compound answered
  `ErrReplyTooBig` where a member reports `ok` false, where it has no `READ` and its bounds
  pass `maxRecord`, or where its charge passes a quarter of the reply pool's ceiling; each
  member whose bound its room or the session's budget lowered counted in `adapter_reads_shortened_total` (D11, R98);
  one reply buffer of the bounds the clamps leave, summed, plus the compound's `ReplyLen(h)`,
  its one header counted once, through `reserveReply`; the members run
  in turn through T5.2b's checks and the chain, the `Request` carried between them, the first
  failure ending the reply; while draining, read once, `judge` first. For a chain: each member
  decoded, unwrapped, admitted and looked up at its own offset, the chain keeping its last
  member's place until the next is admitted and giving it back for one more try where the
  first would wait, before it splits and waits (D8), `prev` handed to `Unwrap` and `Route`, a
  related member after a failed one answered the failed member's status without a call (R42), a
  member whose header fails `Decode`, or that `Unwrap` refuses, splitting the chain's replies as D6
  says, the replies joined with `Chain` into one buffer, `resources.Join` over their reservations,
  wrapped once per record, and sent before a member that `Admit`, tried under an ended
  context and again once the kept place is given back, would make wait, or whose reply buffer
  does not fit at once (`TryGet`), while the chain holds reply reservations, or whose charge would
  take theirs past a quarter of the reply pool's ceiling, or whose reservation's bytes would
  take the record it joins, as `Frame` states it (the replies held as encoded, `Chain`'s
  padding between them and `ReplyLen` of the first member), past `link`'s `maxRecord` (D8,
  R43), each split counted under its reason; a chain member whose row is a compound row refused
  `ErrNotSupported` (R94); a member's
  replay hit asked first under an ended context, the replies before it sent on its `DelayResources`
  and the hit asked again under the member's deadline, and its copy moved into a `TryGet` buffer of
  the chain's own, which `Join` can take, the replies before it sent first when that try fails, each
  counted `reply_pool` (R95); a member answered with a status alone taking its status's buffer with
  `TryGet` first, the replies before it sent on a refusal, counted `reply_pool`, and only then
  taking the connection's one status wait, as D9 states (R96); D9's one 30 s, which the
  reader's refusal and a chain member's status share, counted from when the status starts
  waiting and covering its wait for the one status wait, closing as `status_wait` while that
  wait is not yet taken, else `reply_wait`, in place of the wait for the status wait with no
  deadline that `refuse` and `reserveStatus` keep today; each
  stage observed once per request as T5.1b observes it, a compound's members' runs of `route`,
  `resolve_ids`, `map_error` and `encode` added to its sums, and a chain's `wrap` and `send`
  observed once per record it sends, per RFC 20 §10.1 as #4440 amends it (R97); at a
  `NoReply` member, the later members' headers decoded into a pooled slice and handed to
  `Interim`. `Bind`'s `bound` and `Invocation.Bound` taking the request and the room and
  reporting `ok`, as #4583 declares them in RFC 20 §4.7, with `core.golden`, a single
  request's call handed `maxRecord` less `ReplyLen(h)`; `testproto`'s change 13.
  `ErrorRow.NotFailure` and `Map`'s third result, `notFailure`, a `NotFailure` row taken only
  where no other row matches, with `NewErrorTable`
  refusing a `NotFailure` row that names no `Ops`, whose `Status` is zero or the fault, that
  sets `NoReply` or `Hold`, or whose `Err` matches a value of `vfs.Errors()` or `core.Errors()`
  (R99), as #4583 declares them, with `core.golden`; the runner
  reading `notFailure`, so a compound runs its next member, and a chain its related ones, past
  a `NotFailure` row's status, and stops or fails them past any other (R38, R42); `testproto`'s
  change 12. `Op.MaxMembers` and `core.golden`'s line for it, and `NewOpTable` refusing a
  row with `Members` and no `MaxMembers` (D10), and a table with such a row whose error table
  has no row for `ErrReplyTooBig`, or none for `ErrTooLong`, naming neither `Ops` nor
  `Versions` (D11); `testproto`'s
  compound row sets it to 8 (§1.1's change 4), and its `ReplyLen` covers the compound's head
  and one result's head, which T5.1a's left out; the row for `ErrReplyTooBig` is
  change 8's, added by T5.3, which gains the sentinel. `OpTable.EncodeResult` and
  `Invocation.EncodeHead`, and the compound's reply written as #4478's RFC 20 §4.7 says. In
  `pkg/resources`, `BufPool.Charge(n int) int64`, `chargeOf`'s charge for n bytes, which the
  quarter alone reads, and `Join(n int, bufs ...*Buf) *Buf`, which takes over its members'
  reservations with no new charge, their bytes held uncharged for the one copy into it, RFC 24
  §2.5's one exception to reserving before holding, with `resources.golden`. RFC 20 §4.3 and
  §4.7 say these, as this document's pull request and #4478 amend them.
  `FuzzRecordWalk`, its crashers kept under `testdata/fuzz/FuzzRecordWalk/`.
- **Consumers:** T5.8, T5.5b, T5.5c, T5.11, whose tests reach the service through a chain;
  E4, whose `drainErr` reads the handles `judge` collects (D23).
- **Acceptance criteria:**
  - A compound of three members yields three, in order; one byte more after the last yields
    none and the compound's decode error; a count of three over the bytes of two yields the
    two, with index 2 and the third's decode error; a second member with a code the table
    lacks is reported at index 1 with `ErrNotSupported`, the first returned decoded.
  - A version 1 compound of `PutFH` and two `Create` makes two files; with the first `Create`
    failed by the service, the second does not run and the reply ends at the failure. One
    whose third member does not decode makes the first two files and ends at the third's
    error.
  - A compound of 9 members is answered the too-long status with no member read and no file
    made; one of 8 is decoded. A table whose compound row has no `MaxMembers` panics at
    build, and so does one with no `ErrReplyTooBig` row or whose only one names an operation
    or a range of versions. A table with no `Members` row and no `ErrReplyTooBig` row builds
    without a panic.
  - A compound whose charge passes a quarter of the reply pool's ceiling (the class of the
    members' bounds' sum, the compound's `ReplyLen(h)`, plus `BufPool`'s 8 KiB) is answered
    `ErrReplyTooBig`'s status at once, under a context with no deadline, with no member run and
    nothing reserved; one charged at a quarter runs. With the reply budget full, a compound makes
    no call until room is freed.
  - `judge` serves a compound of a `PutFH` and an `Echo` whose argument says release, and
    refuses one whose `Echo` says none, or whose last member does not decode; it returns the
    `PutFH`'s handle in both. While draining, a compound with one refused member gets no
    reply, makes no file, and its retransmission after the drain runs; a compound sent whole
    before the drain began runs whole.
  - A version 2 chain of a `PutFH` and a related `Create` makes the file under the handle the
    first set; with the `PutFH` refused, the related `Create` is answered the `PutFH`'s
    status and makes none.
  - A chain of a `PutFH`, an `Echo` answered change 12's `NotFailure` status and a related
    `Create` makes the file; with the `Echo` answered any other status, the `Create` is
    answered that status and makes none. A compound of the same three runs its `Create` past
    the `NotFailure` status. `NewErrorTable` panics on a `NotFailure` row that names no `Ops`,
    whose `Status` is zero or the fault, that sets `NoReply` or `Hold`, or whose `Err` is
    `vfs.ErrNotFound` or `core.ErrDecode`.
  - A chain of a member under session A, an unrelated member naming session B whose checksum
    fails, and an unrelated third member under A sends three records: the first's reply
    sealed under A, the second's refusal signed under B and not sealed (§1.1's change 9), and
    the third's reply sealed under A; the client's balance then holds every member's credits.
    A related member whose checksum fails is refused the same way, and a related member after
    it is answered that status, with no call, in the refusal's record.
  - A chain of a member under session A and a second under A whose `next` is bad sends two
    records, counted `decode`: the first holds the first member's reply alone, sealed under A,
    its checksum verifying, and the second the refusal, its checksum 0 and its arguments
    clear; the connection then closes (R93).
  - A chain of two `Echo` on stages whose `FlowControl`, declared in the test, answers both of
    the second member's tries as full, the second once the chain has given its kept place back,
    sends the first reply as a record of its own, counted `flow`, before the second member
    waits in `Admit` with the `FlowControl` counting no place of the chain's, and both are
    answered once the test lets it in.
  - A chain of two `Echo` whose second member's first try finds the cap held by the chain's
    kept place and the test's other requests is admitted on its second try, the place given
    back, and the chain goes out as one record, counted nothing; a second member `Admit`
    refuses on its first try is answered its status while the `FlowControl` counts the chain's
    place still held, and then released.
  - A chain of two `Echo` whose rows the test wraps so that each reply, and its bound, grows
    by 500 KiB while their requests fit, on stages whose `Wrap` adds the bytes the first
    member's `ReplyLen` states, and on a reply pool whose quarter holds both replies' charges
    so that only the record cap splits it: with the record as `Frame` states it (the first
    reply as encoded, the second's reservation, `Chain`'s padding between them and the first
    member's `ReplyLen`) at `testproto`'s `MaxRecord`, the chain goes out as one record; one
    byte past it, or with the replies as encoded alone at `MaxRecord`, it sends the first reply
    as a record of its own, counted `record` and not `quarter`, before the second reserves
    (R43).
  - On a server whose reply pool's quarter holds the compound's charge, and on a file of
    1.5 MiB the test writes through the service, `PutFH, Read(768 KiB), Read(768 KiB)`
    (change 13), past `testproto`'s `MaxRecord`, its 1 MiB cap: the first `Read` is answered
    short with at least one byte and `eof` false, the second whole, the reply within
    `MaxRecord`, and `adapter_reads_shortened_total` up by one (R98).
  - `PutFH` and three `Read(1 MiB)`: answered `ErrReplyTooBig`'s status with no member run,
    and no `Read` reaches the service (R98).
  - `PutFH, Create, Read(10 bytes)` followed by a `Read(2 MiB)` whose bound, taken first at
    `MaxRecord` less the compound's `ReplyLen(h)`, leaves the first `Read` no byte, though it
    could be shortened to make room: answered `ErrReplyTooBig`'s status with no member run and
    no file made (R98).
  - On that server, a compound of a `PutFH`, an `Echo` whose payload takes the members' bounds
    plus the compound's `ReplyLen(h)` one byte past `MaxRecord`, four empty `Echo`s, whose
    results' heads add more to the reply than their arguments add to the request, so the
    request, the root's handle in it, stays within the same 1 MiB cap, and a `Create`, which
    has no `Read`, is answered `ErrReplyTooBig`'s status with no member run and no file made,
    since `Echo` ignores the room; with the payload one byte shorter, at `MaxRecord`, it runs,
    its payload answered intact, and makes the file (R98).
  - An error `errors.Join(pairErr, ErrIO)` from `Echo`, `pairErr` the `NotFailure` row's,
    maps to `ErrIO`'s row, not the `NotFailure` row, and the members after it do not run (R38,
    R42).
  - With the reply pool held full, a header refused on the reader at 0 s takes the one
    status wait and a second, refused at 1 s, waits for it on the reader; once the test frees
    room for the first status alone at 29 s, the second takes the wait, and the connection
    closes at 31 s, counted `reply_wait`, its wait for the status wait counted in its one
    30 s (D9).
  - Every row of `testproto`'s tables but `Park`, whose reply T5.11 holds to the small class,
    encodes its largest reply, a compound's with its members' results, into a buffer of exactly
    `Bound + ReplyLen(h)` from the reply pool without an error and without growing `cap(B)`.
  - A chain of an `Echo` and a member whose row is the compound row is answered the `Echo`'s
    reply and `ErrNotSupported`'s status for the compound, which runs nothing.
  - A chain of an `Echo` and a second `Echo` whose version the router refuses, with the
    reply pool's room held so the status's `TryGet` fails, sends the first reply as a record of
    its own, counted `reply_pool`, and the second's status once the test frees room, the
    `FlowControl` counting the chain's place held while it waits.
  - Per RFC 20 §10.1 as #4440 amends it: a compound of a `PutFH` and an `Echo` observes each
    stage of R97 once, its members' runs summed; a chain of two `Echo` sent as one record
    observes `wrap` and `send` once and every other stage twice, once per member; the chain of
    R96's criterion above, split in two records, observes `wrap` and `send` twice.
  - A chain whose second member is a replay hit, with the reply pool held so its copy's
    reservation answers `DelayResources` under the ended context, sends the first reply as a
    record of its own, counted `reply_pool`, then looks the hit up again under the member's
    deadline and, once the test frees room, answers the cached reply, not the delay status;
    with room for the copy but not for the chain's own buffer, the first reply goes out, then
    the hit in a record of its own, counted `reply_pool`.
  - At the 16 MiB floor, a compound whose members' bounds plus its `ReplyLen(h)` fit the
    transfer class's capacity is answered, and one whose bounds alone equal that capacity is
    refused `ErrReplyTooBig` (D11).
  - A chain of a member under session A and a second under A that a `Security` declared in
    the test refuses with `ErrDecode`, after `testproto`'s own check, sends two records,
    counted `unwrap`: the first the first member's reply, and the second the refusal,
    answered `ErrDecode`'s status, sealed under A, its checksum verifying.
  - A chain's replies arrive as one record whose checksum verifies.
  - A chain of 65 `Echo` on `Bare` is answered whole.
  - On a server with a large reply budget, all of it but three `Echo` replies' charges (each
    its class plus `BufPool`'s 8 KiB) held by a raw reservation the test takes, a chain of
    four such `Echo` on `Bare` is answered in two records, the first three replies and then
    the fourth, counted `reply_pool`, since the quarter of that large ceiling is far above four
    charges and only the pool's room splits the chain; a budget of three charges alone would
    put the quarter at 0.75 of one charge, so the second member would split it first, counted
    `quarter`. An `Echo` on a second connection of that server, sent after the chain, is
    answered too, with no time passing on the clock. Two chains of a `PutFH`, a related
    `Create` and an `Echo`, on two connections of a server with a large reply budget, all of
    it but the four replies before the `Echo`s held by a raw reservation, each `Create` held in the
    service until both are reached, are both answered once the test releases them, with no
    time passing on the clock.
  - A chain of two `Echo` whose charges each pass a quarter of the reply pool's ceiling, on an
    idle pool, is answered in two records, counted `quarter`; with a request of another
    connection waiting on the reply pool, a chain of three small `Echo` goes out one record per
    member; a member `Unwrap` refuses is counted `unwrap`.
  - A chain member whose `Next` points at its own header, behind it or past the record, and
    a compound member whose code takes no byte or whose arguments claim more bytes than are
    left, are answered `ErrDecode`'s status, and nothing past them is read. A chain of three
    whose second member's `next` points at its own header sends two records, counted
    `decode`: the first member's reply, then the second's refusal; the third member's header
    is never read.
  - While draining, a chain whose second of four members is refused answers the first, sends
    one interim that grants the credits of the last three, and the client's balance says so.
  - Two chains on one connection, the first's `Create` held in the service, are answered
    second first; a chain in the service when the drain begins is answered.
  - A sequenced chain sent twice is answered twice and its `Create` runs once.
  - Two servers over two services each apply their own `Create`.
- **Tests:** seam tests in `compound_test.go`, on `testproto`'s compound row and chained
  frames, over `vfstest.Faults` on `memory.New`, what a call applied read from `memory.New`'s
  own state; the walk and `judge` alone through `hooks_test.go`, on bytes built with
  `testproto.Append`. The exact
  count and the trailing byte (catch a loop that stops at the bytes' end and accepts what is
  left). The short compound and the unknown code at index 1 (catch a compound refused whole
  for one member, which outside a drain must still run the members before it). The cap at 9
  and at 8, the 9-member compound's first member garbled so that reading it would answer
  `ErrDecode`'s status (catches a cap off by one, and a member read before the refusal, which
  answers the decode status in place of the too-long one). The row without its cap (catches a
  compound no
  cap bounds). The table with no `ErrReplyTooBig` row, and those whose only one names an
  operation or a range of versions (catch a compound's refusal answered the fault, which
  raises `adapter_unmapped_errors_total` on a healthy node). The table with no `Members` row
  and no `ErrReplyTooBig` row, built in the test, since `testproto`'s tables all carry the row
  (catches a check that demands the row of every table, which would stop NFSv3, MOUNT, NLM,
  NSM and SMB from building, D11). The stop at the first failure (catches a runner that runs on). The
  undecodable third member (catches a compound refused whole outside a drain). A compound
  whose charge passes a quarter of the ceiling while its bounds' sum does not, and one
  charged at a quarter, on a server whose reply budget the test sets, `synctest.Wait`
  showing the reply sent (catches a compound let hold up to the whole
  pool, a sum that waits on a budget that can never grant it, a refusal answered as the
  fault, one answered `ErrTooLong`'s status, which an NFSv4.1 table maps to too many
  operations, a charge off by one at the quarter, and the bare bounds compared in place of
  the charge). The compound sent against a full reply budget, no file in the
  service until the test frees room, which it does once the stream of admissions shows the
  compound admitted (catches a reply reserved after the first member ran). The four
  judgments (catch a role read from the row where the arguments decide, an undecodable
  member served, and a handle dropped). The drained compound and its retransmission (catches
  a judgment per member, which applies the `PutFH`, and a reply cached for a compound that
  did not run). The compound begun before the drain, held in its first member while the
  drain starts (catches the drain read per member). The related pair and its failure
  (catches a related member routed without `prev`, one that calls after a failure, and one
  answered by its own row in place of the failed member's status). The member naming session
  B, the client's balance read after the third record (catches a refusal joined into the
  first member's record, one left unsigned, a later member left unanswered, and its
  credits not granted); the related member's bad checksum and the related member after it
  (catch `Unwrap` handed no `prev`, which then closes the connection, and a related member
  run after the refusal). The bad `next` after a valid member, read from the records' bytes
  (catches the refusal of an undecoded header joined into the first record, where the one
  `Wrap` seals it under the session it only names). The member the test's `Security`
  refuses with `ErrDecode`, wrapping `testproto`'s and standing for SMB's check of an
  encrypted record's inner headers, not a double (catches the carve-out keyed on `ErrDecode`
  rather than on the stage that refused, which sends a refusal of a header `Unwrap` proved
  unsealed, and counts it `decode`). The joined record (catches `Wrap` per
  member, which breaks the
  record's checksum). The 65-member chain on `Bare`, in a `synctest` bubble (catches admissions
  released at the join, which leaves the 65th waiting on its own chain until the bubble
  deadlocks). The chain past the reply budget, in a `synctest` bubble too (catches a member
  that waits on reservations its own record holds, at the head of the reply pool's queue with
  the second connection's `Echo` behind it, until the bubble deadlocks). The two chains, with
  `Faults.Hold` and its `Reached`, in the same bubble (catches an early send only past the
  ceiling, which leaves each chain waiting on bytes only the other's record frees). The two
  members over a quarter (catches a chain that holds the whole floor through its second
  member's call), and the six splits' counts read from the registry (catch a split not
  counted, or counted under another reason). Every row's largest reply in its own reservation
  (catches a row whose bound under-counts its reply, whose bytes an append past `cap(B)`
  allocates uncharged, `pkg/resources/buf.go`'s `decision:`). The `NotFailure` pair (catches a
  runner that stops at every status but success, which fails SMB's related members after
  `STATUS_BUFFER_OVERFLOW`, and one that goes on past every status); the refused rows (catch
  a `NotFailure` row that would let the members after any failure run, the last two keyed on
  an error every operation shares). The
  `FlowControl`'s count of places (catches a member that waits in `Admit` holding the chain's
  place, a chain split without the second try, and a refused member's status sent after the
  place was released). The grown pair,
  at the cap, one byte past it and with the replies alone at it (catches a record measured as
  the replies alone, not as `Frame` states it, which lets a joined record pass what one frame
  header states, and a record split at the cap). The
  two `Read`s (catch a compound refused that a shorter `Read` would fit, which refuses every
  full-size read beside a large `GETATTR`, a `Read` clamped against the cap alone rather than
  its room, which passes `MaxRecord`, a short read answered `eof` true, which a client takes
  as the file's end, and a shortened read not counted). The three `Read`s and the `Read`
  left no byte by the one after it (catch a `Read` left no byte, which Linux turns into `EIO`,
  and a refusal after a member ran). The compound past `MaxRecord` with no `Read` (catches a
  compound reply past what one frame header states, which D8's split, for chains alone,
  never sees, and the cap compared with the reservation's charge rather than its bytes,
  which refuses the compound at `MaxRecord`). The joined error (catches a `NotFailure` row
  taken where another row also matches, which runs the members after a real failure). The
  status wait's one 30 s, in a `synctest` bubble on D24's clock (catches a second refusal's
  30 s started only once it takes the wait, which closes at 59 s).
  The nested compound (catches a compound row run as a chain member, whose one reply cannot
  join the record). The replay hits (catch a hit answered the delay status after the split
  rather than looked up again, which a retransmission would then repeat; a hit's copy joined,
  which `Join` refuses; and a
  wait on the pool while the chain holds reservations). The refused second member (catches a
  status's buffer waited for while the chain holds the first reply's reservation, the cycle
  RFC 24 §2.6 forbids). The stage counts (catch a compound's member stages observed per run
  rather than summed, which counts the compound as several requests; `wrap` and `send`
  observed per member of a joined chain, which reads them twice; and a split chain's second
  record not observed). The walk's bad
  steps, through a header codec and a members table declared in the test that take each
  `Next` and each count as the bytes give them, inputs that stand for a lax protocol and not
  doubles (catch a `Next` that loops on its own header, appending replies for ever, and a
  slice past the record, which panics outside the recovery middleware). The
  chain of three whose second `next` points at its own header, its third an `Echo` that
  would be answered if read, read from the records the client receives and the connection's
  close (catches a runner that runs on past a refused member whose `next` is a bad step,
  which loops on that header or reads the third).
  `FuzzRecordWalk`, over arbitrary records through the same codec and table: no panic, the walk
  ends, every offset it reads lies inside the record and past the one before, and a step that
  does not is `ErrDecode` (catches any bound R93 leaves out). The balance after a refused
  second member (catches credits of later members not granted, and a later member run). Out of
  order, with `Faults.Hold` and its `Reached` (catches requests run one after another). The
  chain in the service at the drain (catches a drain that drops what already runs). The replay,
  both replies the same, where a second run of the `Create` would answer the exists status,
  and `adapter_replay_hits_total` at one (catches `Lookup`'s reply
  ignored, and `Store` after `Wrap`: the second reply then fails its checksum). Two servers
  (catches a service kept in a package variable). A service error no row maps, answered the
  fault status (catches a service error dropped). One child span per member and none for a
  single request (catches a span per request only). Doubles: `vfstest.Faults` over
  `memory.New`, kind 3 over kind 2.
- **Rules:** rule 2: `FuzzRecordWalk` (§2).

### T5.8 The request context

**Subtask T5.8 estimate: 1 man-days.**

- **Track:** A. **Depends on:** T5.4.
- **Needs E4:** nothing. A connection's close is the `link`'s context cancelled and `close()`
  called, through `hooks_test.go`, as E4's `Conn.Close` does.
- **Covers:** R14, R24 (under the attempt's deadline), R34, R81 (end to end), R82, R83.
- **Deliverables:** in `pipeline.go`, the request's context derived from the connection's; the
  request's arrival, as `serve` takes its record, kept as the first attempt's start by the
  request's own context type, which answers the key, so an attempt adds no `context.WithValue`;
  a later chain member's start at its own admission (R81); and
  `reserveReply` run under that attempt's deadline (R24, R81); the
  reply of a request whose context is cancelled dropped, with its reservations released and its
  span ended as dropped, and nothing encoded, except a call whose service had already returned
  its own result on a `Cacheable` row, whose reply is encoded and handed to `Store` without
  being sent (R34).
- **Consumers:** T5.5b, whose attempts each take a fresh deadline under this context; E4's
  drain deadline, which cancels through it.
- **Acceptance criteria:**
  - A `Create` whose call `Faults.Hold` keeps until its context ends ends at the deadline
    RFC 20 §6.4 states, 30 s from its attempt's start on the clock: in a compound, the
    request's arrival, also when its reply reservation waited 10 s for room; as a chain's
    later member, its own admission, 40 s on the clock when the cap held that admission 10 s.
    With the reply budget held full until 40 s, it makes no call, no file in the service, and
    is answered the delay status once room frees.
  - A `Create` so held is answered once the clock passes that deadline, and an error the
    service answers then is mapped by the table.
  - A `Create` so held when its connection closes has its call ended at once, before the
    clock moves; no reply is encoded, which the client's bytes and the reply pool's
    reservations show, its span ends as dropped, and every budget returns to zero.
- **Tests:** seam tests in a `synctest` bubble, on D24's clock, each `Create`'s call held by
  `Faults.Hold` until its context ends, a fault injected, with no wrapper recording what
  reaches the service. The call's end on the clock, in the compound and in the chain
  (catches a context with no deadline, whose call never ends, one counted from the call,
  which ends at 40 s after a 10 s reservation wait, and a chain member's counted from the
  record's arrival, which ends at 30 s). The request delayed before its call by a full reply
  budget until 40 s, no file in the service (catches a reservation that waits with no
  deadline, which makes the call once room frees). `Faults.Fail` with a wrapped
  `context.DeadlineExceeded`, answered the fault status `testproto` gives an error it has no
  row for (catches a deadline error answered outside the table). The close, read from the
  held call's end before the clock moves, the client's bytes, the reply pool, `CheckLeaks`
  and the recording tracer (catches a cancel that does not reach the call, a request that
  outlives its connection, a reply encoded or a reservation leaked for a dropped reply, and
  a span left open).

### T5.5b Held requests

**Subtask T5.5b estimate: 4.5 man-days.**

- **Track:** A. **Depends on:** T5.5a, T5.5d, T5.8.
- **Needs E4:** nothing.
- **Covers:** R12, R14, R50, R51, R52, R53, R54, R55, R56, R57, R58, R59, R60, R61, R62, R63, R64,
  R65, R66, R67, R78 (holds), R85 (the held series), R97 (an attempt's stages).
- **Deliverables:** in `hold.go`, the per-connection table of pending requests under one
  mutex, held for the lookup only: a request's record (its `Invocation`, its retained record,
  its key, its start, its timer); the interim timer (D14), armed only in a table that holds;
  the hold begun on an error whose row has a `Hold`, the floor and the hold pool
  (`Recharge`, D13), the ceiling, D17's refusal; the re-drive (D15) from `Resolve` through the
  expiry check (R55), each under a fresh attempt deadline, 30 s or the hold's deadline if sooner
  (R81), and a fresh reply reservation; the interim, handed no headers, and
  the final header with their `grant` flags; `WithHold` on every call (D16); the cancel after
  `Unwrap`, matched by the protocol's key alone (D27), a cancelled hold answered `ErrCancelled`
  (D17), its `ctx.Err()` replaced before `Map`, which no row maps, the cancel remembered for 5 s
  and at
  most `MaxPending` of them, with RFC 20's
  `ponytail:`; `close` ending every hold; the gauges and the refusal counter; one child span
  per attempt; each attempt's stage runs timed from the attempt's start and added to the
  request's sums, the wait between attempts in none, per RFC 20 §10.1 as #4440 amends it
  (R97). The record kept until the final
  answer is RFC 20 §4.6's, as this pull request amends it (D12). `testproto`'s changes 5 and 6
  of §1.1; its typed `DelayResources` row of change 8 is T5.2a's (D17).
- **Consumers:** T5.5c, T5.11.
- **Acceptance criteria:**
  - In version 2, a `Create` the service answers `ErrDelay` twice gets one interim, runs a
    third time on the backoff and is answered success; in version 1 it is answered the delay
    status at once.
  - Left failing, it is answered the delay status when the clock passes the hold's bound, and
    not before; with the bound the test sets on the protocol shortened between attempts, it
    ends at the new bound.
  - Between attempts the reply budget reads zero, and each attempt's call, held by
    `Faults.Hold` until its context ends, ends 30 s from its own start; a re-drive 5 s before
    the hold's bound ends at the bound.
  - A `Create` the service answers `ErrDelay` of `DelayResources` is answered the delay status
    at once in version 2, with no interim.
  - A session logged off between attempts ends the hold with the no-session status; one
    whose credential expires between attempts ends it with the expired status, and the
    re-drive does not reach the service.
  - A `Create` still in the service after the interval gets an interim, and its final reply
    carries the key.
  - Past `MaxPending`, a hold starting on a service error is answered the too-many-pending
    status; a call found in the service goes pending, its interim leaves the client's balance
    at one, and its final reply grants the remaining credits.
  - With the floor lowered to two requests, the third held raises the hold budget by its
    record's whole charge and lowers the receive budget by it. With the hold budget full, a
    hold starting on a service error is answered D17's refusal at once, with no interim, and
    counted, and a call found in the service goes pending and keeps its receive reservation.
  - With the reply budget held full past its attempt's deadline, a `Create` makes no call,
    gets no interim and is not re-driven, and is answered the delay status once room frees
    (R24).
  - A cancel between attempts is answered the cancel status and gets no reply of its own; a
    cancel sent while an attempt is in the service lets it finish and answer its own result;
    a cancel sent before its target holds ends it as cancelled when it does; an unsealed
    cancel under a session ends nothing.
  - A cancel sent before its target is forgotten after 5 s on the clock, and the ninth such
    cancel drops the first.
  - Closing the connection with a request held leaves every budget at zero and no timer;
    `close()` returns at once, from the test and from a handler's own call, while the request
    is held between attempts, and `wait()` returns once the hold has ended.
  - A cancel naming a held request's key ends that hold: `core` matches keys alone (D27), and
    whether a key carries the session is RFC 22's.
  - A `Create` answered `ErrDelay` once and re-driven 2 s later on the clock puts the 2 s
    under no stage of `adapter_wire_seconds`: each stage is observed once for the request,
    both attempts' runs summed as RFC 20 §10.1 says, and no sum reaches 2 s.
  - Each call carries the hold D16 gives it, read from when a call that waits out what
    `vfs.Hold` reports is answered: in version 2, the time from the
    attempt's start to the deadline the delay row's `Hold` returned at the request's arrival; in version 1, the time
    left to the request's deadline; and none, answered at once, in a table that holds and has
    no row for the clone wait.
- **Tests:** seam tests in `hold_test.go`, version 2, each request a chain of `PutFH` and
  a related `Create`, the clock advanced by the test. The two failures then success, with
  `Faults.Fail` (catches no re-drive, and a second interim). The logoff between attempts
  (catches a re-drive that skips `Resolve`). The credential's expiry, the session's `Expires`
  set between the first attempt and the re-drive on the clock (catches a re-drive that skips
  the expiry check, which applies the `Create` under an expired credential). The bound and its
  change (catch a deadline cached
  at the hold's start). The reply budget and each attempt's deadline, the second read from when
  the re-drive's held call ends (catch a reply reservation held across the wait, and one
  deadline shared by every attempt). The interim for a call in the service, with `Faults.Hold`
  (catches an interim only on an error). The interim of a held last member after an answered
  first, read on `Client.Balance` (catches a hold's interim handed headers, which
  `testproto` would grant credits for). The ceiling, both ways, on `Client.Balance` (catches
  a call in the service refused, and credits granted in full). The floor, lowered (D13),
  reading both budgets as a third is held (catches a charge of the record's length, and a
  receive reservation released before the hold budget took it). The full hold budget, both
  ways (catches a request held with no memory accounted, a call in the service refused
  for memory, and D17's refusal held again by the `ErrDelay` row's `Hold`). The full reply
  budget (catches R24's refusal held, which re-drives a request the pool cannot take). The four cancels (catch a cancel that answers itself, a running attempt cut
  short, a remembered cancel lost, an unverified cancel honored). The cancel under the second
  session (catches a session check in `core` that the protocol's key did not ask for, against
  D27). The record's expiry and bound (catch a record kept for ever, and an unbounded list).
  The close, `close()` called from the test and from the held request's own re-drive (catches
  a timer that fires on a closed connection, and a `close` that waits for the hold it
  ends). Eight requests held between attempts: no file in the service
  until the clock moves, and no goroutine's stack, listed once the eight
  interims have arrived, is inside the hold table's code (catches a goroutine that waits per
  held request). The held gauges and the refusal counter read after each case (catch a gauge
  not lowered when a hold ends). One child span per attempt under one request span (catches a
  span per attempt with no parent, and none). The stages of the re-driven `Create` (catch the
  wait between attempts counted in a stage, and a re-drive's stages timed from the request's
  arrival). The hold handed to the service in versions 2 and 1,
  through a fault declared in the test that waits for what `vfs.Hold` reports on the call's
  context and then answers `ErrDelay` of `DelayClone`, as RFC 17's clone wait will (V30),
  the reply's time read on the clock (catches a call without `WithHold`, answered at once,
  and one bound for both); the third
  case on a table built in the test, since `testproto`'s delay row maps every cause, through
  the test protocol of T5.1a. A second chain answered while the
  first is in the service (catches the table's mutex held across the call).

### T5.5c Chain members that hold

**Subtask T5.5c estimate: 1.5 man-days.**

- **Track:** A. **Depends on:** T5.5b.
- **Needs E4:** nothing.
- **Covers:** R14, R68, R69.
- **Deliverables:** in `chain.go` and `hold.go`, a member before the last answered an error
  whose row holds: `Pends` asked; pending, the replies so far and its interim sent as one
  chain, the members after it run on its final answer, each admitted as D8 says on the
  goroutine of the attempt that answered it (D15's timer goroutine for a re-drive), and
  chained after it; or `ErrNotLast` in the error's place. A member before the last still in
  the service at the interval pends without asking (R60).
- **Consumers:** T5.11; it completes T5.4's chains.
- **Acceptance criteria:**
  - A chain whose second of three members has the pend flag and is delayed by the service
    sends one record with the first member's reply and the interim, then one with the second
    member's final reply and the third's; the client's balance after the first record holds
    the first member's credits in full.
  - Without the flag the second member is answered the not-last status and the third runs.
  - A member held in the service past the interval pends, flag or not.
- **Tests:** seam tests, with `Msg.Pend`. The pending member (catches the later members
  run before it answered). The balance after the first record (catches the credits of an
  answered member withheld with the pending one's). The answered-at-once member (catches the
  hold row's status sent for a hold that did not happen). The member in the service without
  the flag (catches `Pends` asked for a call that may still apply).

### T5.11 Parked requests

**Subtask T5.11 estimate: 3 man-days.**

- **Track:** A. **Depends on:** T5.5b, T5.5c. T5.5c only so that, when this one lands, every
  case of `testproto`'s stateful half runs through `core` at the seam.
- **Needs E4:** nothing. `Conn.Close`'s body is E4's and calls the pipeline's `close`, which
  this subtask extends to parks.
- **Covers:** R14, R24 (parks), R59, R70, R71, R72, R73, R74, R75, R76, R77, R78 (parks), R97
  (a park's `map_error`).
- **Deliverables:** in `dispatch.go`, `Park`'s body; in `hold.go`, the parked state of a
  pending record: the four refusals, the interim (none for a request already pending), the
  record released, the request's own reply buffer kept where it is of the small class and
  otherwise a small-class one taken with `BufPool.TryGet` before the request's is released
  (D9, RFC 24 §3.3), no deadline armed, `done` encoding into that buffer under `Final`'s header
  (D26), the client's cancel answered `ErrCancelled` (D17), `done`'s error replaced before
  `Map`, which no row maps for `context.Canceled`, `drain` cancelling every park and
  replacing its error, `close`
  cancelling and dropping; a parked request's `map_error` timed from `done`, the wait between
  `Park` and `done` in no stage, per RFC 20 §10.1 as #4440 amends it. `testproto`'s change 7
  of §1.1.
- **Consumers:** T5.1c, with which S3 is reached; E4's `Conn.Close`; the RFC 22 plan's waiting
  locks and change notifications.
- **Acceptance criteria:**
  - A parked request gets its interim at once, the receive budget returns to zero while it
    waits and the reply budget holds one small-class charge; released, it is answered under
    its key, its name in the reply.
  - Left parked while the clock passes 30 s and the hold's bound, it is still parked, and is
    answered when released.
  - A park whose name does not fit the small class is answered the overflow status.
  - A park released 10 s after it parked on the clock observes `map_error` under 10 s, timed
    from `done`.
  - A park before the last member, a ninth park, a park while draining and a park with the
    reply budget full each make no call, send no interim, and are answered their status.
  - Cancelled by its client it is answered the cancel status and no file exists; cancelled
    as its call completes it is answered success and the file exists.
  - A drain started with a request parked calls `cancel`, and nothing more is sent for it; a
    park whose call completes as the drain cancels it is answered success. A close calls
    `cancel` and leaves every budget at zero, and `close()` returns while the park waits.
  - A request held, then parked on its re-drive, has received one interim.
  - With the reply pool filled by parks on other connections, a request whose reply
    reservation's wait ends gets its delay status once one park is released, and, with none
    released, its connection is closed with D9's `reply_wait` error 30 s after its status
    began to wait, with its place under `Flow` released (D9).
  - A park whose request's own reply reservation is of the small class keeps it, and is not
    refused while another request waits on the reply pool.
- **Tests:** seam tests, version 2, each a chain of `PutFH` and a related `Park` over a
  `Faults.Hold`. The budgets while parked (catch a record kept, and a reply reserved at its
  bound). The clock moved past both bounds (catches a park ended by the request deadline or
  by a hold's). The long name (catches a reply encoded outside its reservation). The four
  refusals, with no file in the service (catch a refusal after the interim, and the full
  reply pool's `DelayResources` held by the `ErrDelay` row's `Hold`). The two
  cancels: the first during the park's wait, before its `Create`, the second once its `Create`
  is held in the service, where the cancel ends the call's context, the hold passes the call
  through and the memory service applies it, `done` reporting no error (catches a granted call
  reported cancelled). The drain, its success case drained the same way once the `Create` is
  held, and the close (catch a park that waits for the drain's deadline, a granted call
  unanswered, a reservation kept by a dropped reply, and a `close` that waits for the park it
  ends). The
  single interim (catches a second one). The held gauge unchanged by eight parks (catches a
  park counted as held). The pool filled by parks, the clock moved past 30 s with none
  released (catches a status that waits for a park to end, holding its `Flow` place and, at
  64 of them, the reader). The park refused with the reply budget full answered with no wait
  (catches a refusal that waits on the pool it found full); a small park with a waiter
  queued on the pool (catches a park that gives up a reservation it could keep, and is
  refused for it).

### T5.1c The pipeline on E4's connection (S3)

**Subtask T5.1c estimate: 1.25 man-days.**

- **Track:** A. **Depends on:** T5.11, so that S3 is one subtask: when this one lands, every
  case of `testproto`'s stateful half runs through `core`, and the end-to-end specification
  over a socket.
- **Needs E4:** `Server` started on a listener, accept calling `withDefaults`, `newShared`
  and `newPipeline` with the connection's `link`, the reader calling `serve`, the writer
  behind `out` passing its suite, `Conn.Settings` (a `Negotiate`), `Conn.Established` (a
  `Session`), and `Conn.Close` with D1's close order. Nothing here can land before them.
- **Covers:** R11, R14, R22 (the connection not read), R78 (a close from a handler).
- **Deliverables:** in `conn.go`, `Conn.Send`'s body: the message wrapped by the
  connection's `Security` under `h`, then handed to `out` with its `before`. Loopback tests,
  in `conn_test.go`, of the four behaviors only a socket decides (D2) and of `Conn.Close`
  entered from a handler and from the reader. The end-to-end specification turns green
  earlier, with E4's T4.2a, which removes its entry from `test/adapter/known.yaml`; this
  subtask's other loopback tests stand.
- **Consumers:** E6's `New`, which waits for S3; E4's drain, close and cancellation tests,
  which run on this pipeline; T5.10.
- **Acceptance criteria:**
  - `TestConformanceEchoEndToEnd`, green since E4's T4.2a removed its entry from
    `known.yaml`, still passes: an `Echo` over the full protocol is answered, and the server
    leaks nothing when it stops; `TestAnEchoIsAnswered` answers one over `Bare` on the real
    `Conn`.
  - On a `Bare` connection with the reply budget full and 66 `Echo` sent, 64 are admitted, the
    65th is read and waits at `Admit`, and the 66th is not read until one has completed; all
    66 are answered once room is freed.
  - With a client that sends 16 `Echo` and reads nothing, all 16 requests complete; closing
    that client's connection drops their replies and leaves every budget at zero.
  - A `Notify` sends its message through `Conn.Send`: the client verifies its checksum, and
    receives it ahead of the reply of the request it names, that reply queued while the
    client did not read.
  - `Violate`, which calls `Conn.Close` from its handler, returns, and the connection closes;
    so does a connection whose `Unwrap` says close on the reader (D6). A chain of `PutFH`
    and a related `Park` whose read is held while `Violate`, in a record of its own, closes
    the connection has `cancel` called at once, makes no file and leaves every budget at
    zero.
- **Tests:** loopback tests in `conn_test.go`, each ending with `CheckLeaks`. The
  specification (catches a stage left unwired between E4's reader and writer). The 66
  requests: the 66th is not read until the first completes (catches a reader that reads on
  past a blocked `Admit`). The client that reads nothing (catches a request goroutine that
  writes to the socket itself). The notify, its checksum non-zero and verified (catches a
  `Send` that skips `Wrap`, and a `before` the writer ignores, a chain's record included).
  `Violate`, `Unwrap`'s close and the `Park` that `Violate` closes, each under a backstop
  deadline (catch a `Conn.Close` that waits for the goroutine that called it, so that the
  test never ends, and a park registered on a closed connection, which nothing would ever
  end).

### T5.10 The pipeline benchmark and its gate

**Subtask T5.10 estimate: 1.25 man-days.**

- **Track:** A. **Depends on:** T5.1b, for `Deps.TraceIDs`, and T5.1c.
- **Needs E4:** as T5.1c.
- **Covers:** R87, R92.
- **Deliverables:** in `bench_test.go`, `BenchmarkPipeline`, which calls `b.ReportAllocs()`,
  over loopback against `vfstest.Null`, with a registry, tracing off (`Deps.SampleRatio` 0)
  and a logger at a level that drops every line, in seven cases: an `Echo` over `Bare`, which
  reaches no service; a
  version 1 compound of `PutFH` and `Create` over the full protocol, its `Negotiate`,
  `Session` and `Tree` sent before `b.ResetTimer()`, the service reached through a
  pass-through declared in the test that derives one `context.WithCancel` child per call, as
  a real service does; the same compound with its `Create` answered `vfs.ErrDelay` by
  that pass-through, which version 1 answers at once by a sentinel's row late in `Map`'s
  scan; the same two members as a version 2 chain, `Create` related, since version 2's table
  has no compound row; that table holds, so the interim timer (D14) is armed per call; and
  the `Echo` case under `b.RunParallel` with 64
  requests in flight on one connection; a chain of three `Echo`, idle and with the reply pool
  held to one `Echo` reply's room, so D8's early send is measured; and the `Echo` case across
  `GOMAXPROCS` connections, so the budgets' mutexes contend across connections. Loopback's
  round trip dominates ns/op, so only
  allocations are gated; ns/op
  and the mutex and block profiles are compared with `benchstat` over `-count=10`, in RFC 20
  §6.10's nightly run. `TestPipelineAllocs`,
  which reads `testing.AllocsPerRun` over the first four, each count per record sent, a
  chain's or a compound's members together, its requests pre-encoded with
  `testproto.Append` and each reply read into one reused buffer, so the count is the server's
  alone, and each run waiting for its request's end before it returns: nothing running on its
  pipeline (`ConnPipeline(c).Runs()`, already in `hooks_test.go`) and the reply budget, which
  nothing else holds, back at 0 (`Reply.Reserved()`), the writer having released each reply
  once written, so the last run's tail
  lands inside the count; it runs each of the four with tracing off, again under a real
  provider at `Deps.SampleRatio` 0, so no request is sampled, and again at 0.01 with a
  `Deps.TraceIDs`, safe for concurrent use, that returns only IDs the ratio rule rejects
  (bit 63 of the low eight bytes set), warm-up included, and asserts each count equal to
  tracing off's (R92); it
  also counts the version 1 compound of `PutFH` and `Create`, `Create` its last member,
  whose handler returns the zero-size `&empty{}` on either answer, with every call answered
  one `ErrDelay` of `DelayResources` by the pass-through, its error set before the first
  call so it arms nothing per call, at a level that drops every line, and asserts it equal
  to the same compound answered with success, so both runs run the same members and build
  the same reply; both of `testproto`'s tables map that refusal to `StatusDelay` at once, an
  expected refusal logged at debug (RFC 20 §4.5, §6.10), not the unmapped fault logged at
  error; it skips under the race detector as `testproto`'s gate does, and fails above the
  numbers in `testdata/allocs` or when one could be lowered.
- **Consumers:** every later change to the connection, pipeline or pool code, which runs it and
  reports its allocations and its mutex and block profiles (RFC 20 §6.9).
- **Acceptance criteria:** the gate passes at the checked-in numbers; one allocation added per
  request fails it, in each case; a number checked in above the measurement fails it; at
  ratio 0, and at ratio 0.01 on IDs the ratio rule rejects, each case counts what it counts
  with tracing off; the compound refused one
  `ErrDelay` of `DelayResources` counts what the successful one does.
- **Tests:** the gate is the test. It catches an allocation added to the request path, a
  series resolved per request, a `Start` called or a span opened for an unsampled request,
  a debug line built before `Logger.Enabled` (a trace ID boxed into an `any`), a per-request
  `Logger.With`, and a service error mapped through a path that allocates or a scan that
  does. A request context without `AfterFunc` costs a goroutine per derived child but 4
  allocations fewer, so the gate only asks that its numbers be lowered: T5.6's goroutine
  count catches it.
  `Null` is a load, not a double.
- **Rules:** rule 4: this is the pipeline's gate; it lands last so the numbers cover holds and
  parks.

## 7. Order of work

```mermaid
flowchart TD
  S2(["S2 testproto and the import test in CI"]):::sync --> T5_7["T5.7 error tables, landed"]
  S2 --> T5_2a["T5.2a NewOpTable, landed"]
  T5_2a --> T5_9["T5.9 series, landed in part"]
  E4N(["E4 NewServer, #4536"]):::sync --> T5_9
  T5_9 --> T5_6["T5.6 middleware chain, landed in part"]
  S2 --> T5_5d["T5.5d WithHold, landed"]
  S2 --> T5_3["T5.3 cap and reply reservation, landed"]
  E3(["E3 bodies of pkg/resources"]):::sync --> T5_3
  E3 --> T5_5a["T5.5a Recharge, landed"]
  T5_2a --> T5_1a["T5.1a the pipeline, at its seam, landed but core.Row"]
  T5_9 --> T5_1a
  T5_6 --> T5_1a
  T5_3 --> T5_1a
  T5_1a --> T5_1b["T5.1b span, logs and counts, landed in part"]
  T5_1a --> T5_2b["T5.2b row checks, landed"]
  T5_1b --> T5_4["T5.4 compound runner, landed in part"]
  T5_2b --> T5_4
  T5_4 --> C1(["after T5.4: testproto reaches the service at the seam"]):::sync
  T5_4 --> T5_8["T5.8 request context"]
  T5_5a --> T5_5b["T5.5b held requests"]
  T5_5d --> T5_5b
  T5_8 --> T5_5b
  T5_5b --> T5_5c["T5.5c chain members that hold"]
  T5_5b --> T5_11["T5.11 parked requests"]
  T5_5c --> T5_11
  T5_11 --> C2(["after T5.11: every stateful case runs through core at the seam"]):::sync
  E4(["E4 Server, accept, reader, writer"]):::sync --> T5_1c["T5.1c the pipeline on E4's connection"]
  T5_11 --> T5_1c
  T5_1c --> C3(["S3: core serves testproto end to end"]):::sync
  T5_1c --> T5_10["T5.10 benchmark and gate"]
  T5_1b --> T5_10
  classDef sync stroke:#2c5aa0,stroke-width:3px,stroke-dasharray:4 2
```

Fifteen subtasks need no socket, 24 man-days at their estimates; six have landed whole
(T5.7, T5.2a, T5.3, T5.5a, T5.5d, T5.2b), each priced 0, and five in part (T5.9, T5.6, T5.1a,
T5.1b, T5.4), §6 saying what each left. One landed in part keeps its estimate until it lands
whole, but T5.9, priced at what is left of it (§9):

| When | Subtasks | Man-days |
| --- | --- | --- |
| at S2, now; T5.9's resolution at `NewServer` once E4's `NewServer` has landed (#4536) | T5.9's case of two registries and its resolution at `NewServer`, then T5.6's frame key and hinge (T5.7 and T5.2a have landed, #4194, #4229, #4266 and #4426, T5.5d too, #4441, and T5.9 and T5.6 in part, #4444, #4456) | 2.75 |
| now, E3's two pull requests having merged (#4177, #4178) | T5.1a's `core.Row`; T5.1b's stage clock and trace IDs; T5.4, T5.8, T5.5b, T5.5c, T5.11 (T5.3, T5.5a and T5.2b have landed, #4443, #4521, and T5.1a, T5.1b and T5.4 in part, #4487, #4521, #4522, #4566, #4722) | 21.25 |
| once E4's `Server`, accept, reader and writer have landed, its writer passing the suite of `out`, with `Conn.Settings`, `Conn.Established` and `Conn.Close` | T5.1c, T5.10 | 2.5 |

**The critical path** is T5.9, T5.6, T5.1a, T5.1b, T5.4, T5.8, T5.5b, T5.5c, T5.11, T5.1c
and T5.10: all 26.5 man-days, serial, with S3 reached at T5.1c after 25.25. Every subtask
with work left is on it; the six landed whole are priced 0. T5.9's resolution at `NewServer`
waits for E4's `NewServer` (#4536), and T5.1c and T5.10 for the rest of E4, 2.5
man-days after it lands. The least certain subtasks, T5.4, T5.5b and T5.1a, are on the path.
Track C taking T5.9 and T5.6 shortens it only while track A has something else to build;
T5.2a went first because `testproto`'s holding table builds on it.

## 8. Suggested pull requests

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T5.2a | 0 | none | D17's `DelayResources` check and `testproto`'s typed row; delivered by #4194, #4229, #4266 and #4426, with the whole of T5.7 |
| 2 | T5.9 | 1 | PR 1, E4's `NewServer` (#4536) | the case of two registries and the resolution at `NewServer` (#4440); the registry's calls and `core`'s series under D18's two labels delivered by #4444 |
| 3 | T5.6 | 1.75 | PR 2 | the chain; delivered by #4456 but the panic line's frame key (#4583) and the hinge that only marks (#4440) |
| 4 | T5.3, T5.5a | 0 | E3 | what reserves: the cap, the reply reservation, the status's bounded wait, `TryGet` and the ceiling, `Recharge`; delivered by #4443, but for `BufPool.Charge`, now T5.4's |
| 5 | T5.5d | 0 | none | `WithHold` and its reader, which RFC 17's clone wait builds on; delivered by #4441 |
| 6 | T5.1a, T5.1b, T5.2b | 4.5 | PR 3, PR 4 | the suite of `out` first, then one request at the seam with its observability and its row checks: D6's paths; delivered by #4487 and #4521 but `core.Row` and T5.1b's stage clock and trace IDs |
| 7a | T5.4, the compound | 3.25 | PR 6 | the walk, `judge` and the compound runner: D10's cap, D11's quarter, R98's clamp and its four criteria, the compound of `PutFH`, `Echo` and `Create` past `NotFailure` with `Map`'s third result, `NewErrorTable`'s refusals and the joined error, per #4583, the compound's stage sums (R97's first case), every row's largest reply, and `FuzzRecordWalk` over compound members; delivered by #4522 but for R98's clamp, `NotFailure` with `Map`'s third result, `NewErrorTable`'s refusals and the joined error, in #4723, and the compound's stage sums, left |
| 7b | T5.4, the chain | 3.5 | PR 7a | the chain: D8's kept place and splits with their count, the record as `Frame` states it, `Join`, R40 to R45 and R94 to R96, D9's one 30 s, the chain of `PutFH`, `Echo` and related `Create` past `NotFailure`, R97's chain cases, and `FuzzRecordWalk` over a chain's `Next` steps; delivered by #4566 and #4722 but for the chain past `NotFailure`, in #4723, and D9's one 30 s and R97's chain cases, left |
| 8 | T5.8, T5.5b, T5.5c | 7 | PR 4, PR 5, PR 7b | the request's context and the holds built on it |
| 9 | T5.11 | 3 | PR 8 | parks, on the pending table |
| 10 | T5.1c | 1.25 | PR 9, E4 | the pipeline on E4's `Conn`: what only a socket decides, S3 |
| 11 | T5.10 | 1.25 | PR 10 | the gate, measured on the finished path |

A suggestion only: one pull request per subtask works as well.

## 9. Open points

- **The architect's answers** (#4184, 13 Nov) are folded into §4 as he gave them: D1's split
  with its two conditions, D2, D5, D6's `Stages.Errors` with `Unwrap`'s close, D7, D9, D10,
  D11's deferral of the session reply budget, D12, D16, D17 and D18's field. Epic 5 goes
  ahead before epic 4's breakdown, D1 being its input and not renegotiated there.
- **Added after the architect's answers, waiting for his confirmation:** in D1, the `link` in
  place of the address and context read from `Conn`, the queue's bound, and `Conn.Settings`
  and `Conn.Established` needed only from T5.1c (§1.1's changes 10 and 11), all for the seam
  tests D2 allows; D6's chain rule; D8's kept place, given back for one more try before a
  member waits, and its chain
  sending the replies it holds before a member whose reply buffer does not fit at once, or
  whose charge would take theirs past a quarter of the reply pool's ceiling, or whose
  reservation's bytes with the replies it holds would pass the record cap (#4478), each split
  counted, and `BufPool.TryGet` for the try; D9's status-only reply waiting at most 30 s,
  then closing its connection, and `Park` reserving before it releases; D11's refusal of a
  compound whose charge passes a quarter of the reply pool's ceiling, with its own error, and
  `BufPool.Ceiling`, which reads it; D18's once per server and table, at `NewServer` for the
  tables its protocols' `Tables()` list, as #4440 amends RFC 20, into
  a map every request indexes with no lock, in place of the `sync.Once` per table the
  architect asked for, since two servers can share a table and the series are registered
  once in the node's one registry, and
  `Stages.Protocol`, the architect's own fix for what comes before `Route`, with an NFS connection's stages
  naming `nfs3` and a request's in-flight count moving to its table's label at `Route`. Also
  his to say before T5.2a lands: `ErrCancelled` follows RFC 20's spelling and `testproto`'s
  `StatusCancelled`, while Go's is `context.Canceled`.
- **Rules this revision settles, written into the RFCs in this pull request**, which the
  decisions point at: RFC 20 §4.3 (no compound's reply, and no chain's held replies, past a quarter
  of the reply pool, D11);
  §4.7 (`Stages.Protocol`, `OpTable.Protocol` and `ErrReplyTooBig`, and the chain paragraph:
  one place under flow control at a time, which #4583 now has kept until the next
  member is admitted and given back before it waits, the replies sent before a
  member that does not fit or would pass the quarter, and the split at `Decode` or `Unwrap`;
  D6, D8, D11, D18);
  `Park`'s comment (keeping a small reply reservation); §6.4 (the status's 30 s); §6.9 and
  §10.1 (the labels before and from `Route`, with the `ponytail:` for NFS,
  `adapter_chain_splits_total` and the `reply_wait` close; D8, D9, D18). RFC 24 §2.5
  (`BufPool.TryGet`, `BufPool.Ceiling`), §2.6 and R4 (no reply wait while the request holds a
  reply reservation, but for §2.6's exemptions, and the status's 30 s), §3.3 (every reply
  from the reply pool, the status's
  wait, `Park` keeping a small reservation), §3.5's small-request row and §4.2 (D8, D9,
  D11). RFC 20 §4.1's admit row, which a protocol's `Flow` may refuse (D6); `NewOpTable`'s
  demand for an `ErrReplyTooBig` row in a table with a compound row (§4.7, §4.3; D11), with
  RFC 21 §11.5's rows for it; how a refusal at unwrap is signed and sealed, the two facts
  `Unwrap`'s header carries, and that the refusal of a header that failed decode is not
  passed to `Wrap`, alone or in a chain, but an encrypted SMB record's inner headers are
  checked at unwrap, `Decode` leaving a malformed one to `Unwrap`'s `ErrDecode`, stated once
  in §5.5, which §4.1, §4.7 and RFC 22 §4.1 point at (D6); a chain ending at a refused
  member whose `next` is a bad step (§4.7; D6, R93); and
  `NewOpTable`'s refusal of a holding table with a row for `ErrCancelled`, or for
  `&vfs.Delay{Cause: vfs.DelayResources}` whatever its `Ops` or `Versions`, with a `Hold`
  (§4.7, §6.3; D17).
- **Rules #4478 wrote into the RFCs, which this document follows:** RFC 20 §4.7's record cap
  for a chain, its `record` count in §10.1, a compound row refused as a chain member, a replay
  hit inside a chain, a member answered with a status alone, `HeaderCodec.Args` and
  `ReplyLen`, `Framer.Frame` and `MaxRecord`, `OpTable.EncodeResult` and `Invocation.EncodeHead`;
  RFC 24 §2.5's `BufPool.Charge` and `Join` (D8, D11). One reply past the record cap: its
  class does not keep a single operation's under it, since the large class is 8 MiB and NFS's
  cap 1 MiB and 4 KiB; only each protocol's per-operation bound does (RFC 20 §4.2, RFC 21
  §2.3), which `core` does not
  check. A single-reply compound's reply can
  pass it on a large node, NFS's cap being 1 MiB and 4 KiB (RFC 21 §2.3), not the record
  mark's 31-bit limit, and NFSv4.0 having no `ca_maxresponsesize`, so each `READ`'s count is
  clamped by its row's `Bound` hook to the room the runner hands it, and the compound is
  refused `ErrReplyTooBig` where a `READ` would be left less than one byte (D11, R98), as RFC
  20 §4.3, amended by #4583, says.
- **Rules the earlier revisions settled, also written into the RFCs in this pull request**,
  rather than with their subtasks' code: RFC 20 §4.7's `Stages.Errors`, `Route` returning
  its table with its error, `Decode` and `Unwrap` returning a header with the error they can
  answer and none to close, the pipeline sketch and the chain's split in full, with §4.1's
  refusal table and the stages' own table, and §5.5's wrapped refusal and `Unwrap`'s close
  (D6); `ErrDecode`, which `NewErrorTable` demands a row for (§4.7, §4.1; D7);
  `Op.MaxMembers`, which `NewOpTable` demands on a compound row (§4.7, §4.3; D10); a held
  request keeping its record until its final answer and a park releasing it (§4.6 and
  `Park`'s comment; D12); `ErrCancelled`, which `NewOpTable` demands a row for in a table
  that holds, and the hold floor's refusal as `ErrDelay` of `DelayResources` that a typed
  row answers without a hold (§4.7, §4.6, §6.3; D17); and `Buf.Recharge` (RFC 24 §4.3,
  RFC 20 §6.8; T5.5a); a held request counting its receive charge toward the floor's bytes
  (RFC 24 §4.3, RFC 20 §4.6; D13); and the bound on a refused header's status wait, which keeps
  its record's receive charge (RFC 24 §3.3 and §6.1, RFC 20 §6.4 and §6.9; D9). Each subtask
  brings its code and golden line, and rule 9's order
  holds: each amendment precedes its symbol. RFC 17 §5.9's line for `vfs.Hold` (D16) stays
  with T5.5d: RFC 17's surface is its own plan's to review, and that plan's piece 13 (#4239)
  builds the service's side of the same wait. D27's cancel key, and the queue
  behind `out` counting every message (D1), need none: the first is the protocol's key by
  §4.7, the second RFC 20 §6.1 and §6.2 already say.
- **Findings for other documents, not edited here.** The RFC 17 plan's
  piece 11 listed V30 among what it must pass, though it merged (#4157) without the held wait
  V30 tests: #4239 on `develop` gave V30 and V29's clone case to its piece 13 (D16). RFC 20 §6.10's table runs the pipeline
  micro-benchmark nightly, while its §7 puts the allocation gate in `unit/adapter-allocs`,
  which runs on every change: a finding for an RFC 20 pull request; T5.10 follows §7. Parks'
  small reply reservations are bounded per connection by `MaxPending`, but for the calls that
  went pending past it in the service (RFC 24 §3.3, as #4744 amends it), and across
  connections only by the reply pool, which many connections' parks can fill: input to the
  ledger's row for a per-key cap on parks' reply reservations, and to its row for RFC 24's
  turns, whose share per client (RFC 24 §4.1, its R7) bounds them; until then D9's 30 s close
  is the ceiling a status meets.
- **Changes from the epic's first description in who owns what.** `Conn.Close`'s body, which
  that description listed under T5.11, is E4's (§1.2): this epic keeps the pipeline's
  `close`, which T5.1a builds. `Conn.Send`'s body, which it left to E4's writer, is T5.1c's:
  it wraps and calls `out`, and the order against a queued reply stays the writer's. The
  connection, close and byte series are E4's, and so are D1's calls into the pipeline.
- **Against the epic's first description.** That description had eleven subtasks at 26.5
  man-days. The eleven ids stand for the same work. T5.2 is split by order: T5.2a, which
  #4194, #4229, #4266 and #4426 delivered, builds the table before the pipeline, and T5.2b
  checks rows in it. T5.1 is split by concern: the pipeline at its seam, its observability,
  and what a socket decides (T5.1c); the end-to-end specification turns green with E4's
  T4.2a. T5.5 is
  split in four: it would pass the 5 man-day ceiling whole, T5.5a needs E3 and no
  connection, and T5.5d needs neither. T5.4 is whole: its earlier split by what needs a
  connection went with D2. The total is 30.5 man-days: 26.5, plus about 1 for the amendments
  of D6, D7, D10, D12, D17 and D18 with their golden files and eleven changes to `testproto`
  (thirteen now, §1.1),
  plus 0.5 for the suite of `out` and its recorder (D2), plus about 2 for what the reviews
  and the architect's answers added (R93's walk and `FuzzRecordWalk`, `Unwrap`'s close and the
  chain member it refuses, the close that never blocks and its test, the reply reservation's
  ceiling and its error, the series map, T5.10's compound and refused cases), plus about 1.5
  for the pipeline past the 4 man-days this document's first revision gave T5.1 (1 for
  `Send`, D6's paths and the request's observability, which its second revision found too
  much for 4, and 0.5 for T5.1c's loopback tests of what a socket decides), less about 1 for
  what is dropped: the totality helper (D5), the session reply budget (D11) and the three
  connection series. Against the second revision, at 17 subtasks and 30 man-days: D2 tests
  each part once (about 2.25 less), the suite of `out` adds 0.5, the third review and the
  answers about 2, and the admission test on a socket 0.25. `ReplayCache`'s own copy, listed
  under T5.7, was E2's and E3's and is done. The fifth review adds 0.75, to 31.25: T5.3's
  status wait and its try, T5.4's quarter for chains and the split counts, and T5.9's
  stages label, 0.25 each. Writing the rules of D6, D7, D10, D12 and D17 and `Recharge` into
  the RFCs in this pull request, as D18's already was, takes 0.25 off, to 31: from T5.1a,
  whose D6 touched four sections of RFC 20; each of the others is a sentence or a line,
  under the quarter day this document counts in. The ninth review moves 0.25 from T5.5b to
  T5.2a, with the `DelayResources` check, `testproto`'s row for it and `TestErrorRows`'
  rewrite, which the seventh moved there: the total stays 31. #4229 and #4266 then landed what
  was left of T5.7, `ErrDecode` and its check, and `ErrCancelled`'s part of T5.2a, so T5.7 is 0
  and the total 29. #4426 then landed the rest of T5.2a, and #4443 all of T5.3 and T5.5a but
  `BufPool.Charge`, which moved to T5.4, so the three are 0; T5.4 gains 0.75 for #4478's chain
  rules, a compound row as a chain member and a replay hit inside a chain (R94, R95), and
  `Charge`: past the plan's ideal 5 man-days, so its chain half goes in a pull request of its
  own. The total is 26.75. The next review adds 1.25, to 28: no subtask timed the stages of
  `adapter_wire_seconds` but the call's hinge, so T5.1b gains the stage clock (0.5), T5.4
  each member's stages and T5.5b each attempt's (0.25 each); and #4478's status-alone member
  of a chain, which the earlier revision left out, is T5.4's (0.25), which puts T5.4 at 5.75.
  The review after adds 0.5, to 28.5, both T5.4's: R98's refusal of a compound whose reply
  passes the record cap, and the chain's kept place with its second try, as #4583
  amends RFC 20 (0.25 each). §8 ships T5.4 in two pull requests, the compound (#4522) and the
  chain (#4566). #4583's next rules add 0.5, to 29: `ErrorRow.NotFailure` and `Map`'s third
  result, read by the runner (T5.4), and the panic line once a minute per protocol and
  operation (T5.6), 0.25 each. Simone's third review adds 0.5, to 29.5: `core.Row` beside
  `Bind`, which epic 6 builds its rows on (T5.1a), and every row's reply checked within its
  reservation (T5.4), 0.25 each; R95's second `Lookup` was #4478's rule, already counted.
  #4444 had landed T5.9 but the case of two registries Simone's review asks for, so T5.9 is
  0.25 and the total 27.25. #4583 then replaced R98's refusal with `READ`s clamped by their
  row's `Bound` hook to the room the runner hands each member, so `core` reads no count: a
  changed signature, one more `Bound` call per member and one counter, `testproto`'s `Read`
  row (change 13) and its tests. That, R99's two further refusals, D9's one 30 s over the
  status wait, the panic key's frame, and #4440's summed stage runs and trace IDs are priced
  inside the 27.25 the reviews checked. #4441, #4456, #4487 and #4521 then landed T5.5d and
  T5.2b whole and T5.6, T5.1a and T5.1b in part (§6's **Landed:** lines), and #4522, #4566
  and #4722 T5.4 in part. Simone's next review prices T5.5d and T5.2b at 0, as the other
  landed subtasks are (1.5 less), and raises T5.9 to 1 for #4440's resolution at `NewServer`,
  which its 0.25 did not cover (0.75 more): the total is 26.5, which the program plan carries.
  A subtask landed in part keeps its estimate until it lands whole (§7), T5.1a its 2.75 though
  only `core.Row`, the 0.25 above, is left; T5.9 alone is priced at what is left of it.
- **Edits to the program's implementation plan and to the epic 1 and epic 2 documents**,
  made in this document's pull request:
  - the ledger's row for each protocol's error-table rows and totality test now names the
    helper it calls, and the coverage rows for RFC 20 §4.5 and §7.3 send the helper there
    (D5);
  - the row for NFSv4.1's slots now names the session's reply budget and the bound by a
    quarter of the slots on calls waiting under `vfs.WithHold`, and the coverage row for
    RFC 20 §4.3 says what of the reply budget this epic builds (D11, D16);
  - the row "`dittofs_client_connections_active{protocol}`" leaves the ledger, since what an
    epic of the plan builds is not a row (`CLAUDE.md`, Deferral ledgers): the plan's epic 4
    section counts `adapter_connections`, which brings it back, with
    `adapter_connection_closes_total` and `adapter_bytes_total`, and the coverage row for
    RFC 20 §10 names them;
  - a new row gives the RFC 21 and RFC 22 plans `adapter_translation_refused_total`,
    `adapter_record_decode_failures_total` and `adapter_record_replays_total`;
  - a new row points the test of `vfs.WithHold` at its reader to RFC 17's V30 and V29's clone
    case, owned by the RFC 17 plan's piece 13, the held wait behind a clone (#4239), since
    piece 11 merged (#4157) without it (D16);
  - the coverage row for RFC 20 §4.7 gives E4 `Conn.Close`'s body;
  - the rows for `vfs.Grace{Until}` and `vfs.Shares.MoveTarget` name RFC 17's plan as their
    owner, as the epic 1 document's notes do, with no piece of it building either yet. The
    first's trigger is the RFC 22 plan's first row that bounds a hold by a grace's end:
    `core` hands the error to `ErrorRow.Hold` and reads no field of it, so T5.5b does not
    wait for the type. The second's is E4's T4.5b, which calls it (D23) and, as #4744
    amends epic 4's document, builds it; that row stays until T4.5b lands;
  - the row "`metrics.Registry` an alias of `pkg/metrics`' `Metrics`" says what T5.9 adds to
    it and what is still RFC 25's (D19);
  - the program's own descriptions of epic 5 and epic 4 agree with those rows: epic 5's
    loses the totality check, the session reply budget and `Conn.Close`'s body and names its
    split subtasks; epic 4's gains the connection, close and byte series, `Conn.Close`'s
    body, D1's calls with the `link`, and a writer that passes the suite of `out`;
  - epic 5's estimate line and its row in the program's §2 carry this document's figure,
    17 subtasks and 26.5 man-days, and the program's total follows, 91 (both edited in
    this pull request); Marco, the architect, accepted the
    earlier figure against 26.5, quoting 29; 30.5 was the fourth revision's, 31.25 the fifth
    review's, 31 the ninth review's, 29 the tenth's, 26.75 the next, with three subtasks
    landed, 28 the next, with the stage clock, 29 and 29.5 the next, 27.25 the next, with
    T5.9 landed but one test, and 26.5 is this one's, with T5.5d and T5.2b at 0 and T5.9 at
    1 for the resolution at `NewServer`; epic 4's breakdown prices what it gained, and the
    program's estimate line says it leaves that out;
  - `Conn.Settings`'s body is E4's and `Conn.Send`'s is T5.1c's, in the program's epic 4
    section and its coverage row for RFC 20 §4.7; its risk 9 follows D2; RFC 24 §10's two
    gauges leave the ledger's row for epic 7's section, since what an epic of the plan builds
    is not a row;
  - the program's blockers and tracks say that the pipeline's tests run at its seam, and
    only those that need a socket on E4's `Conn` (D2); its sketch of a connection calls
    `serve`;
  - the epic 2 document's citations of T5.1, T5.2 and T5.5 name the part each means, and
    each names the subtask whose test uses what it cites.
- **What the first description names that the branch does not have.** `vfs.WithHold`: T5.5d
  adds it. The service's wait behind a clone that reads it: not on the branch, so T5.5b
  asserts on what reaches the service (D16). `vfs.Grace{Until}`: not on the branch, and not
  needed here. `vfs.Shares.MoveTarget`: not on the branch; E4's T4.5b builds it, as #4744
  amends epic 4's document, and calls it (D23). `Buf.Recharge`: T5.5a adds it. The bodies
  of `pkg/resources`: E3's
  first pull request (#4177, the budgets) has merged and its second (#4178, `BufPool`) has
  merged too; T5.3 and everything after it need both. `vfstest.Null`, `memory.New`,
  `vfstest.Faults` and `adaptertest.CheckLeaks` are on the branch as named. #4194, #4229, #4266
  and #4426 delivered T5.7 whole and T5.2a.
- **Not taken from the third review, with the reason.** Checking D22's switched-off names
  against the tables when settings load: `settings.Adapter`'s check already refuses an empty
  or repeated name, and a name no table has is the protocol's to refuse in its shape's
  `Validate`, which knows its operations; `core` first sees a table at `Route`, after the
  settings loaded. A counter of dropped replies: RFC 20 §10.1 names no such series, and a
  dropped reply already ends its request span as dropped (R88, T5.8); a series would need an
  amendment of §10.1 first.
- **Not confirmed.** What `memory.New` answers a call whose context has ended: T5.8 asserts
  that the reply comes and when, not its status.
- **Least certain:** T5.5b, for the number of paths through the pending table (interim racing
  the answer, cancel racing a re-drive, close racing both); T5.4, the largest subtask, for a
  chain's stop at a `NoReply` member, the least exercised path of the surface, and for what
  `FuzzRecordWalk` finds; T5.1a, whose seam harness (the recorder over a `net.Pipe`, the
  stream of admissions) every later subtask reuses; T5.10's figure, unknown until the path
  exists. T5.4, T5.5b and T5.1a are on the critical path (§7).
