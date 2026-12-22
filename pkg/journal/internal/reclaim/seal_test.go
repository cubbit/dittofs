package reclaim_test

import (
	"errors"
	"math"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

const (
	// sealMax is the footprint maximum the limit tests run a journal at: a
	// few segments past what the spare pool and one active segment hold, so
	// the journal sits at its limit once the pool has settled. The pool keeps
	// a headroom spare per stream.
	sealMax = (3+copyStreams)*copySegCap + copySegCap/2
	// sealHeadroom is the headroom the half test runs: eight records, whose
	// drawing side of four goes below half after three draws.
	sealHeadroom = 8
)

// atLimit fails the test unless the fixture's journal is at its limit, the
// state the headroom is drawn in: a footprint plus a segment cap past the
// maximum.
func atLimit(t *testing.T, p *passFixture) {
	t.Helper()
	st := p.f.core.Stats()
	if st.UsedBytes+copySegCap <= st.MaxBytes {
		t.Fatalf("precondition: the journal holds %d of %d bytes, want it at its limit (footprint plus a segment cap of %d past the maximum)", st.UsedBytes, st.MaxBytes, copySegCap)
	}
}

// TestShareSeal_AtLimit is a share-scoped pass at the journal's limit: the
// share's unreclaimed bytes sit in an active segment no selection offers, the
// pass seals it, selects it and returns its storage. The marker draws on the
// headroom: one draw, and the pass is not refused by the share's limit.
func TestShareSeal_AtLimit(t *testing.T) {
	p := &passFixture{f: newCopyFixtureBounded(t, nil, sealMax, copyHeadroomRecords)}
	file := copyFile(1)
	rec, _, _ := p.f.plant(t, copyTag, file, []byte("unreclaimed bytes in an active segment"), 0)
	p.f.plantDead(t, file)
	p.f.waitSpares(t)
	atLimit(t, p)
	if st, _ := p.f.set.State(rec.Segment); st != segment.Active {
		t.Fatalf("precondition: segment %d is in state %v, want it Active", rec.Segment, st)
	}
	before := p.f.core.Stats()

	freed, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{Share: copyTag})
	if err != nil {
		t.Fatalf("Repack of the share: %v", err)
	}

	if !p.setGone(rec.Segment) {
		t.Errorf("segment %d is still in the set after a share-scoped pass, want it sealed, selected and retired", rec.Segment)
	}
	if freed <= 0 {
		t.Errorf("the pass freed %d bytes, want the sealed segment's storage back", freed)
	}
	if got := p.f.core.Stats().Counters.HeadroomDraws - before.Counters.HeadroomDraws; got != 1 {
		t.Errorf("headroom draws rose by %d, want 1: the seal marker draws on the headroom", got)
	}
}

// TestShareSeal_HeadroomAtHalf is the same pass once the headroom is below
// half: a seal admitted as a class that frees nothing, or against the share's
// limit, would be refused here, and the pass would free nothing.
func TestShareSeal_HeadroomAtHalf(t *testing.T) {
	p := &passFixture{f: newCopyFixtureBounded(t, nil, sealMax, sealHeadroom)}
	// Three seals draw three records of the four the drawing side holds,
	// which leaves it below half.
	for round := range 4 {
		file := copyFile(1)
		rec, _, _ := p.f.plant(t, copyTag, file, []byte("unreclaimed bytes in an active segment"), 0)
		p.f.plantDead(t, file)
		p.f.waitSpares(t)
		atLimit(t, p)
		if _, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{Share: copyTag}); err != nil {
			t.Fatalf("round %d: Repack of the share: %v", round, err)
		}
		if !p.setGone(rec.Segment) {
			t.Fatalf("round %d: segment %d is still in the set, want the share's active segment sealed and retired with %d draws spent", round, rec.Segment, p.f.core.Stats().Counters.HeadroomDraws)
		}
		p.f.waitSpares(t)
	}
	if got := p.f.core.Stats().Counters.HeadroomDraws; got != 4 {
		t.Errorf("headroom draws are %d, want 4: one per seal", got)
	}
}

