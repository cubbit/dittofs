package datapath

import (
	"context"
	"errors"
	"io"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// The runtime half of an unread gate. A header-only record the open held
// unread gates its file — its share tag, for a forget, which names every
// file of it — and the file takes writes but serves no read until the
// record's EFFECT applies. Every gated read, Sync and Since retries the
// record (retryGatedUnread): the kinds the running journal itself applies
// (the removals, the clone target) are re-applied on verifying bytes and
// the gate clears; every other kind's read ENDS the record's SUSPECT
// state alone (the segment stops counting as unread) while its GATE
// stands until the next open's kinds pass consumes the effect — RFC 28
// section 3.3's "until the record reads... by whatever access" ends what
// the device failed to return, and the effect ends where its rule lives.

// retryGatedUnread retries each unread record gating file id of share tag —
// its own, and the forget-shaped ones of the tag — re-applying the ones that
// read and verify. It answers nil where a record stays unread: the gate
// answers that, never an error. An index refusal on a re-apply is returned,
// for the caller to fail its own call with. Content records gate their file
// through contentUnread, which retries them.
func (c *Core) retryGatedUnread(ctx context.Context, id core.FileID, tag core.ShareTag) error {
	// Nothing gates until the set holds a header-only ref of the file or its
	// tag, so the fast path runs before any list work: a journal with no
	// unread records costs one FilesUnread and one TagsUnread.
	if !c.unread.FilesUnread(id) && !c.unread.TagsUnread(tag) {
		return nil
	}
	for _, ref := range c.gatesFor(id, tag) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ref.File == (core.FileID{}) {
			// A tag's gate — a forget's or an unhold's: every access retries
			// the record too — "until the record reads, by whatever access"
			// applies to these like any kind — but the file's caller owns no
			// distinct target: the retry reads the record by its own
			// placement and ends the unread state when its bytes verify.
			c.retryFilelessUnread(ref)
			continue
		}
		if err := c.retryHeaderOnly(ref); err != nil {
			return err
		}
	}
	return nil
}

// retryHeaderOnly re-applies one header-only record of a file under the
// file's append domain and clears its ref when the re-apply clears the gate.
// The domain serialises re-applies of the file's records against each other
// and against writes: two readers of a gated file apply a given record once,
// whichever reached it first — the re-apply's own Gated check answers the
// second. An index refusal is returned.
//
// ponytail: the domain is held across the device read, so a re-read on a slow
// device stalls the file's writes for as long, now every 60 s from the re-read
// worker with no client asking too. Read the record outside the domain and
// take it only for the apply once a profile shows writes waiting on it.
func (c *Core) retryHeaderOnly(ref unread.Ref) error {
	unlock := c.domains.Lock(ref.File)
	defer unlock()
	cleared, err := c.reapplyUnread(ref)
	if err != nil {
		return err
	}
	if cleared {
		c.unread.Clear(ref)
	}
	return nil
}

