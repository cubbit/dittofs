# Design — journal unmark durability and the forget/re-append ledger (#7489, #7531)

Approaches approved in conversation on 2026-12-09. The #7531 design was
revised after an adversarial review found a deadlock in the initially
approved provisional gate; the revised design is recorded here.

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
- Re-appends keep their ordering and Sync behaviour: they are never deferred
  behind a forget.
- A forget record whose `Forget` failed is not re-appended at runtime, so it
  cannot bind after the caller was told it failed; the caller retries the
  uncertain outcome until it returns nil.
- Two forgets in flight never clear each other's collection or ledger.
- A durable newer forget's home does not stay in an older same-tag snapshot,
  while a pending newer one stays until completion, so two forget homes cannot
  hold each other live.
- A forget record does not hold its own home segment live, and two
  placements of one forget identity do not hold each other's homes live:
  one confirmed primary holds the unconfirmed homes, and every other
  placement holds none of them.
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
`MarkOffloaded` remains asynchronous. `Unmark` waits for every record it
appended, not just the last: records of one call can land in different
segments, and an earlier one may be in a failed window while a later one is
already durable. A retry re-clears each pending extent under the file append
domain before it appends, and writes the record at the highest version the
re-clear changed, so a `MarkOffloaded` between the attempts cannot leave
memory and recovery disagreeing.

Rejected: ratify the asynchronous contract in the RFCs only. It is cheaper,
but leaves the failed-append retry bug and makes every caller responsible for
the window in which eviction can drop the only local copy.

### #7531 — re-append ledger and pending `ForgetSet`

Chosen: let re-appends proceed, record the segments of content re-appends
while a forget is between its snapshot and durable return, and extend the
forget record's liveness with that ledger before the forget drops the tag.

Rejected: a provisional gate that defers re-appends. A same-tag content record
can share the zero-file stream with the forget record, so a deferred entry can
block the forget record's own window. Stopping later windows then deadlocks
`Forget`; continuing them violates the re-append ordering invariant.

Rejected: extend `ForgetSet` without a pending hold. The forget record can
become droppable and retire between its durable return and the extension.
The pending hold keeps it live until the extension is complete.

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

### #7531 — re-append ledger and pending `ForgetSet`

`Durability` gains a gate and a per-tag ledger:

- `forgetGate sync.RWMutex` orders re-appends against forget transitions, and
  `ledgerMu` serializes the ledger's appends. A content re-append holds the
  read side across its `forgotten` check and its append. `BeginForget`,
  `NoteForgotten`, `CancelForget`, and `FailForget` take the write side.
  Collection and the ledger are per-tag maps, and each forget operation
  touches only its own tag: two forgets in flight cannot clear or drain each
  other's state.
- `BeginForget(tag)` runs after `Forget`'s barrier and immediately before its
  snapshot. Taking the write side waits for re-appends already in their
  check+append critical section; their `Set.AddRecord` has run, so the
  snapshot sees their segments. It then enables collection for the tag.
- A content re-append that appends while collection is on records
  `{segment, sequence}` in the tag's ledger. It releases the read side before
  its repoint, so the forget never waits on index bookkeeping.
- `CommitForget(tag, seq, apply)` runs after the forget record is durable.
  Under the write gate it stores the final sequence, stops collection,
  clears the older failed attempts' suppressions, takes the ledger, and calls
  `apply` with the segments whose sequence is below the forget's while the
  gate is still held. A window re-append therefore cannot observe the runtime
  mark before the tracker has the ledger. If `apply` answers false, the
  previous mark, suppressions, collection and ledger are restored before the
  gate opens. `NoteForgotten(tag, seq)` is the no-failure wrapper used by the
  tests. Later re-appends of covered records take the existing
  `settleForgotten` path.
- `CancelForget(tag)` discards collection and the ledger. `FailForget(tag,
  seq)` discards them too, activates the failed sequence's suppression after
  its write gate has drained in-flight re-appends, and leaves it suppressed;
  only a successful `NoteForgotten` clears it.

`Core.Forget` registers its record with `RegisterForgetPending`, not the
closed `RegisterForget`. The pending flag keeps the record live while its
snapshot is empty or being extended. `Forget` calls
`CompleteForget(forgetRec, ledgerSegments, durableLoc)` from `CommitForget`'s
callback, before the epoch bump, index drop, and `Set.ForgetTag`.

