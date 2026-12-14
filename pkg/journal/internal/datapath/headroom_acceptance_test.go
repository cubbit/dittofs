package datapath

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// Header-only appenders do not exist yet, so these drive the admission a
// removal path will call (Core.headroom) over a journal really at its
// limit; the content-write side goes through WriteAt.

// acceptanceRecords is the headroom of the cores below: forty records, so
// the open reserve is twenty, the drawing side twenty and half falls at ten
// drawn.
const acceptanceRecords = 40

// atTheLimit returns a core whose journal holds its limit with its pool
// settled, a share on it, and the file the warm write went to. opts adjust
// the core before it is built.
func atTheLimit(t *testing.T, opts ...func(*coreOptions)) (*Core, *kit.Seam, *Share, core.FileID) {
	t.Helper()
	c, seam := newTestCore(t, append([]func(*coreOptions){
		capacityCoreOption((4 + testHeadroomSpares) * testSegmentCap),
		func(o *coreOptions) { o.headroomRecords = acceptanceRecords },
	}, opts...)...)
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, make([]byte, roomAfter(0)+1), 1); err != nil {
		t.Fatalf("the warm write: %v", err)
	}
	waitIn(t, 5*time.Second, "the pool to settle at its last two spares", func() bool {
		pc := c.pool.Counters()
		return pc.Spares == 2 && pc.Held == 0
	})
	// The warm write rolls once, and its seal runs behind the stream: wait
	// for it, so a test's measurements start past it.
	waitIn(t, 5*time.Second, "the warm roll's seal", func() bool { return c.Stats().Sealed >= 1 })
	return c, seam, s, f
}

// admit admits one record of class k, counting it as appended when it is.
func admit(t *testing.T, c *Core, k capacity.RecordClass) (capacity.Draw, error) {
	t.Helper()
	d, err := c.headroom.Admit(k)
	if err == nil && d.Append {
		c.headroom.Drawn(d, 0)
	}
	return d, err
}

// mustAdmit fails the test unless k is admitted for appending.
func mustAdmit(t *testing.T, c *Core, k capacity.RecordClass) {
	t.Helper()
	d, err := admit(t, c, k)
	if err != nil || !d.Append {
		t.Fatalf("%s admission = %+v, %v; want it admitted", k, d, err)
	}
}

// TestRFC1B_RecordsWithoutBytesAtTheLimit_Admission checks every class of
// record without bytes, bar content, is admitted at the journal's limit
// with no refusal naming the share, the journal or the spares, and that
// headroom_draws counts each.
func TestRFC1B_RecordsWithoutBytesAtTheLimit_Admission(t *testing.T) {
	c, _, _, _ := atTheLimit(t)
	draws := c.headroom.Draws()
	// The classes that free nothing go first: they are refused below half.
	classes := []capacity.RecordClass{
		capacity.CloneTarget, capacity.Hold, capacity.Stamp,
		capacity.Release, capacity.Truncate, capacity.Deallocate, capacity.Delete,
		capacity.Offloaded, capacity.Unmark, capacity.Loss, capacity.Unhold,
		capacity.Forget, capacity.Reconciled,
	}
	for _, k := range classes {
		_, err := admit(t, c, k)
		var ns *core.NoSpaceError
		if errors.As(err, &ns) {
			t.Fatalf("%s at the limit was refused naming %s", k, ns.Limit)
		}
		if err != nil {
			t.Fatalf("%s at the limit: %v", k, err)
		}
	}
	if got := c.headroom.Draws(); got != draws+uint64(len(classes)) {
		t.Fatalf("headroom_draws = %d, want %d", got, draws+uint64(len(classes)))
	}
}

// TestEdge_RecordsWithoutBytesAtMaximum checks that at the journal's
// maximum a content write whose roll the filesystem refuses reports the
// device's ENOSPC and not ErrNoSpace, and a record without bytes is still
// admitted beside it.
func TestEdge_RecordsWithoutBytesAtMaximum(t *testing.T) {
	c, seam, s, f := atTheLimit(t)
	// The rule's Caller scopes its refusal to the content write this row
	// itself makes: Core.WriteAt is on the stack of that write alone, never
	// of an idle seal's marker or a spare refill's zero-fill, so the fault
	// stays armed to the row's own write path and no background write
	// consumes it.
	rule := kit.Failing(kit.OpWrite, "*", 0, syscall.ENOSPC)
	rule.Caller = "*datapath.(*Core).WriteAt*"
	if err := seam.Schedule(rule); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	_, err := c.WriteAt(context.Background(), s, f, 1<<20, make([]byte, roomAfter(recordBytes(1))+1), 1)
	if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("the write = %v, want the device's ENOSPC and not ErrNoSpace", err)
	}
	mustAdmit(t, c, capacity.Release)
}

