package reclaim

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// CarriedRec is one header-only record a carry placed: its registration,
// whose Seg and Loc name the copy's own place, beside the index place of the
// copy the pass's later repoint and retirement steps read. From names the
// record's original place in the source, whose index entries — none for a
// header-only kind today, whatever the index holds there tomorrow — the pass's
// repoint moves to To. The Rec the copy registered keeps every field the
// source carried — the kind, file, extent, pair, sequence number and tag, the
// loss record's named number and flags — only Seg and Loc moving to the
// placement.
type CarriedRec struct {
	Rec  Rec
	From index.RecordAt
	To   index.RecordAt
}

// CarryResult is what one Carry placed. A carry appends and registers each
// placed record before it moves to the next, so a unit that abandons midway
// answers the records it had already placed; the pass's later steps own
// them, as they own the copies its content half appended. The deferred
// losses it wrote the records of name no end: the deferral ends only once
// the record is durable, which the caller that waits on the location owns.
type CarryResult struct {
	Carried  []CarriedRec
	Deferred []DeferredCopy
}

// DeferredLoss is one loss whose record a deferral owes: the registry entry
// the layer that keeps the deferred losses hands the pass, mapped field by
// field — the dropped record's owner, place and numbers, why it was dropped,
// and the flags its own record would carry. Declared here, core types only,
// because the pass never imports the layer that keeps the registry; the
// wiring the pass gets maps the entry into this.
type DeferredLoss struct {
	Share     core.ShareTag
	File      core.FileID
	Extent    core.Extent
	Version   core.Version
	Seq       core.Seq
	Reason    core.LossReason
	Offloaded bool
	Synced    bool
}

// DeferredCopy is one deferred loss the carry wrote the record of: the
// registry entry it built the record from, and the place the record landed,
// the location whose durability ends the deferral.
type DeferredCopy struct {
	Loss DeferredLoss
	Loc  segment.Location
}

