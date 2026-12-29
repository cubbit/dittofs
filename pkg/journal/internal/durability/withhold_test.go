package durability_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// TestWithholdDefersTheReportToTheSettledLose pins the placement record: it
// appends and syncs the losing record and claims the piece with no event and
// no raise, and the settling Lose reports the loss once with that bit.
func TestWithholdDefersTheReportToTheSettledLose(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason = core.LossAcknowledged
	l.Synced = true

	placed, err := e.d.Withhold(context.Background(), l)
	if err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	if st := e.d.Stats(); len(st.Losses) != 0 || st.LossGeneration != 0 {
		t.Fatalf("after Withhold: losses = %+v, generation = %d, want no event and no raise", st.Losses, st.LossGeneration)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Fatalf("%d loss records after Withhold, want 1", len(lh))
	}

	ev, err := e.d.Lose(context.Background(), l)
	if err != nil {
		t.Fatalf("Lose settling the placement: %v", err)
	}
	if ev.SeqNum == 0 || ev.Offloaded || ev.Reason != core.LossAcknowledged {
		t.Errorf("settling Lose event = %+v, want an acknowledged, not-offloaded event", ev)
	}
	if st := e.d.Stats(); len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the settling Lose: losses = %+v, generation = %d, want one event and a raise of one", st.Losses, st.LossGeneration)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records after the settling Lose, want 1: the placement's record is the loss", len(lh))
	}
	if ev, err := e.d.Lose(context.Background(), l); err != nil || ev != (core.LossEvent{}) {
		t.Errorf("a second Lose of the same piece = %+v, %v, want the zero event and nil", ev, err)
	}
}

// TestWithholdCorrectsAChangedBitOnTheSettle pins the settlement whose bit
// differs from the placement record's: it appends a corrected record and
// raises the generation by the bit read then.
func TestWithholdCorrectsAChangedBitOnTheSettle(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason = core.LossAcknowledged
	l.Synced = true
	l.Offloaded = true

	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	settled := l
	settled.Offloaded = false
	ev, err := e.d.Lose(context.Background(), settled)
	if err != nil {
		t.Fatalf("Lose settling the placement: %v", err)
	}
	if ev.SeqNum == 0 || ev.Offloaded || ev.Reason != core.LossAcknowledged {
		t.Errorf("settling Lose event = %+v, want an acknowledged event with Offloaded false", ev)
	}
	if st := e.d.Stats(); st.LossGeneration != 1 {
		t.Errorf("generation = %d, want 1: the settled bit is clear", st.LossGeneration)
	}
	_, bodies := e.lossRecords()
	if len(bodies) != 2 {
		t.Fatalf("%d loss records, want the placement's and the corrected one", len(bodies))
	}
	last := bodies[len(bodies)-1]
	if last.Dropped != l.Seq || last.Offloaded || last.Reason != format.LossAcknowledged {
		t.Errorf("corrected record = %+v, want Dropped %d, Offloaded false, acknowledged", last, l.Seq)
	}
}

// TestWithholdRetryAfterASyncFailurePlacesAndReports pins a withheld
// placement whose record appended but never synced: the failure hands the
// piece back, so the retry places the record and the settle reports it.
func TestWithholdRetryAfterASyncFailurePlacesAndReports(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason = core.LossAcknowledged
	l.Synced = true
	if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, errors.New("sync boom"))); err != nil {
		t.Fatalf("schedule the sync failure: %v", err)
	}
	if placed, err := e.d.Withhold(context.Background(), l); err == nil || placed {
		t.Fatalf("Withhold under a failing sync = %v, %v, want the sync error with no placement", placed, err)
	}
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold retry = %v, %v, want the record placed", placed, err)
	}
	ev, err := e.d.Lose(context.Background(), l)
	if err != nil {
		t.Fatalf("Lose settling the retried placement: %v", err)
	}
	if ev.SeqNum == 0 || ev.Offloaded || ev.Reason != core.LossAcknowledged {
		t.Errorf("settling Lose event = %+v, want an acknowledged, not-offloaded event", ev)
	}
	if st := e.d.Stats(); len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the settled retry: losses = %+v, generation = %d, want one event and a raise of one", st.Losses, st.LossGeneration)
	}
}

