# Journal Durability Fixes (#7489, #7531) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `Unmark` durable-before-return with a retry-safe acknowledgement, and keep failed-window and held-copy re-appends from escaping a forget's liveness snapshot.

**Architecture:** `Unmark` clears bits first for eviction safety, appends its records under the file append domain, then waits for durability without that domain; a per-file pending entry makes a failed call retryable with fresh records. `Forget` arms a per-tag provisional gate before its barrier/snapshot, waits for in-flight content re-appends, and defers new ones until the forget resolves; a durable forget settles them without copies, and a failed one re-admits them.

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
3. **Both re-append paths:** the provisional gate must cover `reappendEntry` and `reappendHeld`; covering only failed windows leaves the held-copy path able to escape.
4. **Failed forget re-admission:** a deferred window must resume after `AbortForget`; otherwise a failed forget strands a window that a later sync needs.
5. **In-flight copies:** a re-append that passed the gate before `BeginForget` must finish its append and bookkeeping before the snapshot, or its segment is missed.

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

### Task 2: The provisional forget gate and both re-append paths (#7531)

**Files:**
- Modify: `pkg/journal/internal/durability/sync.go:242-250,300-312` (gate fields, `afterReappend`, `wakeWorkers`)
- Modify: `pkg/journal/internal/durability/reappend.go:103-255,351-453,522-567` (admission, sentinels, both re-append paths)
- Modify: `pkg/journal/internal/durability/holds.go:418-445` (`moveHeld` handles deferred/forgotten)
- Modify: `pkg/journal/internal/datapath/core.go` (`SetAfterReappend` forwarder)
- Modify: `pkg/journal/internal/durability/reappend_forgotten_test.go` (gate unit tests)

**Interfaces:**
- Consumes: `segment.Written`, `core.ShareTag`, `core.Seq`, `core.SegmentID`, `stream.wake`, `Durability.workers`.
- Produces:
  - `type reappendAdmission int`
  - `const (reappendProceed reappendAdmission = iota; reappendDeferred; reappendForgotten)`
  - `var errReappendDeferred`, `errTagForgotten`
  - `func (d *Durability) admitReappend(tag core.ShareTag, seq core.Seq) reappendAdmission`
  - `func (d *Durability) reappendDone(tag core.ShareTag)`
  - `func (d *Durability) BeginForget(tag core.ShareTag)`
  - `func (d *Durability) AbortForget(tag core.ShareTag)`
  - `func (d *Durability) NoteForgotten(tag core.ShareTag, seq core.Seq)` — now also clears the provisional mark and wakes workers.
  - `func (d *Durability) SetAfterReappend(f func(core.ShareTag, bool, core.SegmentID))`
  - `func (c *Core) SetAfterReappend(f func(core.ShareTag, bool, core.SegmentID))`
  - Durability test hook `beforeForgetWait func()`.

- [ ] **Step 1: Write the gate unit tests**

Add to `pkg/journal/internal/durability/reappend_forgotten_test.go`:

```go
func TestForgetGateDefersAndReAdmits(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	if got := d.admitReappend(tag, 1); got != reappendDeferred {
		t.Fatalf("admission under a provisional forget = %v, want deferred", got)
	}
	d.AbortForget(tag)
	if got := d.admitReappend(tag, 1); got != reappendProceed {
		t.Fatalf("admission after an aborted forget = %v, want proceed", got)
	}
	d.reappendDone(tag)
}

func TestForgetGateSettlesAfterNote(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	d.BeginForget(tag)
	d.NoteForgotten(tag, 10)
	if got := d.admitReappend(tag, 9); got != reappendForgotten {
		t.Fatalf("admission below the durable forget = %v, want forgotten", got)
	}
	if got := d.admitReappend(tag, 10); got != reappendProceed {
		t.Fatalf("admission at the durable forget's sequence = %v, want proceed", got)
	}
	d.reappendDone(tag)
}

func TestBeginForgetWaitsForInflight(t *testing.T) {
	d := &Durability{}
	const tag = core.ShareTag(7)
	if got := d.admitReappend(tag, 1); got != reappendProceed {
		t.Fatalf("first admission = %v, want proceed", got)
	}
	started := make(chan struct{})
	done := make(chan struct{})
	d.beforeForgetWait = func() { close(started) }
	go func() {
		d.BeginForget(tag)
		close(done)
	}()
	<-started
	select {
	case <-done:
		t.Fatal("BeginForget returned while a re-append was in flight")
	default:
	}
	d.reappendDone(tag)
	<-done
	if got := d.admitReappend(tag, 1); got != reappendDeferred {
		t.Fatalf("admission after the wait = %v, want deferred", got)
	}
	d.AbortForget(tag)
}

func TestAHeldReappendDefersUnderAProvisionalForget(t *testing.T) {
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
	if _, err := cr.d.reappendHeld(cr.d.made[0], oc); !errors.Is(err, errReappendDeferred) {
		t.Fatalf("reappendHeld under a provisional forget = %v, want errReappendDeferred", err)
	}
	cr.d.AbortForget(1)
	if _, err := cr.d.reappendHeld(cr.d.made[0], oc); err != nil {
		t.Fatalf("reappendHeld after the abort = %v, want it re-admitted", err)
	}
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal/internal/durability -run 'ForgetGate|BeginForgetWaits|HeldReappendDefers' -count=1
```

