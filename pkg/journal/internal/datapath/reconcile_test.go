package datapath

import (
	"context"
	"errors"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

// The DropOlder refusal rows over the real core: the read-only refusal takes
// precedence and the drop still happens; the headroom's refusal keeps each
// unrecorded piece, and Reconciled's steps take them again once the headroom
// returns — the journal's own retry being the next call's.

// TestDropOlderOnAReadOnlyJournalStillDropsInMemory: a read-only journal
// answers ErrJournalReadOnly and drops anyway — the cut happens in memory,
// nothing is recorded, and the reconcile stays owed for every piece, for
// nothing can be recorded until a reopen and that reopen owes the reconcile
// again (RFC 1 §3.3).
func TestDropOlderOnAReadOnlyJournalStillDropsInMemory(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef") // v1 over [0,16)
	syncFiles(t, c, f)

	c.Durability().Enter(syscall.EROFS)
	if err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(2)); !errors.Is(err, core.ErrJournalReadOnly) {
		t.Fatalf("DropOlder on a read-only journal = %v, want ErrJournalReadOnly", err)
	}
	// The drop happened in memory: the file's extents are gone.
	if ps, err := c.Extents(s, f); err != nil || len(ps) != 0 {
		t.Fatalf("Extents after the refused drop = %v, %v; want none — the drop stands in memory", ps, err)
	}
	// The reconcile is owed for the pieces: every one unrecorded.
	if !c.ReconcileOwed() {
		t.Fatal("the reconcile is not owed after a read-only drop")
	}
	if got := c.WhyOwed(); got != core.OwedReasonHeadroom {
		t.Fatalf("WhyOwed = %d, want OwedReasonHeadroom: nothing could be recorded, the same state a refusal keeps", got)
	}
	// And Reconciled answers the read-only refusal at once, the state kept.
	if err := c.Reconciled(ctx); !errors.Is(err, core.ErrJournalReadOnly) {
		t.Fatalf("Reconciled on a read-only journal = %v, want ErrJournalReadOnly", err)
	}
}

// TestReconciledRecordsWhatAHeadroomRefusalKeptUnrecorded: a headroom
// refusal keeps each dropped piece unrecorded and answers ErrNoSpace naming
// the headroom; once the headroom returns — a retirement credits it — the
// next Reconciled appends the kept pieces' records and, with no kept piece
// and no range, settles. A design that gates the file until its loss record
// is durable deadlocks a full journal, so the drop stands either way.
func TestReconciledRecordsWhatAHeadroomRefusalKeptUnrecorded(t *testing.T) {
	c, _, s, _ := atTheLimit(t)
	f := testFile(1)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)

	// Exhaust the drawing side of the headroom with loss-class draws until
	// one refuses: every later loss record the journal would append is
	// refused naming the headroom. The draws are counted so the refund
	// below returns exactly what they spent.
	var drawn []capacity.Draw
	for {
		d, err := admit(t, c, capacity.Loss)
		if err != nil {
			_ = refused(t, err, core.LimitHeadroom)
			break
		}
		drawn = append(drawn, d)
		if len(drawn) > 1000 {
			t.Fatal("the headroom never refused")
		}
	}
	// The published piece drew v2; `below` v3 drops it strictly.
	err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(3))
	_ = refused(t, err, core.LimitHeadroom)
	// The drop stands in memory: [0,16) is gone — it was cut even though
	// no record could follow — while the rest of the warm write, outside e,
	// stays held. The file is ungated: offloads and evictions of it
	// proceed.
	ps, perr := c.Extents(s, f)
	if perr != nil {
		t.Fatalf("Extents after the refused drop: %v", perr)
	}
	for _, e := range ps {
		if e.Off < 16 && e.Off+e.Len > 0 {
			t.Fatalf("Extents after the refused drop = %v, want no held byte over [0,16) — the drop stands in memory", ps)
		}
	}
	if !c.ReconcileOwed() {
		t.Fatal("the reconcile is not owed over the unrecorded pieces")
	}
	if got := c.WhyOwed(); got != core.OwedReasonHeadroom {
		t.Fatalf("WhyOwed = %d, want OwedReasonHeadroom over the refused records", got)
	}
	// The pieces' loss records are what Reconciled's first step owns: the
	// step is refused the same way while the headroom stays exhausted, its
	// state kept.
	if rerr := c.Reconciled(ctx); !errors.Is(rerr, core.ErrNoSpace) {
		t.Fatalf("Reconciled with the headroom exhausted = %v, want ErrNoSpace", rerr)
	}

	// The state the refusal kept is the next call's to take again: the
	// unrecorded pieces still owe their records, and the reconcile stays
	// owed. Once the headroom returns — a credit the ledger takes below —
	// the next Reconciled lands every step: the unrecorded pieces' records
	// first (RecordSuperseded's own appends, past the piece-take a refused
	// Lose leaves held), then the settle, and the debt clears.
	if !c.ReconcileOwed() {
		t.Fatal("the reconcile is not owed after the refused steps")
	}
	// The retirement-side credit, made over the ledger the test drew on:
	// every draw kept, the refund of each returns exactly what it spent —
	// the in-package word for "repack returned headroom" (RFC 1 section
	// 3.3), the credit a settled journal's retirements reach through.
	for _, d := range drawn {
		c.headroom.Refund(d)
	}
	// The unrecorded piece's record is what landed: the journal was at
	// its limit, so every record the retry appended drew on the headroom —
	// over the Reconciled call the draw counter moves by the piece's loss
	// record and the settle's own reconciled record, two for the one piece
	// this row left. A step run through a plain Lose moves it by the
	// settle alone, for the refused take holds the piece and a Lose of it
	// appends nothing.
	before := c.headroom.Draws()
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled once the headroom returned: %v", rerr)
	}
	if c.ReconcileOwed() {
		t.Fatal("the reconcile is still owed after the settle landed")
	}
	if got := c.headroom.Draws() - before; got != 2 {
		t.Fatalf("headroom_draws moved by %d over the retry, want 2: the unrecorded piece's loss record beside the settling record", got)
	}
}