// TestWithholdDeferredSettleReportsAndDefersTheCopy pins a deferred
// settlement of a withheld placement: the loss is reported with the settled
// bit and the deferral is registered for the retiring copy, with no
// corrected record appended now and no leaked holder.
func TestWithholdDeferredSettleReportsAndDefersTheCopy(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason = core.LossAcknowledged
	l.Synced = true
	l.Offloaded = true
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	settled := l
	settled.Offloaded = false
	settled.Deferred = true
	settled.Seg = 7
	ev, err := e.d.Lose(context.Background(), settled)
	if err != nil {
		t.Fatalf("Lose settling the deferred placement: %v", err)
	}
	if ev.SeqNum == 0 || ev.Offloaded || !ev.Deferred || ev.Reason != core.LossAcknowledged {
		t.Errorf("deferred settle event = %+v, want an acknowledged, not-offloaded, deferred event", ev)
	}
	if st := e.d.Stats(); len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the deferred settle: losses = %+v, generation = %d, want one event and a raise of one", st.Losses, st.LossGeneration)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records after the deferred settle, want the withheld one alone", len(lh))
	}
	deferred := e.d.DeferredAgainst(settled.Seg)
	if len(deferred) != 1 || deferred[0].Offloaded || deferred[0].Seq != settled.Seq || deferred[0].Deferred != true {
		t.Fatalf("DeferredAgainst(%d) = %+v, want the settled loss with its clear bit", settled.Seg, deferred)
	}
	if ev, err := e.d.Lose(context.Background(), settled); err != nil || ev != (core.LossEvent{}) {
		t.Errorf("a repeated deferred settle = %+v, %v, want the zero event and nil", ev, err)
	}
	if st := e.d.Stats(); len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the repeated deferred settle: losses = %+v, generation = %d, want no second report", st.Losses, st.LossGeneration)
	}
	if !e.d.EndDeferral(settled.Seg, deferred[0]) {
		t.Error("EndDeferral = false, want the registered entry ended")
	}
}

// TestWithholdDeferredSettleReplacesTheDeferralsBit pins a deferred settle
// whose offloaded bit changed since the deferral was registered: the copy
// writes the record with the settled bit, not the stale one.
func TestWithholdDeferredSettleReplacesTheDeferralsBit(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason = core.LossAcknowledged
	l.Synced = true
	l.Offloaded = false
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	first := l
	first.Deferred = true
	first.Seg = 7
	first.Offloaded = true
	if ev, err := e.d.Lose(context.Background(), first); err != nil || !ev.Offloaded {
		t.Fatalf("first deferred settle = %+v, %v, want the offloaded event", ev, err)
	}
	second := first
	second.Offloaded = false
	if ev, err := e.d.Lose(context.Background(), second); err != nil || ev.Offloaded || ev.SeqNum == 0 {
		t.Fatalf("second deferred settle = %+v, %v, want the settled clear-bit event", ev, err)
	}
	deferred := e.d.DeferredAgainst(second.Seg)
	if len(deferred) != 1 || deferred[0].Offloaded || !deferred[0].Deferred {
		t.Fatalf("DeferredAgainst(%d) = %+v, want one entry with the settled clear bit", second.Seg, deferred)
	}
	old := first
	if e.d.EndDeferral(second.Seg, old) {
		t.Error("EndDeferral with the old bit = true, want false: the replaced entry must not end unwritten")
	}
	if left := e.d.DeferredAgainst(second.Seg); len(left) != 1 {
		t.Errorf("DeferredAgainst(%d) = %+v after ending the old entry, want the current entry kept", second.Seg, left)
	}
	if !e.d.EndDeferral(second.Seg, deferred[0]) {
		t.Error("EndDeferral with the current entry = false, want true")
	}
	if left := e.d.DeferredAgainst(second.Seg); len(left) != 0 {
		t.Errorf("DeferredAgainst(%d) = %+v after EndDeferral, want empty", second.Seg, left)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records after the deferred settles, want the withheld one alone", len(lh))
	}
}