// retryFilelessUnread reads one ref no file owns — a forget or an unhold,
// which gate their tag, a reconcile or reconciled record, which gate nothing,
// or a record a repack carried — by its own header at its own place, and,
// when its bytes verify, ends its unread state: the segment stops being
// suspect. A header-only kind's gate stands — the running journal applies none
// of these on a read, so the next open's kinds pass consumes the record — the
// RFC's own split between the unread state (ends at the read) and a kind's
// effect (ends at the phase that owns it), and the set's Holds keeps the
// segment until then. A carried content ref gates nothing, so its read clears
// it, as the repack's own read would. A read that fails, or bytes that are not
// the record's or do not verify, change nothing.
func (c *Core) retryFilelessUnread(ref unread.Ref) {
	if !c.unread.Gated(ref) {
		return // another access cleared the ref whole
	}
	r, err := c.streams.Stream(0).AcquireRead(ref.Segment)
	if err != nil {
		return
	}
	defer r.Release()
	read := func(b []byte) bool {
		var n int
		var rerr error
		if ref.Direct {
			n, rerr = r.ReadAtDirect(b, ref.Off)
		} else {
			n, rerr = r.ReadAt(b, ref.Off)
		}
		return (rerr == nil || errors.Is(rerr, io.EOF)) && n == len(b)
	}
	hb := make([]byte, format.RecordHeaderSize)
	if !read(hb) {
		return // still unread
	}
	h, derr := format.DecodeRecordHeader(hb, c.identity, ref.Segment, ref.Off)
	if derr != nil || h.File != (core.FileID{}) || (ref.Record != 0 && h.Kind != ref.Record) ||
		(ref.Len > format.RecordHeaderSize && h.Size() != ref.Len) || h.Size() > c.set.Cap()-ref.Off {
		return // bytes that are not the record's own
	}
	b := make([]byte, h.Size())
	if !read(b) {
		return
	}
	if _, verr := format.VerifyRecordBody(b[format.RecordHeaderSize:], c.identity, h); verr != nil {
		return
	}
	if ref.Kind == unread.Content {
		c.unread.Clear(ref)
		return
	}
	c.unread.Verify(ref)
}

// gatesFor returns the header-only refs gating file id — its own, and the
// forget-shaped ones of its tag. The set is the one home the open's seed and
// a runtime mark share, so it answers; no second list is kept.
func (c *Core) gatesFor(id core.FileID, tag core.ShareTag) []unread.Ref {
	return c.unread.FileRefs(id, tag)
}