// TestReconciledAnswersTheReadOnlyRefusalFirst: a read-only journal
// refuses Reconciled at once with ErrJournalReadOnly, its state kept, for
// nothing can be recorded until a reopen and that reopen owes the reconcile
// again (RFC 1 §3.3).
func TestReconciledAnswersTheReadOnlyRefusalFirst(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	c.Durability().Enter(syscall.EROFS)
	if err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(2)); !errors.Is(err, core.ErrJournalReadOnly) {
		t.Fatalf("DropOlder on a read-only journal = %v, want ErrJournalReadOnly", err)
	}
	if err := c.Reconciled(ctx); !errors.Is(err, core.ErrJournalReadOnly) {
		t.Fatalf("Reconciled on a read-only journal = %v, want ErrJournalReadOnly", err)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the reconcile is not owed after the read-only refusal, want the debt standing for the reopen")
	}
}

// TestAReconciledRecordReachesNoShareFigure pins the settle's stream
// append to the route the writers table names for it: a reconciled record is
// the journal's own — tag 0, which no share's figure ever owns — and this
// file's tally-relevant appends ride durability's Config.Landed through
// RecordSuperseded, whose loss records carry the piece's own share. The row
// runs the settle for real and demands no share's figure move for the
// records it landed: a call site that pointed the record at a share's tag,
// or a route that credited some share's tally for it, fails here.
func TestAReconciledRecordReachesNoShareFigure(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	publish(t, c, f, 0, "01234567")
	syncFiles(t, c, f)
	c.SetReconcileOwed(true, nil)
	before := c.set.ShareBytes(1)
	if err := c.Reconciled(context.Background()); err != nil {
		t.Fatalf("Reconciled over the owed settle: %v", err)
	}
	if after := c.set.ShareBytes(1); after != before {
		t.Fatalf("share 1's figure moved %d -> %d over the settle's own records, want none owning their bytes", before, after)
	}
	_ = s
	_ = f
}

// TestARefusedSettleRetriesAtTheSettleAlone pins the state commit over a
// refused settle: when the headroom spends its last draw on the unrecorded piece's
// record — step 1 landing — and refuses the settle that follows, the next
// Reconciled begins at the settle alone and re-spends no headroom over the
// record already durable: a retry that re-appended it would starve the very
// journal whose headroom refused the settle.
func TestARefusedSettleRetriesAtTheSettleAlone(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	// The piece whose loss record the settle's steps owe: published,
	// synced, dropped in memory with its record refused — the state a
	// headroom-exhausted DropOlder leaves.
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	var exhausted []capacity.Draw
	for {
		d, err := admit(t, c, capacity.Loss)
		if err != nil {
			break
		}
		exhausted = append(exhausted, d)
		if len(exhausted) > 1000 {
			t.Fatal("the headroom never refused")
		}
	}
	err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(3))
	_ = refused(t, err, core.LimitHeadroom)
	// Return exactly one draw: the first Reconciled spends it on the
	// unrecorded piece's record — step 1 lands — and the settle, needing
	// another, is refused, the state this row is about.
	c.headroom.Refund(exhausted[len(exhausted)-1])
	if rerr := c.Reconciled(ctx); !errors.Is(rerr, core.ErrNoSpace) {
		t.Fatalf("Reconciled with one draw left = %v, want the settle refused naming the headroom", rerr)
	}
	c.reconcile.mu.Lock()
	if len(c.reconcile.unrecorded) != 0 {
		c.reconcile.mu.Unlock()
		t.Fatal("the refused run left an unrecorded piece, want the record the run landed committed")
	}
	c.reconcile.mu.Unlock()
	if !c.ReconcileOwed() {
		t.Fatal("the refused settle cleared the debt, want it standing")
	}
	// The headroom returns; the retry settles and spends only the settling
	// record's draw — never the piece's record again.
	for _, d := range exhausted {
		c.headroom.Refund(d)
	}
	before := c.headroom.Draws()
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled once the headroom returned: %v", rerr)
	}
	if got := c.headroom.Draws() - before; got != 1 {
		t.Fatalf("the retry spent %d draws, want 1: the settle alone, the landed record never re-appended", got)
	}
	if c.ReconcileOwed() {
		t.Fatal("the reconcile is still owed after the settle")
	}
}

