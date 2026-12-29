package reclaim

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// retireFixture is one journal's retirement periphery over a recorded storage
// seam: a real ledger, a real maker, a real retirer started on its own
// worker, an index and a tracker of it, and the channel the retirer's
// retired-segment hook reports each completed retirement on. The worker under
// test is built per test, over these facts.
type retireFixture struct {
	ix      *index.Index
	set     *segment.Set
	seam    *kit.Seam
	tr      *Tracker
	retirer *segment.Retirer
	retired chan core.SegmentID
	// last is the largest segment id a Maker drew over the seam, so a later
	// spare draws above it instead of over its name.
	last core.SegmentID

	// dur, streams and counters hold the real gate the rows that need a
	// refusing gate build once through gate; nil until then.
	dur      *durability.Durability
	streams  *segment.Streams
	counters *index.Counters
}

// newRetireFixture builds the periphery and starts the retirer's worker. The
// retirer stops with the test.
func newRetireFixture(t *testing.T) *retireFixture {
	t.Helper()
	seam, err := kit.NewSeam(t.TempDir())
	if err != nil {
		t.Fatalf("the seam could not be made: %v", err)
	}
	set := segment.NewSet(segCap, nil)
	maker := segment.NewMaker(seam.FS(), set, 1<<62, 0, nil)
	cache := segment.NewDescriptors(seam.FS(), format.SegmentName, core.NewDescriptorBudget(64))
	retired := make(chan core.SegmentID, 256)
	r := segment.NewRetirer(segment.RetirerConfig{
		Set:     set,
		Cache:   cache,
		Maker:   maker,
		FS:      seam.FS(),
		Retired: func(id core.SegmentID) { retired <- id },
	})
	r.Start()
	t.Cleanup(r.Stop)
	ix := index.New(1 << 20)
	return &retireFixture{
		ix:      ix,
		set:     set,
		seam:    seam,
		tr:      New(ix, nil),
		retirer: r,
		retired: retired,
	}
}

// takeIn makes one more spare over the fixture's seam and takes it into the
// fixture's set: a real further segment, Active and holding nothing.
func (f *retireFixture) takeIn(t *testing.T) core.SegmentID {
	t.Helper()
	maker := segment.NewMaker(f.seam.FS(), f.set, 1<<62, f.last, nil)
	seg, err := maker.Make()
	if err != nil {
		t.Fatalf("the maker could not make a spare: %v", err)
	}
	if err := f.set.Take(seg); err != nil {
		t.Fatalf("Take: %v", err)
	}
	f.last = seg
	return seg
}

// sealed takes one fresh segment in and seals it early: Sealed, at its cap,
// holding nothing.
func (f *retireFixture) sealed(t *testing.T) core.SegmentID {
	t.Helper()
	seg := f.takeIn(t)
	if err := f.set.Seal(seg, false); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return seg
}

// worker builds the worker under test over the fixture with a fast tick
// (the retirer's own rhythm is one second; a test shortens it, as the
// executor's comment allows) and starts it. gate may be nil, which the
// worker's contract keeps for mechanics tests.
func (f *retireFixture) worker(t *testing.T, gate Gate, exec Executor) *Worker {
	t.Helper()
	w := NewWorker(f.set, f.tr, gate, exec)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	w.Start()
	return w
}

// at64 is one causality record's location inside a segment: offset 64, the
// first record slot, some width. The values are the gate's to read, nothing
// more.
func at64(seg core.SegmentID) segment.Location {
	return segment.Location{Segment: seg, Off: 64, Len: 16}
}

// rigDomains is a file append domain table that never blocks: the gate rig's
// rows take no domain, nothing contending.
type rigDomains struct{}

func (rigDomains) Lock(core.FileID) func() { return func() {} }

// gate builds the real retirement gate over the fixture: a durability layer
// with one append stream of the fixture's own set, whose ledger answers the
// worker's asks — a record not yet covered by a sync answers not durable,
// and the record the row appends is made durable or not by the stream's real
// sync, parked at the seam's hold like any call. Take every fabricated
// segment the row needs before calling this: the rig's pool maker draws its
// ids above the fixture's last only, so a segment taken later could share a
// name with the spares the pool made.
func (f *retireFixture) gate(t *testing.T) *durability.Durability {
	t.Helper()
	if f.dur != nil {
		return f.dur
	}
	counters := &index.Counters{}
	d, err := durability.New(durability.Config{
		Clock:    kit.NewStopwatchClock(),
		Domains:  rigDomains{},
		Index:    f.ix,
		Dir:      t.TempDir(),
		Counters: counters,
		MarkLoss: f.ix.Lose,
	})
	if err != nil {
		t.Fatalf("durability.New: %v", err)
	}
	maker := segment.NewMaker(f.seam.FS(), f.set, 1<<62, f.last, nil)
	pool := segment.NewPool(maker, segment.Targets{Content: 1}, d.Admit, nil)
	cache := segment.NewDescriptors(f.seam.FS(), format.SegmentName, core.NewDescriptorBudget(64))
	// The cleanups run last in, first out: the worker under test stops
	// before them, then the layer joins, the streams close, the pool stops
	// and the descriptors shut down — the order the durability harness
	// itself closes in.
	t.Cleanup(func() {
		if err := cache.Shutdown(); err != nil {
			t.Errorf("the rig's cache Shutdown: %v", err)
		}
	})
	t.Cleanup(pool.Stop)
	streams := segment.NewStreams(1, core.JournalID{1}, f.set, pool, cache, d.Sink)
	t.Cleanup(func() { _ = streams.Close() })
	t.Cleanup(d.Stop)
	pool.Start()
	for deadline := time.Now().Add(10 * time.Second); pool.Counters().Spares < 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the rig's pool never readied a spare: %+v", pool.Counters())
		}
	}
	// The pool settles, its opening spare made or refused at the maximum, so
	// no make is in flight when the test starts; a pool the maximum leaves
	// short answers its idle shortage.
	if err := pool.WaitSpares(t.Context()); err != nil && !errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("WaitSpares once the rig's spare was ready: %v", err)
	}
	f.dur, f.streams, f.counters = d, streams, counters
	d.Start(streams)
	return d
}

// appendRecord appends one content record of id through the rig's real
// stream and returns where it landed: a true ledger entry whose durability
// the gate answers by — not durable until a sync has covered it, which the
// row leads and the seam's hold may park.
func (f *retireFixture) appendRecord(t *testing.T, id core.FileID, v core.Version) segment.Location {
	t.Helper()
	seq, err := f.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	pl, err := f.streams.Stream(0).Append(format.RecordHeader{
		Kind: format.KindWrite, File: id, Extent: core.Extent{Off: 0, Len: 16},
		Seq: seq, Version: v, Tag: 1,
	}, format.RecordBody{Payload: make([]byte, 16), MTime: 1})
	if err != nil {
		t.Fatalf("the rig's append: %v", err)
	}
	return pl.Loc
}

// queuedEntry reports whether the worker's queue still holds seg's entry,
// and whether that entry still carries recorded locations. The rows assert
// requeue and drop with it: a requeue keeps the entry and its locations, a
// drop empties the queue, and a tick scan's prompt-only re-offer fills it
// again with none.
func queuedEntry(w *Worker, seg core.SegmentID) (queued, located bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.entries[seg]
	return ok, ok && len(e.locs) != 0
}

