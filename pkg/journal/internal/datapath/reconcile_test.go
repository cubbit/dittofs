package datapath

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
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

// TestARefusedSettleRetriesAtTheSettleAlone pins the state commit this round
// asked for: when the headroom spends its last draw on the unrecorded piece's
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