// TestAForgetBeforeTheWalkSettlesNothing pins the settle's gate at the
// engine's own forget sites: the engine forgets tags
// before and beside the reconcile (RFC 8 section 2.5's step 1), so a forget
// that settles a debt whose steps never ran in this process — an unsettled
// reconcile record the open found, with counted ranges unnamed and no
// unrecorded piece recorded — would bury the debt durably, and a crash
// rebuild would serve the content it existed to drop. The forget's settle
// runs only over steps Reconciled completed this process.
func TestAForgetBeforeTheWalkSettlesNothing(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	// The debt an open hands the core: owed, one counted range unnamed, no
	// unrecorded piece — the shape an open over an unsettled reconcile
	// record seeds before any walk ran.
	c.SetReconcileOwed(true, []core.NamedRange{{Segment: 1, Start: 64, End: 200}})
	if !c.ReconcileOwed() {
		t.Fatal("the seeded debt does not stand")
	}
	// The forget of a content-bearing tag, the engine's own step-1 shape:
	// it must NOT settle — the steps never ran here.
	if serr := s.Close(); serr != nil {
		t.Fatalf("Close the share before the forget: %v", serr)
	}
	if ferr := c.Forget(ctx, 1); ferr != nil {
		t.Fatalf("Forget: %v", ferr)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the forget settled the debt whose steps never ran, want it standing for the next Reconciled")
	}
	// The unnamed range survives the forget too: the next Reconciled names
	// it before any settle.
	c.reconcile.mu.Lock()
	ranges := len(c.reconcile.ranges)
	c.reconcile.mu.Unlock()
	if ranges != 1 {
		t.Fatalf("the forget dropped the unnamed ranges to %d, want the one the next Reconciled names", ranges)
	}
	// And the walk's own Reconciled settles it lawfully: the range named,
	// the debt cleared.
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled after the forget: %v", rerr)
	}
	if c.ReconcileOwed() {
		t.Fatal("the reconcile is still owed after the lawful settle")
	}
}

// TestAForgetBeforeTheWalkOverNamedRangesSettlesNothing pins the steps'
// own conjunct of the settle's gate: an open owed by an earlier reconcile
// record whose ranges are already named — no counted range, no unrecorded
// piece — and a forget before the walk must not settle it, for no step of
// this process has run: the walk's DropOlder has not yet dropped what the
// debt exists to drop.
func TestAForgetBeforeTheWalkOverNamedRangesSettlesNothing(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	c.SetReconcileOwed(true, nil)
	if serr := s.Close(); serr != nil {
		t.Fatalf("Close the share before the forget: %v", serr)
	}
	if ferr := c.Forget(ctx, 1); ferr != nil {
		t.Fatalf("Forget: %v", ferr)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the forget settled a debt whose steps never ran in this process, want it standing for the walk")
	}
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled after the forget: %v", rerr)
	}
	if c.ReconcileOwed() {
		t.Fatal("the reconcile is still owed after the walk's own settle")
	}
}

