# Journal Durability Fixes (#7489, #7531) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `Unmark` durable-before-return with a retry-safe acknowledgement, and keep failed-window and held-copy re-appends from escaping a forget's liveness snapshot without deferring them.

**Architecture:** `Unmark` clears bits first for eviction safety, appends under the file append domain, then waits for durability without that domain; a per-file pending entry makes a failed call retryable with fresh records. For forgets, content re-appends proceed normally but record their segments in a per-tag ledger while collection is armed; the forget record is registered pending, and `CompleteForget` folds the ledger into every live placement's `ForgetSet` before the tag drops. A failed forget's record is suppressed before append so it cannot bind at runtime.

**Tech Stack:** Go, `pkg/journal`, `pkg/journal/internal/{datapath,durability,reclaim}`, `journaltest/kit`, the `journal_conformance` build tag.

**Spec:** `.planning/2026-12-09-issues-7489-7531-journal-durability-design.md`

## Global Constraints

- No mocks or stubs beyond the three kinds `CLAUDE.md` permits.
- No `time.Sleep` in tests; synchronise on channels, wait groups, or the condition itself, with one generous timeout only as a backstop.
- Every new regression test is observed failing on its assertion before the production fix lands.
- `WaitDurable` is never called with a file append domain held.
- Source comments describe behaviour only: no issue, PR, plan, or task identifiers.
- Signed commits (`git commit -S`); one branch; one PR closing both issues; no follow-up issues.
- Worktree: `~/dittofs-worktrees/7489-7531-journal-durability` on `fix/7489-7531-journal-durability`.

## Review Focus

1. **Partial unmark append:** the first extent's record lands, the second fails; the retry must write both records, not return nil over the cleared bits.
2. **Unmark wait locking:** a `Release` issued while `Unmark` waits must be refused, not blocked on the file append domain.
3. **Both re-append paths:** the ledger must cover `reappendEntry` and `reappendHeld`; covering only failed windows leaves the held-copy path outside the `ForgetSet`.
4. **Failed forget:** its record must not be re-appended at runtime, while content re-appends resume and the collection/ledger is discarded.
5. **Pending liveness:** a forget registered pending must survive an emptied snapshot and a repack carry, `CompleteForget` must extend every placement, and `rec.Seg` must never be in its own snapshot.

---

### Task 1: `Unmark` is durable before return and retry-safe (#7489)

**Files:**
- Modify: `pkg/journal/internal/datapath/core.go` (Core fields)
- Modify: `pkg/journal/internal/datapath/offload.go:208-255` (`Core.Unmark`, pending helpers)
- Modify: `pkg/journal/offload.go:184-194` (public `Unmark` contract)
- Modify: `pkg/journal/conformance/rfc28_a_test.go` (new regression rows)
- Modify: `pkg/journal/conformance/damage_kinds_test.go:308-317` (stale decision marker)
- Modify: `docs/internals/rfcs/rfc-1-journal.md` (§3.3 and §5.1)
- Modify: `docs/internals/rfcs/rfc-28-journal-format.md` (§3.2 and the unmark check row)
- Modify: `docs/internals/rfcs/rfc-8-engine.md` (§2.5 and §10.4)

**Interfaces:**
- Consumes: `Core.appendHeader`, `Core.headroom`, `Core.index`, `Core.dur.WaitDurable`, `Core.domains`, `core.FileID`, `core.Extent`, `core.Version`.
- Produces:
  - `type pendingUnmark struct { extent core.Extent; version core.Version }`
  - Core fields `unmarkShards [unmarkShardCount]sync.Mutex`, `unmarkMu sync.Mutex`, `unmarkPending map[core.FileID][]pendingUnmark`, with `const unmarkShardCount = 64`.
  - `func (c *Core) lockUnmark(id core.FileID) func()`
  - `func (c *Core) pendingUnmarks(id core.FileID) []pendingUnmark`
  - `func (c *Core) setPendingUnmarks(id core.FileID, p []pendingUnmark)`
  - `func (c *Core) Unmark(ctx context.Context, s *Share, id core.FileID, extents []core.Extent) error` — nil only after the appended records are durable.

- [ ] **Step 1: Write the two red conformance tests**

Add to `pkg/journal/conformance/rfc28_a_test.go`:

```go
// TestRFC28A_UnmarkIsDurableBeforeReturn: an unmark whose call returned
// survives a crash with no later Sync; the bit stays clear.
func TestRFC28A_UnmarkIsDurableBeforeReturn(t *testing.T) {
	f := journaltest.New(t)
	h := f.Share(0)
	a := writeSynced(t, f, 0, 0, 0, 64<<10)
	mark(t, h, a.id, a.extent, a.version)
	syncFiles(t, h, a.id) // the offloaded record is durable; only the unmark is in question
	if err := h.Unmark(t.Context(), a.id, []journal.Extent{a.extent}); err != nil {
		t.Fatalf("Unmark: %v", err)
	}
	f.Crash()
	h = f.Share(0)
	if entryAt(t, f, a.id, 0).Offloaded {
		t.Fatal("the offloaded bit stands after a crash following Unmark's nil return, want it clear: the unmark record was not durable")
	}
}

// TestRFC28A_UnmarkRetryAfterAppendFailure: a failed append leaves the bits
// clear in memory, and the retry must write the records rather than answer
// nil over an unrecorded clear. write_2 fails the second of two extents.
func TestRFC28A_UnmarkRetryAfterAppendFailure(t *testing.T) {
	for _, failOn := range []int{1, 2} {
		t.Run(fmt.Sprintf("write_%d", failOn), func(t *testing.T) {
			f := journaltest.New(t)
			h := f.Share(0)
			a := writeSynced(t, f, 0, 0, 0, 64<<10)
			b := writeSynced(t, f, 0, 0, 64<<10, 64<<10)
			mark(t, h, a.id, a.extent, a.version)
			mark(t, h, b.id, b.extent, b.version)
			syncFiles(t, h, a.id)

			rule := kit.FailingFrom(kit.OpWrite, "*", failOn, 1, syscall.EIO)
			rule.Caller = "*datapath.(*Core).Unmark*"
			if err := f.Seam.Schedule(rule); err != nil {
				t.Fatalf("Schedule: %v", err)
			}
			exts := []journal.Extent{a.extent, b.extent}
			if err := h.Unmark(t.Context(), a.id, exts); err == nil {
				t.Fatal("the faulted Unmark answered nil, want its append refused")
			}
			if entryAt(t, f, a.id, 0).Offloaded || entryAt(t, f, b.id, 64<<10).Offloaded {
				t.Fatal("an extent's bit stands after the failed Unmark, want both clear in memory")
			}
			if err := h.Unmark(t.Context(), a.id, exts); err != nil {
				t.Fatalf("the retry: %v", err)
			}
			f.Crash()
			h = f.Share(0)
			if entryAt(t, f, a.id, 0).Offloaded || entryAt(t, f, b.id, 64<<10).Offloaded {
				t.Fatal("an offloaded bit stands after the retry and a crash, want both clears durable")
			}
		})
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test -tags=journal_conformance ./pkg/journal/conformance \
  -run '^TestRFC28A_Unmark(IsDurableBeforeReturn|RetryAfterAppendFailure)$' -count=1 -v
```

Expected: both fail. The first finds the bit set after the crash. The retry row answers nil on the retry, then finds the bits set after the crash.

- [ ] **Step 3: Implement durable, retry-safe `Unmark`**

In `core.go`, add the shard array, pending mutex/map, and `unmarkShardCount`. In `offload.go`:

- `lockUnmark` hashes `id.Bytes()` into the shard array and returns the unlock.
- `pendingUnmarks` returns a copy under `unmarkMu`; `setPendingUnmarks` stores or deletes under `unmarkMu`.
- `Unmark` validates as today, takes `lockUnmark`, re-checks the tag, loads pending entries, takes the file append domain, appends fresh records for pending entries, then clears/appends the requested extents, releases the domain, and calls `WaitDurable(last)`.
- Every append/wait error stores the union of prior pending entries and every extent cleared in this call (with its `Marked.Newest` version) before returning.
- A nil wait clears the pending entry. An empty location with no pending entries is a nil no-op.
- Keep `MarkOffloaded` asynchronous and add a `decision:` marker explaining that losing its record is the safe direction.

- [ ] **Step 4: Run the tests to verify they pass**

Run the Step 2 command. Expected: PASS.

- [ ] **Step 5: Add the concurrent-release regression test**

Add to `pkg/journal/conformance/rfc28_a_test.go`:

```go
// TestRFC28A_UnmarkWaitDoesNotBlockRelease: while Unmark waits for its
// record, the cleared in-memory bit must refuse Release, and the wait must
// not hold the file append domain.
func TestRFC28A_UnmarkWaitDoesNotBlockRelease(t *testing.T) {
	f := journaltest.New(t)
	h := f.Share(0)
	a := writeSynced(t, f, 0, 0, 0, 64<<10)
	mark(t, h, a.id, a.extent, a.version)
	syncFiles(t, h, a.id)

	hold := f.Seam.Hold(t, kit.OpSync, "*")
	done := make(chan error, 1)
	go func() { done <- h.Unmark(t.Context(), a.id, []journal.Extent{a.extent}) }()
	select {
	case <-hold.Reached():
	case err := <-done:
		t.Fatalf("Unmark returned before its record was durable: %v", err)
	}
	wantRelease(t, h, a.id, a.extent, false)
	hold.Release()
	if err := <-done; err != nil {
		t.Fatalf("Unmark: %v", err)
	}
}
```

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test -tags=journal_conformance ./pkg/journal/conformance \
  -run '^TestRFC28A_Unmark' -count=1 -v