// waitCond polls cond, with a short pause between polls, until it holds
// inside the bounded window, failing the test when it never does.
func waitCond(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); ; time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened inside %v", what, d)
			return
		}
	}
}

// tick runs what one tick of the worker runs, the scan and then the pass, on
// the caller's goroutine. A test that never starts the worker drives it with
// tick and pass, so no scan it did not ask for can offer a segment beside its
// own offers: the scan rightly offers any sealed segment nothing holds,
// one still being set up or one handed over and not yet retired included.
func tick(w *Worker) {
	w.scan()
	w.pass()
}

// waitRetired waits for the retirer to report its next completed retirement
// and fails the test unless it is want's.
func (f *retireFixture) waitRetired(t *testing.T, want core.SegmentID) {
	t.Helper()
	select {
	case id := <-f.retired:
		if id != want {
			t.Fatalf("the retirer retired segment %v, want %v", id, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the handed-over segment %v never retired", want)
	}
}

// recordedExec hands each call to the executor it wraps and counts them: the
// requirement these tests assert on is which hand-overs reach the executor,
// and a wrapper that records the call and passes it through, never answering
// in its place, keeps that record.
type recordedExec struct {
	next Executor
	mu   sync.Mutex
	n    int
}

func (e *recordedExec) Enqueue(id core.SegmentID, reason segment.Reason) {
	e.mu.Lock()
	e.n++
	e.mu.Unlock()
	e.next.Enqueue(id, reason)
}

func (e *recordedExec) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n
}

// oneRec is one header-only write record registered live of seg, so the
// tracker holds the segment: the registration the tests place between an
// offer and the worker's pass.
func oneRec(seg core.SegmentID) Rec {
	return Rec{
		Kind: format.KindWrite, File: fid(3), Seg: seg,
		Ext:  core.Extent{Off: 0, Len: 4096},
		Pair: index.Numbers{Version: ver(2), Seq: 1}, Seq: 1,
	}
}

// TestEmptiedRetiresANotHeldSealedSegment: the mover's offer of a fresh,
// not-held, sealed segment is claimed, re-checked, gated and handed over as
// a NotHeld retirement: the retirer reports one retirement, the freed
// counter rises by the segment's accounted size, the ledger's snapshot drops
// the segment, and nothing counts a double retire.
func TestEmptiedRetiresANotHeldSealedSegment(t *testing.T) {
	f := newRetireFixture(t)
	w := f.worker(t, nil, f.retirer)
	seg := f.sealed(t)

	w.Emptied(seg, at64(seg))
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("Emptied retired segment %v, want %v", id, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Emptied of a not-held sealed segment: no retirement arrived, want segment %v", seg)
	}

	for _, row := range f.set.Snapshot() {
		if row.ID == seg {
			t.Fatalf("the retired segment %v is still in the ledger's snapshot, want it gone", seg)
		}
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(segCap); got != want {
		t.Fatalf("FreedBytes after one retirement = %d, want %d", got, want)
	}
	if got := f.set.Counters().DoubleRetires; got != 0 {
		t.Fatalf("DoubleRetires = %d, want 0: one offer, one retirement", got)
	}
}

// TestANotYetDurableRecordRequeuesUntilItsSyncCoversIt: the mover's offer
// names a record whose sync cannot complete — a real record of the rig's
// real stream, its fsync parked at the seam — and the real ledger answers it
// not durable, so the entry keeps requeueing and no hand-over reaches the
// executor while the fsync stands. The requeue itself is read in process:
// two passes ran over the candidate and the queue entry kept its recorded
// location, which only a requeue does — a drop empties the entry, and the
// tick scan's prompt-only re-offer fills it with none. The released fsync
// covers the record, and the requeued offer retires the segment.
func TestANotYetDurableRecordRequeuesUntilItsSyncCoversIt(t *testing.T) {
	f := newRetireFixture(t)
	seg := f.sealed(t)
	d := f.gate(t)
	exec := &recordedExec{next: f.retirer}
	w := NewWorker(f.set, f.tr, d, exec)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)

	var passes atomic.Int32
	w.afterClaim = func(core.SegmentID) { passes.Add(1) }

	loc := f.appendRecord(t, fid(3), ver(1))
	hold := f.seam.Hold(t, kit.OpSync, format.SegmentName(loc.Segment))
	syncDone := make(chan error, 1)
	go func() { _, err := d.Sync(context.Background(), fid(3)); syncDone <- err }()
	select {
	case <-hold.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("the recorded record's sync was never issued: no fsync reached the seam's hold")
	}
	if d.Durable(loc) {
		t.Fatal("the ledger answered the record durable while its fsync stood parked at the seam, want not durable")
	}

	// The worker starts only now: the segment is sealed and empty from the
	// start, so a tick scan running earlier would offer it prompt-only,
	// freeze a pending tail without the parked record and retire it.
	w.Start()
	w.Emptied(seg, loc)
	waitCond(t, 5*time.Second, "two passes over the refused candidate", func() bool {
		return passes.Load() >= 2
	})
	if queued, located := queuedEntry(w, seg); !queued || !located {
		t.Fatalf("the refused candidate's queue entry is queued=%v located=%v, want the requeue to keep it with its recorded location", queued, located)
	}
	if got := exec.count(); got != 0 {
		t.Fatalf("Enqueue called %d times while the offer's record could not sync, want 0", got)
	}
	// Bounding window, not a truth: the fast ticks ran further passes inside
	// it, and each must have been refused by the still-parked record.
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v while its offer's record could not sync, want none", id)
	case <-time.After(300 * time.Millisecond):
	}

	hold.Release()
	select {
	case err := <-syncDone:
		if err != nil {
			t.Fatalf("Sync after its parked fsync was released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Sync never returned once its parked fsync was released")
	}
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("after the record went durable, retired segment %v, want %v", id, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("after the record went durable, no retirement arrived, want segment %v", seg)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(segCap); got != want {
		t.Fatalf("FreedBytes after the requeued offer's retirement = %d, want %d", got, want)
	}
	if got := f.set.Counters().DoubleRetires; got != 0 {
		t.Fatalf("DoubleRetires = %d, want 0", got)
	}
}

// TestTheHandOverWaitsOnARecordAnotherMoverLeftUnsynced: an offer may name a
// record that is already durable — one mover's crossing — while another
// record of the same stream, appended after that sync was issued, still
// cannot sync: the shape of a truncation whose cut emptied a segment behind
// a record the offer names nowhere. The offer's own gate answers durable, so
// only the hand-over's pending-record barrier stands between the segment and
// an unlink that would lose the unsynced record; the release covers it and
// exactly one retirement follows.
func TestTheHandOverWaitsOnARecordAnotherMoverLeftUnsynced(t *testing.T) {
	f := newRetireFixture(t)
	seg := f.sealed(t)
	d := f.gate(t)
	exec := &recordedExec{next: f.retirer}
	w := NewWorker(f.set, f.tr, d, exec)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)

	// The first mover's record, appended and made durable by its own sync:
	// the record its offer is gated on.
	first := f.appendRecord(t, fid(3), ver(1))
	if _, err := d.Sync(context.Background(), fid(3)); err != nil {
		t.Fatalf("the first record's sync: %v", err)
	}
	if !d.Durable(first) {
		t.Fatal("the first record answered not durable after its own sync completed, want durable")
	}

	// The second mover's record, appended after that sync returned — beyond
	// everything it captured — and parked at the seam: not durable.
	second := f.appendRecord(t, fid(4), ver(1))
	if second.Segment != first.Segment {
		t.Fatalf("the two records landed in segments %v and %v, want the stream's one shared active segment", first.Segment, second.Segment)
	}
	hold := f.seam.Hold(t, kit.OpSync, format.SegmentName(second.Segment))
	syncDone := make(chan error, 1)
	go func() { _, err := d.Sync(context.Background(), fid(4)); syncDone <- err }()
	select {
	case <-hold.Reached():
	case <-time.After(5 * time.Second):
		t.Fatal("the second record's sync was never issued: no fsync reached the seam's hold")
	}
	if d.Durable(second) {
		t.Fatal("the second record answered durable while its fsync stood parked at the seam, want not durable")
	}

	// The worker starts only now: the segment is sealed and empty from the
	// start, so a tick scan running earlier would offer it prompt-only,
	// freeze a pending tail without the parked record and retire it.
	w.Start()

	// The offer names the durable record alone. Bounding window, not a
	// truth: full scan passes run inside it, and each must be held back by
	// the pending record the gate adds.
	w.Emptied(seg, first)
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v while the second record stood unsynced, want the hand-over held back", id)
	case <-time.After(300 * time.Millisecond):
	}
	if got := exec.count(); got != 0 {
		t.Fatalf("Enqueue called %d times while the second record stood unsynced, want 0", got)
	}

	// The release covers the pending record, the barrier lifts and the
	// handed-back candidate retires — once.
	hold.Release()
	select {
	case err := <-syncDone:
		if err != nil {
			t.Fatalf("the second record's Sync after its parked fsync was released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second record's Sync never returned once its parked fsync was released")
	}
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("after the pending record went durable, retired segment %v, want %v", id, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("after the pending record went durable, no retirement arrived, want segment %v", seg)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(segCap); got != want {
		t.Fatalf("FreedBytes after the held-back candidate's retirement = %d, want %d", got, want)
	}
	if got := f.set.Counters().DoubleRetires; got != 0 {
		t.Fatalf("DoubleRetires = %d, want 0", got)
	}
}

// TestHeldRecheckUnderTheClaimDropsTheCandidate: a live-record registration
// landing between the offer and the worker's pass is caught by the Held
// re-check under the claim — the candidate is dropped, nothing reaches the
// executor — and the record's release is what makes the segment offerable
// again, by the tick scan's fresh prompt rather than the dropped entry.
func TestHeldRecheckUnderTheClaimDropsTheCandidate(t *testing.T) {
	f := newRetireFixture(t)
	exec := &recordedExec{next: f.retirer}
	// Collected before Start, so the record is registered between the offer
	// and the first pass, exactly as a registration that raced the offer.
	w := NewWorker(f.set, f.tr, nil, exec)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	seg := f.sealed(t)

	rec := oneRec(seg)
	f.tr.Register(rec)
	w.Emptied(seg, at64(seg))
	w.Start()

	// Bounding window, not a truth: no hand-over may reach the executor
	// while the record is registered, and the worker ticks fast enough
	// that several passes ran inside it.
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v while its record was registered, want no retirement", id)
	case <-time.After(300 * time.Millisecond):
	}
	if got := exec.count(); got != 0 {
		t.Fatalf("Enqueue called %d times for a segment held again, want 0", got)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(0); got != want {
		t.Fatalf("FreedBytes while the segment was held = %d, want %d", got, want)
	}

	// The release leaves the segment not held; the scan offers it and the
	// retirement lands, proving the entry's drop left nothing stalled.
	f.tr.Unregister(rec)
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("retired segment %v after the record's release, want %v", id, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no retirement after the record's release, want segment %v", seg)
	}
}

// TestAPromptOnlyCandidateWaitsOneTickALocatedOneDoesNot: a prompt-only
// candidate waits until a full tick has passed since it was first offered —
// with a tick far longer than any test wait, it never retires — while a
// candidate that gains a location meanwhile is handed over on the next pass,
// tick or not, because the location's gate answer replaces the wait.
func TestAPromptOnlyCandidateWaitsOneTickALocatedOneDoesNot(t *testing.T) {
	f := newRetireFixture(t)
	w := NewWorker(f.set, f.tr, nil, f.retirer)
	w.tickEvery = time.Hour
	t.Cleanup(w.Stop)
	w.Start()
	seg := f.sealed(t)

	w.Prompt(seg)
	// Bounding window, not a truth: no tick has passed, so no prompt-only
	// hand-over may happen.
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v before one tick, want the backstop to hold the prompt-only candidate", id)
	case <-time.After(300 * time.Millisecond):
	}

	w.Emptied(seg, at64(seg))
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("retired segment %v, want %v", id, seg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("a candidate with a recorded location was not handed over without a tick, want segment %v retired", seg)
	}
}

// TestTheTickScanOffersWhatNothingHolds: the tick scan offers a sealed
// segment nothing offered by hand, and its retirement lands after the
// backstop's tick; a sealed segment whose record is registered is skipped by
// the same scan and never handed over.
func TestTheTickScanOffersWhatNothingHolds(t *testing.T) {
	f := newRetireFixture(t)
	f.worker(t, nil, f.retirer)
	seg := f.sealed(t)
	held := f.sealed(t)
	heldRec := oneRec(held)
	f.tr.Register(heldRec)

	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("the scan retired segment %v, want %v", id, seg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the tick scan never offered the untouched sealed segment %v, want its retirement", seg)
	}

	// Bounding window, not a truth: several scans ran inside it, and each
	// must skip the segment whose record is registered.
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v whose record is registered, want no retirement", id)
	case <-time.After(300 * time.Millisecond):
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(segCap); got != want {
		t.Fatalf("FreedBytes with one segment freed = %d, want %d: the held segment must not be freed", got, want)
	}
}

// TestTwoWorkersRetireOneSegmentOnce: two workers over one set, tracker and
// executor, both offered the same segment, retire it exactly once: one
// retirement, its bytes freed once, the footprint lowered once, the segment
// gone from the ledger.
//
// Both workers may hand the segment over. Each releases its claim before
// its hand-over, so the second can reach the executor after the first's
// retirement has completed and left the queue. That retire then finds the
// segment gone and subtracts nothing. RFC 1 §7.3 counts such a retire and
// calls it harmless: two paths that can select one segment will sooner or
// later both retire it. So the double-retire count is bounded by the extra
// hand-overs, not held at zero.
func TestTwoWorkersRetireOneSegmentOnce(t *testing.T) {
	f := newRetireFixture(t)
	exec := &recordedExec{next: f.retirer}
	w1 := f.worker(t, nil, exec)
	w2 := f.worker(t, nil, exec)
	seg := f.sealed(t)
	usedBefore := f.set.Counters().UsedBytes

	w1.Emptied(seg, at64(seg))
	w2.Emptied(seg, at64(seg))
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("retired segment %v, want %v", id, seg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("two workers on one segment: no retirement arrived, want segment %v", seg)
	}
	w1.Stop()
	w2.Stop()

	// The join has happened, so every hand-over of seg is in the executor's
	// queue or already drained. The queue runs in order and no claim is held
	// any more, so the sentinel retires only after the executor has tried
	// every hand-over of seg queued before it. The sentinel is made only
	// now: a running worker's tick scan would offer it too.
	sentinel := f.sealed(t)
	f.retirer.Enqueue(sentinel, segment.NotHeld)
	select {
	case id := <-f.retired:
		if id != sentinel {
			t.Fatalf("a second retirement of segment %v arrived, want exactly one of %v and then the sentinel %v", id, seg, sentinel)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the sentinel segment %v never retired, want it retired behind every hand-over of %v", sentinel, seg)
	}

	handovers := exec.count()
	if handovers < 1 {
		t.Fatalf("hand-overs of segment %v = %d, want at least 1", seg, handovers)
	}
	if got, limit := f.set.Counters().DoubleRetires, uint64(handovers-1); got > limit {
		t.Fatalf("DoubleRetires = %d after %d hand-overs, want at most %d: only a hand-over past the first may find the segment gone", got, handovers, limit)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(2*segCap); got != want {
		t.Fatalf("FreedBytes after two offers and the sentinel = %d, want %d: each segment is freed once", got, want)
	}
	// usedBefore counts seg but not the sentinel, made and retired since.
	if got, want := f.set.Counters().UsedBytes, usedBefore-segCap; got != want {
		t.Fatalf("UsedBytes after the retirements = %d, want %d: the footprint falls by each segment once", got, want)
	}
	for _, row := range f.set.Snapshot() {
		if row.ID == seg {
			t.Fatalf("the segment %v is still in the ledger's snapshot, want it gone", seg)
		}
	}
}

// TestAHandOverAfterTheRetirementCountsOneDoubleRetire: a hand-over that
// reaches the executor once the segment's retirement has completed — the
// late second hand-over two workers can make, each releasing its claim
// before handing over — retires nothing: no second retirement, no bytes
// freed or footprint lowered again, and exactly one double retire counted
// (RFC 1 §7.3).
func TestAHandOverAfterTheRetirementCountsOneDoubleRetire(t *testing.T) {
	f := newRetireFixture(t)
	exec := &recordedExec{next: f.retirer}
	w := f.worker(t, nil, exec)
	seg := f.sealed(t)
	usedBefore := f.set.Counters().UsedBytes

	w.Emptied(seg, at64(seg))
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("retired segment %v, want %v", id, seg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no retirement arrived, want segment %v", seg)
	}
	w.Stop()

	// The retired signal fires inside the retirement, before the executor
	// drops seg from its queue; a hand-over then would be deduplicated, not
	// late. The queue runs in order on one goroutine, so a first sentinel's
	// retirement says seg's retirement has returned and left the queue.
	retireSentinel := func(what string) core.SegmentID {
		t.Helper()
		sentinel := f.sealed(t)
		f.retirer.Enqueue(sentinel, segment.NotHeld)
		select {
		case id := <-f.retired:
			if id != sentinel {
				t.Fatalf("%s: segment %v retired, want only the sentinel %v", what, id, sentinel)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: the sentinel segment %v never retired", what, sentinel)
		}
		return sentinel
	}
	retireSentinel("behind the first retirement")

	// The late hand-over, then a sentinel behind it: its retirement says the
	// late one was tried.
	exec.Enqueue(seg, segment.NotHeld)
	retireSentinel("behind the late hand-over")

	if got, want := exec.count(), 2; got != want {
		t.Fatalf("hand-overs of segment %v = %d, want %d: the worker's and the late one", seg, got, want)
	}
	if got, want := f.set.Counters().DoubleRetires, uint64(1); got != want {
		t.Fatalf("DoubleRetires = %d, want %d: the late hand-over finds the segment gone and is counted", got, want)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(3*segCap); got != want {
		t.Fatalf("FreedBytes = %d, want %d: the segment and the two sentinels, each freed once", got, want)
	}
	// usedBefore counts seg but not the sentinels, made and retired since.
	if got, want := f.set.Counters().UsedBytes, usedBefore-segCap; got != want {
		t.Fatalf("UsedBytes = %d, want %d: the late hand-over lowers the footprint by nothing", got, want)
	}
}

// TestARefusedClaimDropsTheEntryALaterPromptReoffers: a candidate whose
// claim another holder refuses is dropped, its recorded location with it.
// The drop is read in process: a pass claimed, was refused, and the queue
// entry is gone — where a requeue would have kept it, location and all, and
// every later pass would have found the claim still taken and re-refused.
// A later Prompt offers the segment again fresh, with no location, and the
// retirement lands.
func TestARefusedClaimDropsTheEntryALaterPromptReoffers(t *testing.T) {
	f := newRetireFixture(t)
	w := NewWorker(f.set, f.tr, nil, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	seg := f.sealed(t)

	if !f.set.Claim(seg) {
		t.Fatalf("Claim: the external claim could not take the segment")
	}
	claimed := make(chan struct{})
	var once sync.Once
	w.afterClaim = func(core.SegmentID) { once.Do(func() { close(claimed) }) }
	w.Start()

	w.Emptied(seg, at64(seg))
	select {
	case <-claimed:
	case <-time.After(2 * time.Second):
		t.Fatalf("the worker never ran its pass over the refused claim, want the pass to have claimed and been refused")
	}

	// The pass refused the claim and dropped the entry; the bounded wait
	// covers the drop landing on the worker's goroutine behind the claim
	// the hook reports. A requeue would have kept the entry here for the
	// external claim stands, so every later pass finds nothing new.
	waitCond(t, 2*time.Second, "the refused claim to drop the candidate's entry", func() bool {
		queued, _ := queuedEntry(w, seg)
		return !queued
	})

	// The external claim gone, the later prompt re-offers the segment fresh
	// and the retirement lands.
	f.set.Release(seg)
	w.Prompt(seg)
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("retired segment %v, want %v", id, seg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the later Prompt did not re-offer the dropped candidate, want segment %v's retirement", seg)
	}
	if got := f.set.Counters().DoubleRetires; got != 0 {
		t.Fatalf("DoubleRetires = %d, want 0", got)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(segCap); got != want {
		t.Fatalf("FreedBytes after the re-offer's retirement = %d, want %d", got, want)
	}
}

// TestStopJoinsAndLaterOffersDrop: Stop joins the worker's goroutine, offers
// after it drop, and the executor is never reached — the freed counter stays
// zero, the segment stays in the ledger, and no retirement is completed.
func TestStopJoinsAndLaterOffersDrop(t *testing.T) {
	f := newRetireFixture(t)
	exec := &recordedExec{next: f.retirer}
	w := NewWorker(f.set, f.tr, nil, exec)
	w.tickEvery = 10 * time.Millisecond
	w.Start()
	w.Stop() // returning at all is Stop joining, within the test's own timeout

	seg := f.sealed(t)
	w.Emptied(seg, at64(seg))
	w.Prompt(seg)
	// Bounding window, not a truth: the offers dropped synchronously inside
	// Stop, so this only guards against a pass that escaped the join.
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v after Stop, want the offers dropped", id)
	case <-time.After(200 * time.Millisecond):
	}
	if got := exec.count(); got != 0 {
		t.Fatalf("Enqueue called %d times after Stop, want 0: the executor was reached past a joined worker", got)
	}
	if got, want := f.retirer.Counters().FreedBytes, uint64(0); got != want {
		t.Fatalf("FreedBytes after Stop = %d, want %d", got, want)
	}
	found := false
	for _, row := range f.set.Snapshot() {
		if row.ID == seg {
			found = true
		}
	}
	if !found {
		t.Fatalf("the segment %v left the ledger without a retirement, want it still in the set", seg)
	}
	if got := f.set.Counters().DoubleRetires; got != 0 {
		t.Fatalf("DoubleRetires = %d, want 0", got)
	}
}

// TestPromptFiredFromTheSealObserverWhileARetirementCompletes: the candidate
// fires from inside the set's seal observer — whose delivery the set holds a
// lock across the whole callback — while the worker completes another
// segment's retirement concurrently, whose unlink needs the very lock the
// delivery holds. The queue-only candidate and the claim's release order
// keep this a wait, never a deadlock: every round's two segments retire, and
// the ledger counts no double retire at the end.
func TestPromptFiredFromTheSealObserverWhileARetirementCompletes(t *testing.T) {
	const rounds = 15
	f := newRetireFixture(t)
	var w *Worker
	tr := New(f.ix, func(seg core.SegmentID) { w.Prompt(seg) })
	tr.SetMember(func(seg core.SegmentID) bool {
		_, err := f.set.State(seg)
		return err == nil
	})
	w = NewWorker(f.set, tr, nil, f.retirer)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)
	f.set.OnSeal(tr.SealObserved)
	w.Start()

	for round := 0; round < rounds; round++ {
		ended := f.takeIn(t)
		if err := f.set.End(ended); err != nil {
			t.Fatalf("End: %v", err)
		}
		copies := f.takeIn(t)
		tr.HoldEnded(ended, copies, 10)

		// The mover's offer racing the seal: the worker retires this
		// segment while the observer below fires the candidate.
		other := f.sealed(t)
		w.Emptied(other, at64(other))

		if err := f.set.Seal(copies, true); err != nil {
			t.Fatalf("Seal of the copies' segment: %v", err)
		}

		// Collect until both of the round's segments retired. Segments of
		// earlier rounds (the copies, sealed holding nothing) are re-handed
		// by later ticks' scans and tolerated here.
		want := map[core.SegmentID]struct{}{ended: {}, other: {}}
		for len(want) > 0 {
			select {
			case id := <-f.retired:
				delete(want, id)
			case <-time.After(2 * time.Second):
				t.Fatalf("retirements stalled inside the seal observer's round; still waiting for %v", want)
			}
		}
	}
	if got := f.set.Counters().DoubleRetires; got != 0 {
		t.Fatalf("DoubleRetires after %d rounds = %d, want 0", rounds, got)
	}
}

// TestClassFlightRefusesTheMatesHandOver: the guard the identity-class hold
// rule owes its safety. One record identity — one registration in each of
// two sealed segments that hold nothing else — answers both segments not
// held, and a hand-over of both at once would destroy the one record its
// class still needed: whichever retirement unlinked first, the other's
// cycle could sweep its last placement away before the re-hold landed. The
// guard keeps one in-flight retirement per class: exactly one of the two
// hand-overs proceeds, the other is refused and requeued; the first segment's
// sweep — the retirement itself reports nothing, so the sweep is driven here
// through SegmentRetired as the durable signal would — takes the original's
// registration, re-holds the survivor as its class's last placement, and
// clears the flight; and the survivor's next pass, finding it held again,
// drops it: never handed over.
func TestClassFlightRefusesTheMatesHandOver(t *testing.T) {
	f := newRetireFixture(t)
	exec := &recordedExec{next: f.retirer}
	// Never started: the test runs each of the worker's passes itself.
	w := NewWorker(f.set, f.tr, nil, exec)

	// Two sealed segments, one identity registered once in each: two
	// placements, so the class holds neither segment.
	src, mate := f.sealed(t), f.sealed(t)
	f.tr.Register(oneRec(src))
	f.tr.Register(oneRec(mate))
	if got := f.tr.Held(src); got {
		t.Fatalf("Held of the source with its class's placement = %v, want false: one identity in two placements holds neither", got)
	}
	if got := f.tr.Held(mate); got {
		t.Fatalf("Held of the mate with its class's placement = %v, want false: one identity in two placements holds neither", got)
	}

	// Both queued, in order: the first pass hands the source over and must
	// refuse the mate, whose identity class is in flight.
	w.Emptied(src, at64(src))
	w.Emptied(mate, at64(mate))
	w.pass()
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times over one class's two placements, want 1: one hand-over per class while the first is in flight", got)
	}
	if queued, located := queuedEntry(w, mate); !queued || !located {
		t.Fatalf("the refused mate's worker entry = queued %v located %v, want both true: a refusal requeues the entry, locations kept", queued, located)
	}
	if queued, _ := queuedEntry(w, src); queued {
		t.Fatalf("the handed-over source is still queued, want its entry dropped by the hand-over")
	}

	// The source's retirement, reported by the retirer as production would.
	// Until its sweep runs the class is still in flight, so a tick in between
	// refuses the mate again.
	f.waitRetired(t, src)
	tick(w)
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times after a tick between the source's retirement and its sweep, want 1: the class is in flight until the sweep", got)
	}
	if queued, located := queuedEntry(w, mate); !queued || !located {
		t.Fatalf("the mate's worker entry before the source's sweep = queued %v located %v, want both true: a refusal requeues the entry, locations kept", queued, located)
	}

	// The sweep — the durable signal's own step, driven here directly.
	f.tr.SegmentRetired(src, nil)
	if got := f.tr.Held(mate); !got {
		t.Fatalf("Held of the mate after the source's sweep = %v, want true: the class's last placement re-held it", got)
	}

	// The requeued mate's next pass finds it held and drops it, and the scan
	// after that does not offer it again.
	w.pass()
	if queued, _ := queuedEntry(w, mate); queued {
		t.Fatalf("the re-held mate is still queued after its next pass, want its entry dropped")
	}
	w.scan()
	if queued, _ := queuedEntry(w, mate); queued {
		t.Fatalf("the re-held mate is queued again after a scan, want the scan to skip a held segment")
	}
	w.pass()
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times after the sweep re-held the survivor, want 1: a held segment is never handed over", got)
	}
}

// TestReleaseClassesInFlightGivesBackOnlyItsOwnShare: two hand-overs holding
// marks naming one segment share them; the release of one leaves the other's
// marks refusing a class-mate, and only the last release clears them.
func TestReleaseClassesInFlightGivesBackOnlyItsOwnShare(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg, mate := f.seg, f.takeIn(t)
	tr.Register(oneRec(seg))
	tr.Register(oneRec(mate))
	busy, releaseFirst := tr.MarkClassesInFlight(seg)
	if busy != nil {
		t.Fatalf("MarkClassesInFlight(seg) = %v, want nil", busy)
	}
	if busy, releaseSecond := tr.MarkClassesInFlight(seg); busy != nil {
		t.Fatalf("second MarkClassesInFlight(seg) = %v, want nil", busy)
	} else {
		releaseFirst()
		if busy, _ := tr.MarkClassesInFlight(mate); len(busy) == 0 || busy[0] != seg {
			t.Fatalf("MarkClassesInFlight(mate) = %v after one release, want the segment busy", busy)
		}
		releaseSecond()
	}
	if busy, release := tr.MarkClassesInFlight(mate); busy != nil {
		t.Fatalf("MarkClassesInFlight(mate) = %v after both releases, want nil", busy)
	} else {
		release()
	}
}

// TestReleaseQueuedClassesInFlightKeepsADirectToken: a failed queued worker
// retirement releases the worker's token alone while a direct hand-over's
// marks stay standing until its own release.
func TestReleaseQueuedClassesInFlightKeepsADirectToken(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg, mate := f.seg, f.takeIn(t)
	tr.Register(oneRec(seg))
	tr.Register(oneRec(mate))
	busy, _ := tr.markClassesInFlightQueued(seg)
	if busy {
		t.Fatal("markClassesInFlightQueued(seg) = refused, want allowed")
	}
	busySegs, releaseDirect := tr.MarkClassesInFlight(seg)
	if busySegs != nil {
		t.Fatalf("MarkClassesInFlight(seg) = %v, want nil", busySegs)
	}
	tr.ReleaseQueuedClassesInFlight(seg)
	if busy, _ := tr.MarkClassesInFlight(mate); len(busy) == 0 || busy[0] != seg {
		t.Fatalf("MarkClassesInFlight(mate) = %v after the queued token released, want the segment busy from the direct token", busy)
	}
	releaseDirect()
	if busy, release := tr.MarkClassesInFlight(mate); busy != nil {
		t.Fatalf("MarkClassesInFlight(mate) = %v after the direct release, want nil", busy)
	} else {
		release()
	}
}

// TestValidateDirectHandoverMarksALateClass pins the under-claim direct
// gate: a class registered after the caller's pre-claim mark is marked under
// the standing token, while the token stays the caller's to release, and a
// segment held again refuses with ErrHeld.
func TestValidateDirectHandoverMarksALateClass(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg, mate := f.seg, f.takeIn(t)
	busy, release := tr.MarkClassesInFlight(seg)
	if busy != nil {
		t.Fatalf("MarkClassesInFlight(seg) = %v, want nil", busy)
	}
	late := func(s core.SegmentID) Rec {
		r := oneRec(s)
		r.File = fid(4)
		r.Pair = index.Numbers{Version: ver(3), Seq: 2}
		r.Seq = 2
		return r
	}
	tr.Register(late(seg))
	tr.Register(late(mate))
	if err := tr.ValidateDirectHandover(seg); err != nil {
		t.Fatalf("ValidateDirectHandover(seg) = %v, want nil", err)
	}
	if busy, r := tr.MarkClassesInFlight(mate); len(busy) == 0 || busy[0] != seg {
		t.Fatalf("MarkClassesInFlight(mate) = %v, want segment %d busy through the late class", busy, seg)
	} else {
		r()
	}
	release()
	if busy, r := tr.MarkClassesInFlight(mate); busy != nil {
		t.Fatalf("MarkClassesInFlight(mate) = %v after the direct token released, want nil", busy)
	} else {
		r()
	}

	heldSeg := f.takeIn(t)
	if busy, releaseHeld := tr.MarkClassesInFlight(heldSeg); busy != nil {
		t.Fatalf("MarkClassesInFlight(heldSeg) = %v, want nil", busy)
	} else {
		held := late(heldSeg)
		held.File = fid(5)
		held.Pair = index.Numbers{Version: ver(4), Seq: 3}
		held.Seq = 3
		tr.Register(held)
		if err := tr.ValidateDirectHandover(heldSeg); !errors.Is(err, segment.ErrHeld) {
			t.Fatalf("ValidateDirectHandover over a segment held again = %v, want %v", err, segment.ErrHeld)
		}
		releaseHeld()
	}
}

// TestFailedClassMarksStayAcrossAnUnmovedRetry pins that a segment whose
// retirement failed after moving storage keeps its class marks even when a
// retry fails without moving anything and gives back the last hand-over
// token; only the segment's own sweep clears them.
func TestFailedClassMarksStayAcrossAnUnmovedRetry(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg, mate := f.seg, f.takeIn(t)
	tr.Register(oneRec(seg))
	tr.Register(oneRec(mate))
	if busy, _ := tr.markClassesInFlightQueued(seg); busy {
		t.Fatal("markClassesInFlightQueued(seg) = refused, want allowed")
	}
	tr.MarkRetirementFailed(seg)
	tr.ReleaseQueuedClassesInFlight(seg)
	if !tr.RetirementFailed(seg) {
		t.Fatal("RetirementFailed = false after an unmoved failure released the token, want true")
	}
	if busy, _ := tr.MarkClassesInFlight(mate); len(busy) == 0 || busy[0] != seg {
		t.Fatalf("MarkClassesInFlight(mate) = %v after an unmoved retry failed, want segment %d still busy", busy, seg)
	}
	tr.SegmentUnlinked(seg)
	if tr.RetirementFailed(seg) {
		t.Fatal("RetirementFailed = true after the segment's own sweep cleared the marks, want false")
	}
	if busy, release := tr.MarkClassesInFlight(mate); busy != nil {
		t.Fatalf("MarkClassesInFlight(mate) = %v after the sweep, want nil", busy)
	} else {
		release()
	}
}

// TestGateQueuedHandoverMarksAClassRegisteredAfterTheWorkerToken pins that
// the queued retirement's gate walks the segment's current classes: a repack
// may have re-registered a class in the segment after the worker took its
// marks, and that class must hold the segment through a class-mate's flight.
func TestGateQueuedHandoverMarksAClassRegisteredAfterTheWorkerToken(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg, mate := f.seg, f.takeIn(t)
	dummy := f.takeIn(t)
	tr.Register(oneRec(seg))
	tr.Register(oneRec(dummy))
	if busy, _ := tr.markClassesInFlightQueued(seg); busy {
		t.Fatal("markClassesInFlightQueued(seg) = refused, want allowed")
	}
	late := func(s core.SegmentID) Rec {
		r := oneRec(s)
		r.File = fid(4)
		r.Pair = index.Numbers{Version: ver(3), Seq: 2}
		r.Seq = 2
		return r
	}
	tr.Register(late(seg))
	tr.Register(late(mate))
	if err := tr.GateQueuedHandover(seg); err != nil {
		t.Fatalf("GateQueuedHandover(seg) = %v, want nil", err)
	}
	if busy, release := tr.MarkClassesInFlight(mate); len(busy) == 0 || busy[0] != seg {
		t.Fatalf("MarkClassesInFlight(mate) = %v, want segment %d busy through the class registered after the worker token", busy, seg)
	} else {
		release()
	}
}

// TestPruneClassesInFlightNeedsBothVanishedAndSwept: the janitor behind the
// in-flight class gate clears a mark only when both of the hand-over's ends
// lie behind it — the retiring segment answers gone from the set, and the
// registry holds no placement of the marked class in it. Neither leg alone
// does: a still-member segment has not retired at all, and a gone segment
// whose registrations still stand is in the gap between its set exit and
// its sweep, the very gap the mark covers, and only the registry's leaving —
// what the sweep's takes do, re-holding the survivor with them — says the
// flight is over.
func TestPruneClassesInFlightNeedsBothVanishedAndSwept(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	gone, mate := f.seg, f.takeIn(t)
	present := true
	tr.SetMember(func(core.SegmentID) bool { return present })

	tr.Register(oneRec(gone))
	tr.Register(oneRec(mate))
	class := identityOf(oneRec(gone))
	if refused := tr.markClassesInFlight(gone); refused {
		t.Fatalf("the gate refused the hand-over of a class nothing marked, want it marked and the hand-over allowed")
	}
	seg, ok := tr.inflight[class]
	if !ok || seg != gone {
		t.Fatalf("the in-flight mark after the gate's take = segment %v present %v, want it naming the handed-over segment %v", seg, ok, gone)
	}
	// The mate's hand-over consults the mark and answers refused.
	if refused := tr.markClassesInFlight(mate); !refused {
		t.Fatalf("the gate allowed the mate's hand-over beside its class's in-flight retirement, want it refused")
	}

	// Still a member: the janitor keeps the mark.
	tr.pruneClassesInFlight()
	if seg, ok := tr.inflight[class]; !ok || seg != gone {
		t.Fatalf("the in-flight mark after a prune with its segment still a member = segment %v present %v, want it kept naming %v", seg, ok, gone)
	}
	// Gone from the set is not enough: the registry still holds the
	// segment's placement, the sweep's gap the mark exists for.
	present = false
	tr.pruneClassesInFlight()
	if seg, ok := tr.inflight[class]; !ok || seg != gone {
		t.Fatalf("the in-flight mark after a prune over a gone segment whose placement is still registered = segment %v present %v, want it kept naming %v: the sweep has not run", seg, ok, gone)
	}
	// The registration leaving — the sweep's own step, which re-holds the
	// survivor with the same take — is the mark's other half.
	tr.Unregister(oneRec(gone))
	if got := tr.Held(mate); !got {
		t.Fatalf("Held of the mate after the release of the gone placement = %v, want true: the survivor re-held", got)
	}
	tr.pruneClassesInFlight()
	if seg, ok := tr.inflight[class]; ok {
		t.Fatalf("the in-flight mark after a prune over a gone segment with no placement left = segment %v present %v, want it cleared", seg, ok)
	}
	// The flight over, the mate's hand-over is the gate's to answer by its
	// hold alone.
	if refused := tr.markClassesInFlight(mate); refused {
		t.Fatalf("the gate refused the mate's hand-over after its class's flight ended, want it allowed again")
	}
}

// TestClassFlightSweepBetweenHeldReadAndGateNeverHandsOver: the one
// interleaving the per-gate tests cannot see — the in-flight source's sweep
// landing inside a mate's pass, between its Held read and its class-gate
// consult. The Held read answers false (the class stood in two places), the
// sweep re-holds the mate as its class's last placement beside clearing the
// mark inside the one registry section it takes both in, and the gate's
// consult — the first thing on the pass to take that registry again — finds
// no mark and allows: a hand-over would retire the mate holding the class's
// last, still-undroppable placement, destroying a record whose covered
// older records survive elsewhere. The re-read past the gate is what sees
// the committed re-hold, drops the entry and never hands the mate over.
func TestClassFlightSweepBetweenHeldReadAndGateNeverHandsOver(t *testing.T) {
	f := newRetireFixture(t)
	exec := &recordedExec{next: f.retirer}
	// Never started: the test runs each of the worker's passes itself.
	w := NewWorker(f.set, f.tr, nil, exec)
	tr := f.tr

	// One identity over two placements: the source and its mate, neither
	// held while the class stands in two places.
	src, mate := f.sealed(t), f.sealed(t)
	tr.Register(oneRec(src))
	tr.Register(oneRec(mate))

	// The flight: the source is handed over and the real retirer retires
	// it, its sweep not yet relayed, exactly the production window a mate's
	// pass can land inside.
	w.Emptied(src, at64(src))
	w.pass()
	f.waitRetired(t, src)
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times for the source's hand-over, want 1", got)
	}

	// The mate's pass, with the source's sweep driven inside the window: the
	// hook runs between the mate's Held read (still false — the sweep has not
	// run) and the class gate's consult.
	swept := false
	w.beforeGate = func(id core.SegmentID) {
		if id != mate || swept {
			return
		}
		swept = true
		tr.SegmentRetired(src, nil)
	}
	w.Emptied(mate, at64(mate))
	w.pass()
	if !swept {
		t.Fatal("the mate's pass never reached the class gate, so the sweep did not land inside its window")
	}
	// The sweep re-holded the mate as its class's last placement.
	if got := tr.Held(mate); !got {
		t.Fatalf("Held of the mate after the source's sweep = %v, want true: the class's last placement re-held it", got)
	}

	// The fixed path drops the entry at the re-read; the bug handed the mate
	// over. Whichever branch ran, the entry is gone - the hand-over count is
	// the verdict.
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times with the mate's survivor re-hold committed before its gate consult, want 1: a swept class's mate must never be handed over", got)
	}
	if queued, _ := queuedEntry(w, mate); queued {
		t.Fatalf("the mate is still queued after the pass that found it re-held, want its entry dropped")
	}
	w.scan()
	if queued, _ := queuedEntry(w, mate); queued {
		t.Fatalf("the mate's worker entry is back after a scan, want it dropped: a held segment is not a candidate")
	}
	w.pass()
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times after a tick over the re-held mate, want 1: a held segment is never handed over", got)
	}
}