// TestARemovalMarkerOutranksAnUnrecordedPiece pins the removal-marker leg of
// the reconcile's first step: an unrecorded piece a later removal covers
// whole, at a version above the piece's, needs no loss record of its own —
// the removal's record outranks it — so the step clears it without
// appending one, and the debt settles over the settling record alone.
func TestARemovalMarkerOutranksAnUnrecordedPiece(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	c.SetReconcileOwed(true, nil)
	exhaust := func() []capacity.Draw {
		var drawn []capacity.Draw
		for {
			d, err := admit(t, c, capacity.Loss)
			if err != nil {
				return drawn
			}
			drawn = append(drawn, d)
			if len(drawn) > 1000 {
				t.Fatal("the headroom never refused")
			}
		}
	}
	drawn := exhaust()
	err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 16}, ver(3))
	_ = refused(t, err, core.LimitHeadroom)
	for _, d := range drawn {
		c.headroom.Refund(d)
	}
	c.reconcile.mu.Lock()
	unrecorded := slices.Clone(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if len(unrecorded) != 1 {
		t.Fatalf("the refused drop left unrecorded pieces %+v, want the one", unrecorded)
	}
	// The removal over the piece, at a version above it.
	if _, derr := c.Deallocate(ctx, s, f, core.Extent{Off: 0, Len: 16}); derr != nil {
		t.Fatalf("Deallocate over the piece: %v", derr)
	}
	// At the limit every record draws on the headroom: the run draws for
	// the settling record alone, never for a loss record of the piece.
	before := c.headroom.Draws()
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled over the outranked piece: %v", rerr)
	}
	if got := c.headroom.Draws() - before; got != 1 {
		t.Fatalf("Reconciled drew the headroom %d times, want 1 (the settling record): the removal's record outranks the piece, no loss record is owed", got)
	}
	if c.ReconcileOwed() {
		t.Fatal("the debt stands over a piece the removal outranks, want it settled")
	}
}

// TestThePerRangeRecordsShareOneSync pins step 2's sync: every per-range
// reconciled record is appended before any is waited on, so the counted
// ranges' records reach storage in one sync of their own, and the settling
// record in one more — never one sync per range.
func TestThePerRangeRecordsShareOneSync(t *testing.T) {
	c, seam := newTestCore(t)
	ctx := context.Background()
	c.SetReconcileOwed(true, []core.NamedRange{
		{Segment: 1, Start: 64, End: 200},
		{Segment: 2, Start: 64, End: 200},
		{Segment: 3, Start: 64, End: 200},
	})
	// The zero file's stream opens its segment on its first record; one
	// warm-up record puts it in place before the count starts.
	if _, err := c.appendReconciled(ctx, core.NamedRange{Segment: 9, Start: 64, End: 200}); err != nil {
		t.Fatalf("the warm-up record: %v", err)
	}
	home, ok := c.Streams().For(core.FileID{}).OpenSegment()
	if !ok {
		t.Fatal("the zero file's stream holds no open segment after its first record")
	}
	name := format.SegmentName(home)
	before := seam.CallsFor(kit.OpSync, name)
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	if c.ReconcileOwed() {
		t.Fatal("the reconcile is still owed after the settle")
	}
	if now, ok := c.Streams().For(core.FileID{}).OpenSegment(); !ok || now != home {
		t.Fatalf("the records left the warm segment %d for %d: the count reads one segment only", home, now)
	}
	if got := seam.CallsFor(kit.OpSync, name) - before; got != 2 {
		t.Fatalf("Reconciled synced the records' segment %d times, want 2: one for the three per-range records, one for the settling record", got)
	}
}

// TestTheSettleKeepsThePerRangeRecordsTillTheirRangeLeftDurably checks the
// reconcile kinds' lifetimes at run time (RFC 1 §7.2): the reconcile record
// the open registered is droppable once the settle is durable, and the
// per-range records Reconciled appends hold their own segment while the
// counted range's segment is still on disk — the settle alone frees nothing
// — and give it up at the range's durable unlink or recycle. A settling
// record sharing the reconcile record's own segment shares its unlink too,
// so it needs no wait of its own.
func TestTheSettleKeepsThePerRangeRecordsTillTheirRangeLeftDurably(t *testing.T) {
	c, seam := newTestCore(t)
	ctx := context.Background()
	// A real spare takes the counted range's segment's place, so the durable
	// unlink that ends the per-range record's wait is one the tracker's
	// retirement relays reach. It draws above every id the core's own pool
	// took, so it lands nowhere it owns.
	names, err := seam.FS().List()
	if err != nil {
		t.Fatalf("listing the journal directory for its highest id: %v", err)
	}
	maker := segment.NewMaker(seam.FS(), c.set, 1<<62, segment.HighestID(names), nil)
	rangeSeg, err := maker.Make()
	if err != nil {
		t.Fatalf("the maker could not make the range's spare: %v", err)
	}
	if err := c.set.Take(rangeSeg); err != nil {
		t.Fatalf("Take: %v", err)
	}
	// The warm-up record opens the zero file's stream, as an open's own
	// reconcile record does, and names the same range: one wait to end.
	if _, err := c.appendReconciled(ctx, core.NamedRange{Segment: rangeSeg, Start: 64, End: 200}); err != nil {
		t.Fatalf("the warm-up record: %v", err)
	}
	home, ok := c.Streams().For(core.FileID{}).OpenSegment()
	if !ok {
		t.Fatal("the zero file's stream holds no open segment after its first record")
	}
	owed := reclaim.Rec{Kind: format.KindReconcile, Seg: home, Pair: index.Numbers{Seq: 1}, Seq: 1}
	c.liveness.Register(owed)
	c.SetReconcileOwed(true, []core.NamedRange{{Segment: rangeSeg, Start: 64, End: 200}})
	if !c.liveness.Held(home) {
		t.Fatal("precondition: the segment holding an unsettled reconcile record is not held")
	}
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled: %v", err)
	}
	if !c.liveness.Droppable(owed) {
		t.Fatal("the reconcile record is not droppable once its settle is durable")
	}
	if !c.liveness.Held(home) {
		t.Fatalf("segment %d stopped holding at the settle: the per-range records wait on their range's segment %d (RFC 1 §7.2)", home, rangeSeg)
	}
	// The range's segment retires, its unlink durable only then: the open
	// could no longer count the range again once the removal is durable.
	c.liveness.SegmentRetired(rangeSeg, nil)
	if !c.liveness.Held(home) {
		t.Fatalf("segment %d stopped holding before the range's segment left durably, want it held through the retirement (RFC 1 §7.2)", home)
	}
	c.liveness.RemovalDurable(rangeSeg)
	if c.liveness.Held(home) {
		t.Fatalf("segment %d, holding only the settled debt's records, is still held after the range's segment left durably", home)
	}
}