Expected: compile failure — the gate types, methods, and hook do not exist.

- [ ] **Step 3: Implement the gate and wire both re-append paths**

In `sync.go`:

- Add `forgetMu sync.RWMutex`, `provisional map[core.ShareTag]bool`, `reappendInflight map[core.ShareTag]int`, `reappendDrained map[core.ShareTag]chan struct{}`, `afterReappend func(core.ShareTag, bool, core.SegmentID)`, and `beforeForgetWait func()`.
- Initialise the maps in `New`; the methods also initialise them lazily for bare test layers.
- Factor `SpareLanded`'s worker loop into `wakeWorkers()`.

In `reappend.go`:

- `admitReappend` takes `forgetMu.Lock`; a covering `forgets` entry answers `reappendForgotten`, a provisional tag answers `reappendDeferred`, otherwise it increments the in-flight count and ensures the drained channel exists.
- `reappendDone` decrements; at zero it closes and removes the drained channel.
- `BeginForget` sets `provisional[tag]` under the lock, captures the drained channel, calls `beforeForgetWait`, then waits on the channel if non-nil.
- `AbortForget` clears provisional and wakes workers. `NoteForgotten` stores the sequence in `forgets`, clears provisional, and wakes workers.
- `reappendEntry` computes `content := isContent(e.w)`. For content, it calls `admitReappend`; `reappendForgotten` settles and reports `afterReappend(tag, false, 0)`, `reappendDeferred` reports the same and returns `errReappendDeferred`. On `reappendProceed`, it defers `reappendDone(tag)`, appends, repoints, and reports `afterReappend(tag, true, p.Loc.Segment)`.
- `reappendWindow` checks `errors.Is(err, errReappendDeferred)` before the generic error arms: it sets `refused = true`, breaks, and logs nothing.
- `reappendHeld` admits on `c.Share`/`c.Seq`; deferred returns `errReappendDeferred`, forgotten returns `errTagForgotten`, proceed defers `reappendDone(c.Share)` across the append and repoint.

In `holds.go`, `moveHeld` returns quietly on `errReappendDeferred`, lets the held record go on `errTagForgotten`, and keeps its existing error logging for everything else.

In `datapath/core.go`, add the `SetAfterReappend` forwarder with the same test-seam rationale as `SetAfterCopies`. In `sync.go`, add the `SetAfterReappend` setter.

- [ ] **Step 4: Run the gate tests and the durability package**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal/internal/durability -run 'ForgetGate|BeginForgetWaits|HeldReappendDefers' -count=1 -v
go test ./pkg/journal/internal/durability -count=1
```

Expected: PASS.

- [ ] **Step 5: Commit**

```bash
gofmt -w pkg/journal/internal/durability/sync.go pkg/journal/internal/durability/reappend.go pkg/journal/internal/durability/holds.go pkg/journal/internal/durability/reappend_forgotten_test.go pkg/journal/internal/datapath/core.go
git add pkg/journal/internal/durability/sync.go pkg/journal/internal/durability/reappend.go pkg/journal/internal/durability/holds.go pkg/journal/internal/durability/reappend_forgotten_test.go pkg/journal/internal/datapath/core.go
git commit -S -m "fix(journal): gate content re-appends across a forget (#7531)"
```

---

### Task 3: Arm the gate in `Forget` and prove the crash window closed (#7531)

**Files:**
- Modify: `pkg/journal/internal/datapath/forget.go:100-102,217-252` (arm/abort/finalise)
- Modify: `pkg/journal/forget_window_reappend_test.go` (new integration row)
- Modify: `pkg/journal/internal/durability/reappend.go:413-442` (`settleForgotten` comment)
- Modify: `pkg/journal/internal/reclaim/live.go:1091-1138` (`RegisterForget` snapshot comment)
- Modify: `docs/internals/rfcs/rfc-1-journal.md` (§3 `Forget`, §7.2 liveness, §8.4 atomicity)

**Interfaces:**
- Consumes: `Durability.BeginForget`, `Durability.AbortForget`, `Durability.NoteForgotten`, `Core.SetAfterReappend` from Task 2.
- Produces: `Core.Forget` arms the gate before its census/barrier and always resolves it on return.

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

observed := make(chan struct {
	copied bool
	seg    core.SegmentID
}, 8)
j.core.SetAfterReappend(func(tag core.ShareTag, copied bool, seg core.SegmentID) {
	if tag == tagT {
		observed <- struct {
			copied bool
			seg    core.SegmentID
		}{copied, seg}
	}
})
homeHold := seam.Hold(t, kit.OpSync, format.SegmentName(home))
forgetDone := make(chan error, 1)
go func() { forgetDone <- j.Forget(t.Context(), tagT) }()
<-homeHold.Reached()

// Fail A's sync, then drive U's Sync in a goroutine. Its window holds T's
// unsynced secret and U's record. Wait for T's re-append observation.
if err := seam.Schedule(kit.Failing(kit.OpSync, format.SegmentName(a), 1, syscall.EIO)); err != nil {
	t.Fatalf("Schedule: %v", err)
}
syncDone := make(chan error, 1)
go func() { _, err := uh.Sync(t.Context(), fu); syncDone <- err }()
var copied bool
var raced core.SegmentID
select {
case o := <-observed:
	copied, raced = o.copied, o.seg
case <-time.After(10 * time.Second):
	t.Fatal("no re-append observation for the forgotten tag")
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

Then, with `escaped := copied`:

- If `escaped`, assert `j.core.Set().State(raced)` still succeeds.
- `WaitSpares`, repack `{old, a}`, and assert both left the set.
- If `escaped`, assert `j.core.Liveness().LiveRecords() != 0`; on the unfixed code it is zero.
- Roll the zero-file stream with two `fz` writes/syncs, `WaitSpares`, repack `{home}`.
- Assert `home` is still in the set when `escaped`, and gone when not.
- Close U, `crashDeferralJournal`, `seam.SetFault(nil)`, `reopenDeferralJournal`, attach T, and assert `th2.Files()` yields nothing and `readBytes(t, th2, ft, 0, len(secret))` reports the extent missing.

On the unfixed code, `copied` is true, the liveness assertion and home assertion fail, and the reopened journal lists/serves `ft`. With the gate, `copied` is false, the copy is never made, and the terminal assertions pass.

- [ ] **Step 2: Run the test to verify it fails**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal -run '^TestAWindowReappendRacingForgetsLivenessIsCovered$' -count=1 -v
```