```

Expected: PASS, including the existing `TestRFC28A_UnmarkClears`.

- [ ] **Step 6: Update the public contract and RFCs**

- `pkg/journal/offload.go`: `Unmark` says it waits for its records; `MarkOffloaded` remains explicitly asynchronous.
- RFC 1 §3.3: distinguish the two acknowledgements; §5.1 adds the rule that `Unmark`'s record is durable before a nil return, because a resurrected bit can let eviction drop the only copy.
- RFC 28 §3.2: replace "An unmark is safe in every case"; state that a returned unmark is durable, a crash before return can leave the bit standing, and reseed still handles tail loss/stale refs. Update the unmark check row so it does not imply an extra `Sync` is required.
- RFC 8 §2.5 and §10.4: `Unmark`'s nil return is durable; reseed remains mandatory for tail loss and for re-deriving no-ref/destroyed-material bits.
- `damage_kinds_test.go`: replace the marker that says the async ruling would overturn the unproven-unmark row; the row still covers a crash before return and a lost synced tail.

- [ ] **Step 7: Verify and commit**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
gofmt -w pkg/journal/internal/datapath/core.go pkg/journal/internal/datapath/offload.go pkg/journal/offload.go pkg/journal/conformance/rfc28_a_test.go pkg/journal/conformance/damage_kinds_test.go
go test ./pkg/journal/internal/datapath ./pkg/journal -count=1
go test -tags=journal_conformance ./pkg/journal/conformance -run 'Unmark|MarkOffloaded' -count=1
go vet ./pkg/journal/internal/datapath ./pkg/journal/conformance
```

Expected: all PASS.

```bash
git add pkg/journal/internal/datapath/core.go pkg/journal/internal/datapath/offload.go pkg/journal/offload.go pkg/journal/conformance/rfc28_a_test.go pkg/journal/conformance/damage_kinds_test.go docs/internals/rfcs/rfc-1-journal.md docs/internals/rfcs/rfc-28-journal-format.md docs/internals/rfcs/rfc-8-engine.md
git commit -S -m "fix(journal): make Unmark durable before returning (#7489)"
```

---

### Task 2: Re-append ledger and failed-forget suppression (#7531)

**Files:**
- Modify: `pkg/journal/internal/durability/sync.go:242-250,300-312` (gate, ledger, suppression, test hooks)
- Modify: `pkg/journal/internal/durability/reappend.go:103-255,351-453,522-567` (ledger, suppression, both re-append paths)
- Modify: `pkg/journal/internal/durability/holds.go:418-445` (`moveHeld` handles a forgotten held record)
- Modify: `pkg/journal/internal/datapath/core.go` (`SetAfterReappend`, `SetBeforeReappendAppend` forwarders)
- Modify: `pkg/journal/internal/durability/reappend_forgotten_test.go` (ledger and suppression tests)

**Interfaces:**
- Consumes: `segment.Written`, `core.ShareTag`, `core.Seq`, `core.SegmentID`, `format.KindForget`, `stream.wake`, `Durability.workers`.
- Produces:
  - `type reappendRecord struct { seg core.SegmentID; seq core.Seq }`
  - `type forgetID struct { tag core.ShareTag; seq core.Seq }`
  - `var errTagForgotten`
  - Durability fields `forgetGate sync.RWMutex`, `ledgerMu sync.Mutex`, `collect map[core.ShareTag]bool`, `reappendLedger map[core.ShareTag][]reappendRecord`, `suppressedForgets map[forgetID]struct{}`, `afterReappend func(core.ShareTag, core.SegmentID)`, `beforeReappendAppend func(core.ShareTag)`.
  - `func (d *Durability) BeginForget(tag core.ShareTag)`
  - `func (d *Durability) CancelForget(tag core.ShareTag)`
  - `func (d *Durability) FailForget(tag core.ShareTag, seq core.Seq)`
  - `func (d *Durability) NoteForgotten(tag core.ShareTag, seq core.Seq) []core.SegmentID`
  - `func (d *Durability) SuppressForget(tag core.ShareTag, seq core.Seq)`
  - `func (d *Durability) forgetSuppressed(tag core.ShareTag, seq core.Seq) bool` — caller holds `forgetGate` for reading.
  - `func (d *Durability) recordReappend(tag core.ShareTag, seq core.Seq, seg core.SegmentID)` — caller holds `forgetGate` for reading.
  - `func (d *Durability) settleSuppressed(st *stream, w *window, e entry)`
  - `func (d *Durability) SetAfterReappend(f func(core.ShareTag, core.SegmentID))`
  - `func (d *Durability) SetBeforeReappendAppend(f func(core.ShareTag))`
  - `func (c *Core) SetAfterReappend(f func(core.ShareTag, core.SegmentID))`
  - `func (c *Core) SetBeforeReappendAppend(f func(core.ShareTag))`

- [ ] **Step 1: Write the ledger and suppression tests**

Add to `pkg/journal/internal/durability/reappend_forgotten_test.go` (adding `slices` to its imports):