// TestAPartialRefusalKeepsOnlyTheRefusedPiece pins the partial-refusal
// branch: three unrecorded pieces against one refundable
// draw — the first record lands, the rest are refused — and the state the
// refusal answers over keeps exactly the refused two, the landed one never
// re-appended by the retry. The run's commit subtracts what landed on every
// return, this branch among them, and the refusal answers over a debt still
// owed.
func TestAPartialRefusalKeepsOnlyTheRefusedPiece(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	// Pieces at two offsets kept unrecorded by an exhausted headroom: the
	// walk's own refusal shape, over one file — the warm write's part
	// beside them makes three.
	publish(t, c, f, 0, "0123456789abcdef")
	publish(t, c, f, 4096, "0123456789abcdef")
	syncFiles(t, c, f)
	var drawn []capacity.Draw
	for {
		d, err := admit(t, c, capacity.Loss)
		if err != nil {
			break
		}
		drawn = append(drawn, d)
		if len(drawn) > 1000 {
			t.Fatal("the headroom never refused")
		}
	}
	err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 8192}, ver(3))
	_ = refused(t, err, core.LimitHeadroom)
	c.reconcile.mu.Lock()
	held := len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	// The extent's pieces: the warm write's remaining part at [16, 8192),
	// and the two publishes' — three below v3.
	if held != 3 {
		t.Fatalf("the refused drop left %d unrecorded pieces, want the three", held)
	}
	// One draw back: the first record lands, the rest are refused, and
	// the state the refusal answers over holds exactly the refused two.
	c.headroom.Refund(drawn[len(drawn)-1])
	if rerr := c.Reconciled(ctx); !errors.Is(rerr, core.ErrNoSpace) {
		t.Fatalf("Reconciled with one draw = %v, want ErrNoSpace for the pieces it could not record", rerr)
	}
	// The refusal clears no debt: the two refused pieces still owe it.
	if !c.ReconcileOwed() {
		t.Fatal("the partial refusal cleared the owed flag, want the refused pieces holding the debt")
	}
	c.reconcile.mu.Lock()
	held = len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if held != 2 {
		t.Fatalf("the partial refusal left %d unrecorded pieces, want the two it refused (the landed one subtracted)", held)
	}
	// The headroom returns; the retry lands the refused piece's record —
	// and spends one draw for it plus the settle's, never the landed one
	// again.
	for _, d := range drawn {
		c.headroom.Refund(d)
	}
	c.SetReconcileOwed(true, nil) // the debt's word stands whatever the settle spent
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled once the headroom returned: %v", rerr)
	}
	if got := len(c.Durability().Failed()); got != 0 {
		t.Fatalf("the failed list holds %d seqs, want none: every record landed", got)
	}
}