// Carry places a fresh copy of every header-only record registered live in
// seg, the claimed source segment whose content the caller already copied.
// res is the same unit's Copy result: its copies are the pass's own, on
// disk already, so the drop decision below must count them — a copy the
// pass carries content forward under carries an old version below the
// removals that could outrank it, and a decision that reads the ranges
// without the copies' notes would drop those removals as dead weight.
//
// Before the walk, each copy in res.Copies is noted through the index over
// the extent it covers with the pair its record carries — a record can
// never sit on disk unnoted, and the copies are on disk — and the drop
// decision runs once over their files beside the source's: the re-test
// releases each registered record the index now answers droppable, which
// is the drops the segment gets; the walk enumerates what the re-test left,
// so a record it released is carried nowhere and a record it kept is —
// except a release the copies overturn, which the prologue's re-learn
// takes back before the walk. A note that fails abandons the unit before
// anything is read: an unnoted copy on disk is the worse failure, so the
// error answers whole. The walk below still re-asks each record it visits
// under its file's domain, a narrowing race guard against what moved
// between the re-test and the visit, so the two decisions cannot disagree.
//
// The walk visits one file at a time under the file's append domain, in
// (file, sequence) order; a forget record names no file, so it takes no
// domain and appends on the zero file's deterministic stream. A file whose
// tag the forgetting mark answers is skipped whole, exactly as the content
// half skips it; a record the drop test answers droppable under the domain
// — a settle racing the walk may have made it dead weight — has its own
// registrations taken and is skipped, without a re-test of its whole file.
// Any read, decode or verify failure abandons the unit: the error answers
// with nothing appended after it and nothing dropped, so a rotten
// header-only record is never silently left behind while the pass retires
// its source segment.
func (c *Copier) Carry(ctx context.Context, seg core.SegmentID, res Result) (CarryResult, error) {
	if err := ctx.Err(); err != nil {
		return CarryResult{}, err
	}
	// The pass's own copies, counted before the decision: every placement
	// piece of a split copy is its own entry in res.Copies, so each piece
	// is noted where it landed.
	files := make([]core.FileID, 0, len(res.Copies))
	for _, cp := range res.Copies {
		if err := c.ix.NotePlaced(cp.Tag, cp.File, cp.Loc.Segment, cp.Extent, index.Numbers{Version: cp.Version, Seq: cp.Seq}); err != nil {
			return CarryResult{}, fmt.Errorf("reclaim: carrying segment %d: noting the copy of file %v seq %d the unit itself appended: %w", seg, cp.File, cp.Seq, err)
		}
		// A file only the pass's copies touch holds no registered record of
		// this segment, so the retirement must relay its gone step by the
		// pass's own files list, or its drop ranges outlive the retiring
		// segment.
		files = append(files, cp.File)
	}
	// The re-test's files: beside the source's registered records, the
	// copies' files — the copies can cover a file the source's own
	// header-only records never named.
	for _, rec := range c.tracker.registeredIn(seg) {
		files = append(files, rec.File)
	}
	c.tracker.Retest(files...)
	// A release a re-test spent — this one or an earlier event's — is
	// recoverable while the record's bytes stay in this segment, and the
	// copies just noted are what overturns it: the copy the pass placed
	// under a settled removal outranks it from another segment, so the
	// re-learn registers the record again and the walk reaches it through
	// the registry it re-entered. A record the copies do not overturn
	// stays released: dead weight, dropping with the segment.
	c.tracker.relearnReleased(seg)
	// The walk enumerates what the re-test and the re-learn left registered:
	// each record released without recovery is the drop this segment gets,
	// carried nowhere.
	recs := c.tracker.registeredIn(seg)
	for _, rec := range recs {
		if rec.Loc == (segment.Location{}) {
			// A registered record with no place can be neither read nor
			// moved: the registry's word that a segment holds a record the
			// carry cannot reach, a bug in whoever registered it, not a
			// record to skip past.
			return CarryResult{}, fmt.Errorf("reclaim: carrying segment %d: the record of file %v seq %d is registered without its place, want the placement its append reported", seg, rec.File, rec.Seq)
		}
	}
	var out CarryResult
	for i := 0; i < len(recs); {
		j := i + 1
		for j < len(recs) && recs[j].File == recs[i].File {
			j++
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
		var err error
		if recs[i].File == (core.FileID{}) {
			err = c.carryForgetRecs(ctx, recs[i:j], &out)
		} else {
			unlock := c.dom.Lock(recs[i].File)
			err = c.carryFile(ctx, recs[i].File, recs[i:j], &out)
			unlock()
		}
		if err != nil {
			return out, err
		}
		i = j
	}
	// Every deferred loss the segment owes, beside the walk's records: each
	// becomes the loss record its deferral promised, written the way the
	// walk's copies are. An admission or append error abandons the unit like
	// the walk's own aborts, the records already placed answering for
	// themselves.
	//
	// The read is a snapshot: a deferral raised in the gap after it stays
	// uncounted here, so the retirement path must re-check Held after it,
	// which counts what the gap raised.
	if c.deferred != nil {
		for _, entry := range c.deferred(seg) {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			if err := c.carryDeferredLoss(ctx, seg, entry, &out); err != nil {
				return out, err
			}
		}
	}
	return out, nil
}

// carryDeferredLoss writes the record of one deferred loss the walk's
// segment holds, under the entry's file append domain on the file's stream:
// the admission every appending call asks runs first, the repack copy — the
// one class the headroom cannot refuse — and its draw pairs with drawn once
// the record appended; a fresh sequence number follows, since a deferred
// loss record never had one; then the record itself, built from the entry,
// under a repack roll. The finished placement is noted through the index
// and registered live like every record the walk places, and the result
// answers it for the caller that waits out the location's durability to end
// the deferral. This ends nothing: EndDeferral, and the SetDeferred that
// lowers the source with it, are the durable-waiting caller's.
func (c *Copier) carryDeferredLoss(ctx context.Context, seg core.SegmentID, entry DeferredLoss, out *CarryResult) error {
	// A settlement may have replaced the entry's offloaded bit since the
	// walk snapshot it: build the record from the current entry.
	if c.deferredOne != nil {
		if cur, ok := c.deferredOne(seg, entry.Seq, entry.Extent); ok &&
			cur.File == entry.File && cur.Version == entry.Version {
			entry = cur
		}
	} else {
		for _, cur := range c.deferred(seg) {
			if cur.File == entry.File && cur.Version == entry.Version && cur.Seq == entry.Seq && cur.Extent == entry.Extent {
				entry = cur
				break
			}
		}
	}
	if c.admit == nil {
		return fmt.Errorf("reclaim: carrying segment %d: a deferred loss of file %v seq %d arrived with no admission wired", seg, entry.File, entry.Seq)
	}
	unlock := c.dom.Lock(entry.File)
	defer unlock()
	if c.forgetting != nil && c.forgetting(entry.Share) {
		// The walk skips a forgotten tag's file whole, and the deferral's
		// record answers the same skip: a record written now would carry a
		// fresh sequence number above the forget record's, outside its
		// snapshot, and would replay a loss for content the forget drops.
		// Nothing is appended or registered for it — the tag's drop subsumes
		// its loss — and the deferral stays standing in the registry, for
		// the forget's own path to clear as it clears the tag.
		return nil
	}
	// No failure from here owes a Refund: a refusal moved no headroom
	// counter, and the RepackCopy admission this draw took drew nothing on
	// the headroom ledger, so a failed append refunds nothing.
	draw, err := c.admit(capacity.RepackCopy)
	if err != nil {
		return fmt.Errorf("reclaim: carrying segment %d: admitting the deferred loss of file %v seq %d on the repack reserve: %w", seg, entry.File, entry.Seq, err)
	}
	seq, err := c.counters.NextSeq()
	if err != nil {
		return fmt.Errorf("reclaim: carrying segment %d: numbering the deferred loss of file %v seq %d: %w", seg, entry.File, entry.Seq, err)
	}
	h := format.RecordHeader{
		Kind:    format.KindLoss,
		File:    entry.File,
		Extent:  entry.Extent,
		Seq:     seq,
		Version: entry.Version,
		Tag:     entry.Share,
	}
	body := format.RecordBody{Loss: format.Loss{
		Dropped:   entry.Seq,
		Synced:    entry.Synced,
		Offloaded: entry.Offloaded,
		Reason:    format.LossReasonOf(entry.Reason),
	}}
	// ponytail: in a copy a loss record takes its real bytes, 184 — a
	// 96-byte header, a 16-byte payload and a 72-byte footer entry — against
	// at least 168 for the header-only record it replaces, so a segment of
	// nothing but dropped header-only records needs a tenth more than one
	// segment's cap of repack reserve. Upgrade to sizing the reserve at
	// 11/10 of a cap when a deferred loss is seen in the field.
	roll := segment.Roll{Repack: true, Pin: c.tracker}
	pl, err := c.streams.For(entry.File).AppendRoll(h, body, roll)
	// The same refill race the copy's roll meets: one wait on the pool's
	// settle before the refusal is the unit's.
	if err != nil && c.waitSpare != nil && ctx.Err() == nil &&
		errors.Is(err, core.ErrNoSpace) && c.waitSpare(ctx) == nil {
		pl, err = c.streams.For(entry.File).AppendRoll(h, body, roll)
	}
	if err != nil {
		if pl.Loc != (segment.Location{}) {
			c.tracker.AbandonReappend(pl.Loc)
		}
		return fmt.Errorf("reclaim: carrying segment %d: placing the deferred loss record of seq %d: %w", seg, entry.Seq, err)
	}
	// Pinned until the note and registration name it; a failed note
	// leaves it dead weight.
	defer c.tracker.Unpin(pl.Loc.Segment)
	if c.drawn != nil {
		c.drawn(draw, pl.Loc.Segment)
	}
	// The record is on disk from here: it joins the result before the note
	// that can fail, so the caller counts it either way.
	out.Deferred = append(out.Deferred, DeferredCopy{Loss: entry, Loc: pl.Loc})
	if err := c.ix.NotePlaced(entry.Share, entry.File, pl.Loc.Segment, entry.Extent, index.Numbers{Version: entry.Version, Seq: seq}); err != nil {
		return fmt.Errorf("reclaim: carrying segment %d: noting the deferred loss record of seq %d: %w", seg, entry.Seq, err)
	}
	// Superseded carries the entry's reason: a deferred loss can be one a
	// superseding record outranked, and that copy answers the rule that
	// leaves no marker to settle. An unsynced copy registers without the
	// original's presence marks — the marks are keyed by the original's
	// Rec — so its drop test runs without the named-record holder set.
	//
	// decision: unsynced, the copy's drop test bounded by the MayOutrank
	// outranking guard alone, which keeps it while any segment holding the
	// named record still has its ranges noted. Overturned by a holder whose
	// ranges the index no longer knows — a retired-but-unrelayed segment
	// would be one.
	c.tracker.Register(Rec{
		Kind: format.KindLoss, File: entry.File, Seg: pl.Loc.Segment, Ext: entry.Extent,
		Pair: index.Numbers{Version: entry.Version, Seq: seq},
		Seq:  seq, Named: entry.Seq, Tag: entry.Share, Synced: entry.Synced,
		Superseded: entry.Reason == core.LossSuperseded,
		Loc:        pl.Loc,
	})
	return nil
}

// carryFile carries one file's records under the file's append domain, which
// the caller holds.
func (c *Copier) carryFile(ctx context.Context, file core.FileID, recs []Rec, out *CarryResult) error {
	tag, ok := c.ix.Owner(file)
	if !ok {
		// The forget path's drop clears the file's tag under this same
		// domain, so a Forget racing the pass reads here as the tag cleared:
		// the file is skipped, its records left to the drop. An error
		// would fail the unit over a race the forget owns.
		return nil
	}
	if c.forgetting != nil && c.forgetting(tag) {
		// The whole file is abandoned, exactly as the content half abandons
		// it: nothing of it is appended or registered, since the tag's drop
		// is the forget's own.
		return nil
	}
	for _, rec := range recs {
		if c.tracker.Drop(rec) {
			// A settle or a retirement racing the walk may have made the
			// record dead weight: the drop takes the registrations of it
			// still live, and nothing is carried for it. It takes this
			// record alone, not a re-test of the whole file: the file's
			// other records are taken by the racing event's own re-test and
			// by the one the source segment's retirement runs, and a
			// re-test per visited record walks all of the file's records
			// once for each, a pass quadratic in a heavy file's records.
			continue
		}
		cr, err := c.carryRecord(ctx, rec)
		if cr.Rec.Loc.Len > 0 {
			// A record that landed is counted even when its note failed.
			out.Carried = append(out.Carried, cr)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// carryForgetRecs carries the forget records of the walk, which name no
// file: no append domain exists to hold, so their copies are appended on the
// zero file's deterministic stream and registered with the snapshot the
// source carried — the forget's liveness rule moves with the record, since
// the original's own registration will go when the source segment retires.
// The tag a forget record names is the tag it ends, so the forgetting mark
// that answers true for it abandons its copy exactly as a file's whole skip
// does.
func (c *Copier) carryForgetRecs(ctx context.Context, recs []Rec, out *CarryResult) error {
	for _, rec := range recs {
		if c.forgetting != nil && c.forgetting(rec.Tag) {
			continue
		}
		if c.tracker.Drop(rec) {
			// The walk's race guard, as carryFile's: the drop takes this
			// record's registrations alone.
			continue
		}
		cr, err := c.carryRecord(ctx, rec)
		if cr.Rec.Loc.Len > 0 {
			// A record that landed is counted even when its note failed.
			out.Carried = append(out.Carried, cr)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// carryRecord places one fresh copy of rec, wherever the caller's walk
// stands: it reads the record whole at rec's place through the unread-set
// read with rec's header-only kind and metadata — so a failed read is held
// unread as the record it is — decodes and verifies it with the journal's
// codec, appends the same header and body under a repack roll, registers the
// copy at its placement, and notes the copy through the index so it is never
// on disk unnoted.
func (c *Copier) carryRecord(ctx context.Context, rec Rec) (CarriedRec, error) {
	identity := c.streams.For(rec.File).Identity()
	b, err := c.readSource(ctx, unread.Ref{
		SegmentRange: core.SegmentRange{Segment: rec.Loc.Segment, Off: rec.Loc.Off, Len: rec.Loc.Len},
		Kind:         unread.HeaderOnly,
		File:         rec.File,
		Tag:          rec.Tag,
		Record:       rec.Kind,
		Seq:          rec.Seq,
		Version:      rec.Pair.Version,
	})
	if err != nil {
		// An I/O failure abandons the unit as a content source's does: Try
		// marked the place unread, and nothing was appended or dropped.
		return CarriedRec{}, fmt.Errorf("reclaim: carrying the record of seq %d: %w", rec.Seq, err)
	}
	h, derr := format.DecodeRecordHeader(b[:format.RecordHeaderSize], identity, rec.Loc.Segment, rec.Loc.Off)
	if derr == nil {
		// The read returned the header and the body its decode sized whole,
		// so the slice below is exactly the record's body.
		var body format.RecordBody
		body, derr = format.VerifyRecordBody(b[format.RecordHeaderSize:], identity, h)
		if derr == nil {
			return c.placeCarried(ctx, rec, h, body)
		}
	}
	// decision: a header-only record that does not decode or verify never
	// reaches the corruption handler — it backs no held piece, so a corrupt
	// report would count damage it cannot and would strand the marker such
	// an answer would leave. The unit is abandoned instead: an error
	// answers, nothing further is appended and nothing dropped, so a rotten
	// removal record is never left silently behind while its source segment
	// is retired over it. Overturned by a ruled loss record for a rotten
	// removal, which this path would then write in place of the error.
	return CarriedRec{}, fmt.Errorf("reclaim: carrying segment %d: the record of file %v seq %d does not decode or verify: %w", rec.Loc.Segment, rec.File, rec.Seq, derr)
}

// placeCarried appends the verified record under a repack roll and finishes
// the placement: the copy registers live at the place it landed — a forget
// record with the snapshot its source carried, cloned so the registered
// copy owns its own — and the copy's own segment is noted through the
// index over the extent the record covers. A forget record names no file,
// so there is no index entry to note: its placement is the tracker's alone.
func (c *Copier) placeCarried(ctx context.Context, rec Rec, h format.RecordHeader, body format.RecordBody) (CarriedRec, error) {
	// The same header as the source's, kind, file, extent, sequence number,
	// version, tag and suspended-times mask unchanged; the stream fills the
	// segment, the offset and the synced-through of the place it lands.
	nh := format.RecordHeader{
		Kind:    h.Kind,
		File:    h.File,
		Extent:  h.Extent,
		Seq:     h.Seq,
		Version: h.Version,
		Tag:     h.Tag,
		Suspend: h.Suspend,
	}
	roll := segment.Roll{Repack: true, Pin: c.tracker}
	pl, err := c.streams.For(rec.File).AppendRoll(nh, body, roll)
	// The same wait-retry the copy's roll takes: the pool's refill racing
	// the unit's next roll, parked on the settle once.
	if err != nil && c.waitSpare != nil && ctx.Err() == nil &&
		errors.Is(err, core.ErrNoSpace) && c.waitSpare(ctx) == nil {
		pl, err = c.streams.For(rec.File).AppendRoll(nh, body, roll)
	}
	if err != nil {
		if pl.Loc != (segment.Location{}) {
			c.tracker.AbandonReappend(pl.Loc)
		}
		return CarriedRec{}, fmt.Errorf("reclaim: placing the carried record of seq %d: %w", rec.Seq, err)
	}
	// Pinned until its registration and note below name the copy.
	defer c.tracker.Unpin(pl.Loc.Segment)
	cp := rec
	cp.Seg = pl.Loc.Segment
	cp.Loc = pl.Loc
	// decision: the copy doubles its identity class at its registration,
	// before its bytes are durable, so the source stops holding from here.
	// What protects the window is the source itself: the pass holds its
	// claim until its unit's copies are durable, and a worker's own
	// hand-over of it would park on the same unit's recorded locations and
	// frozen pending tail — so a crash before the copy is durable finds
	// the source's bytes on disk to rebuild from. Overturned by a path
	// that releases the claim or unlinks the source before the copies it
	// placed are durable; moving the doubling to the copy's durability is
	// the upgrade.
	if rec.Kind == format.KindForget {
		c.tracker.CarryForget(rec, cp)
	} else {
		c.tracker.Register(cp)
	}
	// The record is on disk from here, so it answers with its place even when
	// the note below fails: the caller counts it before it gives the unit up.
	placed := CarriedRec{
		Rec:  cp,
		From: index.RecordAt{Segment: rec.Loc.Segment, Offset: uint32(rec.Loc.Off)},
		To:   index.RecordAt{Segment: pl.Loc.Segment, Offset: uint32(pl.Loc.Off)},
	}
	if rec.File != (core.FileID{}) {
		note := c.ix.NotePlaced
		if rec.Kind == format.KindLoss {
			note = c.ix.NoteOwned
		}
		if err := note(rec.Tag, rec.File, pl.Loc.Segment, Covered(rec), rec.Pair); err != nil {
			return placed, fmt.Errorf("reclaim: noting the carried record of seq %d: %w", rec.Seq, err)
		}
	}
	return placed, nil
}

// relearnReleased re-asks, for the pass about to carry seg, every
// registration a re-test's release spent in seg, with the pass's copies now
// noted through the index: a record that still answers droppable stays
// released — its release was sound, and nothing the pass did overturns it,
// so it drops with the segment as the dead weight it is — while one the
// copies now keep is registered again, once per registration the release
// spent, through the same register path the original took so the counts
// move, and the walk below reaches it through the registry it re-entered.
// The ask runs under rm against the copies' notes, and the registrations
// run after it, outside the lock, so no registering path is re-entered
// under rm.
func (t *Tracker) relearnReleased(seg core.SegmentID) {
	t.rm.Lock()
	rel := t.released[seg]
	if len(rel) == 0 {
		t.rm.Unlock()
		return
	}
	var again []Rec
	for rec, n := range rel {
		if t.droppableLocked(rec) {
			continue
		}
		delete(rel, rec)
		for range n {
			again = append(again, rec)
		}
	}
	if len(rel) == 0 {
		delete(t.released, seg)
	}
	t.rm.Unlock()
	// A record re-released after this point re-enters the released set by
	// count, so the second pass re-learns it exactly the same way.
	for _, rec := range again {
		t.Register(rec)
	}
}

// registeredIn returns the distinct records registered live in seg, sorted
// by (file, sequence) so a unit's walk is deterministic whatever the
// registry's map order is: one Rec per distinct record, whatever live
// registrations count it — the copy a carry places registers one more, and
// the next walk finds the record once either way. The walk stays scoped to
// the segment's own files table — a registration entering its sole segment
// and a class's re-hold entering its placements' files name the record's
// file there before its weight can hold the segment — so the scan grows with the
// segment's files, never with the whole ledger. A segment no state exists
// for answers nothing.
//
// ponytail: the walk costs the records of the segment's named files, not
// the segment's own — segState.files never shrinks and a file's registry
// entry keeps its records of every segment — so one shared file makes the
// walk long. Replace with a per-segment records index when a carry of a
// many-file segment shows in a profile.
func (t *Tracker) registeredIn(seg core.SegmentID) []Rec {
	t.rm.Lock()
	st := t.stateOf(seg)
	if st == nil {
		t.rm.Unlock()
		return nil
	}
	st.mu.Lock()
	files := make([]core.FileID, 0, len(st.files))
	for f := range st.files {
		files = append(files, f)
	}
	st.mu.Unlock()
	var out []Rec
	for _, f := range files {
		for rec := range t.recs[f] {
			if rec.Seg == seg {
				out = append(out, rec)
			}
		}
	}
	t.rm.Unlock()
	slices.SortFunc(out, func(a, b Rec) int {
		aI, bI := a.File.Bytes(), b.File.Bytes()
		if n := bytes.Compare(aI[:], bI[:]); n != 0 {
			return n
		}
		return cmp.Compare(a.Seq, b.Seq)
	})
	return out
}

// UnregisterAt releases every registration of the record whose bytes sit at
// offset off of segment seg, and forgets its released entries too, so a
// carry cannot relearn it: a record an acknowledgement turned into a loss,
// whose bytes no read returns, so no carry may copy it and nothing it held
// keeps its segment standing. A record nothing registered releases nothing.
func (t *Tracker) UnregisterAt(seg core.SegmentID, off int64) {
	for _, rec := range t.registeredIn(seg) {
		if rec.Loc.Segment == seg && rec.Loc.Off == off {
			t.Unregister(rec)
		}
	}
	t.rm.Lock()
	for rec := range t.released[seg] {
		if rec.Loc.Segment == seg && rec.Loc.Off == off {
			delete(t.released[seg], rec)
		}
	}
	if len(t.released[seg]) == 0 {
		delete(t.released, seg)
	}
	t.rm.Unlock()
}

// forgetSnapshotOf returns a clone of the forget record rec's snapshot: the
// segments still holding records of its tag below it, the rule its copy's
// registration re-enters. A clone, so the registered copy owns its own
// snapshot; nil when the record carries none.
func (t *Tracker) forgetSnapshotOf(rec Rec) []core.SegmentID {
	t.rm.Lock()
	defer t.rm.Unlock()
	snap := t.forgets[rec]
	if len(snap) == 0 {
		return nil
	}
	out := make([]core.SegmentID, 0, len(snap))
	for s := range snap {
		out = append(out, s)
	}
	return out
}

// CarryForget registers cp, the carried copy of src, with the source's
// snapshot and pending state. It runs under one hold of rm, so a concurrent
// CompleteForget either extends the source before the clone, and the copy
// starts from the completed snapshot, or extends both placements after the
// copy is registered. A source with no snapshot is skipped: it is already
// droppable or gone, and a copy would register no liveness of its own.
func (t *Tracker) CarryForget(src, cp Rec) {
	t.rm.Lock()
	crossed, rel, retest, ok := t.carryForgetLocked(src, cp)
	var next segment.Location
	var reappend bool
	if ok {
		next, reappend = t.takePendingReappendLocked(cp.Loc)
	}
	t.rm.Unlock()
	if !ok {
		return
	}
	t.fireCrossed(crossed)
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	if retest {
		t.retest(cp.File)
	}
	if reappend {
		t.RegisterReappend(cp.Loc, next)
		// The pending re-append's pin on the new home releases now the
		// registration has moved there, as Register does for the same pin.
		t.Unpin(next.Segment)
	}
}

// carryForgetLocked is CarryForget under rm. ok is false when src carries no
// snapshot, so there is nothing to clone.
func (t *Tracker) carryForgetLocked(src, cp Rec) (crossed []core.SegmentID, rel []spentRec, retest, ok bool) {
	srcSnap, ok := t.forgets[src]
	if !ok {
		return nil, nil, false, false
	}
	pending := t.forgetPending[src]
	segs := make([]core.SegmentID, 0, len(srcSnap))
	for s := range srcSnap {
		segs = append(segs, s)
	}
	crossed, rel, retest = t.registerForgetLocked(cp, segs, pending, false)
	return crossed, rel, retest, true
}

// moveForgetReappendLocked moves a failed window's forget placement to its
// re-appended copy. The failed source is not a fallback for the copy, so its
// registration goes before the copy's lands; leaving both would let the
// identity class's two-segment rule make the durable copy weightless while
// the failed source survives. A confirmed source is the exception: it is
// already durable, so it stays beside the unconfirmed copy and the ordinary
// carry rule keeps the pair safe. The caller holds rm.
func (t *Tracker) moveForgetReappendLocked(src, cp Rec) (crossed []core.SegmentID, rel []spentRec, retest, ok bool) {
	srcSnap, ok := t.forgets[src]
	if !ok {
		// A forget registered through the plain Register path carries no
		// snapshot. Move its registration like any other record's rather
		// than leave it behind; the forget-specific paths always have a
		// snapshot and take the branch below.
		delta, taken := t.take(src)
		if !taken {
			return nil, nil, false, false
		}
		t.forgetTaken(src)
		return t.addLocked(cp), []spentRec{{rec: src, delta: delta}}, false, true
	}
	if t.forgetConfirmed[src] {
		return t.carryForgetLocked(src, cp)
	}
	pending := t.forgetPending[src]
	segs := make([]core.SegmentID, 0, len(srcSnap))
	for s := range srcSnap {
		segs = append(segs, s)
	}
	delta, taken := t.take(src)
	if !taken {
		return nil, nil, false, false
	}
	t.forgetTaken(src)
	rel = append(rel, spentRec{rec: src, delta: delta})
	crossed, movedRel, retest := t.registerForgetLocked(cp, segs, pending, false)
	rel = append(rel, movedRel...)
	return crossed, rel, retest, true
}