// TestClassFlightItsOwnMarkDoesNotRefuseItsSegment: a hand-over that never
// ends in a sweep — here a real retirer of a read-only journal, which
// refuses every retirement whole before it claims anything, the same shape
// a retirer re-check finding the segment held again or a pass whose carry
// kept it leaves — keeps the marks it made and the segment a member with
// them: refused by its own mark on every later pass, it would never be
// reclaimed again, which is the wedge re-born. The gate's own mark is not
// busy for the marked segment: a registration making it held again and a
// release making it not-held once more, its second hand-over proceeds while
// a mate under the same mark keeps answering refused, and the re-mark names
// the same segment for the same class — no state changed.
func TestClassFlightItsOwnMarkDoesNotRefuseItsSegment(t *testing.T) {
	f := newRetireFixture(t)
	// The read-only retirer: a real Retirer whose every retirement is
	// refused whole — no ledger call, no claim, no storage — so the hand-overs
	// the test counts end in no sweep and the segments stay members.
	ro := segment.NewRetirer(segment.RetirerConfig{
		Set:   f.set,
		Cache: segment.NewDescriptors(f.seam.FS(), format.SegmentName, core.NewDescriptorBudget(64)),
		Maker: segment.NewMaker(f.seam.FS(), f.set, 1<<62, f.last, nil),
		FS:    f.seam.FS(),
		ReadOnly: func() error {
			return errors.New("reclaim: the test journal is read-only")
		},
	})
	ro.Start()
	t.Cleanup(ro.Stop)
	exec := &recordedExec{next: ro}
	// Never started: the test runs each of the worker's passes itself. With no
	// tick to wait out, a segment the scan finds is handed over by the pass
	// right after it.
	w := NewWorker(f.set, f.tr, nil, exec)
	w.tickEvery = 0
	tr := f.tr

	// One identity in two placements: the source holds one, the mate the
	// other, so neither segment is held.
	src, mate := f.sealed(t), f.sealed(t)
	tr.Register(oneRec(src))
	tr.Register(oneRec(mate))

	w.Emptied(src, at64(src))
	w.pass()
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times for the source's first hand-over, want 1", got)
	}
	// The abandoned mark: the source's hand-over made it, and the refused
	// retirement leaves it standing while the source is still a member.
	if seg, ok := inFlightOf(tr, identityOf(oneRec(src))); !ok || seg != src {
		t.Fatalf("the in-flight mark after the refused hand-over = segment %v present %v, want it standing and naming the source %v", seg, ok, src)
	}
	// A mate under the same mark keeps answering refused.
	if refused := tr.markClassesInFlight(mate); !refused {
		t.Fatalf("the gate allowed a mate's hand-over under the standing mark, want it refused")
	}

	// Held again: a registration of the source's own, a fresh identity's
	// sole placement, keeps the scans off it. Not-held again once the
	// registration leaves, and the second hand-over must proceed past the
	// segment's own mark.
	fresh := Rec{
		Kind: format.KindWrite, File: fid(9), Seg: src,
		Ext:  core.Extent{Off: 0, Len: 4096},
		Pair: index.Numbers{Version: ver(2), Seq: 7}, Seq: 7,
		Loc: at64(src),
	}
	tr.Register(fresh)
	if got := tr.Held(src); !got {
		t.Fatalf("Held of the source with a fresh sole placement = %v, want true: the scans must skip it", got)
	}
	w.scan()
	if queued, _ := queuedEntry(w, src); queued {
		t.Fatalf("the held source is queued after a scan, want the scan to skip a held segment")
	}
	w.pass()
	if got := exec.count(); got != 1 {
		t.Fatalf("Enqueue called %d times after a tick over the held source and its mate, want 1: the scan skips the one and the mark refuses the other", got)
	}
	tr.Unregister(fresh)
	tick(w)
	if got := exec.count(); got != 2 {
		t.Fatalf("Enqueue called %d times over the source's two hand-overs, want 2: a mark naming the candidate itself is not busy for it", got)
	}
	// The mark's final state: re-marked by the same segment, no change.
	if seg, ok := inFlightOf(tr, identityOf(oneRec(src))); !ok || seg != src {
		t.Fatalf("the re-marked in-flight mark = segment %v present %v, want it still naming the source %v", seg, ok, src)
	}
}

