package datapath

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// retainedVersions returns the versions f retains, in the index's order.
func retainedVersions(c *Core, f core.FileID) []core.Version {
	var out []core.Version
	for _, r := range c.Index().Retained(f) {
		out = append(out, r.Version)
	}
	return out
}

// TestHoldKeepsWhatItCoversUntilUnhold walks one hold over a real core: the
// marks are raised only once their records are durable, an overwrite's
// synced lift keeps the held version, Held reads its bytes, and the unhold
// drops it with its figure.
func TestHoldKeepsWhatItCoversUntilUnhold(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)

	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{f: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if got, want := c.Index().HoldMarks(f), []index.HoldMark{{Tag: 1, Cut: 7, Version: v1}}; !slices.Equal(got, want) {
		t.Fatalf("marks after Hold = %+v, want %+v", got, want)
	}
	publish(t, c, f, 0, "ABCDEFGHIJKLMNOP")
	syncFiles(t, c, f)
	if got := retainedVersions(c, f); !slices.Equal(got, []core.Version{v1}) {
		t.Fatalf("retained after the overwrite synced = %v, want [%v]: the hold keeps it", got, v1)
	}
	if got := c.Held(s); got != 16 {
		t.Fatalf("Held = %d, want 16, the held version's bytes", got)
	}

	if err := c.Unhold(ctx, s, 7); err != nil {
		t.Fatalf("Unhold: %v", err)
	}
	if got := retainedVersions(c, f); len(got) != 0 {
		t.Fatalf("retained after Unhold = %v, want none", got)
	}
	if got := c.Held(s); got != 0 {
		t.Fatalf("Held after Unhold = %d, want 0", got)
	}
	if got := c.Index().HoldMarks(f); len(got) != 0 {
		t.Fatalf("marks after Unhold = %+v, want none", got)
	}
}

