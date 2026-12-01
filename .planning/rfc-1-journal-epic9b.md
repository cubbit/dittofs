# Epic 9b: journal v2 offload, release and holds

**Sources:** [RFC 1](../docs/internals/rfcs/rfc-1-journal.md) §3.3 (offload, marking outside an
offer, `DropSuperseded` excluded — epic 7b's), §3.5, §3.9 (this epic's counters), §3.11, §7.1,
§9.4, §9.6 (J4, J5, J8);
[RFC 28](../docs/internals/rfcs/rfc-28-journal-format.md) §3.2 (this epic's reopen rows), §4.2,
§4.4 (record-body bit flips).
**Track:** B.
**Epic 9b estimate: 6 subtasks, 34 man-days.**
**Depends on:** epic 9a landed (its liveness tracker, unread set, `Repack`, `Forget`, `Strand`);
epic 7b's T7.18 before the holds ship — an open refuses a hold, unhold or stamp record until it
lifts that, and of this epic only T9.17 needs it.
**Blocks:** epic 12's parked rows — J4, J5 and J8, the model's `Offload` and `Release` steps, the
soak's offload load, and the `known.yaml` entries that fail on this epic's stubs.

What this epic owns:

- `Offload` and `OffloadMany`, the frozen `Offered` reader, `limit` with its artificial ends,
  `widen` neighbours, `report` marking block by block, partial success, unoffered reports, pins.
- `MarkOffloaded`, `Unmark`, the below-half rule, the reseed semantics and the stale rule.
- `Release` and release records, all-or-nothing, with the auto-retire arming epic 9a owns.
- Snapshot holds: `Hold`, `Unhold`, `Stamp`, `Held`, retained-extent lifetimes under a hold,
  `Superseded` in offers.
- The counters `offered_bytes`, `marked_bytes`, `released_bytes` and the `offload_pass` span.
- The J4, J5 and J8 benchmarks, the pin bounds settled by measurement, the model's and the
  soak's offload and release steps, and the conformance rows that call this epic's calls before
  a reopen.

What it does not own:

- `Repack`, retirement, `Forget`, `Strand`: epic 9a's, landed. A pin is an exclusion its
  selection already reads.
- The corruption handler `Offered` calls when a record does not verify: epic 6's, landed.
- The journal half of the reconcile and of the acknowledge (`DropSuperseded`, `DropOlder`):
  epic 7b's.
- Rebuilding the offloaded bits, the retained extents under a hold and the tags at open: epic 7a
  wrote the rebuild, epic 7b the hold records' half; this epic writes the records they come from.
- The engine's offload pipeline that calls `Offload`, `report` and `Release`: RFC 8's second
  part.
- The cluster parts of RFC 1 §3 (per-shard forget records, replicated holds): outside the
  single-node scope.

## Requirements

| # | Requirement | Kind | Source | Subtasks |
| --- | --- | --- | --- | --- |
| R1 | `Offload` offers held extents of the file whose offloaded bit is unset and whose version is at or below `through`, never an extent above it, and marks exactly the extents a `report` named — including after `fn` returns an error, so a partial success is honoured — while a report naming an extent that was not offered is rejected as an error | MUST, MUST NOT | RFC 1 §3.3 | T9.13, T9.14 |
| R2 | The offer is frozen: a write or a removal during `fn` changes what `ReadAt` serves, never what `Offered` returns; the offered records stay in place until `fn` returns; the superseding write's offloaded bit stays unset even if a report names its offset; a report naming an extent removed meanwhile marks nothing | MUST, MUST NOT | RFC 1 §3.3 | T9.13 |
| R3 | `Offered` returns no unverified byte: before it returns any byte of a record it has read that record's whole payload and verified its checksum during the offer; a record that does not verify is dropped by the corruption rule and the read fails; an unread record is neither dropped nor served — its extent is left out of every stretch, the offer tries its record apart, and a failed read leaves the extent dirty and fails no other part; a read outside the offered extents, or after `fn` returns, fails rather than return other bytes | MUST, MUST NOT | RFC 1 §3.3; RFC 28 §2.3, §3.3 | T9.13 |
| R4 | Each `Dirty` extent carries its version and the cut its existence commit read, `Stamped` false only for a version whose stamp was lost, which is offered all the same; `Oldest` and `Newest` bound the offered records, neighbours included | MUST | RFC 1 §3.3 | T9.13 |
| R5 | `limit` bounds the dirty bytes one call offers: extents in offset order, an extent larger than what remains offered as a prefix ending at the limit, whose artificial end leaves the tail dirty and adds no content-chosen boundary | MUST | RFC 1 §3.3 | T9.13 |
| R6 | With `widen` above zero each offer carries held extents whose offloaded bit is set and that are contiguous with an offered dirty extent, up to `widen` bytes each side, frozen in `Offered` and counted in `Oldest` and `Newest`; a report naming a neighbour changes nothing | MUST | RFC 1 §3.3 | T9.13 |
| R7 | `OffloadMany` holds every rule of the section per file, each file bounded by its own `Through`, with `limit` across the files; an implementation builds `Offload` on it | MUST, SHOULD | RFC 1 §3.3 | T9.13 |
| R8 | An offer pins at most 64 segments, an extent in a pinned segment never counting again, and pins at most 256 journal-wide, each pinned segment counted once across running offers; it takes no extent from a segment a running repack pass has selected — from its copy once repack has repointed it, else a later call — so the first extent always fits; `PinnedSegments` reports them | MUST, bound | RFC 1 §3.3; plan §5, epic 9 (its pin bounds) | T9.13 |
| R9 | `report` marks *k* extents in O(*k* log *n*) without scanning the file's other extents, may run any number of times while `fn` runs, and once `fn` has returned fails and marks nothing; marking appends an offloaded record naming the file, the extents and the newest version marked, except below half the headroom, where it appends none and the bits are lost with the next crash | MUST | RFC 1 §3.3; RFC 28 §3.2 | T9.14 |
| R10 | `MarkOffloaded` sets, never clears, the bits of the extents it names whose held content is not newer than `newest`; `Unmark` clears them and appends an unmark record; recovery decides a bit from the offloaded and unmark records by the highest sequence whose version is at or above the content's, and infers it from nothing else | MUST, MUST NOT | RFC 1 §3.3; RFC 28 §3.2 | T9.15 |
| R11 | A held extent whose content is older than the `oldest` of the ref that covers it — restored content — is dropped exactly as a corrupt one and reported as a stale loss event, counting `stale_extents` | MUST | RFC 28 §3.2; RFC 1 §3.8 | T9.15 |
| R12 | `Release` refuses an extent whose offloaded bit is unset with no partial progress; it appends one release record per extent, with a new sequence number, drawn on the reserved headroom, durable before the segment holding the released record is unlinked; it frees no storage, `UnreclaimedBytes` rises by what it released, and a released extent is absent from reads at once | MUST, MUST NOT | RFC 1 §3.5, §7.1 | T9.16 |
| R13 | `Hold` records one durable hold mark per file before it returns; `Stamp` records the cut an existence commit read for the versions it covered, a refused stamp recording nothing and reading as the lost stamp; `Unhold` releases the cut, keeping what another live cut's hold still covers; `Held` reports held bytes from a maintained counter, and they count against capacity | MUST | RFC 1 §3.11 | T9.17 |
| R14 | An existence-committed version is superseded only once its successor's existence commits: until then it is not released, not dropped by repack and not offered as superseded; content at or below a live hold mark whose offloaded bit is unset is kept as a retained extent — offered in `Superseded`, and held again when the superseding record's window fails, except a reconcile-retained piece — until its offload commit is reported, its successor commits by `Stamp`, its hold is released, the superseding record syncs or its tag is forgotten | MUST, MUST NOT | RFC 1 §3.11 | T9.17 |
| R15 | A hold is released for a version when that version's offload commits; released held content nothing else holds is reclaimable as any superseded record is | invariant | RFC 1 §3.11 | T9.17 |
| R16 | Stranded extents are offered, evicted and served by none of the stranded tag's calls; `Forget` drops the tag's hold marks alongside its own rule | MUST | RFC 1 §3, epic 9a (T9.11, T9.10) | T9.17 |
| R17 | `offered_bytes`, `marked_bytes` and `released_bytes` are maintained since open, and the offload pass carries a span | MUST | RFC 1 §3.9; plan §5, epic 9 (its spans) | T9.14, T9.16 |
| R18 | J4 (offload offer), J5 (reclamation under load) and J8 (repack write amplification) run per RFC 1 §9.6's method, recorded but not gated, and the pin bounds, proposed 64 and 256, are settled by measurement | test row, bound | RFC 1 §9.6; plan §6 (proposed constants) | T9.18 |
| R19 | The model alphabet gains `Offload` and `Release` steps and the soak gains offload and release load | MUST | plan §5, epic 9; epic 12's parked rows | T9.18 |
| R20 | A bit flip in a record's body is caught on the read that would serve it, dropping or refetching by the offloaded bit, never serving other bytes | MUST | RFC 28 §4.4 | T9.18 |

## 6. Subtasks

Two independent fronts open at once: the offer machinery and the reseed-side marking. Release
needs both fronts' outputs; holds need only the offer front's; the closer runs last.

### T9.13 The frozen offer: pins, selection, `Offload`, `OffloadMany`, `Offered`

**Subtask T9.13 estimate: 8 man-days.**

Over the 5-day ceiling: the pin set lives only as long as the offer's selection does, and the
`Offered` reader cannot be tested without the assembly that gathers its extents, so selection,
pins and the reader are one piece; splitting them builds the pin bookkeeping twice.

- **Depends on:** none of this epic.
- **Covers:** R1 (its offer half), R2, R3, R4, R5, R6, R7, R8, and the unread exclusion.
- **Deliverables:**
  - `OffloadMany` over `Capture` values — the existing stubs in `offload.go` filled — with
    `Offload` built on it.
  - Offer assembly: the `Through` bound, per-extent version and stamp, `Oldest` and `Newest`,
    offset order, the prefix at `limit`, the artificial end, `widen` neighbours with their
    versions only.
  - The pin set: set on selection, counted once per segment across offers, cleared when `fn`
    returns, refused at 64 per offer and 256 journal-wide — named constants with the RFC's
    `decision:` note, settled by measurement in T9.18. The exclusion ask of 9a's selection
    predicate ("is this segment selected by a pass?"), which its T9.4 built: an offer never
    takes an extent from a repack-selected segment.
  - `Stats.PinnedSegments` from a maintained counter.
  - The frozen `Offered` reader: whole-payload verification before any byte, the reads pinned
    through 9a's claims, a superseding write or a removal during `fn` changing nothing it
    returns; an unread record excluded from every stretch, the offer trying it apart, a failed
    read leaving its extent dirty and failing no other part (the unread set's `Offered` call).
- **Acceptance criteria:** a write during the callback leaves the offered bytes and the marked
  set exactly the RFC's example in §3.3; a rotten record fails the read and is never hashed; a
  scattered dirty set from 64 KiB extents gathers at most 64 segments into one offer and offers
  the rest in later calls; repack never has a pinned segment among its candidates; the pin count
  returns to zero when the callback returns.
- **Tests:** RFC 1 §9.4 A [§3.3] "write during offload", [§3.3] "offer stops at `through`,
  per-extent stamps" with [§3.11] "lost stamp is offered", [§8.4] "a read's `asOf` against a
  change in flight" (its offer half), [§8.5] "unlink under read" and "repack under read" (their
  offer halves), §9.2's offered-edge rows; B [§3.3] "pinned segments bounded" and "pins
  bounded across offers", A [§3.3] "no pin on a segment under repack"; the seam tearing and
  losing reads under `Offered`, and holding a pass against a pinned segment.

### T9.14 `report`, incremental marking and its counters

**Subtask T9.14 estimate: 3.5 man-days.**

- **Depends on:** T9.13, whose offers and intersection it marks against.
- **Covers:** R1 (its marking half), R9, R17 (its half).
- **Deliverables:**
  - `report`: marking in O(*k* log *n*) through the index (no scan of the file's other
    extents), acceptance by intersection with what was offered, the post-`fn` refusal, the
    failed-record error path that marks nothing.
  - The offloaded record the marking appends, and the below-half-headroom rule that appends
    none; `offered_bytes` and `marked_bytes`; the `offload_pass` span. An offloaded record a
    `report` appends is not synced on write: a crash may lose it and the bits with it, the
    safe direction (RFC 28 §3.2).
- **Acceptance criteria:** the RFC's 16-block example holds: block 3 reported alone becomes
  evictable at once, block 9's failure leaves everything reported marked and the rest dirty.
- **Tests:** RFC 1 §9.4 A [§3.3] "incremental report" and B [§8.1] "removals do not wait on
  offload"; the RFC 1 §9.7 report-cost counted check (the comparison counters epic 4 maintains)
  at 150,000 extents; a report naming a neighbour or an unoffered extent refused.

### T9.15 `MarkOffloaded`, `Unmark` and the stale rule

**Subtask T9.15 estimate: 3 man-days.**

- **Depends on:** none of this epic. Independent of the offer path: it is the reseed's side, and
  the reopen rows run through 7a's rebuild, which landed.
- **Covers:** R10, R11.
- **Deliverables:**
  - `MarkOffloaded` and `Unmark`'s stubs filled: never clearing a bit, marking only what is not
    newer, the unmark record, the below-half rule shared with T9.14's.
  - The stale rule on `MarkOffloaded`: a held extent older than the ref's `oldest` dropped as a
    corrupt one is, reported stale, counting `stale_extents`.
  - The reseed-facing rows that reopen through 7a's rebuild.
- **Acceptance criteria:** after a crash the bits come back set only where the records say, never
  the reverse; a restored old segment reads stale at reseed and refetches.
- **Tests:** RFC 28 §4.2 C "bits survive restart", "reseed by version", "stale extent", A
  "unmark clears", C "version floor" (its reseed half); the conformance tests 7a parked here —
  `TestRFC28C_SourcesAgree`, `TestRFC28C_VersionFloor`, `TestRFC1C_Monotonicity` among them —
  leave the known-failure list, the `stub: MarkOffloaded` rows re-messaging as the call lands,
  their count re-read when the subtask starts.

### T9.16 `Release` and release records

**Subtask T9.16 estimate: 3.5 man-days.**

- **Depends on:** T9.14, T9.15, whose marking it requires — it refuses an unset bit, and its
  tests need evictable extents.
- **Covers:** R12, R17 (its half).
- **Deliverables:**
  - `Release`: refusal of an unset bit with no partial progress, one release record per extent,
    headroom draws, `UnreclaimedBytes`, and the arming of 9a's auto-retire once the records are
    durable.
  - `release` record liveness in 9a's tracker (it is the removal's rule, which landed); this
    subtask produces the records.
  - decision: `Release` appends every record of one call in one append and makes them durable
    with one sync, not one per extent. The RFC leaves the pattern open — §3.5 demands
    durability only before the released record's segment is unlinked — and per-extent syncs
    would spend headroom I/O no caller asked for. Overturned by a caller shown to need a
    released extent durable mid-call, before the rest append — the one contrast one sync
    cannot give.
  - `released_bytes`; the existing `Release` stub in `offload.go` filled.