// TestEdge_SealAtMaximum checks that at the journal's maximum a stream's
// seal writes its marker and footer, refused neither with ErrNoSpace nor
// with an error of its own, and moves neither the footprint nor the headroom.
func TestEdge_SealAtMaximum(t *testing.T) {
	c, _, _, f := atTheLimit(t)
	used, draws := c.set.Counters().UsedBytes, c.headroom.Draws()
	res, err := c.Streams().For(f).Seal(false)
	if errors.Is(err, core.ErrNoSpace) {
		t.Fatalf("the seal at the maximum was refused: %v", err)
	}
	if err != nil || res.TailErr != nil {
		t.Fatalf("Seal = %+v, %v; want a clean seal", res, err)
	}
	if got := c.set.Counters().UsedBytes; got != used {
		t.Fatalf("the seal moved the footprint %d -> %d", used, got)
	}
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("the explicit seal drew on the headroom: headroom_draws = %d, was %d", got, draws)
	}
	mustAdmit(t, c, capacity.Release)
}

// TestRollSealAtTheLimitCountsWithoutDrawing checks that a header-only
// record that rolls at the journal's limit counts both its own draw and the
// roll's seal in headroom_draws, while only the record draws the ledger:
// RFC 1 §6 reserves at least one seal marker and footer per open stream
// beside headroom_records.
func TestRollSealAtTheLimitCountsWithoutDrawing(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	// Fill the active segment to its seal reserve, so the next header-only
	// record cannot fit and rolls.
	room := c.Streams().For(f).Room()
	if room <= 0 {
		t.Fatalf("the warm write left %d bytes of room in the active segment, want a positive fill", room)
	}
	seq, err := c.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	if _, err := c.Streams().For(f).Append(format.RecordHeader{
		Kind: format.KindWrite, File: f, Extent: core.Extent{Len: room}, Seq: seq, Tag: 1,
	}, format.RecordBody{Payload: make([]byte, room)}); err != nil {
		t.Fatalf("filling the active segment: %v", err)
	}

	draws, spent := c.headroom.Draws(), c.headroom.Spent()
	if _, err := c.Truncate(context.Background(), s, f, 0); err != nil {
		t.Fatalf("Truncate at the limit: %v", err)
	}
	// No Sealed assertion: the truncate makes the warm segment's records
	// dead, so the retirer may remove the sealed segment at once and the
	// gauge falls back. The draws are the roll's own evidence.
	if got := c.headroom.Draws() - draws; got != 2 {
		t.Fatalf("headroom_draws moved by %d over a truncate that rolled, want 2: the record and the roll's seal", got)
	}
	if got := c.headroom.Spent() - spent; got != capacity.RecordCharge {
		t.Fatalf("the ledger moved by %d bytes, want %d: only the truncate draws it, the seal's reserve is beside headroom_records", got, capacity.RecordCharge)
	}
}

// idleAtTheLimit returns a core at its limit with the idle sealer on
// clock, a share and the warm file, its warm roll's seal landed.
func idleAtTheLimit(t *testing.T, clock kit.DrivenClock) (*Core, *kit.Seam, *Share, core.FileID) {
	t.Helper()
	c, seam := newTestCore(t, func(o *coreOptions) {
		o.maxBytes = (4 + testHeadroomSpares) * testSegmentCap
		o.headroomRecords = acceptanceRecords
		o.idleSealBytes = 1
		o.clock = clock
	})
	s := mustShare(t, c, 1)
	f := testFile(1)
	if _, err := c.WriteAt(context.Background(), s, f, 0, make([]byte, roomAfter(0)+1), 1); err != nil {
		t.Fatalf("the warm write: %v", err)
	}
	waitIn(t, 5*time.Second, "the pool to settle at its last two spares", func() bool {
		pc := c.pool.Counters()
		return pc.Spares == 2 && pc.Held == 0
	})
	waitIn(t, 5*time.Second, "the warm roll's seal", func() bool { return c.Stats().Sealed >= 1 })
	return c, seam, s, f
}