// TestACancelledStepOneLosesNoDebt pins the unexpected-error path: a
// context cancelled inside step 1 stops the run with the landed pieces
// subtracted and every unvisited piece kept — the caller's cancellation is
// the caller's answer, and the debt the steps did not reach stands
// untouched for the next call.
func TestACancelledStepOneLosesNoDebt(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	publish(t, c, f, 4096, "0123456789abcdef")
	publish(t, c, f, 8192, "0123456789abcdef")
	syncFiles(t, c, f)
	var drawn []capacity.Draw
	for {
		d, err := admit(t, c, capacity.Loss)
		if err != nil {
			break
		}
		drawn = append(drawn, d)
		if len(drawn) > 1000 {
			t.Fatal("the headroom never refused")
		}
	}
	err := c.DropOlder(ctx, s, f, core.Extent{Off: 0, Len: 12288}, ver(3))
	_ = refused(t, err, core.LimitHeadroom)
	// Four pieces unrecorded (the warm write's part beside the three
	// publishes); one draw refunded so the FIRST record lands before the
	// cancellation bites, separating the landed piece (subtracted) from
	// the three the run never reached (kept).
	c.reconcile.mu.Lock()
	held := len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if held != 4 {
		t.Fatalf("the refused drop left %d unrecorded pieces, want the four", held)
	}
	c.headroom.Refund(drawn[len(drawn)-1]) // one record back: the first lands, the second meets the cancellation
	// A context that cancels between the first and second records: Err is
	// read once at Reconciled's entry and once per piece's record, so
	// after: 2 bites on the second record's read, the first landed.
	cctx := &cancelAfterCtx{after: 2}
	cctx.base = ctx // live: the cancellation bites on the counter alone
	if rerr := c.Reconciled(cctx); !errors.Is(rerr, context.Canceled) {
		t.Fatalf("Reconciled over the cancelled context = %v, want context.Canceled", rerr)
	}
	c.reconcile.mu.Lock()
	held = len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	// The landed first record is subtracted; the three unvisited stand.
	if held != 3 {
		t.Fatalf("the cancelled run left %d unrecorded pieces, want the three unvisited (the landed one subtracted): no debt may be lost to the caller's cancellation", held)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the cancelled run cleared the debt, want it standing")
	}
}

// TestACancelledDropOlderKeepsTheCutsDebt pins DropOlder's unexpected-error
// return: a context cancelled between two pieces' loss records stops the
// call, but the cut already happened in memory, so the piece whose record
// the cancellation refused and every piece not reached yet join the debt —
// a later Reconciled records them before it settles, never settling over
// pieces no record names.
func TestACancelledDropOlderKeepsTheCutsDebt(t *testing.T) {
	c, _ := newTestCore(t)
	s := mustShare(t, c, 1)
	f := testFile(1)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	publish(t, c, f, 4096, "0123456789abcdef")
	last := publish(t, c, f, 8192, "0123456789abcdef")
	syncFiles(t, c, f)
	c.SetReconcileOwed(true, nil)
	// Err is read once at DropOlder's entry and once per piece's record:
	// after: 2 lands the first record and refuses the second.
	cctx := &cancelAfterCtx{base: ctx, after: 2}
	err := c.DropOlder(cctx, s, f, core.Extent{Off: 0, Len: 12288}, core.Version{Counter: last.Counter + 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DropOlder over the cancelled context = %v, want context.Canceled", err)
	}
	c.reconcile.mu.Lock()
	unrecorded := slices.Clone(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if len(unrecorded) != 2 || unrecorded[0].Extent.Off != 4096 || unrecorded[1].Extent.Off != 8192 {
		t.Fatalf("the cancelled cut left unrecorded pieces %+v, want the refused one at 4096 and the unreached one at 8192", unrecorded)
	}
	// The next Reconciled records both before it settles.
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled after the cancelled cut: %v", rerr)
	}
	c.reconcile.mu.Lock()
	left := len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if left != 0 || c.ReconcileOwed() {
		t.Fatalf("after the Reconciled: %d unrecorded, owed %v; want both recorded and the debt settled", left, c.ReconcileOwed())
	}
}

// TestACancelledPlaceNamesTheRangesAlreadyAppended pins step 2's
// unexpected-error path: a context cancelled on the second range's place
// still waits the first range's appended record, so the run subtracts it and
// the retry places only the range the cancellation refused — never the placed
// one again, which would draw its headroom twice.
func TestACancelledPlaceNamesTheRangesAlreadyAppended(t *testing.T) {
	c, _ := newTestCore(t)
	ctx := context.Background()
	first := core.NamedRange{Segment: 1, Start: 64, End: 200}
	second := core.NamedRange{Segment: 2, Start: 64, End: 200}
	c.SetReconcileOwed(true, []core.NamedRange{first, second})
	// Err is read once at Reconciled's entry and once per range's place:
	// after: 2 lands the first place and refuses the second.
	cctx := &cancelAfterCtx{base: ctx, after: 2}
	if rerr := c.Reconciled(cctx); !errors.Is(rerr, context.Canceled) {
		t.Fatalf("Reconciled over the cancelled context = %v, want context.Canceled", rerr)
	}
	c.reconcile.mu.Lock()
	left := slices.Clone(c.reconcile.ranges)
	c.reconcile.mu.Unlock()
	if len(left) != 1 || left[0] != second {
		t.Fatalf("the cancelled run left ranges %+v, want only the refused second range %+v: the appended first one is named and must not be placed again", left, second)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the cancelled run cleared the debt, want it standing")
	}
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled retry: %v", rerr)
	}
	if c.ReconcileOwed() {
		t.Fatal("the retry left the debt owed, want it settled")
	}
}