- **Acceptance criteria:** a released extent reads as absent at once; its storage returns only
  with the segment's retirement; a refused call releases nothing at all.
- **Tests:** RFC 1 §9.4 A [§3.5] "refusal", [§7.1] "partial release keeps the record whole",
  [§3.11] "retained extents survive repack" (its release half), C [§3.5] "release survives
  restart" and "release record lost", B [§3.5] "freed means freed" (its release half); the
  parked reopen tests (`TestDamage_SegmentDeleted` among them) turn green.

### T9.17 Snapshot holds: the records, the lifetimes, `Superseded`

**Subtask T9.17 estimate: 7.5 man-days.**

Over the 5-day ceiling: retained lifetimes end by an offload commit reported through the offer,
so the records, the index rules and `Superseded` cannot be built against a stubbed offer without
building it twice; and a hold's own record rules are small beside them.

- **Depends on:** T9.13, T9.14, and epic 7b's T7.18 landed, which stops an open refusing a
  hold record.
- **Covers:** R13, R14, R15, R16.
- **Deliverables:**
  - `Hold`, `Unhold` and `Stamp` (the stubs in `holds.go` filled): the durable hold marks, the
    stamps with their lost-stamp refusal, `Unhold` keeping other live cuts, `Held` from a
    maintained counter with its bytes against capacity. A `Stamp`'s record is made durable by
    the file's next `Sync`, which every existence commit takes first (RFC 1 §3.11).
  - Retained-extent lifetimes over a hold: supersede under a live hold mark leaves a retained
    extent, ending by the four paths, held again only through a failed window for non-reconcile
    pieces; 9a's "always live" carry of hold records narrowed to the real liveness rule;
    `Forget`'s drop of hold marks (hooking into the landed 9a T9.10) and `Strand`'s exclusion of
    a stranded tag's extents from serve, evict and offer.
  - `Offer.Superseded`: the retained extents a live hold keeps, each with its version and stamp,
    offered for history through the file's `Through`; an overwrite of offered content never
    marked through its successor's report; a version whose stamp was lost offered with `Stamped`
    false; an offload commit releasing the hold for that version.
