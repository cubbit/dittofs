# Audit: internal/adapter/smb

Base: `develop` at `49050f296` · 2026-12-17 · Lenses: simplify, structure, tests, bugs, security, slop, docs, practices · Cap: 15 per lens
Decisions checked against: the palace, the RFCs, `.planning/` and the code's markers

## 1. Summary

| Lens | High | Med | Low | Questions | Refuted | Known | Unverified |
| --- | --- | --- | --- | --- | --- | --- | --- |
| simplify | 0 | 0 | 7 | 1 | 3 | 0 | 0 |
| structure | 0 | 0 | 6 | 0 | 3 | 0 | 0 |
| tests | 0 | 1 | 7 | 0 | 1 | 0 | 0 |
| bugs | 0 | 0 | 2 | 0 | 0 | 0 | 0 |
| security | 0 | 0 | 1 | 0 | 0 | 0 | 0 |
| slop | 0 | 0 | 4 | 1 | 0 | 0 | 0 |
| docs | 0 | 5 | 5 | 0 | 2 | 1 | 0 |
| practices | 0 | 0 | 7 | 1 | 0 | 1 | 0 |

59 findings, two of them already known (#5259). Nothing is high. 45 survived the verifier, 36
once the ones several lenses found are merged, in 8 epics of about 11.5 man-days. docs-7 was
refuted in review.

The worst is documentation: five passages of `docs/internals/smb-protocol.md` describe the deleted
v1 adapter (its handlers, credit windows and config keys) as the code that runs today. Next come
tests that cannot fail: two refusal rows that would still pass, through another check, with the
maximum check they test removed, and a freshness test whose seed fails for the wrong reason. The
codec generator has two checks that fail open on tag layouts no type uses yet, and `FuzzRecord`, the
fuzz target of the first parser a client reaches, never runs past its seeds. The rest is small:
names, duplicated helpers and comments that drifted.

Healthy: framing, the header and chain walk, the reply size cap and admission held up under the
security read; the module records 16 `decision:` and 3 `ponytail:` markers; both fuzz targets
check against an oracle of their own. Every lens ran.

## 2. Scope

| Package | Non-test lines | Holds |
| --- | --- | --- |
| `internal/adapter/smb` | 48 | `New` and the command table, empty until the first command's row |
| `internal/adapter/smb/protocol` | 288 | the header, chain, credit and error stages core calls |
| `internal/adapter/smb/wire` | 841 | framing, the SMB2 header, the reply header, the ERROR body, and the generated codecs' runtime |
| `internal/adapter/smb/wire/gen` | 1,192 (and 53 in `testdata/stale`) | the codec generator |

- 2,422 lines of non-test Go and 4,285 lines of tests in 11 test files. The generated codec
  (`codec_gen_test.go`) is a test file: no production struct is generated yet.
- Largest files: `wire/gen/gen.go` 681, `wire/codec.go` 491, `wire/gen/emit.go` 439,
  `wire/header.go` 235, `protocol/stages.go` 224.
- Fuzz targets: `FuzzRecord` (`wire/fuzz_test.go`) and `FuzzCodec` (`wire/codec_fuzz_test.go`).
  No build tags.
- Owners over six months: Marco Moschettini, most commits; Lucian; a few commits by others.
- Open issues that name the module: #5259, #5288 and #5289 (the generator), #7235
  (numbers in code, adapters first), #5040, #2995. The older SMB issues (#3038, #3039, #3081,
  #3430, #3431, #6983) are about the v1 adapter this module replaced.
- The module is a wireframe: no command has a row, so every command is answered
  STATUS_NOT_SUPPORTED, and SMB ships after v1.0. Findings about behaviour only a future command
  needs were out of scope.
- The finders read the module's files, and outside it for context: core's pipeline, chain,
  server and metrics; `nfs/wire` and `nfs.go` for comparison; `pkg/resources/buf.go`;
  `test/suites.yaml` and `test/fuzz-weekly/tests.txt`; RFC 20, RFC 22 and the RFC 22 plan;
  `docs/internals/smb-protocol.md`, `architecture.md`, `acl-design.md`, `testing.md` and
  `testing-flaky.md`. Every package of the module was opened. `pkg/adapter/smb` (19 lines) and
  `test/fsfuzz/fixture/smb` are outside the module and were not audited.
- `dt flaky scan` was not run, since the audit ran on a machine without Go; the tests lens read
  for the flaky shapes instead.

## 3. Verified findings

### bugs

- **bugs-1** (low) `internal/adapter/smb/wire/gen/gen.go:577`: the arm check undercounts a
  `[]uint16`. `structMax` counts a `[]uint16` field's `max` as bytes, though it is a count of
  2-byte entries, while `bounds()` and the emitted `MaxWire` count `2*max`; it also leaves out a
  nested union's `align-1` and the fill byte. `structMax` alone feeds the check that refuses an
  arm larger than its union's default (gen.go:456), so the check passes arms the encoder then
  refuses with `errMax`: a request decodes, and its reply goes out as the fault status. Why: a
  decoded value must encode back within its maxima (the `decision:` at wire/codec.go:122, RFC 20
  §5.1); the generator should fail the build instead. Fix: delete `structMax` and `fieldMax` and
  run the arm check on `bounds()`'s memoised `str`, once `check` has passed; add a gen test row
  with a `[]uint16` arm whose doubled max passes the default's. Also: simplify-1, structure-2.
  Verified: confirmed; no type trips it today (every default has `max=1024`), and #5259 point 5
  records the align and fill drift but not the doubling.
- **bugs-2** (low) `internal/adapter/smb/wire/gen/gen.go:526`: a linked chain may be generated
  without `align=8`. `checkChain` asks for an 8-byte align on counted chains only. A linked chain
  (`chain=L`) placed after a field of odd length starts off the 8-byte grid, `Encoder.Link` pads
  each member relative to `Origin` (codec.go:478), and the step it writes is not a multiple of 8,
  which `Decoder.Link` refuses (codec.go:268), as would a client (MS-SMB2 2.2.13.2). Why: the
  generated codec fails its own round trip. Fix: extend the align check in `checkChain` to linked
  chains and say so in main.go's tag list. Verified: confirmed; no type has this shape
  (`CreateRequest.Contexts` sets `align=8`), and #5259 point 3 is about a different count.

### security

- **security-1** (low) `internal/adapter/smb/wire`: an unbounded-length class finding. Its path,
  evidence and fix go to a maintainer privately, as `REVIEW.md` §2 says. Verified: confirmed.

### tests

- **tests-1** (med) `internal/adapter/smb/wire/codec_test.go:431`: two "past their maximum" rows
  cannot fail. "negotiate contexts past their maximum" (count 17) and "dialects past their
  maximum" (65 dialects) are refused by the maximum check today (`Chain` and `Next` check it
  first, codec.go:296 and :162), but both also claim more data than the 162-byte body holds, so
  with that check removed `errOffset` (the contexts) and `errBody` (the dialects) refuse them
  instead, and the loop only checks `err == nil`. Why: remove the decode-side maximum checks,
  the bound on what a peer can make the server allocate, and both rows stay green (`CLAUDE.md`,
  "A test must be able to fail").
  Fix: give each input the bytes its claim needs, export the sentinels through
  `export_test.go`, and assert `errors.Is(err, wire.ErrMax)` per row. Verified: confirmed against
  the golden bytes: 17 × 8 = 136 is more than the 114 bytes left, and 130 more than 126.
