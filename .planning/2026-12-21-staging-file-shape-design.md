# Staging-file shape (RFC 28 §2.6 shape B) design proposal

**Status:** proposed for measurement; benchmark candidate, not production.
**Owner:** journal (RFC 28 §2.6, J9).
**Implementation:** `pkg/journal/journaltest/staging/` (candidate), J9 rows in
`pkg/journal/conformance/staging_j9_bench_test.go`.
**Closes:** the deferral row "the staging-file shape of J9" in
`.planning/rfc-1-journal-plan.md` §6.1.

Shape B is one file per dirty slice plus one append-only header log per
journal. Like shape A it sits behind the journal's `WriteAt`/`Sync`/`ReadAt`/
offload calls and keeps content versions and offloaded bits; unlike A it has
no segments, no catalogs, no catalog rebuild and no repack. The candidate
below exists so J9 can measure both shapes on the same workloads and the same
device. It is not wired into the node; the production journal remains the
segments shape.

## Layout

- `format` — the journal's 56-byte format file: version, journal identity,
  installation, checksum. Same bytes and semantics as the production format
  file so both shapes name the same journal.
- `header.log` — fixed 160-byte entries, one per header-only record: every
  kind of RFC 28 §2.3 except `write` and `fill` (release, truncate,
  deallocate, delete, clone target, offloaded, unmark, loss, hold, unhold,
  stamp, forget, reconcile, reconciled). Each entry carries the journal-wide
  sequence number, the record's content version, tag, file, extent and a
  fixed body (64 bytes; clone spec 56, loss 16, cut 8, reconciled 16). The
  log is appended and synced per entry; a torn tail is truncated at the first
  entry that does not verify. Dead entries are dropped by RFC 1 §7.2's live
  rules and compaction rewrites the log under a temporary name and a durable
  rename, bounded by `HeadroomRecords`.
- `slice-<16-digit-number>.slc` — one file per dirty slice: a fixed 104-byte
  header (magic, identity, file id, kind, tag, sequence number, content
  version, offset, length, mtime, payload CRC32C, header CRC32C), then the
  payload. A write or fill creates one file; its sequence number comes from
  the same journal-wide counter as the header log and its content version
  from the same version counter. The slice is written before `Sync`, synced
  by one file sync per slice and one directory sync per new slice, and is
  what a `Sync` makes durable.

## How the shape meets RFC 28 §2.6's list