// TestSegmentSetScopeSealsNothing: a pass naming a segment set seals nothing;
// the segments it names are the caller's to have sealed.
func TestSegmentSetScopeSealsNothing(t *testing.T) {
	p := &passFixture{f: newCopyFixtureBounded(t, nil, sealMax, copyHeadroomRecords)}
	rec, _, _ := p.f.plant(t, copyTag, copyFile(1), []byte("unreclaimed bytes in an active segment"), 0)
	p.f.waitSpares(t)
	before := p.f.core.Stats().Counters.HeadroomDraws

	if _, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{Share: copyTag, Segments: []core.SegmentID{rec.Segment}}); err != nil {
		t.Fatalf("Repack: %v", err)
	}
	if st, err := p.f.set.State(rec.Segment); err != nil || st != segment.Active {
		t.Errorf("segment %d is in state %v (%v) after a segment-set pass, want it still Active", rec.Segment, st, err)
	}
	if got := p.f.core.Stats().Counters.HeadroomDraws; got != before {
		t.Errorf("headroom draws moved from %d to %d, want a pass that seals nothing to draw nothing", before, got)
	}
}

// TestZeroScopeSeal_AtLimit is a zero-scope pass at the journal's limit: the
// journal-wide capacity scope seals the active segment holding the
// unreclaimed bytes, selects it and returns its storage.
func TestZeroScopeSeal_AtLimit(t *testing.T) {
	p := &passFixture{f: newCopyFixtureBounded(t, nil, sealMax, copyHeadroomRecords)}
	file := copyFile(1)
	rec, _, _ := p.f.plant(t, copyTag, file, []byte("unreclaimed bytes in an active segment"), 0)
	p.f.plantDead(t, file)
	p.f.waitSpares(t)
	atLimit(t, p)
	before := p.f.core.Stats()

	freed, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{})
	if err != nil {
		t.Fatalf("Repack with a zero scope: %v", err)
	}
	if !p.setGone(rec.Segment) {
		t.Errorf("segment %d is still in the set after a zero-scope pass, want it sealed, selected and retired", rec.Segment)
	}
	if freed <= 0 {
		t.Errorf("the pass freed %d bytes, want the sealed segment's storage back", freed)
	}
	if got := p.f.core.Stats().Counters.HeadroomDraws - before.Counters.HeadroomDraws; got != 1 {
		t.Errorf("headroom draws rose by %d, want 1: the seal marker draws on the headroom", got)
	}
}

// TestSealer_ZeroScopeSkipsAFullyLiveSegment: a zero-scope seal leaves an
// active segment whose payload is all live alone. Sealed early it would
// return its free tail, then fail the selector's floor and hold the stream's
// one seal slot until it went.
func TestSealer_ZeroScopeSkipsAFullyLiveSegment(t *testing.T) {
	p := &passFixture{f: newCopyFixture(t)}
	live := func(id core.SegmentID) int64 {
		b := p.f.ix.SegmentBytes(id)
		return b.Held + b.Retained
	}
	sl := reclaim.NewSealer(p.f.core.Streams(), p.f.set, live, nil, nil, nil)
	file := copyFile(1)
	rec, _, _ := p.f.plant(t, copyTag, file, []byte("fully live payload"), 0)

	if n := sl.SealAll(nil, nil); n != 0 {
		t.Fatalf("SealAll sealed %d segments, want 0: the segment's payload is all live", n)
	}
	if st, _ := p.f.set.State(rec.Segment); st != segment.Active {
		t.Fatalf("segment %d is in state %v, want it still Active", rec.Segment, st)
	}

	p.f.plantDead(t, file)
	if n := sl.SealAll(nil, nil); n != 1 {
		t.Fatalf("SealAll sealed %d segments after a dead record landed, want 1", n)
	}
}