// TestAcknowledgeSealAtTheLimitCountsWithoutDrawing checks that the seal
// that closes an acknowledged active segment at the journal's limit counts
// in headroom_draws without drawing the ledger: it is mandatory for the
// retirement, as a roll's seal is for its successor.
func TestAcknowledgeSealAtTheLimitCountsWithoutDrawing(t *testing.T) {
	c, _, _, f := atTheLimit(t)
	seg, ok := c.Streams().For(f).OpenSegment()
	if !ok {
		t.Fatal("the warm file's stream has no open segment")
	}
	draws, spent := c.headroom.Draws(), c.headroom.Spent()
	if err := c.closeAcked(seg); err != nil {
		t.Fatalf("closeAcked(%d): %v", seg, err)
	}
	if got := c.headroom.Draws() - draws; got != 1 {
		t.Fatalf("headroom_draws moved by %d over an acknowledgement's seal at the limit, want 1", got)
	}
	if got := c.headroom.Spent() - spent; got != 0 {
		t.Fatalf("the ledger moved by %d bytes over an acknowledgement's seal, want 0: it is mandatory, its reserve beside headroom_records", got)
	}
}

// TestShareSealKeepsItsDrawWhenTheLedgerRefuses checks that a share-scoped
// repack's seal whose marker, footer and trailer are durable but whose
// ledger transition is refused keeps its headroom draw: the seal stands on
// disk, so the draw is not refunded.
func TestShareSealKeepsItsDrawWhenTheLedgerRefuses(t *testing.T) {
	var target atomic.Uint64
	var syncs atomic.Int32
	c, _, s, f := atTheLimit(t, func(o *coreOptions) {
		o.wrapSink = func(c *Core, sink func(uint32) segment.Sink) func(uint32) segment.Sink {
			return func(no uint32) segment.Sink {
				real := sink(no)
				return segment.Sink{
					Track: real.Track,
					Synced: func(seg core.SegmentID, through int64) {
						if real.Synced != nil {
							real.Synced(seg, through)
						}
						if seg == core.SegmentID(target.Load()) && syncs.Add(1) == 2 {
							_ = c.set.End(seg)
						}
					},
				}
			}
		}
	})
	seg, ok := c.Streams().For(f).OpenSegment()
	if !ok {
		t.Fatal("the warm file's stream has no open segment")
	}
	target.Store(uint64(seg))
	draws, spent := c.headroom.Draws(), c.headroom.Spent()
	if _, err := c.Repack(context.Background(), testSegmentCap, reclaim.Scope{Share: s.Tag}); err != nil {
		t.Fatalf("Repack: %v", err)
	}
	if got := c.headroom.Draws() - draws; got != 1 {
		t.Fatalf("headroom_draws moved by %d over a seal whose ledger refused it, want 1: the seal is durable", got)
	}
	if got := c.headroom.Spent() - spent; got != capacity.RecordCharge {
		t.Fatalf("the ledger moved by %d bytes over a seal whose ledger refused it, want %d: the draw stands", got, capacity.RecordCharge)
	}
}

// TestIdleSealAtTheLimitDraws checks that an idle seal at the journal's
// limit is admitted on the headroom: headroom_draws counts it and the
// ledger carries its charge until the segment retires.
func TestIdleSealAtTheLimitDraws(t *testing.T) {
	clock := kit.NewStopwatchClock()
	c, _, _, _ := idleAtTheLimit(t, clock)

	draws, spent := c.headroom.Draws(), c.headroom.Spent()
	pass, err := c.sealer.WaitPass(t.Context())
	if err != nil {
		t.Fatalf("WaitPass: %v", err)
	}
	clock.Advance(2 * core.IdleSealAge)
	select {
	case <-pass:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle sealer did not finish a pass")
	}
	if got := c.headroom.Draws() - draws; got != 1 {
		t.Fatalf("headroom_draws moved by %d over an idle seal at the limit, want 1", got)
	}
	if got := c.headroom.Spent() - spent; got != capacity.RecordCharge {
		t.Fatalf("the ledger moved by %d bytes over an idle seal at the limit, want %d", got, capacity.RecordCharge)
	}
}