- **tests-2** (low) `internal/adapter/smb/wire/fuzz_test.go:102`: `FuzzRecord` checks the
  header half one way only. Any nil header with an error passes, and any answerable-but-malformed
  result skips the gate checks, so a `DecodeHeader` that refuses a valid header never fails the
  target; its flag oracle is the package's own `replyFlags`. Why: refusing a valid chain closes
  the connection for every client. Fix: compute the verdict from the target's own reading of the
  bytes and fail on any difference; use the literal bit list instead of `replyFlags`. Verified:
  downgraded to low; unit cases over six golden headers still pin valid acceptance.
- **tests-4** (low) `internal/adapter/smb/wire/wire_test.go:481`:
  `TestAFloodedRecordWritesNoPastCapFrame` repeats a smaller test at about 19 MB per run. Its
  one assertion takes the same branch (frame.go:50) as `TestAppendFramePastTheCapIsRefused`, and
  the real guard against reply amplification is core's record cap, which core's tests cover.
  Fix: delete it, or pin the case at the adapter level in `smb_test.go`. Verified: confirmed.
- **tests-5** (low) `internal/adapter/smb/wire/wire_test.go:389`: the async middle-member block
  reads back what it wrote, through the same offsets, and its "never written into the signed
  request" check runs before the only call that writes. Fix: delete the block and move the
  comparison after `AppendReply`, on a buffer sharing the request's backing array. Verified:
  confirmed.