- **Acceptance criteria:** a cut's held content is served to `Offload` until its offload commit
  reports, whatever overwrites it meanwhile; nothing at or below a live mark with its bit unset
  is released, evicted or lost while the cut lives; `Held` is O(1), no walk.
- **Tests:** RFC 1 §9.4 A [§3.11] "retained extents survive repack" (its hold half), C [§3.8]
  "a loss survives restart" (its hold half), A [§3.4] "fill safety" and "fill sets the bit"
  (their offer halves), an overwrite-under-a-cut row pair at the conformance tier, an unhold
  row — released held content nothing else holds is reclaimed, `UnreclaimedBytes` falling with
  the retirement (R15) — and a stranded tag's extents are offered, evicted and served by none
  (R16); the `Stamp` and `Hold`
  stubs' `known.yaml` entries leave with them; `-race` over concurrent holds and
  writes.

### T9.18 The closer: model and soak steps, J4, J5, J8, bit flips, the burn-down

**Subtask T9.18 estimate: 8.5 man-days.**

Over the 5-day ceiling, but three independent pieces a team may split on demand: benchmarks, the
model and soak steps, and the flip matrix with the burn-down, in that order of size.

- **Depends on:** T9.14, T9.16, T9.17.
- **Covers:** R18, R19, R20.
- **Deliverables:**
  - J4 (≤1 µs per offered extent, index insertion ≤2 µs at 10^6), J5 (J1's p99 ≤1.5× with
    release and repack running beside it), J8 (repack write amplification:
    `repacked_bytes` per `released_bytes`, against the §7.1 ponytail's gate) and 7b's J7
    re-run on real marks, which sets its target, run on the
    reference device per RFC 1 §9.6's method, registered `manual`; the pin bounds measured
    under a journal held at its limit, with a keep-or-change decision each.
  - The reference model's alphabet extended with offload, report and release, references and
    `Compare` after every step; the model run's and the soak's parked steps (epic 12's T12.5
    alphabet and T12.6 soak load) gained them, the soak keeping its overwrites, deletes and
    truncates beside them.
  - RFC 28 §4.4's systematic bit flips in record bodies — the kinds this epic writes, `hold`,
    `unhold`, `stamp`, `offloaded`, `unmark` and `release` included — caught on the read or the
    offer that would serve it.
  - The known-failure burn-down: the entries that fail on this epic's stub messages — `stub:
    MarkOffloaded`, `stub: Offload`, `stub: Release`, `stub: Stamp`, `stub: Hold` — and the rows
    epic 12 tagged by issue, their counts re-read when the subtask starts since the list drifts,
    each removed by the subtask that turned it green and the stragglers here.
- **Acceptance criteria:** each benchmark records the raw figures, the filesystem and mount
  options, and the sync bound; each proposed constant ends measured or explicitly kept; a
  planted bug in the model's `Release` fails a seed and shrinks; the soak holds flat with
  offload running; no `known.yaml` entry names a landed 9b stub message; a flip never serves
  bytes other than the ones written.
- **Tests:** the flip matrix per record-body region on a real filesystem via the seam; the model
  over many seeds and the soak's short calibration run; the benchmarks compared with `benchstat`
  over `-count=10` on the same machine; the harness refuses a RAM-backed device; the whole suite
  green under `-race` and in the non-race allocation job.

## Order and pull requests

Two fronts from the start; the dependency graph:

- T9.13 and T9.15 start at once, neither depending on the other.
- T9.14 starts once T9.13 lands; T9.16 needs T9.14 and T9.15; T9.17 needs T9.13 and T9.14 (and
  epic 7b's T7.18 outside this epic).
- T9.18 is the closer: it needs T9.14, T9.16 and T9.17, but its three pieces may be split and
  started as their inputs land (the benchmarks after T9.14 and T9.16; the model and soak after
  T9.17).
- Longest chain: T9.13 → T9.14 → T9.17 → T9.18, with 7b's T7.18 binding T9.17 externally.

| PR | Subtasks | Man-days | After | Why together |
| --- | --- | --- | --- | --- |
| 1 | T9.13 | 8 | — | the offer machinery, the one blocker of almost everything |
| 2 | T9.15 | 3 | — | the reseed-side marking, an independent front |
| 3 | T9.14 | 3.5 | PR 1 | marking against the offer and its intersection |
| 4 | T9.16 | 3.5 | PR 1–3 | release, over marking and bits |
| 5 | T9.17 | 7.5 | PR 1, PR 3 (and 7b's T7.18 landed) | the hold records, their lifetimes and `Superseded` |
| 6 | T9.18 | 8.5 | PR 3–5 | the closer; split on demand into its three pieces |

PRs 1 and 2 are open at once; only PR 4 can overlap PR 5. A suggestion only: one PR per
subtask works too.

## Open points

- T9.17 ships only after epic 7b's T7.18 has lifted the hold, unhold and stamp refusal: until
  then an open refuses a journal holding any of those records, so a crash between `Hold` and
  the lift wedges the reopen.
- J8 has no proposed target: it is the gate of RFC 1 §7.1's ponytail, which recommends freeing
  whole records at release if repack's write amplification under an eviction-heavy load is too
  high; its first measured result decides.
- The pin bounds (64 per offer, 256 journal-wide) are settled by measurement in T9.18; an offer
  that ends at its bound often enough that blocks fall short of their target overturns them.
- `Offer`'s callback carries the carver and the uploader the engine builds; until RFC 8's second
  part lands, the conformance suite drives `fn` with in-sequence readers over the real seam.
- T9.18 re-reads the lists when it starts: epic 12's classification was taken at `9efa0702f`,
  and 7b's landing moves rows between messages.
- The subtask issues created for this epic (Step 6 of `epic-breakdown`) carry a
  `journal v2, subtask T9.x:` title prefix, as 7a's did (#4035).
- A batching `Release` caller — many extents across many files per eviction pass — is what the
  one-sync pattern of T9.16's `decision:` is built for; whether the offload-engine plan's
  eviction loop needs mid-call durability instead is its owner's to say.