`CompleteForget` applies to every live placement of the same forget identity
(tag and sequence), because repack may have carried the record. It confirms
the placement the durable wait followed, clears the pending flags, applies
the primary rule, adds the ledger segments, and drops a placement whose
snapshot is empty. It returns false when no registered placement is the one
the wait followed and none was already confirmed; `Forget` then suppresses
the record, abandons its placements and returns an error rather than
acknowledge a forget whose durable copy liveness cannot name. A placement
whose snapshot empties while it is unconfirmed is safe to drop because the
confirmed primary holds its home. `SegmentRetired` leaves a pending forget
registered when its snapshot empties; `forgetTaken` clears the pending flag.

Placements of one forget identity (tag and sequence) never hold each other
live. Exactly one confirmed placement — the durable primary, the one a
successful wait followed — holds every unconfirmed placement's home in its
snapshot, and every other placement excludes all same-identity homes. A
placement is confirmed when `WaitDurableAt` followed it or when repack's wait
for a carried copy completed. The primary is the confirmed placement with the
lowest location, so the choice is stable and a new primary is promoted when
one leaves. This keeps one durable copy alive until every unsynced copy's
home has retired, while no two placements hold each other. The rule is
applied at registration, carry, completion, confirmation and open, so it is
independent of registration order and of the order in which a ledger segment
is learned.

A failed window's re-appended header-only record is registered at its new
home. The durability layer reports the old and new places to the tracker,
which clones the original Rec — with the flags its drop rule needs — from its
placement index and moves the live registration to the copy. The failed
original is not a fallback: leaving both placements would let the identity
class's two-segment rule make the durable copy weightless while the failed
one survives. A confirmed forget source is the exception, because it is
already durable and can stay beside its unconfirmed copy. A re-append that
reaches the tracker before the append's caller registers the original leaves
its new place in a pending map and pins the copy's segment, so the copy can
neither retire nor be lost to that race. The caller consumes the handoff and
registers the copy in the same registry-lock hold, never registering the
failed original first; a chained re-append is moved under the same hold. The
pin is released once the copy's registration lands. An append that fails
after its bytes reached the stream calls `AbandonReappend`: the failed place
and every handoff connected to it are tombstoned and dropped, their pins are
released, and a later re-append of that record or its copies is let through
without a handoff. Tombstones leave when their segment retires. A pending
entry whose original never registers is dropped when the copy's segment
retires.

Repack carries the pending state atomically: `CarryForget(src, cp)` clones the
source's snapshot and pending flag and registers the copy under one registry
lock. A completion therefore cannot interleave between the clone and the
registration: a copy made before completion is extended by that completion,
and one made after it starts from the completed snapshot. A source that is not
registered is skipped.

A durable newer forget's placement segments are removed from older same-tag
forgets' snapshots and buckets, and an older snapshot never gains a durable
newer forget's placement segment. A pending newer forget is not treated as
covering the older one until `CompleteForget` clears its pending flag: until
then its home may stay in the older snapshot, which is conservative and cannot
drop the older record early. Completion removes the now-durable placements
from the older snapshots; carrying a pending forget leaves them, carrying a
durable one removes them, and open applies the rule in both directions. The
newer record covers the older one's records in that segment, so leaving a
durable newer home in the older snapshot would let two forget homes hold each
other live forever.

#### Failed forget records

Suppression is armed, never active before the append. `FailForget(tag, seq)`
activates it only after `WaitDurable` has answered and its write gate has
drained in-flight re-appends; a runtime window re-append of that forget record
is then settled without a copy. Activating it earlier would settle the record
while `Forget` is still waiting for it, and `WaitDurable` treats a lost record
as pending while the journal takes writes, so the forget would hang.

- `FailForget` activates the suppression, clears the tag's collection and
  ledger, and leaves the failed sequence suppressed. If `CompleteForget`
  cannot confirm the durable placement, `CommitForget` has already restored
  the prior runtime mark, the older suppressions, the collection and the
  ledger, so windows keep treating the tag's content as live for the caller's
  retry and no re-append acted on the unconfirmed mark.
