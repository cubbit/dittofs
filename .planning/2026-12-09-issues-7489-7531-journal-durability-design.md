# Design — journal unmark durability and the forget/re-append gate (#7489, #7531)

Approaches approved in conversation on 2026-12-09. This document is the
implementation contract; it is committed before the plan and the code.

## Intent

Close two journal windows that can lose the only copy of data or resurrect a
forgotten file, without opening follow-up issues. The work lands together on
`fix/7489-7531-journal-durability`, with regression tests that fail on the
unfixed code and RFC text that states the resulting contract.

## Goals

- `Unmark` returns nil only once every unmark record it appended is durable.
  A crash after that return cannot resurrect the cleared offloaded bit.
- A failed `Unmark` append or durability wait is retryable: the retry writes a
  fresh record for every extent whose bit it cleared, rather than returning
  nil over an unrecorded clear.
- `Release` stays refused while an `Unmark` is waiting for durability, and the
  wait never holds the file append domain.
- A forget's liveness snapshot names every segment that can hold a record of
  its tag below the forget's sequence number, including copies made by failed
  window and held-copy re-appends.
- A forget that cannot become durable re-admits the re-appends it held; a
  durable forget settles them without writing a copy.
- RFC 1, RFC 28 and RFC 8 state the same contracts as the code.

## Non-goals

- `MarkOffloaded` stays asynchronous. Losing its record loses an offload bit,
  the safe direction (a redundant re-offload), and it is not the report path.
- The engine's reseed and eviction loops are not built on `develop`; this
  change does not implement them. It keeps RFC 8's reseed gate for device tail
  loss and stale-ref reconciliation.
- No new on-disk record kind and no recovery format change.
- No follow-up issues. Findings that belong to these two contracts are fixed
  in this branch.

## Constraints

- No mocks or stubs beyond the repository's three permitted test-double kinds.
- Deterministic tests: no `time.Sleep`, no fixed ports, and every new test is
  observed failing on its assertion before the fix lands.
- `WaitDurable` is never called with a file append domain held.
- Source comments describe behaviour and carry no issue/PR/plan identifiers.
- One branch, signed commits, one PR closing both issues.

## Approaches

### #7489 — durable `Unmark`

Chosen: make `Unmark` durable-before-return and make its retry explicit.
`MarkOffloaded` remains asynchronous.

Rejected: ratify the asynchronous contract in the RFCs only. It is cheaper,
but leaves the failed-append retry bug and makes every caller responsible for
the window in which eviction can drop the only local copy.

### #7531 — provisional forget gate

Chosen: stop new content re-appends of the tag before the forget's snapshot,
wait for re-appends already in flight, and re-admit deferred records if the
forget fails. The snapshot is taken after the gate is armed, so every segment
that can hold a below-sequence copy is named.

Rejected: let the copies land and extend `ForgetSet` after the durable return.
That requires tracking every raced copy through ledger, window, lost and
carried placements, and extending every live placement of the forget record.
It has more ways to miss a segment than preventing the copy has.

## Design

### #7489 — `Unmark` acknowledgement and retry

`Core.Unmark` keeps the current clear-first order, so a concurrent `Release`
sees an unset bit and refuses for the whole operation:

1. Serialize `Unmark` calls per file with a small shard of mutexes. The shard
   is held across the durability wait; it is not the file append domain.
2. Under the file append domain, clear each extent's bits through
   `index.Unmark` and append its unmark record through `appendHeader`,
   collecting the last record's location. Refund the headroom draw when no
   record is appended.
3. Release the file append domain, then call `WaitDurable` on the last
   location. Records of one file share one append stream, and a roll makes the
   segment it leaves durable, so the last location covers the call's earlier
   records.
4. On nil, clear any pending retry state. On an append or wait error, keep a
   pending entry naming every extent whose bit was cleared and the version its
   record must carry, and return the error.

A retry first appends fresh records for the pending extents, then processes
the extents the caller named. Fresh records are used instead of waiting on old
locations because a failed location may be lost, not merely slow; duplicate
unmark records are harmless. The pending map is keyed by `FileID`, holds only
failed calls, and is cleared on success. The per-file shard avoids a mutex per
file and keeps unrelated files independent except for hash collisions.

The wait is not context-cancellable, matching `Forget`'s durability wait. A
caller that sees an error must retry or reseed; the in-memory bits stay clear,
which is the safe direction for eviction.

`MarkOffloaded` is unchanged. Its public contract remains asynchronous, and a
lost mark costs a redundant offload rather than the only local copy.

### #7531 — provisional forget gate

`Durability` gains a small gate beside its existing `forgets` map:

- `forgetMu` protects a `provisional` set and the in-flight re-append table.
- `admitReappend(tag, seq)` answers `proceed`, `deferred`, or `forgotten`.
  A durable forget covering the record answers `forgotten`; a provisional
  forget answers `deferred`; otherwise the caller is counted in flight and
  must call `reappendDone(tag)`.
- `BeginForget(tag)` sets the provisional mark and waits for the in-flight
  count to reach zero. New re-appends of the tag defer; re-appends of other
  tags proceed.
- `NoteForgotten(tag, seq)` stores the final sequence, clears the provisional
  mark, and wakes the workers. `AbortForget(tag)` clears the mark and wakes
  them without a final sequence.

`reappendEntry` consults the gate only for content records. A deferred record
returns a private sentinel, leaves its window entry untouched, and stops that
window's pass without logging a storage error; later windows keep their order.
A forgotten record takes the existing `settleForgotten` path. A proceeding
record calls `reappendDone` after its append and repoint bookkeeping, so the
forget's wait covers both the bytes and the index move.

`reappendHeld` takes the same gate. A deferred held copy stays held for the
next pass; a forgotten one is let go without a copy, because the forget owns
the record.

`Core.Forget` arms the gate after taking the forgetting mark and before its
census, barrier, and snapshot. It defers `AbortForget` on every failure return.
After the wait, no new copy of the tag can appear, and every in-flight copy has
completed `Set.AddRecord` at append time, so the existing `c.set.Snapshot()`
names its segment. No reclaim tracker or carry change is needed.

After the forget record is durable, `NoteForgotten` makes deferred records
settle without copies. If the record cannot be appended or made durable, the
deferred abort clears the gate and wakes the workers, which re-admit the
records. `Forget`'s existing failure semantics are otherwise unchanged.

A test-only `afterReappend(tag, copied, seg)` seam reports whether a content
re-append copied or deferred, and the segment of a copy, so the integration
test can release the forget at the exact interleaving without sleeps.

## Tests

### #7489

- Conformance: make the offloaded record durable, call `Unmark` with no later
  `Sync`, crash, and assert the bit is still clear. This fails on the current
  code.
- Conformance: fail the first or second unmark append, retry, crash, and assert
  every cleared bit stays clear. This covers the pending retry and the
  multi-extent partial append.
- Conformance: park `Unmark` at its durability sync, assert `Release` is
  refused while the call waits, then release the sync and assert nil.
- Existing unmark, damage, read-only, and signature tests remain green.

### #7531

- Durability unit tests: the gate defers under a provisional forget, resumes
  after `AbortForget`, settles after `NoteForgotten`, and `BeginForget` waits
  for an in-flight re-append.
- Root journal integration test: hold retirements, park the forget at its
  durability sync, fail the content segment's sync, and wait for the
  `afterReappend` observation. On the unfixed code the copy is made outside
  the snapshot; with the gate it defers. Retire the original snapshot
  segments, assert the forget record still holds its home, then crash/reopen
  and assert the forgotten file is absent.
- Existing forget-window, forget-liveness, and re-append tests remain green.

### Verification

- Targeted `go test` for `./pkg/journal/internal/durability`,
  `./pkg/journal/internal/datapath`, `./pkg/journal/internal/reclaim`, and
  `./pkg/journal`.
- `go test -race` over the same packages.
- `go test -tags=journal_conformance ./pkg/journal/conformance` targeted rows,
  then `test/harness/bin/dt run journal-conformance`.
- `test/harness/bin/dt run unit`.
- `go vet ./...` and `go fmt ./...` on the changed packages.

## Documentation

- RFC 1 §3.3: `Unmark` is durable on nil return; `MarkOffloaded` is not.
  §5.1 gains the unmark ordering rule. The `Forget` section, §7.2 liveness,
  and §8.4 atomicity describe the provisional gate and the snapshot it makes
  complete.
- RFC 28 §3.2: an unmark whose call returned survives; a crash before return
  can leave the earlier bit standing; reseed still handles device tail loss
  and stale refs. The unmark check row no longer implies an extra `Sync` is
  required.
- RFC 8 §2.5 and §10.4: `Unmark`'s nil return is durable, while reseed remains
  mandatory for tail loss and for re-deriving no-ref/destroyed-material bits.
- Source comments and `decision:`/`ponytail:` markers are updated where the
  old ceiling was the race being fixed.

## Rollout

Two signed commits on `fix/7489-7531-journal-durability`: the durable `Unmark`
first, then the forget gate. One PR closes #7489 and #7531. No follow-up
issues are opened.