// TestWithholdConcurrentSettleReportsOnce pins two settlements racing on one
// withheld placement: the first call marks the claim settling before it
// appends its correction, and the second reports nothing and raises nothing,
// so the loss event and the generation raise land once.
func TestWithholdConcurrentSettleReportsOnce(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason = core.LossAcknowledged
	l.Synced = true
	l.Offloaded = true
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	settled := l
	settled.Offloaded = false
	reached := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e.d.SetBeforeSync(func() {
		once.Do(func() {
			close(reached)
			<-release
		})
	})
	type result struct {
		ev  core.LossEvent
		err error
	}
	waited := make(chan struct{})
	var waitOnce sync.Once
	e.d.SetBeforeClaimWait(func() { waitOnce.Do(func() { close(waited) }) })
	first := make(chan result, 1)
	go func() {
		ev, err := e.d.Lose(context.Background(), settled)
		first <- result{ev, err}
	}()
	select {
	case <-reached:
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the first settle never reached its corrected record's sync")
	}
	second := make(chan result, 1)
	go func() {
		ev, err := e.d.Lose(context.Background(), settled)
		second <- result{ev, err}
	}()
	select {
	case <-waited:
	case r := <-second:
		t.Fatalf("the concurrent settle returned = %+v, %v before waiting on the first settle", r.ev, r.err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the concurrent settle never waited on the first settle")
	}
	select {
	case r := <-second:
		t.Fatalf("the concurrent settle returned = %+v, %v while the first settle held its sync", r.ev, r.err)
	default:
	}
	close(release)
	r := <-first
	if r.err != nil {
		t.Fatalf("the first settle: %v", r.err)
	}
	sr := <-second
	if sr.err != nil || sr.ev != (core.LossEvent{}) {
		t.Errorf("the concurrent settle = %+v, %v, want the zero event and nil", sr.ev, sr.err)
	}
	if r.ev.SeqNum == 0 || r.ev.Offloaded {
		t.Errorf("the first settle's event = %+v, want an acknowledged clear-bit event", r.ev)
	}
	if st := e.d.Stats(); len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the concurrent settles: losses = %+v, generation = %d, want one event and one raise", st.Losses, st.LossGeneration)
	}
	if lh, _ := e.lossRecords(); len(lh) != 2 {
		t.Errorf("%d loss records after the concurrent settles, want the withheld record and one correction", len(lh))
	}
}

// TestWithholdMarkLossErrorRefusesThePlacement pins a withholding whose
// marker could not be cut: the record does not stand placed, the error
// reaches the caller, and the retry places the record again once the marker
// lands.
func TestWithholdMarkLossErrorRefusesThePlacement(t *testing.T) {
	e := newEnv(t)
	e.markErr = errors.New("mark boom")
	l := loss(11)
	l.Reason = core.LossAcknowledged
	l.Synced = true
	if placed, err := e.d.Withhold(context.Background(), l); err == nil || placed {
		t.Fatalf("Withhold with a failing marker = %v, %v, want the marker error and no placement", placed, err)
	}
	e.markErr = nil
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold retry = %v, %v, want the record placed", placed, err)
	}
	ev, err := e.d.Lose(context.Background(), l)
	if err != nil || ev.SeqNum == 0 {
		t.Fatalf("Lose settling the retried placement = %+v, %v, want a published event", ev, err)
	}
	if st := e.d.Stats(); len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the settled retry: losses = %+v, generation = %d, want one event and one raise", st.Losses, st.LossGeneration)
	}
}