- **tests-7** (low) `internal/adapter/smb/protocol/stages_test.go:457`:
  `TestTheRecordCapIsAMessagesCap` compares `wire.MaxRecord` with its own literal
  (`docs/internals/testing.md`, "Writing tests"). Fix: delete it, and add an end-to-end row in
  `smb_test.go` that sends a request of exactly the cap and expects STATUS_NOT_SUPPORTED.
  Also: practices-8. Verified: confirmed.
- **tests-8** (low) `internal/adapter/smb/smb_test.go:378`: the success-path tests build a server
  production never builds. `TestAnEchoRowIsServed` and `TestAFailedRowIsAnsweredTheErrorBodyAlone`
  copy `New`'s wiring by hand, without its `ErrNotSupported` and `ErrCancel` rows or its port, so
  a change to `New` leaves them green. Fix: move `New`'s body into an unexported
  `build(d, s, rows ...core.RowDef)` that `New` and the tests share. Verified: confirmed.
- **tests-9** (low) `internal/adapter/smb/wire/gen/emit.go:117`: `since=` on a fixed or byte
  field is generated but never decoded. The only `since=` in a test type is on a counted chain;
  no golden, round trip or `FuzzCodec` target decodes fields that shift with the dialect. Fix: a
  test struct with a `since=0x300` field before a located one, goldens at 0x210 and 0x311, and a
  `FuzzCodec` reader for it. Verified: confirmed.

### slop

- **slop-1** (low) `internal/adapter/smb/wire/gen/testdata/stale/types.go:1`: the freshness
  check's seed fails for the wrong reason. `Pair` has no `smb2:` tag, so `generate` refuses it
  (gen.go:201) and `stale()` counts the error as a difference; `TestFreshnessCheckFindsAHandEdit`
  never reaches the byte comparison. Fix: tag `Pair`, regenerate, hand-edit one emitted line, and
  assert that `generate` succeeds on the seed. Verified: downgraded to low;
  `TestGeneratedCodeIsFresh` still compares the real files byte for byte.
- **slop-3** (low) `internal/adapter/smb/wire/frame.go:42`: `AppendFrame`'s doc says remote input
  reaches its refusal "without a bug anywhere", which contradicts the `decision:` at
  protocol.go:55 and core's chain split, and its own last sentence. Fix: say the refusal is a
  floor only a bug in core's cap can reach. Verified: confirmed.
- **slop-5**: merged into practices-2.

### docs

- **docs-1** (med) `docs/internals/smb-protocol.md:181`: the Code Structure tree shows the
  deleted v1 adapter (`dispatch.go`, `header/`, `auth/`, `signing/`, `lease/`, `v2/handlers/`);
  the module is `smb.go`, `protocol/`, `wire/` and `wire/gen/`. Fix: draw the real layout.
  Verified: confirmed; the doc has no design banner.