Expected: FAIL. The log shows a raced copy, `LiveRecords()` falls to zero after `old` and `a` retire, `home` retires, and the reopened journal serves the forgotten file.

- [ ] **Step 3: Arm the gate in `Forget`**

In `pkg/journal/internal/datapath/forget.go`, immediately after `defer c.clearForgetting(tag)`:

```go
c.dur.BeginForget(tag)
provisional := true
defer func() { if provisional { c.dur.AbortForget(tag) } }()
```

After the successful `c.dur.NoteForgotten(tag, seq)` at the current line 252, set `provisional = false`. Every earlier return — empty census, headroom refusal, append refusal, failed durability wait — takes the deferred abort. Update the function comment to state that the gate makes the snapshot complete.

- [ ] **Step 4: Run the integration and neighbouring tests**

Run:

```bash
cd ~/dittofs-worktrees/7489-7531-journal-durability
go test ./pkg/journal -run '^(TestAWindowReappendRacingForgetsLivenessIsCovered|TestAForgottenTagsRecordInAFailedWindowIsNeverRebuiltAfterTheForgetRecordRetires|TestReopenAssembled_ForgetLivenessHoldsItsHoldersTillTheyRetire)$' -count=1 -v
go test ./pkg/journal/internal/durability ./pkg/journal/internal/datapath ./pkg/journal/internal/reclaim -count=1
```

Expected: PASS.

- [ ] **Step 5: Update the forget contract and comments**

- `datapath/forget.go`: document that the provisional gate and in-flight wait make the liveness snapshot cover every below-sequence copy.
- `durability/reappend.go` `settleForgotten`: replace the old "window narrowed, not closed" ceiling with the gate/re-admission rule; keep the record-model rationale.
- `reclaim/live.go` `RegisterForget`: state that the caller's barrier plus the provisional gate keeps the snapshot exact; remove the re-append ceiling.
- RFC 1 §3 `Forget`, §7.2 liveness, and §8.4 atomicity: name failed-window and held-copy re-appends, the provisional gate, the in-flight wait, and re-admission on a failed forget.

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
git commit -S -m "fix(journal): hold re-appends across a forget's snapshot (#7531)"
```

---

### Task 4: Whole-branch verification, review, and PR

**Files:**
- Modify: any file a reviewer finds defective.
- Modify: `.planning/2026-12-09-issues-7489-7531-journal-durability-design.md` only if a decision changed.

**Interfaces:**
- Consumes: both completed fixes and their tests.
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
3. A fresh adversarial reviewer for concurrency/durability. Its claim to break: "After these changes, an unmark that returned nil is durable and retry-safe, and no content re-append of a forgotten tag can land outside the forget's liveness snapshot." Require file:line citations and an explicit list of clauses it could not break.

Address every real finding in this branch; open no follow-up issues.

- [ ] **Step 5: Open the PR**

Follow the `pr-opening` skill. Target `develop`, assignee `didimelli`, title `fix(journal): close the unmark and forget durability windows (#7489, #7531)`, body with `Closes #7489` and `Closes #7531`, the root causes, the reproduction evidence, and the test commands run. Enable auto-merge only after Copilot findings are addressed.

- [ ] **Step 6: Final verification and report**

Re-run the targeted tests on the final head, confirm both issues are closed by the merged PR, and report the two root causes, the PR, and any premise that changed. Do not report either issue done until its PR is merged and the issue is closed.