```go
func TestForgetLedgerReturnsOnlySegmentsBelowTheForget(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	d.forgetGate.RLock()
	d.recordReappend(tag, 5, core.SegmentID(101))
	d.recordReappend(tag, 15, core.SegmentID(102))
	d.forgetGate.RUnlock()
	got := d.NoteForgotten(tag, 10)
	if len(got) != 1 || got[0] != core.SegmentID(101) {
		t.Fatalf("NoteForgotten segments = %v, want [101]", got)
	}
}

func TestCancelForgetClearsTheLedger(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	d.forgetGate.RLock()
	d.recordReappend(tag, 5, core.SegmentID(101))
	d.forgetGate.RUnlock()
	d.CancelForget(tag)
	d.forgetGate.RLock()
	n := len(d.reappendLedger[tag])
	d.forgetGate.RUnlock()
	if n != 0 {
		t.Fatalf("the ledger holds %d entries after CancelForget, want 0", n)
	}
}

func TestSuppressedForgetIsNotReappended(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr := newFailRig(t, nil)
	seq, err := fr.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	p, err := fr.streams.For(core.FileID{}).Append(format.RecordHeader{
		Kind: format.KindForget, Tag: 7, Seq: seq,
	}, format.RecordBody{})
	if err != nil {
		t.Fatalf("append the forget record: %v", err)
	}
	fr.d.FailForget(7, seq)
	fr.failSyncKeepingPages(t, p.Loc.Segment, errors.New("sync boom"))
	fr.awaitResolved(t)
	if _, ok := fr.writesOutside(t, p.Loc.Segment)[seq]; ok {
		t.Fatalf("the suppressed forget record of seq %d was re-appended, want it settled", seq)
	}
}

func TestAHeldReappendJoinsTheLedger(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cr := newCorruptRig(t, nil)
	f := file(1)
	r := cr.reappend(t, f, 0, "aaaa")
	cr.d.RegisterCopy(r.c.Seq, r.orig, r.kept)
	oc := ownedCopy{
		File: f, Seq: r.c.Seq, Record: r.c.Record, Copy: r.orig,
		Share: 1, Version: r.c.Version, Extent: r.c.Extent,
	}
	cr.d.BeginForget(1)
	loc, err := cr.d.reappendHeld(cr.d.made[0], oc)
	if err != nil {
		t.Fatalf("reappendHeld: %v", err)
	}
	segs := cr.d.NoteForgotten(1, r.c.Seq+1)
	if !slices.Contains(segs, loc.Segment) {
		t.Fatalf("NoteForgotten segments = %v, want the held copy's segment %d", segs, loc.Segment)
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal/internal/durability -run 'ForgetLedger|CancelForget|SuppressedForget|HeldReappendJoins' -count=1
```

Expected: compile failure — the ledger, suppression, and hook types do not exist.

- [ ] **Step 3: Implement the ledger, suppression, and both re-append paths**

In `sync.go`:

- Add `forgetGate`, `collect`, `reappendLedger`, `suppressedForgets`, `afterReappend`, and `beforeReappendAppend`.
- Initialise the maps in `New`; methods also initialise them lazily for bare test layers.

In `reappend.go`:

- `BeginForget` takes `forgetGate.Lock`, sets `collect[tag]`, clears any stale ledger for the tag under `ledgerMu`, and unlocks. Acquiring the write lock is what drains re-appends already in their check+append critical section.
- `CancelForget` clears `collect` and the ledger under `ledgerMu`; it leaves the suppression alone, because an append that failed may still have left bytes and only a successful `NoteForgotten` clears it. `FailForget` clears `collect` and the ledger but leaves the suppression. `SuppressForget` records `forgetID{tag,seq}`. Mark the suppression map `ponytail:`: it keeps one entry per failed forget append for the layer's life, which is bounded by failed forgets; prune it when the failed segment retires if a long-lived journal shows it in a heap profile.
- `NoteForgotten` takes `forgetGate.Lock`, stores the final sequence in `forgets`, clears `collect` and `forgetID{tag,seq}`'s suppression, takes the ledger under `ledgerMu`, unlocks, and returns the segments whose ledger sequence is below `seq`.
- `recordReappend` appends to the tag's ledger under `ledgerMu`; the caller holds `forgetGate` for reading, so the lock order is always `forgetGate` then `ledgerMu`.
- `reappendEntry` computes `content := isContent(e.w)`. For content it calls `beforeReappendAppend(tag)` before taking `forgetGate.RLock`; if `forgotten(e.w)` is true it releases and settles. Otherwise it appends, records the ledger entry when collection is on, releases the read side, then repoints and reports `afterReappend(tag, p.Loc.Segment)`. The hook runs before the read lock so a test can park a re-append while `BeginForget` still takes the write side.
- For a header-only `KindForget`, take the read side, test `forgetSuppressed(e.w.Tag, e.w.Seq)` before decoding, settle without a copy when it is suppressed, and otherwise decode and append under the read side before releasing. Other header-only records keep their existing path. Header-only records never enter the ledger.
- `settleSuppressed` removes the window entry and marks it lost exactly as `settleForgotten` does, without a copy or loss record.
- `reappendHeld` calls `beforeReappendAppend(c.Share)`, answers an already-durable forget before reading the copy, then re-reads the copy, takes the read side, re-checks `forgotten`, appends, records the ledger entry when collection is on, releases, repoints, and reports `afterReappend`. The second check under the read lock is the one that closes the race with `NoteForgotten`; the early answer avoids a read for a record the forget already covers.

In `holds.go`, `moveHeld` lets the held record go on `errTagForgotten` and keeps its existing error logging for other failures. There is no deferred sentinel.

In `datapath/core.go`, add the two forwarders with the same test-seam rationale as `SetAfterCopies`. In `sync.go`, add the matching setters.

- [ ] **Step 4: Run the durability tests**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal/internal/durability -run 'ForgetLedger|CancelForget|SuppressedForget|HeldReappendJoins' -count=1 -v
go test ./pkg/journal/internal/durability -count=1
```

Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w pkg/journal/internal/durability/sync.go pkg/journal/internal/durability/reappend.go pkg/journal/internal/durability/holds.go pkg/journal/internal/durability/reappend_forgotten_test.go pkg/journal/internal/datapath/core.go
git add pkg/journal/internal/durability/sync.go pkg/journal/internal/durability/reappend.go pkg/journal/internal/durability/holds.go pkg/journal/internal/durability/reappend_forgotten_test.go pkg/journal/internal/datapath/core.go
git commit -S -m "fix(journal): record re-appends that race a forget (#7531)"
```