- **docs-2** (med) `docs/internals/smb-protocol.md:143`: request processing says session and tree
  context are validated and lists commands served from `internal/adapter/smb/handlers/`; the
  router checks nothing yet and the table is empty. Fix: say every command is answered
  STATUS_NOT_SUPPORTED through core's pipeline and that the command list is RFC 22's design.
  Verified: confirmed; the goroutine-per-record sketch is roughly right, since core runs each
  record on its own goroutine.
- **docs-3** (med) `docs/internals/smb-protocol.md:274`: Credit Flow Control documents v1's
  `CreditConfig` (8192), `session/sequence_window.go` and its strategies. Every reply grants one
  credit today (a recorded `ponytail:`), and RFC 22 §3.3 sets 512. Fix: replace the section with
  a short note on both. Verified: confirmed.
- **docs-5** (med) `docs/internals/smb-protocol.md:394`: dialect selection offers SMB 2.0.2,
  which RFC 22 §3.1 refuses, and its YAML uses `min_dialect`/`max_dialect`, keys that do not
  exist; the setting is `dialects: {min, max}`. Fix: drop the 2.0.2 row and use the real keys.
  Verified: confirmed.
- **docs-6** (med) `docs/internals/smb-protocol.md:925`: "DittoFS implements" byte-range locking,
  oplocks, CHANGE_NOTIFY, a cipher order, a connection drop and a durable-handle scavenger; none
  of it runs, and line 1027 of the same doc says the adapter serves no command. Fix: a design
  banner at the top, as `architecture.md` has, and "the design has" for "DittoFS implements".
  Verified: confirmed.
- **docs-4** (low) `docs/internals/smb-protocol.md:230`: the READ buffer pool names
  `internal/adapter/pool` and `SMBResponseBase.ReleaseData`, neither of which exists. Fix:
  delete it or point to RFC 20 §5.3. Verified: downgraded to low; the note just above it already
  says no file operation is served.
- **docs-8** (low) `docs/internals/acl-design.md:130`: SMB integration cites
  `internal/adapter/smb/handlers/security.go`, deleted. Fix: say SD translation lands with
  QUERY_INFO and SET_INFO per RFC 22 §11. Verified: confirmed.
