package recovery

import (
	"context"
	"fmt"
	"io"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// ReconcileAppend is what the open's reconcile append needs beside the state:
// the pieces the continued journal owns — the raise the generation takes,
// the set the taken spare enters, the storage the record is written
// through, seeded with the journal identity — and the two draws, of its
// next sequence number and of the reconcile spare.
type ReconcileAppend struct {
	Set      *segment.Set
	FS       storage.FS
	Identity core.JournalID

	// RaiseCounted raises the loss generation once per uncounted range
	// this open counts, before anything is appended. Nil raises nothing,
	// the shape a rig-level check takes; a journal that opens always has
	// one.
	RaiseCounted func(n int)

	// Register lands the record's liveness with the journal's own tracker,
	// after the append the open's seed could not carry: no retirement
	// unlinks the spare while the reconcile it owes stands.
	Register func(reclaim.Rec)

	// NextSeq draws the record's sequence number from the journal's own
	// counter, so no record the journal later appends is outranked by it.
	NextSeq func() (core.Seq, error)

	// TakeSpare draws the reconcile spare: the reconcile class first, a
	// headroom spare behind it. Its error — a device that holds none and
	// cannot make one — is the open's, and nothing has been retired.
	TakeSpare func(ctx context.Context) (core.SegmentID, error)
}

// AppendReconcile lands the reconcile record an open that counted ranges that
// name no record owes: appended and made durable inside the spare kept for
// it, before the open retires a segment or empties one it ended — the order
// the retirements gate on, for the evidence of a range does not outlive them
// and only the record keeps the debt a later open reads. It runs once the
// journal the recovery continued into exists, inside its before-retire steps
// beside the open's loss records: the emptying below it is the first thing
// that retires.
//
// The one-append rule, in the RFC's own wording: the record is appended
// "unless an unsettled one is on disk that no per-range reconciled record
// follows, which keeps the same debt" — the state the kinds pass folds
// into DebtKept. Where a per-range reconciled did follow the unsettled
// record, its counted ranges are covered, so a new range this open found
// owes a record of its own; and where every record on disk is settled,
// this open's own range writes one. An open that counted nothing appends
// nothing: the record stands until the settle whatever later opens find.
//
// The spare is taken into the set, written with the record's bytes and sealed
// at once: the marker alone, no footer, the early seal that returns all but
// the record to the filesystem. The seal's first step makes the record durable
// before its marker is written, so a write or a sync that fails fails the
// open, which has retired nothing — the emptying below is the open's first
// retirement, and it never runs over the failure.
//
// The generation is raised first, once per range this open counted, before
// anything is appended: a caller reading a generation below the raise could
// stage a write a counted range had superseded.
func AppendReconcile(ctx context.Context, st *State, ra ReconcileAppend) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The raise precedes every write, and the count is the open's uncounted
	// ranges alone: a range a reconciled record on disk names was counted
	// by the open that raised for it then.
	if ra.RaiseCounted != nil {
		ra.RaiseCounted(len(st.Tails.Ranges))
	}

	// The one-append rule: an unsettled reconcile record on disk keeps the
	// debt this open's own ranges stand in, and a second record would spend
	// a spare every retry would spend again. An open that counted nothing
	// and found no unaccounted corruption owes no record of its own either
	// way; one that found a corrupt record whose effect its replacement
	// loss does not carry owes the reconcile that judges it, so the debt
	// outlives the corrupt record's segment.
	if st.Kinds.DebtKept || (len(st.Tails.Ranges) == 0 && !st.Unaccounted) {
		return nil
	}
	if ra.NextSeq == nil || ra.TakeSpare == nil {
		return fmt.Errorf("recovery: the reconcile append needs the journal's sequence draw and spare take")
	}
	if ra.Set == nil || ra.FS == nil {
		return fmt.Errorf("recovery: the reconcile append needs the continued journal's set and storage")
	}
	seq, err := ra.NextSeq()
	if err != nil {
		return err
	}
	id, err := ra.TakeSpare(ctx)
	if err != nil {
		return err
	}

	// The spare is taken into the set already — the pool's own Take
	// entered the row the seal writer holds — so the append writes over a
	// segment the ledger answers Active; nothing here adopts it twice.

	// The record: the journal's own debt, naming no file, no share and no
	// extent, in a segment whose header names no stream and no predecessor,
	// for its records are never a stream's own.
	h := format.RecordHeader{
		Kind:    format.KindReconcile,
		Segment: id,
		Offset:  format.SegmentHeaderSize,
		Seq:     seq,
	}
	body := format.RecordBody{}
	buf := format.AppendSegmentHeader(nil, format.SegmentHeader{
		Version:  ra.Set.FormatVersion(),
		Identity: ra.Identity,
		ID:       id,
		Stream:   format.NoStream,
	})
	h.Layout = format.LayoutForVersion(ra.Set.FormatVersion())
	buf = format.AppendRecordVersion(buf, ra.Identity, ra.Set.FormatVersion(), h, body)

	if err := writeReconcileFile(ra.FS, id, buf); err != nil {
		return err
	}

	// The footerless early seal: the truncation takes back the free tail the
	// spare's cap allocated, down to the record's end, and the marker then
	// writes past the header and the record alone. A failure at any
	// step ends the row in the set — a failed segment, never sealed — and
	// nothing durable is claimed for the record the failure lost; the open
	// fails having retired nothing.
	cache := segment.NewDescriptors(ra.FS, format.SegmentName, core.NewDescriptorBudget(1))
	ref, aerr := cache.AcquireWrite(id)
	if aerr != nil {
		_ = cache.Shutdown()
		return aerr
	}
	marker := format.SegmentHeaderSize + h.Size()
	serr := segment.WriteSealNoFooter(ra.Set, ref, ra.Identity, id, marker, func(core.SegmentID, int64) {})
	ref.Release()
	if sherr := cache.Shutdown(); serr == nil {
		serr = sherr
	}
	if serr != nil {
		return serr
	}

	// The record's liveness: registered against its segment, so no
	// retirement unlinks the spare while the reconcile it owes stands; the
	// settle is a later step's, and the record rides here until then.
	if ra.Register != nil {
		ra.Register(reclaim.Rec{
			Kind: format.KindReconcile,
			Seg:  id,
			Pair: index.Numbers{Seq: seq},
			Seq:  seq,
			Loc:  segment.Location{Segment: id, Off: format.SegmentHeaderSize, Len: h.Size()},
		})
	}
	// The record this open appended keeps the reconcile owed until it
	// settles: the figures the opened journal serves read the state, which
	// the append reaches after the recovery's own pass folded it.
	st.Kinds.Owed = true
	st.Kinds.DebtKept = true
	return nil
}

// writeReconcileFile writes the spare id's whole beginning — its header and
// the record — and makes it durable: the write the seal's first sync then
// proves, kept its own step so a failure answers the write's error and the
// seal writer answers the sync's.
func writeReconcileFile(fs storage.FS, id core.SegmentID, buf []byte) error {
	f, err := fs.Open(format.SegmentName(id))
	if err != nil {
		return err
	}
	n, werr := f.WriteAt(buf, 0)
	if werr == nil && n != len(buf) {
		werr = io.ErrShortWrite
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}