// reapplyUnread reads one gated record whole — header and body, both
// checksums checked against the identity the core's records verify under,
// through the direct path when the ref records the unproven tail's origin
// (its first read was the buffered one, so only the device's own bytes may
// answer) — and, when it verifies, applies its effect to the index exactly
// as the open's rebuild would have fed it. A tail hold (Direct) is the
// exception: its record has no synced copy, so its bytes apply nothing and
// clear nothing here, and the next open's tail proof re-appends it. It answers whether the gate
// cleared; the caller holds the record file's append domain, and both the
// reads and the index call run under it, as the file's appends do.
//
// A read that fails — the device not answering again — clears nothing and
// errors nothing: the record stays unread, the gate with it. Bytes that read
// and do not verify keep the gate too: that is damage the journal does not
// serve past, and the next open's scan judges it there.
//
// decision: a kind whose runtime application exists re-applies here — the
// three removals and the clone target all run through the append paths'
// ApplyRemoval, the one rule the running journal already has — and their
// verifying reads clear both the ref and the gate. Every OTHER kind's
// verifying read ends only the SUSPECT state: its GATE stands, because its
// effect (a loss, a release, an offloaded or unmark record, and the
// snapshot holds, unholds and stamps) has no rule that re-applies a record
// read back at run time — their calls apply the records they append, and
// only the open's kinds pass replays one found on disk — and a gate dropped
// on a read alone would
// serve the write a held LOSS record claims dropped (RFC 28's rows
// 1971/1972). The gate lifts at the next open's kinds pass, or when the
// subtask that builds an unapplied kind's runtime rule lands. The ref
// stays in the set for as long as it gates, Verified: the suspect gauge
// drops, the file and retirement answers do not.
func (c *Core) reapplyUnread(ref unread.Ref) (cleared bool, err error) {
	if !c.unread.Gated(ref) {
		return true, nil // another access cleared the record's ref whole
	}
	if ref.Verified && ref.OpenFed {
		// decision: a verified ref of a record the open fed is one the open
		// has settled either way — applied by the rebuild when the device
		// re-read verified, or excluded as torn and never written — so
		// clearing it without a second read and apply matches the rebuilt
		// state in both cases. A repeated apply is not relied on to be
		// harmless: a marker settled in between would be inserted again.
		// Overturned by a path that marks an OpenFed ref Verified without
		// the open having settled it. A verified ref the open did not feed
		// (a clone target) still applies below.
		return true, nil
	}
	r, err := c.streams.For(ref.File).AcquireRead(ref.Segment)
	if err != nil {
		return false, nil // the segment is gone or refusing: still unread
	}
	defer r.Release()
	if ref.Len < format.RecordHeaderSize {
		return false, nil // a shape the seed never spells: judge nothing
	}
	b := make([]byte, ref.Len)
	read := func(b []byte) (int, error) {
		if ref.Direct {
			// The tail rule's origin: only the device's own bytes may
			// answer for a record whose first read was the buffered
			// one, for the cache can hold whole what the device dropped.
			return r.ReadAtDirect(b, ref.Off)
		}
		return r.ReadAt(b, ref.Off)
	}
	n, rerr := read(b)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return false, nil // still unread: the device did not answer
	}
	if int64(n) < ref.Len {
		return false, nil // short of the record's whole bytes
	}
	h, derr := format.DecodeRecordHeader(b[:format.RecordHeaderSize], c.identity, ref.Segment, ref.Off)
	if derr != nil {
		return false, nil // bytes that read and do not verify
	}
	if h.File != ref.File || h.Tag != ref.Tag || h.Offset != ref.Off || h.Size() != ref.Len {
		return false, nil // another record's bytes, or a changed shape
	}
	vb, verr := format.VerifyRecordBody(b[format.RecordHeaderSize:], c.identity, h)
	if verr != nil {
		return false, nil
	}
	ap, ok := kindApplyOf(h, vb)
	if !ok {
		// The kinds with no runtime application VERIFY rather than clear:
		// the record's bytes have read, so its segment stops being suspect
		// (the rule: suspect until the record reads, by whatever access), but
		// its GATE stands — its effect applies nowhere at run time, so a
		// failed Clear here would let the read serve the write a held LOSS
		// record claims dropped (RFC 28's rows 1971/1972). The gate lifts
		// when the next open's kinds pass consumes the record. Overturned by
		// the runtime record-application path a later subtask builds.
		c.unread.Verify(ref)
		return false, nil // the read answered; the gate stays for the kind
	}

	if ref.Direct {
		// decision: a tail hold's record is never applied at run time, even
		// from device bytes that verify: nothing proves it on the device (a
		// failed tail sync cannot), and applying it would serve a removal no
		// sync proved. The gate stands, and the ref is not marked Verified — the
		// open's own settle is what marks a Direct OpenFed ref Verified —
		// until the next open's tail proof re-appends the record and applies
		// it from the synced copy (RFC 28 section 3.3). Overturned by a
		// run-time re-append that applies once the copy's sync returns.
		return false, nil
	}

	loc := segment.Location{Segment: ref.Segment, Off: ref.Off, Len: ref.Len}
	rec := reclaim.Rec{
		Kind: h.Kind,
		File: h.File,
		Seg:  ref.Segment,
		Ext:  ap.Extent,
		Pair: index.Numbers{Version: h.Version, Seq: h.Seq},
		Seq:  h.Seq,
		Tag:  h.Tag,
		Loc:  loc,
	}
	// The liveness registration precedes the marker, as the append path's own
	// ordering does: a marker cutting the last content of the record's
	// segment must not let the worker retire it before this record's
	// registration holds it. A record the open itself fed — OpenFed — or one
	// whose registration the tracker already holds — the record a repack read
	// — must not register another unit: the tracker counts every
	// registration, so a double would leave a stale one behind the first
	// release and the segment would never retire.
	if !ref.OpenFed && !c.liveness.HasRegistration(rec) {
		c.liveness.Register(rec)
	}
	hd, moved, aerr := c.index.ApplyRemoval(h.Tag, h.File, ap.Change, ap.Marker, h.Version, h.Seq,
		index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)}, ap.Clone, ap.Suspend)
	if aerr != nil {
		// The registration stands: the record is on disk and the next
		// rebuild learns its effect from it, whatever this run cannot apply.
		return false, aerr
	}
	for _, seg := range moved {
		if !c.liveness.Held(seg) {
			c.retiring.Emptied(seg, loc)
		}
	}
	c.Account(hd)
	return true, nil
}