- **docs-10** (low) `internal/adapter/smb/wire/header.go:94`: `DecodeHeader`'s doc describes
  callers that do not exist: an upstream sort of SMB1 and transform headers (every record is
  passed straight in, and those headers close the connection), and a caller that writes the
  carried session and tree into the reply (`AppendReply` copies the request's). Fix: say what a
  caller must do once those readers exist. Also: slop-2. Verified: confirmed, narrowed: the
  plan reference on line 99 is known (#5259 point 5).
- **docs-11** (low) `internal/adapter/smb/wire/gen/gen.go:126`: the generator's doc says every
  declared struct gets the full codec (main.go:1 reads the same way, more softly); only tagged
  structs and the ones they hold do, and a held struct gets no `DecodeWire` or `EncodeWire`. Fix:
  say so. Verified: confirmed.
- **docs-13** (low) `internal/adapter/smb/wire/header.go:1`: wire's package doc leaves out the
  codec runtime, the package's largest file, and the generator. Fix: a `wire/doc.go` covering
  framing, the header codec, the runtime and `gen/`. Also: structure-9. Verified: confirmed.

Known: docs-9 is #5259 (point 5).

### practices

- **practices-2** (low) `internal/adapter/smb/wire/fuzz_test.go:49`: `FuzzRecord` never runs past
  its seeds (row F3). Only `FuzzCodec` is in the nightly `fuzz` cell (`test/suites.yaml`) and in
  `test/fuzz-weekly/tests.txt`. Fix: add `FuzzRecord` to `tests.txt` with its owner, and to the
  nightly cell if its budget allows (see §4). Also: tests-3, slop-5. Verified: confirmed; no open
  issue covers it.
- **practices-4** (low) `internal/adapter/smb/wire/codec.go:129`: every offset check is skipped
  for an empty field, in `At` and in `Chain` (codec.go:293), with no `decision:` marker (row
  C4); the encode side has one (codec.go:417). Fix: a marker at both, naming the sections and what
  would overturn it. Verified: confirmed; harmless, since no bytes are read.
- **practices-5** (low) `internal/adapter/smb/wire/codec.go:226`: four `decision:` markers name
  no ceiling (row C4): codec.go:99, :226, :238 and header.go:127. Fix: a withdraw clause on each.
  Verified: confirmed, with codec.go:238 added to the three found.
- **practices-6** (low) `internal/adapter/smb/wire/header.go:129`: comments compare the code with
  the deleted v1 adapter (header.go:129, header.go:165, frame.go:24) (row C1). Fix: delete the
  comparisons; the MS-SMB2 and RFC citations beside them carry the reasoning. Verified:
  confirmed, narrowed: the plan reference on header.go:99 is known (#5259 point 5).
- **practices-7** (low) `internal/adapter/smb/protocol/stages.go:98`: the header stage's own walk
  over wire bytes has no fuzz target (row F1). `FuzzRecord` re-implements the walk, and core's
  `FuzzRecordWalk` runs on a lax test codec. Fix: a protocol-level target that walks a record
  through `headerStage.Decode` and checks `Args` stays inside the record. Verified: confirmed; no
  panic path found by reading.
- **practices-9** (low) `internal/adapter/smb/protocol/stages_test.go:326`: failure messages that
  do not say which value was wrong or what was expected (row T6), also at stages_test.go:420,
  codec_test.go:677 and wire_test.go:82. Fix: name the request and the want. Verified: confirmed;
  conformance only.

Known: practices-1 is #5259 (point 5).

### simplify

- **simplify-2** (low) `internal/adapter/smb/wire/codec.go:292`: `Decoder.Chain` repeats `At`'s
  location checks one for one. Fix: one `locate` helper both call. Verified: downgraded to low;
  both copies are covered by `TestCodecNegativeBoundsAreRefused` and `FuzzCodec`.
- **simplify-3** (low) `internal/adapter/smb/wire/gen/emit.go:173`: the `arm(f)` helper exists
  (gen.go:513) but its test is written inline eight more times. Fix: call `arm(f)`, and a
  `laterArm` for the repeated guard. Verified: confirmed.
- **simplify-5** (low) `internal/adapter/smb/wire/header.go:35`: `ErrUnaddressable` is exported
  and wrapped, but only tests read it; the stage tells an unaddressable header by `h == nil`.
  Fix: delete it and have the tests assert on `h == nil`. Verified: confirmed.
- **simplify-8** (low) `internal/adapter/smb/wire/codec.go:321`: padding to a multiple is written
  three ways (codec.go:321, codec.go:390, header.go:228). Fix: one `pad(n, align)`. Verified:
  confirmed; the bare 7 and 8 at header.go:228 also fall under #7235.
- **simplify-11** (low) `internal/adapter/smb/protocol/protocol.go:33`: the metric label `"smb"`
  is a literal in two packages that must agree (smb.go:46), and nothing checks they do. Fix:
  `Protocol: p.table.Protocol` in `NewConn`. Also: structure-7. Verified: confirmed.

### structure

- **structure-2**: merged into bugs-1.
- **structure-4** (low) `internal/adapter/smb/wire/codec.go:292`: "chain" and "member" each name
  two things: the SMB2 compound (core's sense, `wire.Chain`, protocol's `member`) and a counted or
  linked list of contexts (`Decoder.Chain`, `Decoder.Member`, the generator's `chain` tags). Fix:
  before the first ops struct, keep "chain" for the compound and rename the list primitives
  (`list`, `linked=L`, `Decoder.List`, `Decoder.Item`). Verified: downgraded to low; naming only.
- **structure-6** (low) `internal/adapter/smb/smb.go:24`: the "missing Deps" check is copied
  from `nfs.go` and partly repeats core, which already refuses a nil `Budgets`. Fix: have
  `core.NewServer` refuse a missing `VFS` and `Budgets`, naming each, and delete both copies.
  Also: simplify-6. Verified: confirmed (RFC 20 §2.5 rule 1).
- **structure-8** (low) `internal/adapter/smb/wire/codec.go:90`: the two codec runtimes name one
  primitive differently (`Bytes` here, `Fixed` in NFS) and one name differently (`Next` returns
  bytes here, continues a list in NFS). Fix: align the names. Verified: confirmed; polish.

## 4. Questions for the team

- **simplify-4**: `badNext` is a third header type that keeps a refused first header from
  allocating. Is a zero-allocation refusal path worth the type, or should a refused first header
  take the member path? Source: the `decision:` at `protocol/stages.go:30` and
  `TestHeaderStageAllocs`, which pins the zero allocations.
- **slop-4** (also practices-3): the `decision:` at `wire/gen/emit.go:19` keeps byte fields from
  being lent through `Attach` partly because "resources.Buf has no Attach yet", but
  `(*Buf).Attach` landed on 27 Nov (#6614) and NFS's generator uses it. Does the decision still
  hold on its other ground (no struct holds a `resources.Buf`), with the marker reworded, or is it
  withdrawn now? Source: the marker, written 20 Nov.
- **The sweep, practices-9**: the failure messages that name no want are conformance only, under
  "Assertions name what they check", which `CLAUDE.md` applies when someone touches the code. Do
  we want E8's sweep, or leave it to whoever touches these tests?
- **The fuzz budget, practices-2**: the nightly `fuzz` cell's `ponytail:` says about three more
  targets fill its limit, and outside this module `nfs/wire`'s `FuzzRecord` and `FuzzGSSCred` and
  core's `FuzzConnection` and `FuzzReader` are unlisted too. Weekly only for `FuzzRecord`, or
  nightly as well, and who chooses which targets get the nightly budget?
- **The priorities**: `docs/internals/priorities.md` names SMB (FSLogix) as the first use case,
  while the v1.0-rc milestone (#4053) ships NFS. The priorities proposed in §7 follow the file's
  text, which puts E3 at Testing P1; if v1.0-rc's first use case is NFS, E3 is Testing P2. Which
  holds, and should the file follow the milestone?
- **The docs, E5**: rewrite `smb-protocol.md`'s v1 sections now, or give the doc a design banner
  until the RFC 22 epics resume? And its priority: `priorities.md`'s User documentation covers
  `docs/guide/`, the README and the CLI help, and Architecture covers the RFCs, so no rule matches
  `docs/internals` pages that are not RFCs. The file says to leave it unset and ask a person.
- **#5259**: E1 deletes `structMax`, which also settles the structMax part of #5259's point 5.
  Close that part with E1, or keep #5259 as it is and file the `[]uint16` doubling beside it?

## 5. Rejected findings

| Id | Claim | Why it was refuted |
| --- | --- | --- |
| simplify-7 | three codec golden files repeat bytes other goldens hold | test data only tests reach; and only the codec files annotate the body field by field, so the fix would move annotations, not delete files |
| simplify-9 | two allocation-counting helpers | test-only, and they differ: one pins GOMAXPROCS and averages batches, the other runs inside the fuzz loop |
| simplify-10 | the request-header builder written twice in tests | test-only fixtures in two packages, with different fields and bodies |
| structure-1 | the error table is built outside the package that raises its errors | it follows the `decision:` at smb.go:41, and the RFC 22 plan's T3.8 builds the table, core's rows and the totality test in `ops/errors.go` |
| structure-3 | the generator cannot write into package wire | it fails loudly at build time, no shared type exists, and the plan puts each command's codec in `ops/` |
| structure-5 | wire calls the record a "message" | MS-SMB2 2.1 names the Direct TCP payload SMB2Message; wire follows the spec |
| tests-6 | the concurrency test shares no state | `unit` runs with `-race`, so a shared write added later is flagged, which sequential calls would not do |
| docs-7 | `architecture.md`'s choke points name files that do not exist | the section opens (`architecture.md:167`) by saying its choke points and the durable-handle flow name v1's adapters, deleted on this branch; refuted in review |
| docs-12 | RFC 20 §5.1's tag example has no `max=` | the table shows one tag key per row; the row above shows `max`, and §5.2 states the rule |

## 6. Unverified: needs a run

| Id | Claim | Run |
| --- | --- | --- |

None: every verdict was reached by reading.

## 7. Epics

| Epic | Title | Findings | Man-days | Depends on | Kind | Priority, proposed |
| --- | --- | --- | --- | --- | --- | --- |
| E1 | The codec generator refuses layouts it cannot honour | bugs-1, bugs-2 | 1 | none | bug | Bugs P3.1 |
| E2 | Security (a board draft) | security-1 | 0.25 | none | board draft | Bugs P3.1 |
| E3 | Wire decoding tests that can fail, and fuzzing past the seeds | tests-1, practices-2, tests-2, practices-7, tests-9, slop-1 | 3 | E1 | test | Testing P1 (see §4) |
| E4 | Tests that guard nothing, and tests of a server production never builds | tests-8, tests-4, tests-5, tests-7 | 1.25 | none | test | Testing P3 |
| E5 | The SMB internals docs describe the deleted v1 adapter | docs-1, docs-2, docs-3, docs-5, docs-6, docs-4, docs-8 | 2 | none | documentation | unset, for a maintainer (see §4) |
| E6 | Comments and doc comments that no longer match the code | docs-10, slop-3, docs-11, docs-13, practices-4, practices-5, practices-6 | 1 | none | documentation | Tech debt P3 |
| E7 | One helper per idea, and one name per idea, before the first command | structure-6, simplify-11, simplify-2, simplify-3, simplify-5, simplify-8, structure-4, structure-8 | 2.75 | E1, E3 | tech-debt | Tech debt P3 |
| E8 | Failure messages that name the want (a sweep, if wanted) | practices-9 | 0.25 | none | test | Testing P3 |

Total: 11.5 man-days.

### E1: The codec generator refuses layouts it cannot honour

Two generator checks fail open: a tag layout passes generation, and the codec it emits then
refuses its own output. No type has either shape yet; the first command that does would find out
from a client's request. Findings: bugs-1, bugs-2. Acceptance: a gen test row with an arm holding
a `[]uint16` whose doubled max passes its union's default is refused; a gen test row with a linked
chain without `align=8` is refused; `rg -n 'func \(g \*gen\) (structMax|fieldMax)' internal/adapter/smb/wire/gen`
returns nothing. Depends on: none. Parallel: yes.

### E2: Security (a board draft)

One finding of the unbounded-length class in `internal/adapter/smb/wire`; its details are in the
board draft. Findings: security-1. Acceptance: in the draft. Depends on: none.
Parallel: yes.

### E3: Wire decoding tests that can fail, and fuzzing past the seeds

The decoder's refusals are the bound on what a client can make the server allocate, and the
tests that claim to guard them pass with the checks removed; the first parser a client reaches is
never fuzzed past its seeds. Findings: tests-1, practices-2, tests-2, practices-7, tests-9,
slop-1. Acceptance: with the decode-side maximum checks removed (a mutant), the two "past their
maximum" rows fail; a mutant of `DecodeHeader` that refuses a valid header fails `FuzzRecord`;
`rg -n FuzzRecord test/fuzz-weekly/tests.txt` returns the SMB target; a protocol-level fuzz target
walks records through `headerStage.Decode`; a struct with a dialect-gated fixed field has goldens
at two dialects and a `FuzzCodec` reader; with the byte comparison removed from `stale()`,
`TestFreshnessCheckFindsAHandEdit` fails. Depends on: E1, whose gen test changes come first.
Parallel: yes, beside E2, E4, E5, E6 and E8.

### E4: Tests that guard nothing, and tests of a server production never builds

Four tests cost run time or confidence without guarding what their names claim. Findings:
tests-8, tests-4, tests-5, tests-7. Acceptance: the ECHO and failed-row tests build their server
through the same unexported builder `New` calls, so a row added to `New` reaches them;
`TestAFloodedRecordWritesNoPastCapFrame`, the async middle-member block and
`TestTheRecordCapIsAMessagesCap` are gone; an end-to-end row in `smb_test.go` serves a request of
exactly the record cap. Depends on: none. Parallel: yes; tests-8 touches `smb.go` as E7's
structure-6 does, so whichever lands second rebases.

### E5: The SMB internals docs describe the deleted v1 adapter

A contributor's first map of the adapter leads to files that do not exist, and the credit and
dialect sections give defaults and config keys the code and RFC 22 contradict. Findings: docs-1,
docs-2, docs-3, docs-5, docs-6, docs-4, docs-8. Acceptance:
`rg -n 'internal/adapter/smb/(handlers|session|pending|response\.go|dispatch\.go)' docs/internals/smb-protocol.md docs/internals/acl-design.md`
returns nothing (the RFCs' snapshot rows and `architecture.md`'s bannered section keep theirs);
`rg -n 'min_dialect|max_dialect' docs/internals/smb-protocol.md`
returns nothing; every "DittoFS implements" sentence about an unserved command sits under a design
banner or says "the design". Depends on: none. Parallel: yes.

### E6: Comments and doc comments that no longer match the code

Doc comments on exported functions state contracts no caller keeps, and four `decision:` markers
name no ceiling. Findings: docs-10, slop-3, docs-11, docs-13, practices-4, practices-5,
practices-6. Acceptance: `rg -n 'v1' internal/adapter/smb --glob '!*_test.go'` returns no
comparison with the old adapter; every `decision:` marker in the module names what would
overturn it; `At` and `Chain` carry a marker for the empty-field skip; `wire/doc.go` names the
runtime and the generator. Depends on: none; if E7 renames the list primitives first, this epic
uses the new names. Parallel: yes.

### E7: One helper per idea, and one name per idea, before the first command

Each duplicate and each name with two meanings is cheaper to fix now, while no ops struct uses
the tags, than after the first commands land. Findings: structure-6, simplify-11, simplify-2,
simplify-3, simplify-5, simplify-8, structure-4, structure-8. Acceptance: `core.NewServer`
refuses a missing `VFS` and `Budgets`, and `rg -n 'Deps\.VFS' internal/adapter/smb internal/adapter/nfs --glob '!*_test.go'`
returns nothing; `rg -n 'Protocol: "smb"' internal/adapter/smb/protocol` returns nothing;
`rg -n 'ErrUnaddressable' internal/adapter/smb` returns nothing; no tag, type or method named
`chain` or `member` means a list of contexts. Depends on: E1, so the refactor does not move a
generator bug out of sight, and E3, so it runs under tests that can fail; its renames move what
E3 touches, mechanically. Parallel: no.

### E8: Failure messages that name the want (a sweep, if wanted)

Conformance only: these tests check real behaviour, but their failure messages do not say what
was expected. The question in §4 asks whether the team wants the sweep. Findings: practices-9.
Acceptance: every failure message in the files named prints the got and the want. Depends on:
none. Parallel: yes.

## 8. Lenses with nothing found

None: every lens reported findings. Beyond security-1, the security lens checked the framing cap,
the header and chain walk, the reply size cap, admission (the router's level fails closed), and
errors, logs and test data for echoed request bytes or credentials, and found nothing.

## 9. Method

The `module-audit` skill, adapted from the `repo-audit` skill of
[marmos91/skills](https://github.com/marmos91/skills/tree/main/shared/repo-audit). Eight finder
agents, one per lens, then two verifier agents that saw the findings and the recorded decisions
but not the finders' reasoning, each told to refute.