// While one Lose settles a withheld placement with a corrected record whose
// sync fails, a second Lose of the piece waits for the settle and retries
// after the failure instead of answering "already reported" and cutting the
// bytes with no report and no generation raise.
func TestLoseSettlingInFlightDoesNotAnswerReportedWhenItsSyncFails(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason, l.Synced, l.Offloaded = core.LossAcknowledged, true, true
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	l.Offloaded = false
	if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, errors.New("sync boom"))); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	type result struct {
		ev  core.LossEvent
		err error
	}
	second := make(chan result, 1)
	var ran atomic.Bool
	e.d.SetAfterAppend(func() {
		if ran.CompareAndSwap(false, true) {
			ev, err := e.d.Lose(context.Background(), l)
			second <- result{ev: ev, err: err}
		}
	})
	if _, err := e.d.Lose(context.Background(), l); err == nil {
		t.Fatal("the first Lose under a failing sync answered nil, want the sync error")
	}
	select {
	case r := <-second:
		if r.err != nil {
			t.Fatalf("the second Lose = %v, want the retry that succeeds once the failed sync is over", r.err)
		}
		if r.ev.SeqNum == 0 {
			t.Fatal("the second Lose answered the zero event, want the loss published")
		}
	case <-time.After(time.Minute): // backstop only
		t.Fatal("the second Lose never ran")
	}
	st := e.d.Stats()
	if len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the failed settle and its retry: losses = %+v, generation = %d, want one event and one raise", st.Losses, st.LossGeneration)
	}
}