// cancelAfterCtx is a context that answers ctx.Err() until its Nth read,
// the shape a cancellation landing mid-step takes: the counter is read once
// at Reconciled's entry and once per piece's record, so `after` names the
// read the cancellation bites on.
// The counter is unsynchronised, like the context it fakes: one goroutine
// calls Err, in order, as the interface contract lets this test rely on.
type cancelAfterCtx struct {
	base context.Context
	// after names the Err read the cancellation bites on: one at
	// Reconciled's entry, then one per piece's record.
	after int
	reads int
}

func (x *cancelAfterCtx) Deadline() (time.Time, bool) { return x.base.Deadline() }
func (x *cancelAfterCtx) Done() <-chan struct{}       { return x.base.Done() }
func (x *cancelAfterCtx) Value(k any) any             { return x.base.Value(k) }
func (x *cancelAfterCtx) Err() error {
	x.reads++
	if x.reads > x.after {
		return context.Canceled
	}
	return x.base.Err()
}

// TestAForgetStrandsNoUnrecordedPiece pins the forget's settle over an
// unrecorded piece of another share: Reconciled completes its steps; a later
// DropOlder over share 2's file is headroom-refused, its loss record kept
// unrecorded; the forget of share 1 must NOT settle over it — no record the
// forget writes outranks share 2's piece, so a settle here would strand it
// (owed false, the piece's record never written, a rebuild holding it).
func TestAForgetStrandsNoUnrecordedPiece(t *testing.T) {
	c, _, s, f := atTheLimit(t)
	ctx := context.Background()
	s2 := mustShare(t, c, 2)
	g := testFile(2)
	v, err := c.WriteAt(ctx, s2, g, 0, []byte("0123456789abcdef"), 1)
	if err != nil {
		t.Fatalf("WriteAt share 2's file: %v", err)
	}
	syncFiles(t, c, f, g)
	// A completing run with a settled scope: nothing refused (the
	// headroom has room for no unrecorded piece yet), steps done.
	c.SetReconcileOwed(true, nil)
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled: %v", rerr)
	}
	// The later drop whose record the headroom refuses: the state holds
	// share 2's unrecorded piece.
	var drawn []capacity.Draw
	for {
		d, err := admit(t, c, capacity.Loss)
		if err != nil {
			break
		}
		drawn = append(drawn, d)
		if len(drawn) > 1000 {
			t.Fatal("the headroom never refused")
		}
	}
	err = c.DropOlder(ctx, s2, g, core.Extent{Off: 0, Len: 16}, core.Version{Epoch: v.Epoch, Counter: v.Counter + 1})
	_ = refused(t, err, core.LimitHeadroom)
	for _, d := range drawn {
		c.headroom.Refund(d)
	}
	c.reconcile.mu.Lock()
	unrecorded := slices.Clone(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if len(unrecorded) != 1 || unrecorded[0].File != g {
		t.Fatalf("the refused drop left unrecorded pieces %+v, want share 2's one", unrecorded)
	}
	// The forget of share 1's tag, with the walk's steps behind it: the
	// settle must hold — share 2's piece is not the forget's to end.
	if serr := s.Close(); serr != nil {
		t.Fatalf("Close share 1 before the forget: %v", serr)
	}
	if ferr := c.Forget(ctx, 1); ferr != nil {
		t.Fatalf("Forget: %v", ferr)
	}
	if c.pieceOutranked(unrecorded[0]) {
		t.Fatal("share 1's forget outranks share 2's piece, want it outranked by no record")
	}
	if !c.ReconcileOwed() {
		t.Fatal("the forget settled over an unrecorded piece, want the debt standing for the piece's record")
	}
	if got := c.WhyOwed(); got != core.OwedReasonHeadroom {
		t.Fatalf("WhyOwed = %d, want OwedReasonHeadroom over the stranded piece's record", got)
	}
}