---

### Task 3: Pending `ForgetSet` liveness and every placement (#7531)

**Files:**
- Modify: `pkg/journal/internal/reclaim/live.go:229-256,1091-1200` (pending registry, `RegisterForgetPending`, `CompleteForget`, `forgetPendingOf`, `forgetTaken`, `rec.Seg` filter)
- Modify: `pkg/journal/internal/reclaim/droptest.go:136-143,541-566` (pending is not droppable; an emptied pending snapshot is not taken)
- Modify: `pkg/journal/internal/reclaim/carry.go:440,558-567` (carry pending state)
- Modify: `pkg/journal/internal/reclaim/hold_test.go` (pending, completion, self-segment tests)
- Modify: `pkg/journal/internal/reclaim/carry_ext_test.go` (pending carry test)

**Interfaces:**
- Consumes: `Rec`, `core.SegmentID`, `Tracker.forgets`, `Tracker.forgetSegs`, `Tracker.forgetPending`, `Tracker.inSet`, `Tracker.takeDroppableLocked`, `Tracker.releaseCount`.
- Produces:
  - `func (t *Tracker) RegisterForgetPending(rec Rec, segs []core.SegmentID)`
  - `func (t *Tracker) CompleteForget(rec Rec, segs []core.SegmentID)`
  - `func (t *Tracker) CarryForget(src, cp Rec)` — atomically clones the source's snapshot and pending flag into the carried placement.
  - `func (t *Tracker) ForgetLive(tag core.ShareTag) bool` — reports whether any live registration of the tag's forget record remains.
  - `func (t *Tracker) forgetPendingOf(rec Rec) bool`
  - `RegisterForget` keeps its signature and now excludes `rec.Seg` from the snapshot.

- [ ] **Step 1: Write the tracker tests**

Add to `pkg/journal/internal/reclaim/hold_test.go` (adding `slices` to its imports):

```go
func TestRegisterForgetPending_NotDroppableWhenSnapshotEmpties(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other := f.takeIn(t), f.takeIn(t)
	forget := forgetAt(20)
	forget.Seg = home
	tr.RegisterForgetPending(forget, []core.SegmentID{other})
	if tr.Droppable(forget) || !tr.ForgetLive(forget.Tag) {
		t.Fatal("a pending forget is not held live, want it held until CompleteForget")
	}
	tr.SegmentRetired(other, nil)
	if tr.Droppable(forget) || !tr.ForgetLive(forget.Tag) {
		t.Fatal("a pending forget whose snapshot emptied is not held live, want it held")
	}
	tr.CompleteForget(forget, nil)
	if !tr.Droppable(forget) || tr.ForgetLive(forget.Tag) {
		t.Fatal("a completed forget with an empty snapshot is still held, want it released")
	}
}

func TestRegisterForget_ExcludesItsOwnSegment(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	home, other := f.takeIn(t), f.takeIn(t)
	forget := forgetAt(21)
	forget.Seg = home
	tr.RegisterForget(forget, []core.SegmentID{home, other})
	snap := tr.forgetSnapshotOf(forget)
	if slices.Contains(snap, home) {
		t.Fatalf("the forget's snapshot %v names its own home %d, want it excluded", snap, home)
	}
	if !slices.Contains(snap, other) {
		t.Fatalf("the forget's snapshot %v lost the other segment %d", snap, other)
	}
}

func TestCompleteForget_ExtendsEveryPlacement(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	homeA, homeB, oldSeg, newSeg := f.takeIn(t), f.takeIn(t), f.takeIn(t), f.takeIn(t)
	a := forgetAt(22)
	a.Seg = homeA
	b := a
	b.Seg = homeB
	tr.RegisterForgetPending(a, []core.SegmentID{oldSeg})
	tr.RegisterForgetPending(b, []core.SegmentID{oldSeg})
	tr.CompleteForget(a, []core.SegmentID{newSeg})
	for _, rec := range []Rec{a, b} {
		if tr.forgetPendingOf(rec) {
			t.Errorf("placement %+v is still pending after CompleteForget", rec)
		}
		snap := tr.forgetSnapshotOf(rec)
		if !slices.Contains(snap, oldSeg) || !slices.Contains(snap, newSeg) {
			t.Errorf("placement %+v snapshot = %v, want both %d and %d", rec, snap, oldSeg, newSeg)
		}
	}
}
```

Add `TestCarryForgetCarriesPending` to `pkg/journal/internal/reclaim/carry_ext_test.go`: register a forget with `RegisterForgetPending`, carry it through the existing carry fixture, and assert `forgetPendingOf(cp)` is true for the carried placement.