// TestIdleSealRefusedAtTheExhaustedHeadroom checks that an idle seal is
// skipped once only the open reserve is left: it is optional work, so the
// headroom refuses it and nothing is written or drawn.
func TestIdleSealRefusedAtTheExhaustedHeadroom(t *testing.T) {
	clock := kit.NewStopwatchClock()
	c, _, s, _ := idleAtTheLimit(t, clock)
	// Drain on the other stream than the warm file's, so the warm stream
	// keeps an open, idle-due segment for the pass below.
	drain := testFile(2)
	for i := 0; c.headroom.Unused() > 0; i++ {
		if _, err := c.Deallocate(context.Background(), s, drain, core.Extent{Off: 2 * int64(i), Len: 1}); err != nil {
			t.Fatalf("deallocate %d of nothing held: %v", i+1, err)
		}
	}
	// Flush the drain's last roll, whose seal runs behind its stream, so
	// the idle pass below is the only one measured.
	if _, err := c.Streams().For(drain).Seal(false); err != nil &&
		!errors.Is(err, segment.ErrWrongState) && !errors.Is(err, segment.ErrNoSegment) {
		t.Fatalf("seal the drain's stream: %v", err)
	}
	sealed, draws, spent := c.Stats().Sealed, c.headroom.Draws(), c.headroom.Spent()

	pass, err := c.sealer.WaitPass(t.Context())
	if err != nil {
		t.Fatalf("WaitPass: %v", err)
	}
	clock.Advance(2 * core.IdleSealAge)
	select {
	case <-pass:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle sealer did not finish a pass")
	}
	if got := c.Stats().Sealed; got != sealed {
		t.Fatalf("Sealed = %d after an idle pass at an exhausted headroom, want %d: the seal was refused", got, sealed)
	}
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("headroom_draws = %d after a refused idle seal, want %d", got, draws)
	}
	if got := c.headroom.Spent(); got != spent {
		t.Fatalf("the ledger moved by %d bytes over a refused idle seal, want 0", got-spent)
	}
}

// TestIdleSealRefundsAFailedSeal checks that an idle seal whose records
// sync fails before its marker is durable hands its admission back: the
// ledger and headroom_draws are as they were.
func TestIdleSealRefundsAFailedSeal(t *testing.T) {
	clock := kit.NewStopwatchClock()
	c, seam, _, f := idleAtTheLimit(t, clock)
	seg, ok := c.Streams().For(f).OpenSegment()
	if !ok {
		t.Fatal("the warm file's stream has no open segment")
	}
	rule := kit.Failing(kit.OpSync, format.SegmentName(seg), 1, syscall.EIO)
	rule.Caller = "*WriteSeal*"
	if err := seam.Schedule(rule); err != nil {
		t.Fatalf("Schedule: %v", err)
	}
	sealed, draws, spent := c.Stats().Sealed, c.headroom.Draws(), c.headroom.Spent()

	pass, err := c.sealer.WaitPass(t.Context())
	if err != nil {
		t.Fatalf("WaitPass: %v", err)
	}
	clock.Advance(2 * core.IdleSealAge)
	select {
	case <-pass:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle sealer did not finish a pass")
	}
	if state, err := c.set.State(seg); err != nil || state != segment.Ended {
		t.Fatalf("segment %d state = %v, %v; want Ended: the idle seal's failed sync", seg, state, err)
	}
	if got := c.Stats().Sealed; got != sealed {
		t.Fatalf("Sealed = %d after the failed idle seal, want %d", got, sealed)
	}
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("headroom_draws = %d after the failed idle seal, want %d", got, draws)
	}
	if got := c.headroom.Spent(); got != spent {
		t.Fatalf("the ledger moved by %d bytes over the failed idle seal, want 0: the admission was refunded", got-spent)
	}
}

// TestRFC1B_OffloadedRecordsBelowHalfTheHeadroom_Admission checks that below
// half an Offloaded admission says not to append and moves no counter, and a
// hold, stamp and clone target are refused naming the headroom.
func TestRFC1B_OffloadedRecordsBelowHalfTheHeadroom_Admission(t *testing.T) {
	c, _, _, _ := atTheLimit(t)
	for i := 0; i < 11; i++ {
		mustAdmit(t, c, capacity.Release)
	}
	if !c.headroom.BelowHalf() {
		t.Fatal("eleven records drawn left the headroom above half")
	}
	draws := c.headroom.Draws()
	d, err := c.headroom.Admit(capacity.Offloaded)
	if err != nil || d.Append {
		t.Fatalf("Offloaded below half = %+v, %v; want admitted without an append", d, err)
	}
	c.headroom.Drawn(d, 0)
	for _, k := range []capacity.RecordClass{capacity.Hold, capacity.Stamp, capacity.CloneTarget} {
		_, err := admit(t, c, k)
		_ = refused(t, err, core.LimitHeadroom)
	}
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("the dropped and refused admissions moved headroom_draws %d -> %d", draws, got)
	}
}