// TestHoldRegistrationCarriesTheHeaderVersion holds that the liveness
// registration a hold's append makes carries the version its header carries.
func TestHoldRegistrationCarriesTheHeaderVersion(t *testing.T) {
	c, seam := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	if err := c.Hold(context.Background(), s, 7, map[core.FileID]core.Version{f: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	var hold onDisk
	for _, r := range readRecords(t, seam) {
		if r.Header.Kind == format.KindHold {
			hold = r
		}
	}
	if hold.Header.Kind != format.KindHold {
		t.Fatal("fixture: no hold record on disk")
	}
	rec := reclaim.Rec{
		Kind: format.KindHold,
		File: f,
		Seg:  hold.Segment,
		Pair: index.Numbers{Version: hold.Header.Version, Seq: hold.Header.Seq},
		Seq:  hold.Header.Seq,
		Tag:  s.Tag,
		Cut:  7,
		Loc:  segment.Location{Segment: hold.Segment, Off: hold.Header.Offset, Len: hold.Header.Size()},
	}
	if !c.liveness.HasRegistration(rec) {
		t.Fatalf("the tracker has no registration of %+v: the hold's appended registration must carry the header's version", rec)
	}
}

// TestAnUnholdReleasesItsHoldRecords: the segment a cut's hold record rides
// is held while the mark stands and released by the unhold itself, in this
// process, not at the next open: the unhold re-tests the files whose marks
// it dropped, and its own record, which keeps nothing once no other segment
// holds a hold record of its cut.
func TestAnUnholdReleasesItsHoldRecords(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	g := testFile(2)
	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{g: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	seg, ok := c.Streams().For(g).OpenSegment()
	if !ok {
		t.Fatal("the hold's stream holds no open segment after its record")
	}
	if c.Index().SegmentBytes(seg) != (index.SegmentBytes{}) {
		t.Fatalf("precondition: segment %d holds content beside the hold record", seg)
	}
	if !c.liveness.Held(seg) {
		t.Fatalf("segment %d, holding the hold record of a standing mark, is not held", seg)
	}
	if err := c.Unhold(ctx, s, 7); err != nil {
		t.Fatalf("Unhold: %v", err)
	}
	if other, _ := c.Streams().For(core.FileID{}).OpenSegment(); other != seg {
		t.Fatalf("precondition: the unhold landed in segment %d, not the hold's %d", other, seg)
	}
	if c.liveness.Held(seg) {
		t.Fatalf("segment %d, holding only the ended cut's records, is still held after the unhold", seg)
	}
}

// TestHoldRefusesTheShapesItCannotRecord: a zero cut, no marks and a zero
// version are refused before anything is appended, and raise no mark.
func TestHoldRefusesTheShapesItCannotRecord(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	before := c.headroom.Draws()
	for _, tc := range []struct {
		name  string
		cut   core.SnapshotCut
		marks map[core.FileID]core.Version
	}{
		{"zero cut", 0, map[core.FileID]core.Version{f: ver(1)}},
		{"no marks", 1, nil},
		{"zero version", 1, map[core.FileID]core.Version{f: {}}},
	} {
		if err := c.Hold(ctx, s, tc.cut, tc.marks); !errors.Is(err, core.ErrInvalidSetting) {
			t.Fatalf("Hold with %s = %v, want ErrInvalidSetting", tc.name, err)
		}
	}
	if got := c.headroom.Draws() - before; got != 0 {
		t.Fatalf("the refused holds drew %d records, want none", got)
	}
	if got := c.Index().HoldMarks(f); len(got) != 0 {
		t.Fatalf("a refused hold raised %+v", got)
	}
}

// TestUnholdEndsAReconcileRetainedPieceThroughItsRecord pins the ending of a
// piece the reconcile kept for a hold: the unhold leaves it only once its
// superseded loss record is durable, and then the debt settles.
func TestUnholdEndsAReconcileRetainedPieceThroughItsRecord(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{f: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(v1.Counter+5)); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	if got := c.WhyOwed(); got != core.OwedReasonHold {
		t.Fatalf("WhyOwed under the hold = %d, want OwedReasonHold", got)
	}
	lossesBefore := len(c.Stats().Losses)

	if err := c.Unhold(ctx, s, 7); err != nil {
		t.Fatalf("Unhold: %v", err)
	}
	if got := retainedVersions(c, f); len(got) != 0 {
		t.Fatalf("retained after Unhold = %v, want the reconcile-retained piece gone", got)
	}
	var superseded bool
	for _, l := range c.Stats().Losses[lossesBefore:] {
		superseded = superseded || (l.File == f && l.Version == v1 && l.Reason == core.LossSuperseded)
	}
	if !superseded {
		t.Fatalf("no superseded loss names v1 after the unhold ended it: %+v", c.Stats().Losses)
	}
	if c.ReconcileOwed() {
		t.Fatalf("the reconcile is still owed (%d) after the unhold ended its last kept piece", c.WhyOwed())
	}
}

// TestStrandRefusesOffersReleasesAndMarks: a stranded tag's handle offers,
// releases and marks nothing, and still reads.
func TestStrandRefusesOffersReleasesAndMarks(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v := publish(t, c, f, 0, "0123456789abcdef")
	if err := c.Strand(1); err != nil {
		t.Fatalf("Strand: %v", err)
	}
	e := []core.Extent{{Off: 0, Len: 16}}
	if err := c.OffloadMany(ctx, s, []Capture{{ID: f, Through: v}}, 0, 0, func(context.Context, []Offer, func(core.FileID, []core.Extent) error) error {
		t.Fatal("the stranded tag's offer reached its callback")
		return nil
	}); !errors.Is(err, core.ErrStranded) {
		t.Fatalf("OffloadMany through a stranded tag = %v, want ErrStranded", err)
	}
	if err := c.MarkOffloaded(ctx, s, f, e, v, v); !errors.Is(err, core.ErrStranded) {
		t.Fatalf("MarkOffloaded through a stranded tag = %v, want ErrStranded", err)
	}
	if err := c.Release(ctx, s, f, e); !errors.Is(err, core.ErrStranded) {
		t.Fatalf("Release through a stranded tag = %v, want ErrStranded", err)
	}
	if ps, err := c.Extents(s, f); err != nil || len(ps) != 1 {
		t.Fatalf("Extents through the stranded tag's own handle = %v, %v; want the write still held and served", ps, err)
	}
}

// TestReconciledEndsAPieceItsOffloadReleased: a reconcile-retained piece
// whose offload commit was reported leaves at the next Reconciled, through
// its superseded loss record, and the debt then settles — the settle's step
// for a piece whose retention ended.
func TestReconciledEndsAPieceItsOffloadReleased(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{f: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(v1.Counter+5)); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	// The report's marking of the kept piece: its offload committed under
	// the cut, which ends its hold.
	unlock := c.domains.Lock(f)
	hd, _, _, err := c.Index().MarkOffered(f, core.Extent{Off: 0, Len: 16}, v1, v1, true)
	c.Account(hd)
	unlock()
	if err != nil {
		t.Fatalf("MarkOffered: %v", err)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the marking alone settled the debt, want it standing until the piece's record lands")
	}
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled after the marking: %v", err)
	}
	if got := retainedVersions(c, f); len(got) != 0 {
		t.Fatalf("retained after Reconciled = %v, want the offloaded piece gone", got)
	}
	if c.ReconcileOwed() {
		t.Fatalf("the reconcile is still owed (%d) after its last kept piece ended", c.WhyOwed())
	}
}

// TestHoldsRaceWritesUnholdsAndStamps runs holds, unholds and stamps beside
// writes and syncs of the same files, for the race detector: the marks move
// under each file's append domain and lock, the writes' lifts consult them
// under the same lock. Once all are joined and every cut is unheld, no mark
// is left and nothing but what the last sync's lift keeps is retained.
func TestHoldsRaceWritesUnholdsAndStamps(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	ctx := context.Background()
	files := []core.FileID{testFile(1), testFile(2)}
	for _, f := range files {
		mustWrite(t, c, s, f, 0, make([]byte, 4096))
	}
	syncFiles(t, c, files...)
	const rounds = 40
	var wg sync.WaitGroup
	errs := make(chan error, 4*rounds)
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := range rounds {
			f := files[i%len(files)]
			if _, err := c.WriteAt(ctx, s, f, 0, make([]byte, 4096), 1); err != nil {
				errs <- err
				return
			}
			if _, err := c.Sync(ctx, s, f); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range rounds {
			cut := core.SnapshotCut(i%3 + 1)
			marks := map[core.FileID]core.Version{}
			for _, f := range files {
				marks[f] = c.NextVersion()
			}
			if err := c.Hold(ctx, s, cut, marks); err != nil {
				errs <- err
				return
			}
			if err := c.Unhold(ctx, s, cut); err != nil {
				errs <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range rounds {
			if err := c.Stamp(ctx, s, files[i%len(files)], c.NextVersion(), core.SnapshotCut(i+1)); err != nil {
				errs <- err
				return
			}
			_ = c.Held(s)
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a concurrent call failed: %v", err)
	}
	for _, f := range files {
		if got := c.Index().HoldMarks(f); len(got) != 0 {
			t.Fatalf("file %v keeps marks %+v after every cut was unheld", f, got)
		}
	}
}

// TestAnOffloadReportedWithNoRecordLeavesTheReconcileOwed pins RFC 1 §3.3's
// ending that appends no record: an offload of a reconcile-retained piece
// reported below half the headroom marks the piece in memory alone, so the
// piece stays retained, Reconciled and an unhold leave it, and the debt
// stays owed until the next open, answering the ending.
func TestAnOffloadReportedWithNoRecordLeavesTheReconcileOwed(t *testing.T) {
	c, _, s, _ := atTheLimit(t)
	g := testFile(2)
	ctx := context.Background()
	v1 := publish(t, c, g, 0, "0123456789abcdef")
	syncFiles(t, c, g)
	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{g: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	below := c.NextVersion()
	if err := c.DropOlder(ctx, s, g, core.Extent{Off: 0, Len: 16}, below); err != nil {
		t.Fatalf("DropOlder: %v", err)
	}
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	for !c.headroom.BelowHalf() {
		draw, err := c.headroom.Admit(capacity.Release)
		if err != nil || !draw.Append {
			t.Fatalf("an admission to draw the headroom below half = %+v, %v", draw, err)
		}
		c.headroom.Drawn(draw, 0)
	}
	err := c.OffloadMany(ctx, s, []Capture{{ID: g, Through: below}}, 0, 0, func(_ context.Context, offers []Offer, report func(core.FileID, []core.Extent) error) error {
		if len(offers) != 1 || len(offers[0].Superseded) != 1 || offers[0].Superseded[0].Version != v1 {
			t.Fatalf("the offer carries %+v, want the reconcile-retained v1 in Superseded", offers)
		}
		return report(g, []core.Extent{offers[0].Superseded[0].Extent})
	})
	if err != nil {
		t.Fatalf("OffloadMany: %v", err)
	}
	if got := c.WhyOwed(); got != core.OwedReasonEnding {
		t.Fatalf("WhyOwed after an ending that appended no record = %d, want OwedReasonEnding", got)
	}
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	if err := c.Unhold(ctx, s, 7); err != nil {
		t.Fatalf("Unhold: %v", err)
	}
	if got := retainedVersions(c, g); !slices.Equal(got, []core.Version{v1}) {
		t.Fatalf("retained = %v, want v1 kept for the next open: its ending appended no record", got)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the reconcile settled over an ending that appended no record")
	}
}

// TestAHoldRegistersItsRecordAfterItsMark: the re-test another cut's
// unhold runs — after its own unlock, free to land between any two steps of
// a racing hold — spends no hold record. Registered before its mark is
// raised, the record answers the !HoldMarked rule at exactly that re-test
// and drops, and the mark then stands over a record nothing registered: once
// the segment seals and retires, the fold of a crash rebuilds no hold the
// caller was answered success, with the content it covered. The mark is
// raised before the record registers, so the re-test reads the two as one
// or finds the record not registered at all.
func TestAHoldRegistersItsRecordAfterItsMark(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	v1 := publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	before := c.liveness.LiveRecords()
	c.SetHoldBetween(func(id core.FileID) {
		c.liveness.Retest(id) // the re-test a concurrent cut's unhold runs, landed between the two steps
	})
	if err := c.Hold(ctx, s, 7, map[core.FileID]core.Version{f: v1}); err != nil {
		t.Fatalf("Hold: %v", err)
	}
	if got, want := c.liveness.LiveRecords()-before, 1; got != want {
		t.Fatalf("live records added by the hold = %d, want %d: the re-test between the record's append and its mark must find no registration to spend", got, want)
	}
}