- [ ] **Step 2: Run the tests to verify they fail**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal/internal/reclaim -run 'RegisterForgetPending|RegisterForget_Excludes|CompleteForget' -count=1
```

Expected: compile failure — the pending API does not exist.

- [ ] **Step 3: Implement pending registration, completion, and carry**

In `live.go`:

- Add `forgetPending map[Rec]bool` to `Tracker`.
- Factor `RegisterForget` into a helper that filters `rec.Seg` out of the snapshot. `RegisterForgetPending` calls it with `pending=true`: it always creates a `forgets[rec]` entry (possibly empty), sets `forgetPending[rec]`, and never runs the empty-snapshot re-test. `RegisterForget` leaves no `forgets` entry when its filtered snapshot is empty and runs the re-test, as the existing empty-snapshot path does.
- `CompleteForget` takes `rm`, finds every `forgets` key with the same tag and sequence, adds the supplied segments except each placement's own `rec.Seg` and segments not in the set, and clears `forgetPending` for those placements and for any matching key whose `forgets` entry is already gone. For a placement whose snapshot is empty it deletes the `forgets` entry and any `forgetSegs` bucket entries, then uses `takeDroppableLocked`; it releases the taken counts after unlocking.
- `forgetPendingOf` answers under `rm`.
- `ForgetLive(tag)` scans the `forgets` keys under `rm` and reports whether any placement of the tag's forget record is still registered.
- `forgetTaken` deletes `forgetPending[rec]`.

In `droptest.go`:

- `droppableLocked` for `KindForget` returns false while `forgetPending[rec]` is set.
- `SegmentRetired`, when a snapshot empties, leaves the registration and an empty `forgets[rec]` in place if pending; it still removes the retired segment's `forgetSegs` bucket.

In `carry.go`, replace the `forgetSnapshotOf` + `RegisterForget` pair with `Tracker.CarryForget(rec, cp)`. `CarryForget` takes `rm` once, clones the source snapshot and pending flag, registers the copy with that same state, and fires any crossed candidates after unlocking. A completion cannot interleave between the clone and the registration: a copy made before completion is extended by that completion, and one made after it starts from the completed snapshot.

- [ ] **Step 4: Run the reclaim tests**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal/internal/reclaim -count=1
```

Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w pkg/journal/internal/reclaim/live.go pkg/journal/internal/reclaim/droptest.go pkg/journal/internal/reclaim/carry.go pkg/journal/internal/reclaim/hold_test.go pkg/journal/internal/reclaim/carry_ext_test.go
git add pkg/journal/internal/reclaim/live.go pkg/journal/internal/reclaim/droptest.go pkg/journal/internal/reclaim/carry.go pkg/journal/internal/reclaim/hold_test.go pkg/journal/internal/reclaim/carry_ext_test.go
git commit -S -m "fix(journal): hold a forget's liveness until its re-appends are named (#7531)"
```

---

### Task 4: Arm the ledger in `Forget` and prove the crash window closed (#7531)

**Files:**
- Modify: `pkg/journal/internal/datapath/forget.go:154-252` (arm, suppress, complete, fail)
- Modify: `pkg/journal/forget_window_reappend_test.go` (new integration row)
- Modify: `pkg/journal/internal/durability/reappend.go:413-442` (`settleForgotten` comment)
- Modify: `pkg/journal/internal/reclaim/live.go:1091-1138` (`RegisterForget` snapshot comment)
- Modify: `docs/internals/rfcs/rfc-1-journal.md` (§3 `Forget`, §7.2 liveness, §8.4 atomicity)

**Interfaces:**
- Consumes: `Durability.BeginForget`, `CancelForget`, `FailForget`, `SuppressForget`, `NoteForgotten`, `Tracker.RegisterForgetPending`, `Tracker.CompleteForget`, `Core.SetBeforeReappendAppend`, `Core.SetAfterReappend`.
- Produces: `Core.Forget` arms collection before its snapshot, suppresses the record before append, and always resolves the gate on return.

- [ ] **Step 1: Write the integration regression test**

Add to `pkg/journal/forget_window_reappend_test.go` a test named
`TestAWindowReappendRacingForgetsLivenessIsCovered`, using the existing
`openDeferralJournal`, `writeAtReady`, `fileOf`, `sealedSegmentOf`,
`crashDeferralJournal`, `reopenDeferralJournal`, and `readBytes` helpers.

The test's exact choreography:

```go
const (tagT, tagU = ShareTag(3), ShareTag(8); piece = 600 << 10; budget = int64(8 << 20))
j, seam, dir, id, clock := openDeferralJournal(t)
j.core.HoldRetirements()
streams := j.core.Streams()
if _, placed := streams.StreamOf(core.FileID{}); !placed {
	streams.SeedStream(core.FileID{}, 0)
}
forgetStream, _ := streams.StreamOf(core.FileID{})
fileStream := (forgetStream + 1) % streams.Len()
fo, ft, fu, fz := fileOf(1), fileOf(2), fileOf(3), fileOf(4)
for _, f := range []FileID{fo, ft, fu} {
	streams.SeedStream(core.FileID(f), uint32(fileStream))
}
streams.SeedStream(core.FileID(fz), uint32(forgetStream))
th, err := j.Share(tagT, 0, Version{})
if err != nil {
	t.Fatalf("attach the forgotten tag: %v", err)
}
uh, err := j.Share(tagU, 0, Version{})
if err != nil {
	t.Fatalf("attach the other tag: %v", err)
}
writeAtReady(t, th, fo, 0, bytes.Repeat([]byte{0x4B}, piece))
if _, err := th.Sync(t.Context(), fo); err != nil {
	t.Fatalf("sync the tag's old content: %v", err)
}
writeAtReady(t, uh, fu, 1<<20, bytes.Repeat([]byte{0x4C}, piece))
if _, err := uh.Sync(t.Context(), fu); err != nil {
	t.Fatalf("sync the roll's piece: %v", err)
}
old := sealedSegmentOf(t, j, tagT)
secret := bytes.Repeat([]byte{0x5A}, 4096)
writeAtReady(t, th, ft, 0, secret) // unsynced
a, ok := streams.For(core.FileID(ft)).OpenSegment()
if !ok {
	t.Fatal("the file's stream holds no open segment")
}
writeAtReady(t, uh, fz, 0, bytes.Repeat([]byte{0x33}, 4096))
if _, err := uh.Sync(t.Context(), fz); err != nil {
	t.Fatalf("sync the forget stream's filler: %v", err)
}
home, ok := streams.For(core.FileID{}).OpenSegment()
if !ok || home == a {
	t.Fatalf("the forget record's stream holds segment %d (ok %v), want one other than %d", home, ok, a)
}
if err := th.Close(); err != nil {
	t.Fatalf("close the forgotten tag's handle: %v", err)
}