// A Lose that reaches the take while a Withhold of the same piece has just
// taken the claim waits for that withhold to place its record and then
// settles the loss, rather than taking the piece as its own and reporting
// nothing.
func TestLoseWaitsForAnInFlightWithholdBeforeSettling(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason, l.Synced, l.Offloaded = core.LossAcknowledged, true, false
	atTake := make(chan struct{})
	resumeTake := make(chan struct{})
	var firstTake atomic.Bool
	e.d.SetBeforeTake(func() {
		if firstTake.CompareAndSwap(false, true) {
			close(atTake)
			<-resumeTake
		}
	})
	syncReached := make(chan struct{})
	resumeSync := make(chan struct{})
	var syncOnce sync.Once
	e.d.SetBeforeSync(func() {
		syncOnce.Do(func() {
			close(syncReached)
			<-resumeSync
		})
	})
	waitReached := make(chan struct{})
	var waitOnce sync.Once
	e.d.SetBeforeClaimWait(func() { waitOnce.Do(func() { close(waitReached) }) })
	type result struct {
		ev     core.LossEvent
		placed bool
		err    error
	}
	lose := make(chan result, 1)
	go func() {
		ev, err := e.d.Lose(context.Background(), l)
		lose <- result{ev: ev, err: err}
	}()
	select {
	case <-atTake:
	case r := <-lose:
		t.Fatalf("Lose = %+v, %v before taking the piece", r.ev, r.err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("Lose never reached the take")
	}
	withhold := make(chan result, 1)
	go func() {
		placed, err := e.d.Withhold(context.Background(), l)
		withhold <- result{placed: placed, err: err}
	}()
	select {
	case <-syncReached:
	case r := <-withhold:
		t.Fatalf("Withhold = placed %v, %v before its sync", r.placed, r.err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("Withhold never reached its sync")
	}
	close(resumeTake)
	select {
	case <-waitReached:
	case r := <-lose:
		t.Fatalf("Lose returned %+v, %v before waiting on the in-flight withhold", r.ev, r.err)
	case r := <-withhold:
		t.Fatalf("Withhold returned placed %v, %v before its sync was released", r.placed, r.err)
	case <-time.After(time.Minute): // backstop only
		t.Fatal("Lose never waited on the in-flight withhold")
	}
	close(resumeSync)
	w := <-withhold
	if w.err != nil || !w.placed {
		t.Fatalf("Withhold = placed %v, %v, want the record placed", w.placed, w.err)
	}
	s := <-lose
	if s.err != nil || s.ev.SeqNum == 0 {
		t.Fatalf("Lose settling the withhold = %+v, %v, want the loss published", s.ev, s.err)
	}
	st := e.d.Stats()
	if len(st.Losses) != 1 || st.LossGeneration != 1 {
		t.Errorf("after the withhold and its settle: losses = %+v, generation = %d, want one event and one raise", st.Losses, st.LossGeneration)
	}
	if lh, _ := e.lossRecords(); len(lh) != 1 {
		t.Errorf("%d loss records after the withhold and its settle, want one", len(lh))
	}
}

// A deferred Lose of a placement claim that already reported its loss still
// registers the deferral its caller pins the segment for, so the retiring
// copy can end it rather than leaving the pin until reopen.
func TestDeferredLoseOfAReportedPlacementRegistersTheDeferral(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason, l.Synced, l.Offloaded = core.LossAcknowledged, true, false
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	if ev, err := e.d.Lose(context.Background(), l); err != nil || ev.SeqNum == 0 {
		t.Fatalf("settling Lose = %+v, %v, want the loss reported", ev, err)
	}
	deferred := l
	deferred.Deferred = true
	deferred.Seg = 7
	if _, err := e.d.Lose(context.Background(), deferred); err != nil {
		t.Fatalf("deferred Lose of the reported placement: %v", err)
	}
	got := e.d.DeferredAgainst(7)
	if len(got) != 1 {
		t.Fatalf("DeferredAgainst(7) = %+v, want the deferred entry registered", got)
	}
	if !e.d.EndDeferral(7, got[0]) {
		t.Fatal("EndDeferral = false, want the registered entry ended")
	}
}

// Name records a synced acknowledged loss record for the planner without
// overwriting a placed claim's bit: settling the placement with the bit the
// record carries appends no corrected record.
func TestNameKeepsAPlacedClaimsBit(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason, l.Synced, l.Offloaded = core.LossAcknowledged, true, true
	if placed, err := e.d.Withhold(context.Background(), l); err != nil || !placed {
		t.Fatalf("Withhold = %v, %v, want the record placed", placed, err)
	}
	e.d.Name(core.LossEvent{File: l.File, Extent: l.Extent, Version: l.Version,
		Reason: core.LossAcknowledged, Offloaded: false, Synced: true}, l.Seq)
	if _, err := e.d.Lose(context.Background(), l); err != nil {
		t.Fatalf("Lose settling the placement: %v", err)
	}
	if _, bodies := e.lossRecords(); len(bodies) != 1 {
		t.Fatalf("%d loss records after Name and settling Lose, want the single placement record", len(bodies))
	}
}

// A Withhold refused on a piece reopened from an earlier placed-but-unsynced
// loss must hand its claim back before keeping the unsynced debt: the claim's
// wait channel closes, so the retry and a later Lose do not wedge on it.
func TestWithholdRefusalOnARetakenUnsyncedPieceDoesNotWedgeLaterCalls(t *testing.T) {
	e := newEnv(t)
	l := loss(10)
	l.Reason, l.Synced, l.Offloaded = core.LossAcknowledged, true, false
	if err := e.seam.Schedule(kit.Failing(kit.OpSync, "*.seg", 1, errors.New("sync boom"))); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	if _, err := e.d.Lose(context.Background(), l); err == nil {
		t.Fatal("Lose under a failing sync answered nil, want the sync error")
	}
	e.d.Stop()

	reopen := e.newDurability()
	refuse := errors.New("refused")
	reopen.SetReadOnly(func() error { return refuse })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second) // backstop bound only
	defer cancel()
	if placed, err := reopen.Withhold(ctx, l); !errors.Is(err, refuse) || placed {
		t.Fatalf("Withhold under refusal = placed %v, %v, want the refusal with no placement", placed, err)
	}
	reopen.SetReadOnly(func() error { return nil })
	if placed, err := reopen.Withhold(ctx, l); err != nil || !placed {
		t.Fatalf("Withhold retry = placed %v, %v, want the record placed", placed, err)
	}
	ev, err := reopen.Lose(ctx, l)
	if err != nil || ev.SeqNum == 0 {
		t.Fatalf("Lose settling the retried placement = %+v, %v, want the loss published", ev, err)
	}
}