- `NoteForgotten` clears the suppression on success: the record is durable,
  and a later re-append is legitimate. It also clears every older failed
  attempt of the tag, because a durable forget at a higher sequence covers
  them and their re-appends can no longer change recovery.
- `CancelForget` discards collection and the ledger and leaves the suppression
  alone. An append that failed may still have left bytes, and only a
  successful `NoteForgotten` clears the mark.

A failed `Forget` abandons every placement of its record, including a copy a
repack carried while it was pending, so no placement stays pending forever.
Older same-tag snapshots deliberately keep the failed record's home until it
retires: the failed record may still hold records below an older forget, and
the older forget must not drop while that home stands.

A failed `Forget` is an uncertain outcome, not a retraction. A record that
survives to a reopen is applied by recovery, which rebuilds its liveness from
the records actually on disk; the caller **MUST** retry the forget until it
returns nil. The runtime re-append is suppressed, so the record cannot bind
behind the caller's back while the journal runs.

#### Test seams

`afterReappend(tag, seg)` reports a content copy's segment, and
`beforeReappendAppend(tag)` parks a re-append before its gate/append. Together
they let the integration test place a copy after the forget's snapshot and
before `NoteForgotten` without sleeps.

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

- Durability: the ledger collects per tag and only while armed,
  `NoteForgotten` returns only segments below its sequence, `CancelForget`
  discards it, `FailForget` touches only its own tag and activates the
  suppression, and a suppressed forget record is settled rather than
  re-appended. A one-shot sync failure of the forget record heals by
  re-append, so `Forget` returns nil; a read-only failure returns an error
  without hanging.
- Reclaim: a pending forget is not droppable and is not taken when its
  snapshot empties; `CompleteForget` extends every placement and drops an
  empty one; `RegisterForget` excludes `rec.Seg`; a durable newer forget's
  home leaves an older same-tag snapshot, a pending one stays until
  completion, and `CompleteForget` and `CarryForget` do not re-add it;
  `CarryForget` skips an unregistered source.
- Root journal integration: hold retirements, park a content re-append before
  its append, run `Forget` through its snapshot to the durability wait, then
  release the re-append. On the unfixed code the copy is outside the snapshot;
  with the ledger it joins the pending `ForgetSet`. Retire the original
  snapshot segments and assert the forget home is still held; retire the
  copy's segment and assert the home can retire; crash/reopen and assert the
  forgotten file is absent.
- Existing forget-window, forget-liveness, and re-append tests remain green.

### Verification

- Targeted `go test` for `./pkg/journal/internal/durability`,
  `./pkg/journal/internal/datapath`, `./pkg/journal/internal/reclaim`, and
  `./pkg/journal`.
- `go test -race` over the same packages.
- `go test -tags=journal_conformance ./pkg/journal/conformance` targeted rows,
  then `test/harness/bin/dt run journal-conformance`.
- `test/harness/bin/dt run unit`.
- `go vet ./...` and `go fmt` on the changed packages.

## Documentation

- RFC 1 §3.3: `Unmark` is durable on nil return; `MarkOffloaded` is not.
  §5.1 gains the unmark ordering rule. The `Forget` section, §7.2 liveness,
  and §8.4 atomicity describe the per-tag re-append ledger, the pending
  liveness hold, completion before the drop, failed-forget suppression and its
  uncertain-outcome retry contract, and the rule that keeps a newer forget's
  home out of an older same-tag snapshot.
- RFC 28 §3.2: an unmark whose call returned survives; a crash before return
  can leave the earlier bit standing; reseed still handles device tail loss
  and stale refs. The unmark check row no longer implies an extra `Sync` is
  required.
- RFC 8 §2.5 and §10.4: `Unmark`'s nil return is durable, while reseed remains
  mandatory for tail loss and for re-deriving no-ref/destroyed-material bits.
- Source comments and `decision:`/`ponytail:` markers are updated where the
  old ceiling was the race being fixed.

## Rollout

Three signed commits on `fix/7489-7531-journal-durability`: the durable
`Unmark`, the re-append ledger and pending `ForgetSet`, then the failed-forget
suppression and integration coverage. One PR closes #7489 and #7531. No
follow-up issues are opened.