// TestSealer_ZeroScopeSkipsAPinnedSegment: an active segment holding a record
// appended but not yet named by the index is pinned; its charged bytes read as
// dead until the publish names it, so a zero-scope pass leaves the segment
// active until the pin releases.
func TestSealer_ZeroScopeSkipsAPinnedSegment(t *testing.T) {
	p := &passFixture{f: newCopyFixture(t)}
	file := copyFile(1)
	stream := p.f.core.Streams().For(file)
	seq, err := p.f.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	placed, err := stream.AppendRoll(format.RecordHeader{
		Kind: format.KindWrite, File: file,
		Extent: core.Extent{Len: 5}, Seq: seq,
		Version: core.Version{Counter: 1}, Tag: copyTag,
	}, format.RecordBody{Payload: []byte("hello")}, segment.Roll{Pin: p.f.core.Liveness()})
	if err != nil {
		t.Fatalf("AppendRoll: %v", err)
	}
	seg := placed.Loc.Segment
	if _, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{}); err != nil {
		t.Fatalf("Repack with a zero scope: %v", err)
	}
	if st, err := p.f.set.State(seg); err != nil || st != segment.Active {
		t.Fatalf("segment %d is in state %v (%v) after a zero-scope pass while a record was pinned, want it still Active", seg, st, err)
	}
	p.f.core.Liveness().Unpin(seg)
	if _, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{}); err != nil {
		t.Fatalf("Repack after the pin released: %v", err)
	}
	if st, err := p.f.set.State(seg); err == nil {
		if st == segment.Active {
			t.Fatalf("segment %d is still Active after the pin released, want it sealed or retired", seg)
		}
	} else if !errors.Is(err, segment.ErrNotInSet) {
		t.Fatalf("segment %d after the pin released: state error %v, want a sealed state or %v", seg, err, segment.ErrNotInSet)
	}
}

// TestZeroScopeSealSkipsAnActiveLiveHeaderSegment drives a real zero-scope
// Pass over an active segment holding only a live header-only removal record:
// the pass's guard reads the core's tracker, so it seals nothing, frees
// nothing and draws no headroom marker across repeated passes. Unwiring the
// guard makes each pass seal and copy the record.
func TestZeroScopeSealSkipsAnActiveLiveHeaderSegment(t *testing.T) {
	p := &passFixture{f: newCopyFixtureBounded(t, nil, sealMax, copyHeadroomRecords)}
	p.f.core.HoldRetirements()
	file := copyFile(1)
	rec, _, _, _ := p.f.plantRemoval(t, copyTag, file, format.KindDelete, core.ChangeDelete,
		core.Extent{}, core.Extent{Len: math.MaxInt64}, false)
	p.f.core.Liveness().Register(rec)
	p.f.waitSpares(t)
	before := p.f.core.Stats().Counters.HeadroomDraws

	for pass := range 3 {
		freed, err := p.f.core.Repack(t.Context(), copySegCap, reclaim.Scope{})
		if err != nil {
			t.Fatalf("pass %d: Repack with a zero scope: %v", pass, err)
		}
		if freed != 0 {
			t.Errorf("pass %d freed %d bytes, want 0: the segment holds only live header-only records", pass, freed)
		}
	}
	if st, err := p.f.set.State(rec.Seg); err != nil || st != segment.Active {
		t.Errorf("segment %d is in state %v (%v) after the zero-scope passes, want it Active", rec.Seg, st, err)
	}
	if got := p.f.core.Stats().Counters.HeadroomDraws - before; got != 0 {
		t.Errorf("headroom draws rose by %d over zero-scope passes on a live header-only segment, want 0", got)
	}
}

// TestSealer_ZeroScopeWorthiness covers the worth-sealing predicate over its
// inputs: the rows and the live and liveHeader callbacks. The real tracker and
// index are exercised by TestZeroScopeSealSkipsAnActiveLiveHeaderSegment and
// TestSealer_ZeroScopeSkipsAFullyLiveSegment.
func TestSealer_ZeroScopeWorthiness(t *testing.T) {
	const (
		segID    core.SegmentID = 7
		recBytes                = 100
		overhead                = 40
		liveByte                = recBytes - overhead
	)
	cases := []struct {
		name       string
		row        segment.Row
		live       int64
		liveHeader bool
		want       bool
	}{
		{name: "no record", row: segment.Row{ID: segID, State: segment.Active}, want: false},
		{name: "droppable header-only records", row: segment.Row{ID: segID, State: segment.Active, RecordBytes: overhead, Overhead: overhead}, want: true},
		{name: "live header-only records", row: segment.Row{ID: segID, State: segment.Active, RecordBytes: overhead, Overhead: overhead}, liveHeader: true, want: false},
		{name: "fully live payload", row: segment.Row{ID: segID, State: segment.Active, RecordBytes: recBytes, Overhead: overhead}, live: liveByte, want: false},
		{name: "dead payload", row: segment.Row{ID: segID, State: segment.Active, RecordBytes: recBytes, Overhead: overhead}, want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := &passFixture{f: newCopyFixture(t)}
			live := func(core.SegmentID) int64 { return c.live }
			sl := reclaim.NewSealer(p.f.core.Streams(), p.f.set, live, nil, nil, nil)
			liveHeader := func(core.SegmentID) bool { return c.liveHeader }
			if got := sl.WorthSealing([]segment.Row{c.row}, segID, liveHeader); got != c.want {
				t.Fatalf("WorthSealing(%s) = %v, want %v", c.name, got, c.want)
			}
		})
	}
}