park := make(chan struct{})
release := make(chan struct{})
j.core.SetBeforeReappendAppend(func(tag core.ShareTag) {
	if tag != tagT {
		return
	}
	close(park)
	<-release
})
racedCh := make(chan core.SegmentID, 4)
j.core.SetAfterReappend(func(tag core.ShareTag, seg core.SegmentID) {
	if tag == tagT {
		racedCh <- seg
	}
})

homeHold := seam.Hold(t, kit.OpSync, format.SegmentName(home))
forgetDone := make(chan error, 1)
go func() { forgetDone <- j.Forget(t.Context(), tagT) }()
<-homeHold.Reached()

if err := seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(a), 1, syscall.EIO)); err != nil {
	t.Fatalf("Schedule: %v", err)
}
syncDone := make(chan error, 1)
go func() { _, err := uh.Sync(t.Context(), fu); syncDone <- err }()
select {
case <-park:
case <-time.After(10 * time.Second):
	t.Fatal("the forgotten tag's re-append never reached the gate")
}
close(release)
var raced core.SegmentID
select {
case raced = <-racedCh:
case <-time.After(10 * time.Second):
	t.Fatal("the forgotten tag's re-append made no copy")
}
if raced == old || raced == a || raced == home {
	t.Fatalf("the re-append landed in segment %d, want a segment other than old %d, failed %d, and forget home %d", raced, old, a, home)
}
homeHold.Release()
if err := <-forgetDone; err != nil {
	t.Fatalf("Forget: %v", err)
}
if err := <-syncDone; err != nil {
	t.Fatalf("the sync over the failed window: %v", err)
}
seam.SetFault(nil)
```

Then:

- `WaitSpares`, repack `{old, a}`, and assert both left the set.
- `live := j.core.Liveness().ForgetLive(tagT)`; if `!live`, `t.Errorf("the forget record is not live after its snapshot segments retired, want it held by the raced copy's segment %d", raced)`.
- If `live`, `WaitSpares`, repack `{raced}`, assert it left the set, and assert `!j.core.Liveness().ForgetLive(tagT)`: the copy's segment was the last snapshot member, so the forget record is droppable. On the unfixed code `raced` is left on disk, which is what lets the terminal assertion show the resurrection.
- Roll the zero-file stream with two `fz` writes/syncs, `WaitSpares`, repack `{home}`, and assert `home` left the set.
- Close U, `crashDeferralJournal`, `seam.SetFault(nil)`, `reopenDeferralJournal`, attach T, and assert `th2.Files()` yields nothing and `readBytes(t, th2, ft, 0, len(secret))` reports the extent missing.

On the unfixed code the copy is outside the snapshot: `ForgetLive` is false after `old` and `a` retire, `home` retires, and the reopened journal serves the forgotten file from the copy segment the test deliberately leaves on disk.

- [ ] **Step 2: Run the test to verify it fails**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal -run '^TestAWindowReappendRacingForgetsLivenessIsCovered$' -count=1 -v
```

Expected: FAIL. The copy is made outside the snapshot, `ForgetLive` is false after `old` and `a` retire, `home` retires, and the reopened journal lists/serves `ft`.

- [ ] **Step 3: Arm the ledger and suppression in `Forget`**

In `pkg/journal/internal/datapath/forget.go`:

- After the barrier loop and before `c.set.Snapshot()`, declare `var seq core.Seq`, call `c.dur.BeginForget(tag)`, set `gateArmed := true`, and defer `if gateArmed { c.dur.CancelForget(tag) }()`.
- After `seq, err = c.counters.NextSeq()` succeeds and before the append, call `c.dur.SuppressForget(tag, seq)`.
- If `c.streams.For(core.FileID{}).Append(...)` fails, call `c.dur.CancelForget(tag)`, set `gateArmed = false`, and return the error. The suppression stays: a failed append may have left bytes, and the sequence is never reused.
- Register the record with `c.liveness.RegisterForgetPending(forgetRec, below)`.
- If `WaitDurable` fails, call `c.dur.FailForget(tag, seq)`, set `gateArmed = false`, unregister the record, and return.
- On success, replace the current `NoteForgotten` call with:

```go
raced := c.dur.NoteForgotten(tag, seq)
c.liveness.CompleteForget(forgetRec, raced)
gateArmed = false
```

`CompleteForget` must run before `forgetEpoch.Add(1)`, the index drop, and `c.set.ForgetTag(tag)`. Update the function comment to describe the ledger and the pending hold.

- [ ] **Step 4: Run the integration and neighbouring tests**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal -run '^(TestAWindowReappendRacingForgetsLivenessIsCovered|TestAForgottenTagsRecordInAFailedWindowIsNeverRebuiltAfterTheForgetRecordRetires|TestReopenAssembled_ForgetLivenessHoldsItsHoldersTillTheyRetire)$' -count=1 -v
go test ./pkg/journal/internal/durability ./pkg/journal/internal/datapath ./pkg/journal/internal/reclaim -count=1
```

Expected: PASS.

- [ ] **Step 5: Update the forget contract and comments**

- `datapath/forget.go`: document the ledger, pending hold, completion, and failed-record suppression.
- `durability/reappend.go` `settleForgotten`: replace the old "window narrowed, not closed" ceiling with the ledger/completion rule.
- `reclaim/live.go` `RegisterForget`: state that the caller's barrier plus the re-append ledger makes the snapshot complete, and that `rec.Seg` is excluded because the record retires with its own segment.
- RFC 1 §3 `Forget`, §7.2 liveness, and §8.4 atomicity: name failed-window and held-copy re-appends, the ledger, the pending hold, completion before the drop, and failed-forget suppression.

- [ ] **Step 6: Verify and commit**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
gofmt -w pkg/journal/internal/datapath/forget.go pkg/journal/forget_window_reappend_test.go pkg/journal/internal/durability/reappend.go pkg/journal/internal/reclaim/live.go
go test ./pkg/journal ./pkg/journal/internal/durability ./pkg/journal/internal/datapath ./pkg/journal/internal/reclaim -count=1
go vet ./pkg/journal ./pkg/journal/internal/durability ./pkg/journal/internal/datapath ./pkg/journal/internal/reclaim
```

Expected: all PASS.

```bash
git add pkg/journal/internal/datapath/forget.go pkg/journal/forget_window_reappend_test.go pkg/journal/internal/durability/reappend.go pkg/journal/internal/reclaim/live.go docs/internals/rfcs/rfc-1-journal.md
git commit -S -m "fix(journal): cover re-appends in a forget's liveness snapshot (#7531)"
```

---

### Task 5: Whole-branch verification, review, and PR

**Files:**
- Modify: any file a reviewer finds defective.
- Modify: `.planning/2026-12-09-issues-7489-7531-journal-durability-design.md` only if a decision changed.

**Interfaces:**
- Consumes: all completed fixes and their tests.
- Produces: a reviewed branch and one PR closing #7489 and #7531.

- [ ] **Step 1: Format, vet, and run the race tests**

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go fmt ./pkg/journal/internal/datapath ./pkg/journal/internal/durability ./pkg/journal/internal/reclaim ./pkg/journal/conformance ./pkg/journal
go vet ./...
go test -race ./pkg/journal/internal/durability ./pkg/journal/internal/datapath ./pkg/journal/internal/reclaim ./pkg/journal -count=1
```

Expected: all PASS. `go vet ./...` may take longer; do not narrow it to only the changed packages.

- [ ] **Step 2: Run the suites as CI does, one at a time**

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
test/harness/bin/dt run unit
test/harness/bin/dt run journal-conformance
```

Expected: both green. Do not run them concurrently. If a known-failure row changes state, stop and investigate rather than editing the known file on a hunch.

- [ ] **Step 3: Check the diff for forbidden deferrals and whitespace**

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
git diff --check origin/develop...HEAD
git diff origin/develop...HEAD | grep -nE 'unverified|not settleable|unknown' || true
```

Expected: no whitespace errors and no hit in a rule or comment that hedges an unverified contract. Fix any hit before the PR.

- [ ] **Step 4: Simplify and review**

Dispatch, in order:

1. `code-simplifier:code-simplifier` over the changed files.
2. `feature-dev:code-reviewer` with the full diff content and absolute paths.
3. A fresh adversarial reviewer for concurrency/durability. Its claim to break: "After these changes, an unmark that returned nil is durable and retry-safe, and every content re-append of a forgotten tag is either named by the forget's liveness snapshot or settled without a copy." Require file:line citations and an explicit list of clauses it could not break.

Address every real finding in this branch; open no follow-up issues.

- [ ] **Step 5: Open the PR**

Follow the `pr-opening` skill. Target `develop`, assignee `didimelli`, title `fix(journal): close the unmark and forget durability windows (#7489, #7531)`, body with `Closes #7489` and `Closes #7531`, the root causes, the reproduction evidence, and the test commands run. Enable auto-merge only after Copilot findings are addressed.

- [ ] **Step 6: Final verification and report**

Re-run the targeted tests on the final head, confirm both issues are closed by the merged PR, and report the two root causes, the PR, and any premise that changed. Do not report either issue done until its PR is merged and the issue is closed.