// removalApply is what one gated removal's re-apply needs: the change the
// index applies, the two extents the record carries — the header's own,
// which the liveness registration notes, and the marker's, which the removal
// stops holding — and a clone target's spec, which its marker carries.
type removalApply struct {
	Change  core.ChangeKind
	Extent  core.Extent     // the header extent the record carries
	Marker  core.Extent     // the extent the removal stops holding
	Suspend core.TimeMask   // the times the removal leaves alone
	Clone   *core.CloneSpec // the clone target's spec, its marker carried facts
}

// kindApplyOf carries one gated record's verified header and body onto the
// apply's facts. The removals and the clone target answer true — the kinds
// whose effect the running journal itself applies anywhere else (the append
// paths' ApplyRemoval, the clone target among them: its marker carries the
// spec, so a restart resumes the clone the record names). A truncate writes
// its size with length 0 and its marker runs from the size to the end of the
// file, a deallocate writes and carries its extent, a delete writes no
// extent and its marker covers the whole file, and a clone target's body is
// the spec its marker carries. Every other kind answers false: its effect
// has no rule that re-applies a record read back at run time (a loss, a
// release, an offloaded or unmark mark, and the snapshot holds, unholds and
// stamps, whose calls apply only the records they append), so the caller
// verifies the ref and keeps the gate for the next open's own pass.
func kindApplyOf(h format.RecordHeader, vb format.RecordBody) (removalApply, bool) {
	switch h.Kind {
	case format.KindTruncate:
		if h.Extent.Len != 0 {
			return removalApply{}, false
		}
		return removalApply{Change: core.ChangeTruncate, Extent: h.Extent, Marker: toEnd(h.Extent.Off), Suspend: h.Suspend}, true
	case format.KindDeallocate:
		return removalApply{Change: core.ChangeDeallocate, Extent: h.Extent, Marker: h.Extent, Suspend: h.Suspend}, true
	case format.KindDelete:
		if h.Extent != (core.Extent{}) {
			return removalApply{}, false
		}
		return removalApply{Change: core.ChangeDelete, Extent: h.Extent, Marker: toEnd(0), Suspend: h.Suspend}, true
	case format.KindCloneTarget:
		// The record's body IS the spec — a clone target's fixed body the
		// verifying read decoded — so presence is a shape question on the
		// decoded fields, not a nil one.
		if h.Extent.Len == 0 {
			return removalApply{}, false
		}
		if vb.Clone == (format.CloneSource{}) {
			return removalApply{}, false
		}
		spec := core.CloneSpec{
			SrcShare: vb.Clone.Share, Src: vb.Clone.File,
			SrcOff: vb.Clone.Off, DstOff: h.Extent.Off,
			Len:  h.Extent.Len,
			AsOf: vb.Clone.AsOf,
		}
		return removalApply{Change: core.ChangeCloneTarget, Extent: h.Extent,
			Marker: h.Extent, Suspend: h.Suspend, Clone: &spec}, true
	}
	return removalApply{}, false
}