// TestRFC1B_RecordsWithoutBytesAtTheLimit_ReserveEdge checks the open
// reserve where it is half the headroom: a delete is admitted with one
// record over the reserve left, refused naming the headroom with exactly the
// reserve left, and an open's record is still admitted.
func TestRFC1B_RecordsWithoutBytesAtTheLimit_ReserveEdge(t *testing.T) {
	c, _, _, _ := atTheLimit(t)
	reserve := capacity.OpenReserveRecords(acceptanceRecords)
	// The last of these is taken with reserve+1 left: the last a delete may take.
	for i := 0; i < acceptanceRecords-reserve; i++ {
		mustAdmit(t, c, capacity.Delete)
	}
	draws := c.headroom.Draws()
	_, err := admit(t, c, capacity.Delete)
	_ = refused(t, err, core.LimitHeadroom)
	if got := c.headroom.Draws(); got != draws {
		t.Fatalf("the refusal moved headroom_draws %d -> %d", draws, got)
	}
	mustAdmit(t, c, capacity.Open)
}

// TestRFC1B_RepackBesideShareAtLimit_Admission checks a repack copy beside a
// share at its limit is admitted and draws nothing from the headroom: the
// reserve's edge, drawn to just over, is where it was after.
//
// ponytail: counting a header-only record into a share's UsedBytes is untested,
// as no appender makes one yet; add it once a removal path appends.
func TestRFC1B_RepackBesideShareAtLimit_Admission(t *testing.T) {
	c, _, _, _ := atTheLimit(t)
	draws := c.headroom.Draws()
	lim := mustLimitShare(t, c, 2, 1)
	_ = refused(t, func() error {
		_, err := c.WriteAt(context.Background(), lim, testFile(2), 1<<20, []byte("w"), 1)
		return err
	}(), core.LimitShare)
	reserve := capacity.OpenReserveRecords(acceptanceRecords)
	for i := 0; i < acceptanceRecords-reserve-1; i++ {
		mustAdmit(t, c, capacity.Delete)
	}
	for i := 0; i < 5; i++ {
		mustAdmit(t, c, capacity.RepackCopy)
	}
	if got := c.headroom.Draws(); got != draws+uint64(acceptanceRecords-reserve-1) {
		t.Fatalf("headroom_draws = %d: a repack copy drew", got)
	}
	mustAdmit(t, c, capacity.Delete) // still reserve+1 left
}

// TestRFC1B_HeadroomSurvivesItsSpareLeavingThePool checks the headroom is
// not read off the pool's ready spares: with every headroom spare taken, as
// header-only rolls at the limit take them, a release and an open's record
// are still admitted and the content throttle does not refuse on that alone.
func TestRFC1B_HeadroomSurvivesItsSpareLeavingThePool(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	for i := range testHeadroomSpares {
		if _, err := c.pool.Take(segment.Headroom); err != nil {
			t.Fatalf("taking headroom spare %d: %v", i+1, err)
		}
	}
	if got := c.pool.Counters().HeadroomBytes; got != 0 {
		t.Fatalf("the pool still holds %d headroom bytes after the take", got)
	}
	mustAdmit(t, c, capacity.Release)
	mustAdmit(t, c, capacity.Open)
	if c.headroom.BelowHalf() {
		t.Fatal("the headroom spare leaving the pool put the headroom below half")
	}
	// A content write is not refused naming the headroom; it may meet
	// another limit, which is not what is under test.
	_, err := c.WriteAt(context.Background(), s, f, 1<<20, []byte("w"), 1)
	var ns *core.NoSpaceError
	if errors.As(err, &ns) && ns.Limit == core.LimitHeadroom {
		t.Fatalf("the write was refused naming the headroom: %v", err)
	}
}

// TestHeadroomTarget_CountsEachStreamsSeal checks the pool's headroom target
// holds a seal's marker, footer entry and trailer per stream on top of the
// records: 2048 records at the charge fill seven segments exactly, so the two
// streams' seals need an eighth.
func TestHeadroomTarget_CountsEachStreamsSeal(t *testing.T) {
	const records = 2048 // 2048 x 224 B = 7 x 64 KiB
	c, _ := newTestCore(t, func(o *coreOptions) { o.headroomRecords = records })
	waitIn(t, 5*time.Second, "the pool to ready eight headroom spares", func() bool {
		return c.pool.Counters().HeadroomBytes >= 8*testSegmentCap
	})
}