| §2.6 requirement | Implementation | Tests (`pkg/journal/journaltest/staging`) |
| --- | --- | --- |
| Every record kind, header-only ones in an append-only header log of fixed-size entries, synced and bounded by live state | `format.go` encodes/decodes all header-log kinds at 160 bytes; `appendHeaderLocked` writes and syncs one entry; `entryDeadLocked` + `compactHeaderLogLocked` bound the log by live state and headroom | `TestHeaderEntryAndSliceHeaderRoundTrip`, `TestHeaderLogCompactionBoundsLiveState`, `TestHeaderOnlyAppendAtShareLimit`, `TestTornHeaderEntryTruncatedAtBadChecksum` |
| One journal-wide sequence counter in every slice header and header-log entry, with content versions of RFC 1 §4.3 | one `seq` and one version counter in `Store`; both stream into slices and entries; `Open` raises both above every recovered record | `TestWriteSyncReadReopenAndCounters` |
| Reclamation: unlink only once nothing is held, retained or offered and after the freeing record is durable; partly released slice rewritten whole-record-only into a new slice; header-log entries dropped by §7.2 | `Release`/removals append and sync the header-log record before reclaiming; whole slices unlink; `rewritePartialLocked` copies held runs to new slices, syncs and directory-syncs them before unlinking the source, charged to the repack reserve; compaction applies §7.2's live rules | `TestReleaseWholeAndPartialSlice`, `TestPartialReleaseNeedsRepackReserve`, `TestPartialReleaseRewriteSurvivesReopen`, `TestReleaseRefusesUnmarkedExtent`, `TestHeaderLogCompactionBoundsLiveState` |
| Recovery from the directory alone: torn slice files, slice files whose directory entry was not synced, torn header-log tail | `recover` truncates a torn header-log tail, verifies each slice whole and removes a torn one, replays slices and log entries in sequence order, and keeps old slices until a new one is synced so a lost directory entry leaves the old copy | `TestRecoveryTornHeaderLogTailAndSlice`, `TestRecoveryKeepsOldSliceWhenDirectoryEntryNotSynced`, `TestTornHeaderEntryTruncatedAtBadChecksum`, `TestRemovalsSurviveReopen`, `TestReopenKeepsRemovalHoles` |
| Capacity, headroom and repack reserve per share | per-share and journal byte limits in `admitSliceLocked`; header-only records draw on the journal's headroom, not a share's byte limit; partial-slice copies draw on the repack reserve until the source is unlinked | `TestCapacityPerShareAndMaxBytes`, `TestHeaderOnlyAppendAtShareLimit`, `TestPartialReleaseNeedsRepackReserve` |
| Superseded slice kept until its superseding write syncs; failed window reported once per file | writes keep the previous slice files until `Sync` succeeds; a failed sync undoes the window in reverse, restores the previous view, removes the uncommitted slices and records one report per affected file for its next `Sync` | `TestSupersededSliceKeptUntilSync`, `TestFailedSyncReportsOncePerFile`, `TestRecoveryKeepsOldSliceWhenDirectoryEntryNotSynced` |
| Offered bytes stable and verified; checks of RFC 1 §9.4 and RFC 28 §4.2 | slices are immutable and checksummed; `Offload` verifies each offered payload, copies it and pins its slices so reclamation cannot unlink or rewrite them during the callback; `ReadAt` verifies the payload before serving and never serves a corrupt byte | `TestOfferedBytesVerifiedAndPinned`, `TestOffloadPinsSliceAcrossSupersedeAndSync`, `TestCorruptSliceReadReturnsCorruptError`, `TestLossEntryMasksItsRecordAcrossReopen` |

Hold/unhold/stamp records mark slices retained and survive reopen
(`TestHoldRetainsUntilUnhold`, `TestHoldSurvivesReopen`); fills fill only
missing ranges and refuse stale versions (`TestFillFillsOnlyMissingAndRefusesStale`).

## J9 rows for both shapes

The segments side is the existing `BenchmarkJ9_SmallFileCommit`,
`BenchmarkJ1_LargeSequential`, `BenchmarkJ9_RandomOverwrites`,
`BenchmarkJ6_ReopenFromCatalogs` and `BenchmarkJ8_RepackAmplification`. The
staging side is `BenchmarkJ9_SmallFileCommitStaging`,
`BenchmarkJ9_LargeSequentialStaging`, `BenchmarkJ9_RandomOverwritesStaging`,
`BenchmarkJ9_ReopenStaging` and `BenchmarkJ9_SpaceAmplificationStaging` in
`pkg/journal/conformance/staging_j9_bench_test.go`. Both sides run on the
same `DITTOFS_BENCH_DIR`, use the same scale knobs and refuse RAM-backed
filesystems. `BenchmarkJ8_RepackAmplification` additionally reports
`allocated-per-held` (of its `UsedBytes` and `HeldBytes`), the space figure
the staging row reports as well; at the small scale the segments row's fixed
spare footprint dominates that ratio, so the space comparison is meaningful
only at the reference host's full scale.

A first local run (Apple M5, 24 GB, APFS, small scale with the env overrides
below, one count of one iteration each) is recorded in
`docs/internals/journal-bench-results.md` under "Davide's MacBook". It is a
developer-box run and decides nothing: the gate needs the reference host at
full scale, ten counts, both shapes in one run. The rows are manual-tier like
the rest of J9 and are selected by `journal-bench` and
`journal-bench-data`'s patterns.

## Ceilings of the candidate

- One mutex; the candidate is built for the three J9 workloads, not for
  16-stream throughput parity.
- No spare files or cancellable pool: a slice is a file created on the write
  path; the shape's cost is one file sync per slice plus one directory sync
  per new slice, as §2.6 predicts.
- Header-log compaction runs inline when the headroom bound would be passed.
- This package is a benchmark candidate and is not imported by the node.