// contentUnread tries each live unread content record of file id once more —
// a buffered read whose bytes verify clears the record, one whose bytes do
// not keeps it unread without gating so the access that reads the record
// judges it, a tail hold's stays refused — and reports whether any still
// gates the file.
// A ref is live when the index names a held or retained piece at it (RFC 28
// section 3.3's own definition: a record that backs neither is dead, never
// serves and gates nothing until reclaim prunes it), and an offloaded one
// does not gate: its extent reads as missing. A cancelled ctx is returned as
// itself. The caller holds no append domain, as a read holds none.
//
// applied is the file's applied version when the caller has one — Since's
// from — and then only a record above it gates, as RFC 28 says. A caller
// without one passes nil.
//
// decision: ReadAt and Sync pass no applied version, so a live record that is
// not wholly offloaded gates the file even when it is applied but not yet
// offloaded (the window between the apply and the offload, or a partly
// offloaded record), where RFC 28 lets the file's other extents serve. The
// journal cannot tell them apart: it keeps no applied version of its own and
// neither call is handed one. The gate fails closed. Overturned by an applied
// version handed to those calls, through Settle or an argument, which would
// narrow them to Since's exact rule.
func (c *Core) contentUnread(ctx context.Context, id core.FileID, applied *core.Version) (bool, error) {
	refs := c.unread.ContentRefs(id)
	if len(refs) == 0 {
		return false, nil // the common case: nothing unread, nothing asked of the index
	}
	st := c.streams.For(id)
	gated := false
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		at := index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)}
		held, live, verdict := c.retryContent(ctx, st, id, at)
		if !live {
			continue // dead: nothing serves from it
		}
		if verdict != 0 && verdict != recordVerifies {
			// Bytes came back and do not verify: the range stays unread, but
			// it does not gate, so an access that reads the record judges it.
			c.unread.Mark(ref)
			continue
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !c.unread.Gated(ref) {
			continue
		}
		if len(held) > 0 && !slices.ContainsFunc(held, func(p index.Piece) bool { return !p.Offloaded }) {
			continue // offloaded whole: its extent reads as missing
		}
		if applied != nil && !c.aboveApplied(id, at, held, *applied) {
			continue // applied: the file's other extents serve
		}
		gated = true
	}
	return gated, nil
}

// retryContent reads the content record at at of file id once more, through
// the pieces the index places at it — held, or retained when its extent was
// overwritten before any access tried it — so a read that returns bytes
// clears it and one that fails keeps it unread. live is false for a record
// the index no longer names: it is dead, nothing serves from it and nothing
// reads it. held is the record's held pieces. verdict is the read's verdict
// over the bytes it returned, and 0 when no read returned bytes.
func (c *Core) retryContent(ctx context.Context, st *segment.Stream, id core.FileID, at index.RecordAt) (held []index.Piece, live bool, verdict recordVerdict) {
	if !c.index.Names(id, at) {
		return nil, false, 0
	}
	held = c.index.HeldAt(id, at)
	var pieces []index.Placed
	for _, p := range held {
		placed, _ := c.index.Span(id, p.Extent)
		for _, pc := range placed {
			if pc.Record == at {
				pieces = append(pieces, pc)
			}
		}
	}
	if len(pieces) == 0 {
		for _, r := range c.index.Retained(id) {
			if r.Record == at {
				pieces = append(pieces, index.Placed{Extent: r.Extent, Record: r.Record, Skip: r.Skip,
					Version: r.Version, Seq: r.Seq, Tag: r.Tag})
			}
		}
	}
	if len(pieces) > 0 {
		bp := recordBufs.Get().(*[]byte)
		var err error
		_, _, _, verdict, err = c.readRecordHeld(ctx, st, id, at, pieces, bp, false, nil)
		recordBufs.Put(bp)
		if err != nil {
			verdict = 0
		}
	}
	return held, true, verdict
}

// aboveApplied reports whether the record at at carries a version above
// applied: any held piece of it, or any retained one when it backs no held
// piece. A record whose version no piece names counts as above.
func (c *Core) aboveApplied(id core.FileID, at index.RecordAt, held []index.Piece, applied core.Version) bool {
	for _, p := range held {
		if p.Version.Compare(applied) > 0 {
			return true
		}
	}
	if len(held) > 0 {
		return false
	}
	found := false
	for _, r := range c.index.Retained(id) {
		if r.Record != at {
			continue
		}
		found = true
		if r.Version.Compare(applied) > 0 {
			return true
		}
	}
	return !found
}