// TestTheSettleHoldsOverAPieceDroppedBehindTheSnapshot pins the settle's
// gate over the state, not the run's snapshot: a DropOlder appends an
// unrecorded piece behind Reconciled's own snapshot — between the run's
// steps and its settle — and the settle must hold for it: settling over it
// would strand the piece's record, for the next Reconciled answers at
// !owed and never writes it.
func TestTheSettleHoldsOverAPieceDroppedBehindTheSnapshot(t *testing.T) {
	c, _, _, f := atTheLimit(t)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	c.SetReconcileOwed(true, nil)
	tag, _ := c.index.Owner(f)
	// The concurrent drop's piece, appended at the run's own settle gate:
	// the record it owes is the dropped record's own (a refused drop's
	// shape, planted straight into the debt the way noteDrops would).
	fired := false
	c.SetReconcilePause(func() {
		if fired {
			return
		}
		fired = true
		c.noteDrops(f, nil, []durability.Loss{
			{Share: tag, File: f, Extent: core.Extent{Off: 0, Len: 16},
				Version: ver(2), Seq: 3, Reason: core.LossSuperseded, Synced: true},
		})
	})
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled over the behind-snapshot drop: %v", rerr)
	}
	// The settle held: the debt stands over the appended piece, its record
	// the next call's first step.
	if !c.ReconcileOwed() {
		t.Fatal("the settle landed over a piece dropped behind the snapshot, want the debt standing")
	}
	c.reconcile.mu.Lock()
	held := len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if held != 1 {
		t.Fatalf("the behind-snapshot piece was lost from the debt (%d), want it stranded for the next call", held)
	}
	// And that next call records it and settles lawfully.
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled after the held settle: %v", rerr)
	}
	if c.ReconcileOwed() {
		t.Fatal("the debt stands after the lawful settle")
	}
}

// TestADropNotedWhileTheSettleSyncsKeepsTheDebt pins the settle's clear
// over its own window: a DropOlder that notes an unrecorded piece after the
// settle's gate has read the state, while the settling record is appended
// and synced, owes a record the settling one never covered — the clear
// must leave the debt owed, so the next Reconciled records the piece and
// settles again, rather than answering at !owed with the piece's record
// never written.
func TestADropNotedWhileTheSettleSyncsKeepsTheDebt(t *testing.T) {
	c, _, _, f := atTheLimit(t)
	ctx := context.Background()
	publish(t, c, f, 0, "0123456789abcdef")
	syncFiles(t, c, f)
	c.SetReconcileOwed(true, nil)
	tag, _ := c.index.Owner(f)
	fired := false
	c.SetSettlingPause(func() {
		if fired {
			return
		}
		fired = true
		c.noteDrops(f, nil, []durability.Loss{
			{Share: tag, File: f, Extent: core.Extent{Off: 0, Len: 16},
				Version: ver(2), Seq: 3, Reason: core.LossSuperseded, Synced: true},
		})
	})
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled over the drop inside the settle's window: %v", rerr)
	}
	if !fired {
		t.Fatal("the settle never reached its window: no settling record was appended")
	}
	c.reconcile.mu.Lock()
	held := len(c.reconcile.unrecorded)
	c.reconcile.mu.Unlock()
	if held != 1 {
		t.Fatalf("the debt holds %d unrecorded pieces after the settle, want the one noted in its window", held)
	}
	if !c.ReconcileOwed() {
		t.Fatal("the settle cleared owed over a piece noted inside its window, want the debt standing for the piece's record")
	}
	if got := c.WhyOwed(); got == core.OwedReasonNone {
		t.Fatal("WhyOwed answers none over the piece noted inside the settle's window, want a reason")
	}
	// The next call records the piece and settles again, lawfully.
	if rerr := c.Reconciled(ctx); rerr != nil {
		t.Fatalf("Reconciled after the window's drop: %v", rerr)
	}
	if c.ReconcileOwed() {
		t.Fatal("the debt stands after the second settle")
	}
}

// TestANewDebtIsNotSettledByAPreviousWalksSteps holds the ending gate
// against a debt that arrives after a completed Reconciled: the earlier
// walk's stepsDone belongs to the debt it settled, so a forget or unhold
// after an acknowledgement's new reconcile record leaves the new debt
// standing for its own Reconciled.
func TestANewDebtIsNotSettledByAPreviousWalksSteps(t *testing.T) {
	c, _ := newTestCore(t)
	ctx := context.Background()

	c.SetReconcileOwed(true, nil)
	if err := c.Reconciled(ctx); err != nil {
		t.Fatalf("Reconciled over the first debt: %v", err)
	}
	if c.ReconcileOwed() {
		t.Fatalf("the first debt is still owed after its walk")
	}

	// A new debt, as Acknowledge's appendReconcile seeds it.
	c.SetReconcileOwed(true, nil)
	if err := c.settleAfterEnding(ctx); err != nil {
		t.Fatalf("settleAfterEnding over the new debt: %v", err)
	}
	if !c.ReconcileOwed() {
		t.Fatalf("a forget/unhold settled a debt whose own walk never ran")
	}
}
