# Epic 7b: journal v2 recovery and identity, the rest

**Sources:** [RFC 28](../docs/internals/rfcs/rfc-28-journal-format.md) §3.1, §3.3, §3.4, §4.2–§4.4;
[RFC 1](../docs/internals/rfcs/rfc-1-journal.md) §3 (`Restamp`, `RebuildFormat`, `AcknowledgeUnreadable`,
`Acknowledge`, `DropSuperseded`, `DropOlder`, `Reconciled`), §3.3 (the metadata reconcile's journal
half), §3.7, §3.11, §4.4, §6, §9.4, §9.6.
**Track:** A.
**Epic 7b estimate: 6 subtasks, 36.5 man-days.**
**Depends on:** epic 7a landed (its `Open`, whose refusals of an unread record, a hold record and a
range that names no record this epic replaces); epic 9a's unread set (T9.3).
**Blocks:** epic 9b's snapshot holds, which ship only once an open stops refusing a hold
record (T7.18); epic 12's rows tagged 7b in `test/journal/known.yaml`; issue
[#6123](https://github.com/cubbit/dittofs/issues/6123), the #4711 remainder — its flip rows
close in T7.19, its lost-removal half riding the epic 19 compose R26 names.

What this epic owns:

- Unread records held at open, the suspect segment and the unread file (RFC 28 §3.3, "A read that
  fails is not a record that does not verify"), replacing 7a's refusal of every read at open, and
  the calls `ReadAt`, `Sync` and `Since` now make into epic 9a's unread set.
- The journal half of the metadata reconcile: the `reconcile` and `reconciled` records, ranges that
  name no record, the reconcile spare, `Stats.Recovery`'s owed and counted fields,
  `DropOlder`'s reconcile-retained pieces, `DropSuperseded` and `Reconciled`.
- `Acknowledge` and `AcknowledgeUnreadable`, with `AckResult` (RFC 28 §3.3, "An operator
  acknowledges a range that never reads").
- `Restamp` and `RebuildFormat` (RFC 28 §3.4).
- Report-only `Verify` with its footprint check (RFC 1 §4.4).
- Retained extents rebuilt from hold, unhold and stamp records at open (RFC 28 §3.1).
- The [#6123](https://github.com/cubbit/dittofs/issues/6123) remainder: the open's refusal of a
  synced record a recorded mark proves lost (`ErrOpenRefused` through `refuseLostTail` /
  `refuseMarkedRange`, `pkg/journal/internal/recovery/marks.go`) ends with the reconcile — the
  loss is counted and committed, so the caller serves `ErrLost` instead of a frozen device, and
  the removal-reconcile recovers the removals a lost mark-protected record leaves owed — its
  lost-removal half composing with the engine's reconcile (R26, epic 19).
- The J6, J7 and J9 recovery benchmarks (RFC 28 §4.3), recorded but not gated.

What it does not own:

- The engine's side of the acknowledge and of the reconcile: running them, marking snapshots
  `failed` from `AckResult`, raising loss sequences, the operation record and its resume in the
  control plane (`Acknowledge`'s steps produce what a resume re-runs, but the operation is
  [RFC 23 §4.6](../docs/internals/rfcs/rfc-23-control-plane.md)'s). RFC 8's second part wires it.
- `Offered`'s call into the unread set: epic 9b, with `Offload`.
- The writing of `format`'s bytes: epic 3's codec and whole-file replace, which `Restamp` and
  `RebuildFormat` call.
- The `journal_range_unreadable` health condition: [RFC 25](../docs/internals/rfcs/rfc-25-observability.md)'s;
  this epic reports the ranges it reads.
- Retained extents rebuilt from offloaded records: epic 7a's, landed (`D5` there). What a hold
  adds on top of them is 9b's to write and 7b's to rebuild.

## Requirements

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | A record is unread, not corrupt, once no read attempt has returned its bytes; its reads are retried only while fewer than 3 attempts have been made and less than 15 s has passed since the first started, the request's deadline not past: its extents stay held, no loss record is appended, it is never reported as corruption, and its segment is suspect, reported and counted, until a read of it returns bytes | MUST | RFC 28 §3.3 | T7.16 |
| R2 | `ReadAt` of an unread extent fails with `ErrUnreadable`, never reporting it `missing` and never serving an older record it supersedes — except where the unread record's own offloaded bit is set, when the extent reads `missing` and resolves as Remote | MUST, MUST NOT | RFC 28 §3.3 | T7.16 |
| R3 | An unread header-only record, and a content record above its file's `applied` whose payload is unread, make their file unread: it takes writes but serves no read, its `applied` never passes the unread record, and `Sync` naming it and `Since` of it fail with `ErrUnreadable`, until the record reads or is acknowledged; an unread forget record makes every file of its tag unread | MUST | RFC 28 §3.3 | T7.16 |
| R4 | The open does not fail on an unread record a verifying header or catalog names: its extents are held as unread and the scan resumes past it; the journal opens and every read of that record's file fails until it reads | MUST | RFC 28 §3.3 | T7.16 |
| R5 | An unread range nothing names is never truncated or cut off as torn and never makes its segment a spare: the open fails instead, naming the segment and the range | MUST NOT | RFC 28 §3.3 | T7.16 |
| R6 | In the unproven tail, a record whose first read failed is held as unread, read only bypassing the page cache; a read returning bytes that verify re-appends it and its file serves only once that copy is synced; one returning bytes that do not verify is torn, with no loss record and no damage; while it is unread its segment is not sealed and takes no further append | MUST | RFC 28 §3.3, §3.1 | T7.16 |
| R7 | A dead unread content record — one that backs no held or retained extent — pins nothing and keeps its segment unselected; an unread header-only record is never dead and its segment stays suspect | invariant | RFC 28 §3.3 | T7.16 |
| R8 | An open that finds a range that names no record reports the segment as damaged, raises the loss generation once, and names it in `Stats.Recovery` | MUST | RFC 28 §3.3 | T7.17 |
| R9 | Before it retires a segment or empties one it ended, an open that found such a range appends a `reconcile` record into the spare kept for it and seals that segment early, unless an unsettled one is on disk that no per-range `reconciled` record follows; if that append or its sync fails the open fails and has retired nothing; a `reconcile` record is settled by a `reconciled` record naming no range, with a higher sequence number, and is live until then | MUST | RFC 28 §3.3 | T7.17 |
| R10 | One spare is kept that only an open's `reconcile` record takes, its replacement made as soon as it is taken; an open finding none takes one of the headroom's spares, counted by `Stats.HeadroomSparesShort`, and the headroom's spare is remade before the open serves; a `reconcile` record draws on no other reserve and is never refused | MUST | RFC 1 §6 | T7.17 |
| R11 | Recovery rebuilds each file's retained extents from the hold, unhold and stamp records on disk with the rest of the index, and an open finding a hold, unhold or stamp record no longer refuses | MUST | RFC 28 §3.1; RFC 1 §3.11; `internal/recovery/kinds.go`'s three-kind refusal | T7.18 |
| R12 | A later open that finds exactly a counted range — one a `reconciled` record names — does not count it again: no loss generation, no damage report, no `Stats.Recovery` entry; damage elsewhere in the segment is a new range; a crash keeping only some of `Reconciled`'s per-range records leaves the rest counted again | MUST | RFC 28 §3.3 | T7.17, T7.18 |
| R13 | `DropOlder` drops the held content of its extent strictly below `below` with reason `superseded`, never yielded by `Since`; content a snapshot hold keeps becomes retained in memory — reconcile-retained — never re-held by a later failed window; whether it is superseded is decided against metadata again at every reconcile; where the headroom cannot carry its loss records it still drops in memory, returns `ErrNoSpace` naming the headroom or `ErrJournalReadOnly`, and keeps each unrecorded piece | MUST | RFC 1 §3.3, §3.8 | T7.18 |
| R14 | `Reconciled` appends and syncs the loss records of every unrecorded piece, then one `reconciled` record per range this open found, in one sync, then settles, once no reconcile-retained piece is left, by a `reconciled` record naming no range — waiting for each ending event's record to be durable, appending a `superseded` loss record for each piece whose retention ended, and only then the settling record; the journal retries a step the headroom refuses | MUST | RFC 1 §3.3; RFC 28 §3.3 | T7.18 |
| R15 | Until the settling record is durable, every open reports the reconcile owed in `Stats.Recovery`; the per-file gating that decides again from metadata what is superseded is R26's compose dependency, not this epic's | MUST | RFC 28 §3.3; RFC 1 §3.7 | T7.18 |
| R16 | Each unread record in an acknowledged range becomes a loss of reason `acknowledged`, always carrying the synced flag, so it reads Lost, never as the write it replaced; `Stamp`, `hold`, `unhold`, `offloaded` and `reconcile` records drop nothing (an `unmark` clears its file's bits, an unread `reconciled` unsettles and re-owes, `reconcile` is re-appended); a removal, release, loss or clone target drops every extent its file holds from a record with a lower content version, and a forget every extent of its tag; a file whose dropped extent lies at or below a live hold mark is named in `AckResult.HoldFiles` | MUST | RFC 28 §3.3 | T7.19 |
| R17 | `Acknowledge` and `AcknowledgeUnreadable` do the same, take the same `marks`, draw their loss records on the open reserve and defer them past it as the open's corrupt drops are, and run the retirement of the segment before they return, so a plain open afterwards finds nothing unread; a resume before the shares attach runs the same calls | MUST | RFC 28 §3.3; RFC 1 §3 | T7.19 |
| R18 | The unnamed part of a range: the scan refuses it and resynchronises past it and the open proceeds; each held extent is then judged against metadata before any share serves — an uncommitted extent, an offloaded one below `applied`, or a committed dirty extent metadata classes as overridden is dropped, the `RemovedThrough` test over-dropping included — bounded by the highest content version among the extents chosen, so a write the file took after that is kept; `AckResult.Unnamed` is set | MUST | RFC 28 §3.3 | T7.20 |
| R19 | `DropSuperseded` copies the part kept before its loss record, one source segment at a time as a repack of it, is idempotent, returns what it has not dropped in `pending`, keeps the file unread while a live unread record pins its segment, and never drops a segment holding a live unread record outside the acknowledgement | MUST | RFC 1 §3.3; RFC 28 §3.3 | T7.20 |
| R20 | A resumed acknowledgement re-runs step 2 only for a range nothing names whose mark is not done, and re-runs steps 1 and 3 per range; a marked-done range runs no check and fails no snapshot; the pending extents recorded against a mark are dropped before re-apply | MUST | RFC 28 §3.3 | T7.20 |
| R21 | `Restamp` rewrites the `format` file's installation ID by the whole-file replace, refusing a directory whose journal identity is not `expect`, and creates nothing | MUST | RFC 28 §3.4; RFC 1 §3 | T7.19 |
| R22 | `RebuildFormat` writes a fresh `format` by the whole-file replace only where at least one segment names `expect` — by a header that verifies naming it, or behind a header that names nothing or is acknowledged by a record that verifies under `expect`'s seed — and no header names another identity; a header acknowledged over its whole slot counts as naming nothing, never as naming `expect`; one naming another identity is reported, not repaired; the version written is the higher of the highest format version a verifying header of `expect` names and the replication extension's, where the store's journal record carries a generation; where none names `expect` the journal is reported lost | MUST | RFC 28 §3.4 | T7.19 |
| R23 | Verification reports rather than repairs: the extents the index claims that the segments do not support, the records precedence says the index must hold, retain or mark but which it lacks, the footers that did not verify, and the footprint mismatch, without mutating the store and without stopping it | MUST, MUST NOT | RFC 1 §4.4 | T7.21 |
| R24 | J6 runs in full; J7 runs against planted bits until 9b's `MarkOffloaded` lands — the shape-check, which sets no target — and on real marks in 9b's T9.18; J9 runs in its segments shape — its space-amplification leg is J8's, pending epic 9b's harness, and the staging-file shape is a row of the plan's §6.1 deferral ledger — on a real filesystem per RFC 28 §4.3 and RFC 1 §9.6's method, recorded but not gated | test row | RFC 28 §4.3 (its J9 row); RFC 1 §9.6; plan §6.1 | T7.21 |
| R25 | A synced record a recorded mark proves lost, where no copy of it verifies, no longer refuses the open once the machinery this epic schedules composes — the counting (T7.17), the settle (T7.18) and the recording side (T7.19): the lost tail is counted as the mark's range, the loss committed through the reconcile, and the open succeeds, so the caller serves `ErrLost` rather than `ErrOpenRefused` instead of a device the engine freezes — safety that holds for the superseded-write rows that flip, needing nothing of the engine; the lost-removal case is R26's | MUST | [#6123](https://github.com/cubbit/dittofs/issues/6123); RFC 28 §3.3 ("A lost synced tail"); the `decision:` markers at `refuseLostTail`/`refuseMarkedRange` | T7.17 (counting), T7.18 (settle), T7.19 (withdrawal) |
| R26 | The removals a lost mark-protected record leaves owed are recovered: this epic's half, the counted ranges, the ranges `Stats.Recovery` names, `Reconciled`'s settle, the acknowledgement's calls: lands with the journal half; the metadata judgement that decides which extents a committed removal superseded is the engine's start-time reconcile (RFC 8 §2.5), owned by `rfc-8-offload-engine-plan.md`'s epic 19, which the withdrawal composes with for the lost-removal case. decision: the flip lands at T7.19 on the journal half alone, because the rows that flip are superseded writes, which the counted loss alone resolves as Lost; a lost truncate or delete has no such protection until epic 19's start gate runs the reconcile: an exposure window this epic knowingly ships between T7.19 and epic 19, which RFC 8 §2.5's interim decision closes for v1.0-rc by serving none of such a journal's shares until epic 19 lands, and the known failure T7.19 registers on #6315 stays red over, overturned the day epic 19's start gates a journal owed a reconcile | MUST | [#6123](https://github.com/cubbit/dittofs/issues/6123); [#6315](https://github.com/cubbit/dittofs/issues/6315); RFC 28 §3.3; RFC 8 §2.5; `rfc-8-offload-engine-plan.md` epic 19 | T7.17, T7.18, T7.19 |
| R27 | A bit flipped in a record header is caught by the scan rules: at open where its header does not verify, else on the read that serves it — the extent dropped and reported by its offloaded bit, or reconciled through the engine where the header names no record — and never served | test row | RFC 28 §4.4; epic 7a's handover of its record-header sites | T7.17 |

## 6. Subtasks

Two independent fronts open at once: the unread half and the reconcile-record half. The
acknowledge composes both, once the reconcile's end has landed, with the #6123 withdrawal pinned
to that compose point; the unnamed range follows the acknowledge.

### T7.16 Unread records, the suspect segment and the unread file

**Subtask T7.16 estimate: 5 man-days.**

- **Depends on:** none of this epic; the unread set is epic 9a's, landed.
- **Covers:** R1–R7.
- **Deliverables:**
  - At open: replace 7a's refusal of a failed read with the unread rule — hold the record's
    extents, count its segment suspect, resume the scan past it, and fail the open only when
    nothing names the range.
  - The unproven-tail case: a record whose first read failed stays unread (never re-appended from
    nothing), read only bypassing the page cache, its segment unsealed while it is unread.
  - The calls into the unread set `ReadAt`, `Sync`, `Since` and the open make — `Offered`'s is
    epic 9b's.
  - The unread-file rules: the applied gate, `Sync`'s and `Since`'s `ErrUnreadable`, the file's
    re-apply once the record reads.
- **Acceptance criteria:** a journal with a catalogued unread record opens; every read of its file
  fails with `ErrUnreadable` until it reads; nothing is dropped, no loss record appended, no
  damage reported for it.
- **Tests:** RFC 28 §4.2 A "a failed read is not damage", "unproven tail with a failed re-read",
  the second half of "unreadable is not empty", "an unread file at start", "an unread file keeps
  its order", "unread, offloaded", "a dead unread record"; each `known.yaml` entry these turn green
  is removed with its code. Fail drives at `ReadAt`, at repack and at open, through the seam
  (kind-3 fault injection over a real filesystem).

### T7.17 Ranges that name no record: the `reconcile` record and the reconcile spare

**Subtask T7.17 estimate: 4.5 man-days.**

- **Depends on:** none of this epic, except 9b's T9.15 for R27's offloaded-first sites, whose
  rows turn green with it. Independent of T7.16: a range that names no record is
  corruption-driven, and 7a's unread refusal covers the other half until T7.16 lands.
- **Covers:** R8, R9, R10, R12 (its open half), R25 (its counting half), R27.
- **Deliverables:**
  - Replace 7a's refusal of a range that names no record with the report: the segment damaged,
    the loss generation raised once, the range named in `Stats.Recovery`.
  - The `reconcile` record: appended into the reconcile spare before any retirement or emptying,
    the segment sealed early, the settle-on-disk rule, the one-append rule across opens.
  - The reconcile spare as a pool class beside the headroom and the repack reserve; the headroom
    fallback and `Stats.HeadroomSparesShort`; spare re-adoption's counting toward it switched on.
  - Counted ranges: the `reconciled` per-range record as recovery input.
  - The #6123 remainder: `refuseLostTail` / `refuseMarkedRange`
    (`pkg/journal/internal/recovery/marks.go`) count the mark's range in `Stats.Recovery` while
    the refusal stands; it is withdrawn only in T7.19, once the recording side
    (`Restamp`, `AcknowledgeUnreadable`) and `Reconciled`'s settle compose — from there a lost
    superseded write is safe; a lost truncate or delete stays R26's exposure until epic 19's
    gate composes.
- **Acceptance criteria:** an open over a corrupted header that names no record opens, reports
  damage, and owes the reconcile across a crash at every step before `Reconciled` lands (in
  T7.18); the open never fails for want of the spare on a full device; a mark-proven synced
  loss is counted in `Stats.Recovery` while its refusal still stands, the withdrawal being
  T7.19's.
- **Tests:** RFC 28 §4.2 C "a range that names no record" (its triggers and non-triggers),
  "a recovery seal holds no catalog of a range", "a lost synced tail", "the reconcile stays owed"
  (its open halves), "a counted range is not counted again" (its reopen halves), "a scan
  resynchronises" (its corrupt length field in a sealed segment with no catalog), the
  named-predecessor half of "truncated sealed segment", each of "a lost synced tail" and
  "the reconcile stays owed" in its counting half, and RFC 28 §4.4's bit flips in a record
  header (R27) — the sites 7a hands this epic, those that mark records offloaded first set up
  through 9b's marking (T9.15) — the #6123 refusal standing; the flip rows are T7.19's.

### T7.18 The reconcile's end: hold records rebuilt, `DropOlder`, `Reconciled`, the settling

**Subtask T7.18 estimate: 7 man-days.**

Over the 5-day ceiling: the settling rules cannot be built against hold records the open still
refuses, so the rebuild (small) and the reconcile's end land as one piece; splitting them leaves
the settle's tests able to plant nothing.

- **Depends on:** T7.17.
- **Covers:** R11, R12 (its `Reconciled` half), R13–R15, R25 (its settle half), R26.
- **Deliverables:**
  - Rebuild each file's retained extents from the hold, unhold and stamp records on disk, in
    7a's attach pass, beside the offloaded bits it already rebuilds; lift 7a's refusal of an
    open that finds a hold, unhold or stamp record, whose `decision:` goes with it. Hold
    records planted through the encoders are the only writer before epic 9b ships.
  - `DropOlder`: the in-memory drop, the `superseded` loss records, reconcile-retained pieces,
    the unrecorded state, the headroom and read-only refusals.
  - `Reconciled`: the unrecorded pieces' loss records, the per-range `reconciled` records, the
    settling record and its three steps, the retry the journal owns.
  - `Stats.Recovery`: reconcile-owed, counted, and the reason it is owed.
- **Acceptance criteria:** once `Reconciled` returns and its settling record is durable, the next
  open owes nothing; a crash at any earlier step leaves it owed and drops the same content again;
  a journal reopened over planted hold records holds the retained extents the lifetime rules say.
- **Tests:** RFC 28 §4.2 C "a held superseded piece stays owed", "the reconcile settles when the
  hold ends", "`Reconciled` with no headroom", "a partly superseded record is still checked";
  catalog and scan rebuilds give the same retained sets; the reopen rows that need real `Hold`
  calls stay epic 9b's, listed for it.

### T7.19 `AcknowledgeUnreadable`, `Acknowledge`, `Restamp` and `RebuildFormat`

**Subtask T7.19 estimate: 8.5 man-days.**

Over the 5-day ceiling: `RebuildFormat`'s row acknowledges the `format` range first, so its
tests cannot exist without the acknowledgement in the same subtask; the two format calls are
small beside it.

- **Depends on:** T7.16, T7.17, T7.18 — the #6123 withdrawal is pinned to the compose of all
  three.
- **Covers:** R16, R17, R21, R22, R25, R26.
- **Deliverables:**
  - `AcknowledgeUnreadable` — the same recovery as `Open`, the same `marks`, then the
    acknowledgement — and `Acknowledge` on an open journal, with `AckResult`, its `HoldFiles`
    and `Unnamed`.
  - Step 1, the per-kind rules of an unread record and the lower-version drops, every loss
    record carrying the synced flag; step 3, the retirement of the segment before return; loss
    records drawn on the open reserve, deferred past it, the deferred copies ordered against the
    unread record's own segment.
  - `Restamp`: the whole-file replace of the installation ID under the identity `expect`, which
    refuses; the "restamp after a lost store" row.
  - `RebuildFormat`: the identity rules over segments and acknowledged headers, the version and
    generation written, the wrong-mount report, the `expect`-zero agreement read.
  - The #6123 withdrawal, pinned to this compose point: with the recording side above and
    T7.18's settle existing, `refuseLostTail`/`refuseMarkedRange` end. A mark-proven lost synced
    tail with no verifying copy opens, its range counted by T7.17, and a lost superseded write
    reads `ErrLost` rather than a frozen refusal — the flip rows' safety, needing nothing of the
    engine. A lost removal record's protection composes with the engine's start-time reconcile
    (RFC 8 §2.5), owned by `rfc-8-offload-engine-plan.md`'s epic 19: the exposure window R26's
    `decision:` names, which T7.19's own issue references so the board carries it.
  - The two `decision:` markers' ceilings in `pkg/journal/internal/recovery/marks.go` rewritten
    with the withdrawal, so a T7.17 or T7.18 implementer reading the code site sees the pin at
    T7.19, not at "the reconcile's journal half lands".
- **Acceptance criteria:** after the call, a plain open finds nothing unread; nothing the RFC
  says drops nothing is dropped; after an acknowledged unreadable `format`, `RebuildFormat`
  rebuilds it and a plain `Open` serves every dirty write; a copied-in foreign segment is never
  repaired over; a mark-proven synced loss opens and its extent serves `ErrLost` (R25).
- **Tests:** RFC 28 §4.2 A "acknowledging a range" (its named half), "same-commit supersession",
  "a header-only record by version", "a lost hold fails its snapshot" (its named half), C
  "`format` rebuilt" and "unidentified directory"'s rebuild halves; the `Restamp` stub's
  `known.yaml` entries that turn green leave with the subtask; the #6123 flip rows:
  `TestRFC8A_SyncedLossReadsLost` and `TestRFC8A_TheJoin` leave `test/engine/known.yaml`
  (#6123) — their `#5261` reasons, which the offload-engine plan's epics 12/16/22 pin, retired
  with the rows deliberately — and `TestComposeOpensTheJournalWithItsMarks`, which pins the
  refusal today, is rewritten to expect a recovered `ErrLost`; `TestATornTruncateBelowItsMarkRefusesTheOpen`, a
  lost truncate and so R26's case, guards R26's window instead of flipping: its greenable half
  stays in `marks_test.go` — the open succeeds and owes the reconcile — and its never-serves
  assertion moves behind `journal_conformance` into `pkg/journal/conformance`, where
  `test/journal/known.yaml` grades it (`unit` has no `known:` file and the conformance cell
  grades only `./pkg/journal/conformance/`, so the row lands nowhere without the move); the
  same change adds `#6315` to `known_test.go`'s `openOwners` and routes the test to it in
  `testOwner` (its message must not end in `names no record`), and the row stays red until
  epic 19's gate closes R26's window; a
  journal-tier row: a mark-proven lost W2 over a synced W1 never serves W1 — before
  `Reconciled` and across a crash before the settle; crashes
  through the call, resumed by a second call, per the seam.

### T7.20 The unnamed range, `DropSuperseded` and the resume

**Subtask T7.20 estimate: 5 man-days.**

- **Depends on:** T7.19, whose step-1 machinery and loss records it reuses.
- **Covers:** R18, R19, R20.
- **Deliverables:**
  - Step 2's per-file judgement of every held extent, driven by what the caller's metadata says —
    the `RemovedThrough` over-drop; the version bound on re-entry so a write taken while the
    file was unread is kept.
  - `DropSuperseded`: partial drops as segment-at-a-time repacks, `pending`, the unread-pinned
    segment rule, idempotence.
  - The resume rules a control-plane mark scopes: what the journal exposes so a start can tell
    done from not-done and re-run only what a mark names.
- **Acceptance criteria:** a journal acknowledging an unnamed range attaches its shares only
  after every extent step 2 leaves has been judged or returned pending; a write taken while the
  file was unread is kept.
- **Tests:** RFC 28 §4.2 A "a removal whose phase 2 is done", "resume after the unlink",
  "a deferred drop in another segment", "a drop races a repack copy", "partial drops at the
  maximum", "a resume scoped by the mark", "a drop held up by a pinned segment", "a partial drop
  survives a restart", "a removal from offset 0".

### T7.21 `Verify`, the recovery benchmarks and the burn-down

**Subtask T7.21 estimate: 6.5 man-days.**

Over the 5-day ceiling: three benchmark families (J6 at three sizes both index-ways, J7, J9)
plus the burn-down and the routing test; epic 12 spends 3.5 on J1–J3 alone.

- **Depends on:** T7.16, T7.17. Independent of the acknowledge subtasks; it can run in parallel
  with T7.19 and T7.20.
- **Covers:** R23, R24.
- **Deliverables:**
  - `Inspect.Verify`: the index read-out against the segments — supported extents, missing
    precedence-required records, unverified footers — plus the footprint mismatch,
    mutation-free and blocking-free beside the running journal. Its reads, named so the
    implementer needs no design round-trip: whole payloads, one record at a time in rising
    offset order, wherever it checks content — a header alone proves nothing the footprint
    check needs — footers and catalog entries elsewhere, no throttle; one pass over the live
    segments, bounded by the descriptor cache. Its cost at 1 TiB held is the page cache of the
    live set, a hot-set flush on an operator tool: the option of the unproven tail's direct-I/O
    reads (or an `fadvise`-style hint) against it is recorded for the implementer, not decided
    here.
  - J6 (reopen at 1 GiB, 100 GiB and 1 TiB, from catalogs and by scan), J7 (reseed at 10^4 to
    10^7 extents; against planted bits until 9b's `MarkOffloaded` lands — the shape-check,
    which sets no target — and on real marks in 9b's T9.18), J9 (the segments shape, its J8
    space-amplification leg pending 9b's T9.18 harness), registered
    `manual` per epic 12's tier rule, run on the reference device; the J6 result recorded
    against the proposed 30 s first-read target.
  - The `known.yaml` rows tagged 7b that no subtask above turned green: a placeholder for the
    message-classed rows — epic 12's classification is by message, and the `names no record`
    suffix set is three rows at the review's snapshot. This subtask owns 7b's rows and the
    `known_test.go` owner routing, kept green as messages move; 9b's T9.18 owns its own rows,
    whoever lands second rebases.
- **Acceptance criteria:** a planted index/segment disagreement is reported, not fixed; each
  benchmark records the device's raw figures, the filesystem and mount options, and the sync
  bound; the lists hold no row 7b owns.
- **Tests:** RFC 1 §9.4 D [§4.4] "verification reports"; the rows failing on the
  `stub: Inspect.Verify` message leave with it — two at the review's snapshot, their count
  re-read when the subtask starts; the harness refuses a RAM-backed device.

## Order and pull requests

Two fronts from the start; the dependency graph:

- T7.16 and T7.17 start at once, neither depending on the other.
- T7.18 starts once T7.17 lands.
- T7.19 needs both fronts and T7.18: its #6123 withdrawal is pinned to the compose.
- T7.21 starts once T7.16 and T7.17 land, in parallel with T7.18, T7.19 and T7.20.
- T7.20 waits on T7.19, which waits on T7.18: the tail of the chain the compose pins.

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T7.16, T7.17 | 9.5 | — | the two independent fronts, both blockers of everything else |
| 2 | T7.18 | 7 | PR 1 (T7.17) | the reconcile's end and the hold-record rebuild |
| 3 | T7.19 | 8.5 | PR 1, PR 2 | the acknowledgement over the unread state, the reconcile records and the settle — the #6123 withdrawal pinned here |
| 4 | T7.20 | 5 | PR 3 | the unnamed range, reusing step 1's machinery |
| 5 | T7.21 | 6.5 | PR 1 | `Verify` and the benchmarks, independent of the acknowledge chain |

PRs 2 and 5 are open at once after PR 1; PR 3 follows PR 2. A suggestion only: one PR per
subtask works too.

## Open points

- J9's second shape is a staging-file design that provides everything RFC 28 §2.6 lists; nothing
  builds it. T7.21 runs the segments shape; the staging-file shape is a row of the plan's §6.1
  deferral ledger, unowned: its trigger is a staging-file design proposed for measurement.
- What a resume re-runs is scoped by marks the control plane holds (RFC 23 §4.6); T7.20 exposes
  what the journal needs read back, and the offload-engine plan's owner confirms the shape.
- Step 2 judges extents against metadata the caller supplies at the acknowledgement; how the
  engine passes the verdicts (a callback against a prepared view) is T7.20's, and the
  offload-engine plan's owner confirms it.
- T7.21's J7 runs against planted bits until 9b's `MarkOffloaded` lands — the shape-check,
  which sets no target — and on real marks in 9b's T9.18, the owner of the faithful run once
  7b closes. The first recorded run replaces the proposed targets (RFC 1 §9.6).
- J6's shape reopens a clean journal, so this epic's biggest new open-time cost — an owed
  reconcile, its re-run gate and step 2's judgement — is recorded as no figure today. Two
  figures are missing, with different owners: a reopen-with-owed leg, which the journal can
  already report (`Stats.Recovery`'s owed flag and its counted ranges), proposed to the RFC 28
  author as a §4.3 amendment once a first J6 result exists; and time-to-settle, where "one full
  reconcile per open" lands, which the epic 19 compose owns (R26).
- The window R26 names is enforced on this side by the known failure T7.19 registers on
  #6315; a one-line note in `rfc-8-offload-engine-epic19.md`'s R31 naming #6123's
  torn-truncate row would make it two-sided. The offload-engine plan's owner takes it with that
  plan's next revision — out of this PR's scope.
- The `known.yaml` rows epic 12 classified by message as 7b's — the `names no record` suffix
  set, three rows at the review's snapshot — are re-read when T7.21 starts; the classification
  by test name epic 12's T12.1 builds sorts them.
- The subtask issues created for this epic (Step 6 of `epic-breakdown`) carry a
  `journal v2, subtask T7.x:` title prefix, as 7a's did (#4035): a bare `T7.16` collides with
  identity v2's #4642. 9b's issues, created from 9b's document, carry the same rule with its
  own ids.
