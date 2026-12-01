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
// unread gates its file — its share tag, for a forget, which names every file
// of it — and the file takes writes but serves no read until the record
// reads. Every gated read, Sync and Since retries the record
// (retryGatedUnread), and a record whose bytes read and verify is re-applied
// right there for the kinds the running journal itself applies: the three
// removals, whose whole effect is the marker their bytes carry. The kinds no
// runtime path applies keep their gate, per the decision at reapplyUnread.

// retryGatedUnread retries each unread record gating file id of share tag —
// its own, and the forget-shaped ones of the tag — re-applying the ones that
// read and verify. It answers nil where a record stays unread: the gate
// answers that, never an error. An index refusal on a re-apply is returned,
// for the caller to fail its own call with.
//
// A forget-shaped ref names no file to serialise on and applies through no
// runtime rule, so it is never retried here: its gate lifts at the next open,
// whose scan reads the record and its kinds' rules consume it.
func (c *Core) retryGatedUnread(ctx context.Context, id core.FileID, tag core.ShareTag) error {
	// Nothing seeds the gates until an open hands the core unread refs, and
	// the unread set alone answers a live gate without them, so the query
	// runs before any list work: a journal with no unread records costs one
	// FilesUnread and one TagsUnread.
	if !c.unread.FilesUnread(id) && !c.unread.TagsUnread(tag) {
		return nil
	}
	for _, ref := range c.gatesFor(id, tag) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ref.File == (core.FileID{}) {
			continue // a forget's gate: no file to re-apply on, and no rule to
		}
		// The file's append domain serialises re-applies of its records
		// against each other and against writes: two readers of a gated file
		// apply a given record once, whichever reached it first — the
		// re-apply's own Unread check answers the second.
		unlock := c.domains.Lock(ref.File)
		cleared, err := c.reapplyUnread(ref)
		if err != nil {
			unlock()
			return err
		}
		if cleared {
			c.unread.Clear(ref)
			c.dropGate(ref)
		}
		unlock()
	}
	return nil
}

// gatesFor returns the seeded header-only refs gating file id — its own, and
// the forget-shaped ones of its tag — under gateMu, so the re-applies below
// read a stable list while other files' retries run beside them.
func (c *Core) gatesFor(id core.FileID, tag core.ShareTag) []unread.Ref {
	c.gateMu.Lock()
	defer c.gateMu.Unlock()
	var out []unread.Ref
	for _, ref := range c.unreadGates {
		if ref.File == id || (ref.File == (core.FileID{}) && ref.Tag != 0 && ref.Tag == tag) {
			out = append(out, ref)
		}
	}
	return out
}

// dropGate takes a re-applied ref out of the gate list, under gateMu alone:
// the caller holds the file's append domain, never this leaf, so the drop
// never blocks another file's retry.
func (c *Core) dropGate(ref unread.Ref) {
	c.gateMu.Lock()
	defer c.gateMu.Unlock()
	c.unreadGates = slices.DeleteFunc(c.unreadGates, func(o unread.Ref) bool {
		return o.Segment == ref.Segment && o.Off == ref.Off && o.File == ref.File && o.Tag == ref.Tag
	})
}

// seedGates keeps the header-only refs of the open's seed — the gate list the
// re-applies read. Content refs are not kept: a read retries those on its
// own record (readRecordHeld) and re-applies nothing.
func (c *Core) seedGates(refs []unread.Ref) {
	for _, ref := range refs {
		if ref.Kind == unread.HeaderOnly {
			c.unreadGates = append(c.unreadGates, ref)
		}
	}
}

// reapplyUnread reads one gated record whole — header and body, both
// checksums checked against the identity the cores records verify under —
// and, when it verifies, applies its effect to the index exactly as the
// open's rebuild would have fed it: a truncate, deallocate or delete leaves
// its marker, its bytes standing now for what they say. It answers whether
// the gate cleared; the caller holds the record file's append domain, and
// both the reads and the index call run under it, as the file's appends do.
//
// A read that fails — the device not answering again — clears nothing and
// errors nothing: the record stays unread, the gate with it. Bytes that read
// and do not verify keep the gate too: that is damage the journal does not
// serve past, and the next open's scan judges it there.
//
// decision: only the three removals re-apply at run time, for they are the
// kinds whose effect the running journal itself applies anywhere else — the
// append paths' ApplyRemoval — so a record applied here is applied by the
// one rule that already exists. Every other held kind keeps its gate: no
// runtime path applies a loss, a release, an offloaded or unmark record
// (Release and MarkOffloaded are stubs; the holds', stamps' and clone's rules
// are the open's own), and a gate cleared without an apply would serve a
// file whose record had changed nothing it says it did. Those gates lift at
// the next open, whose scan reads the record and feeds its kinds' rules;
// overturned by the runtime record-application path a later subtask builds
// for them.
func (c *Core) reapplyUnread(ref unread.Ref) (cleared bool, err error) {
	if !c.unread.Unread(ref) {
		return true, nil // another reader re-applied it while this one queued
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
	n, rerr := r.ReadAt(b, ref.Off)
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
	if _, verr := format.VerifyRecordBody(b[format.RecordHeaderSize:], c.identity, h); verr != nil {
		return false, nil
	}
	ap, ok := kindRemovalOf(h)
	if !ok {
		return false, nil // the decision above names the kinds' ceiling
	}

	loc := segment.Location{Segment: ref.Segment, Off: ref.Off, Len: ref.Len}
	// The liveness registration precedes the marker, as the append path's own
	// ordering does: a marker cutting the last content of the record's
	// segment must not let the worker retire it before this record's
	// registration holds it.
	c.liveness.Register(reclaim.Rec{
		Kind: h.Kind,
		File: h.File,
		Seg:  ref.Segment,
		Ext:  ap.Extent,
		Pair: index.Numbers{Version: h.Version, Seq: h.Seq},
		Seq:  h.Seq,
		Tag:  h.Tag,
		Loc:  loc,
	})
	hd, moved, aerr := c.index.ApplyRemoval(h.Tag, h.File, ap.Change, ap.Marker, h.Version, h.Seq,
		index.RecordAt{Segment: ref.Segment, Offset: uint32(ref.Off)}, nil)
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
// index applies, and the two extents the record carries — the header's own,
// which the liveness registration notes, and the marker's, which the removal
// stops holding.
type removalApply struct {
	Change core.ChangeKind
	Extent core.Extent // the header extent the record carries
	Marker core.Extent // the extent the removal stops holding
}

// kindRemovalOf carries one removal record's header onto the apply's facts.
// Only the three removals answer true — reapplyUnread's decision names the
// ceiling; a truncate writes its size with length 0 and its marker runs from
// the size to the end of the file, a deallocate writes and carries its extent,
// and a delete writes no extent and its marker covers the whole file.
func kindRemovalOf(h format.RecordHeader) (removalApply, bool) {
	switch h.Kind {
	case format.KindTruncate:
		if h.Extent.Len != 0 {
			return removalApply{}, false
		}
		return removalApply{Change: core.ChangeTruncate, Extent: h.Extent, Marker: toEnd(h.Extent.Off)}, true
	case format.KindDeallocate:
		return removalApply{Change: core.ChangeDeallocate, Extent: h.Extent, Marker: h.Extent}, true
	case format.KindDelete:
		if h.Extent != (core.Extent{}) {
			return removalApply{}, false
		}
		return removalApply{Change: core.ChangeDelete, Extent: h.Extent, Marker: toEnd(0)}, true
	}
	return removalApply{}, false
}