// inFlightOf reads the class's in-flight mark under the registry lock, the
// state the gate tests assert it settles on.
func inFlightOf(tr *Tracker, id recId) (core.SegmentID, bool) {
	tr.rm.Lock()
	defer tr.rm.Unlock()
	seg, ok := tr.inflight[id]
	return seg, ok
}

// TestAnUnreadMarkedSegmentNeverRetires is the B5 fence over the worker's own
// requeue mechanics, per the reviewer's recipe: a sealed segment the unread
// answer names is offered to the worker and requeue keeps it — nothing
// reaches the executor — and clearing the name lets the very next tick
// retire it. The set's Holds rule keeps the segment for the record whose
// bytes an access retries; the guard answers it under the claim, exactly
// where the tracker's own Held does.
func TestAnUnreadMarkedSegmentNeverRetires(t *testing.T) {
	f := newRetireFixture(t)
	seg := f.sealed(t)
	exec := &recordedExec{next: f.retirer}
	w := NewWorker(f.set, f.tr, nil, exec)
	w.tickEvery = 10 * time.Millisecond
	t.Cleanup(w.Stop)

	// Name the segment unread: the runtime's answer for a segment holding
	// a record no read returned. The flag is the test's own handle, cleared
	// to flip the worker's answer; the worker's goroutine reads it on every
	// tick, so it is atomic.
	var unread atomic.Bool
	unread.Store(true)
	w.SetUnread(func(id core.SegmentID) bool { return id == seg && unread.Load() })
	w.Start()

	at := at64(seg)
	w.Emptied(seg, at)
	waitCond(t, 5*time.Second, "a pass over the unread-named candidate", func() bool {
		queued, _ := queuedEntry(w, seg)
		return queued
	})
	if got := exec.count(); got != 0 {
		t.Fatalf("Enqueue called %d times while the segment's record was unread, want 0: no pass may hand it over", got)
	}
	// A negative wait, so the assertion is its bound: the fast ticks fired
	// many passes inside the window and each must have requeued — a
	// retirement delivered within it is exactly the failure the fence
	// exists to catch, so the window failing the test is correct.
	select {
	case id := <-f.retired:
		t.Fatalf("retired segment %v while its record was unread, want none", id)
	case <-time.After(300 * time.Millisecond):
	}
	// The entry stays queued with its recorded location across the ticks:
	// the requeue keeps it, where a drop would empty it.
	if queued, located := queuedEntry(w, seg); !queued || !located {
		t.Fatalf("the unread candidate's queue entry is queued=%v located=%v, want the requeue to keep it with its recorded location", queued, located)
	}

	// The name clears: the very next pass retires the segment, proving the
	// guard answered the name alone and nothing else wedged the queue.
	unread.Store(false)
	select {
	case id := <-f.retired:
		if id != seg {
			t.Fatalf("retired segment %v, want %v", id, seg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the segment was never retired after its record read: the guard did not answer the name")
	}
}

// TestClassMarksReleasedWakesOnLastRelease pins the class gate's release
// wake: releasing one of two hand-over tokens wakes nobody, and the last
// release reports the segment ready for a waiter to look again.
func TestClassMarksReleasedWakesOnLastRelease(t *testing.T) {
	f := newFixture(t)
	tr := New(f.ix, nil)
	seg, mate := f.seg, f.takeIn(t)
	tr.Register(oneRec(seg))
	tr.Register(oneRec(mate))
	woke := make(chan core.SegmentID, 2)
	tr.SetClassMarksReleased(func(id core.SegmentID) { woke <- id })
	busy, first := tr.MarkClassesInFlight(seg)
	if busy != nil {
		t.Fatalf("MarkClassesInFlight(seg) = %v, want nil", busy)
	}
	if busy, second := tr.MarkClassesInFlight(seg); busy != nil {
		t.Fatalf("second MarkClassesInFlight(seg) = %v, want nil", busy)
	} else {
		first()
		select {
		case id := <-woke:
			t.Fatalf("the first release woke on segment %d, want no wake while a token remains", id)
		default:
		}
		second()
	}
	select {
	case id := <-woke:
		if id != seg {
			t.Fatalf("the last release woke on segment %d, want %d", id, seg)
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the last release woke nobody")
	}
}