// TestSealer_OnePerStreamUntilRetired seals a share's active segment, then
// asks again while that segment is still in the set: the stream has rolled
// onto a new active segment holding the share's bytes, and nothing seals it
// until the first is retired.
func TestSealer_OnePerStreamUntilRetired(t *testing.T) {
	p := &passFixture{f: newCopyFixture(t)}
	file := copyFile(1)
	live := func(id core.SegmentID) int64 {
		b := p.f.ix.SegmentBytes(id)
		return b.Held + b.Retained
	}
	sl := reclaim.NewSealer(p.f.core.Streams(), p.f.set, live, nil, nil, nil)

	first, _, _ := p.f.plant(t, copyTag, file, []byte("first"), 0)
	if n := sl.SealShare(copyTag); n != 1 {
		t.Fatalf("the first SealShare sealed %d segments, want 1", n)
	}
	if st, _ := p.f.set.State(first.Segment); st != segment.Sealed {
		t.Fatalf("segment %d is in state %v after the seal, want Sealed", first.Segment, st)
	}

	p.f.waitSpares(t)
	second, _, _ := p.f.plant(t, copyTag, file, []byte("second"), 0)
	if second.Segment == first.Segment {
		t.Fatalf("the second write landed in segment %d again, want the stream rolled", second.Segment)
	}
	if n := sl.SealShare(copyTag); n != 0 {
		t.Errorf("SealShare sealed %d segments while the first was still in the set, want 0", n)
	}
	if st, _ := p.f.set.State(second.Segment); st != segment.Active {
		t.Errorf("segment %d is in state %v, want it still Active", second.Segment, st)
	}

	if _, err := p.f.core.Retire(first.Segment, segment.NotHeld); err != nil {
		t.Fatalf("Retire of segment %d: %v", first.Segment, err)
	}
	if n := sl.SealShare(copyTag); n != 1 {
		t.Errorf("SealShare sealed %d segments after the first was retired, want 1", n)
	}
}

// TestSealOpen_RefusesASegmentTheStreamLeft is a seal aimed at a segment the
// stream rolled away from: it is refused and seals nothing, never the
// successor the stream holds now.
func TestSealOpen_RefusesASegmentTheStreamLeft(t *testing.T) {
	p := &passFixture{f: newCopyFixture(t)}
	file := copyFile(1)
	stream := p.f.core.Streams().For(file)

	first, _, _ := p.f.plant(t, copyTag, file, []byte("first"), 0)
	p.f.sealSource(t, file)
	p.f.waitSpares(t)
	second, _, _ := p.f.plant(t, copyTag, file, []byte("second"), 0)

	if _, err := stream.SealOpen(first.Segment, true); !errors.Is(err, segment.ErrNotOpenSegment) {
		t.Fatalf("SealOpen of the segment the stream left: error %v, want %v", err, segment.ErrNotOpenSegment)
	}
	if st, _ := p.f.set.State(second.Segment); st != segment.Active {
		t.Fatalf("the successor is in state %v after a refused seal of its predecessor, want Active", st)
	}
	if _, err := stream.SealOpen(second.Segment, true); err != nil {
		t.Fatalf("SealOpen of the open segment: %v", err)
	}
}
