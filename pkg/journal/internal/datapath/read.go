package datapath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// spanScratchPieces is the stack room ReadAt and Extents keep for a span's
// pieces and gaps: four covers a small file or a read of one record without
// allocating, and a wider span grows onto the heap.
const spanScratchPieces = 4

// ReadAt fills p with the bytes of file id at off that the journal holds. It
// returns the count of bytes it copied into p in n, the extents of
// (off, len(p)) it holds nothing for in missing, the content version of each
// piece it served in held, and the file's change version in asOf. missing and
// held are in offset order, and missing is exact: it names the bytes not
// served, never widened to a record. The bytes of p under it are as they were,
// or zeros where a record read into p did not verify: they are never content.
//
// A cancelled ctx is refused first and changes nothing; a handle whose close
// began is refused next, with core.ErrClosed. The file's tag is checked
// before the read's own shape is looked at — a read of another share's file is
// refused with core.ErrOtherShare, naming both tags, claiming nothing. A
// negative off, or an off whose end overflows, is refused with
// core.ErrInvalidExtent. A zero-length p serves nothing, reports nothing
// missing and does no resolve.
//
// asOf and the span are resolved together under one hold of the file's index
// lock, taking no append domain for the resolve: a change in flight is recorded in the index
// before its version is drawn and its version is not reported until the
// change's whole effect is applied, so asOf never names a change still in
// flight or not yet applied to the index. Each distinct record the span names is read
// once, with no lock held, and no byte of it is served until its header
// decoded at its own place, matched every index entry that named it, and the
// bytes it serves were verified, in p itself for a large read of one record: the checksum table and served pieces for a
// format-3 multi-piece record, the whole payload otherwise. A record that
// fails a check is handed to
// Corrupt under the sequence number its index entries carry, whatever its
// header says: its pieces are served from the copy Corrupt names, or reported
// missing when Corrupt dropped them. A record whose segment was retired
// between the resolve and the read is resolved again once, and what the index
// then names is served or reported missing.
//
// An I/O error is returned wrapped and changes nothing. On any error n and
// held, in offset order, still describe what was copied into p before it, and
// missing is nil.
func (c *Core) ReadAt(ctx context.Context, s *Share, id core.FileID, off int64, p []byte) (n int, missing []core.Extent, held []core.Held, asOf core.Version, err error) {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return 0, nil, nil, core.Version{}, err
	}
	defer exit()
	// The check, like every file-naming call's, claims nothing, so a read may
	// run it, and it refuses a call naming a file another share owns before
	// the read's own shape is looked at — the bytes under a refused read are
	// never served, appended, changed or offered.
	if err := c.checkTag(s, id); err != nil {
		return 0, nil, nil, core.Version{}, err
	}
	// The offset is checked before the zero-length shortcut, unlike WriteAt's:
	// an empty read still answers with asOf, so it is refused for an offset no
	// read may name rather than answered.
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return 0, nil, nil, core.Version{}, core.ErrInvalidExtent
	}

	if len(p) == 0 {
		return 0, nil, nil, c.index.AsOf(id), nil
	}
	// A file with an unread header-only record serves no read whole: the
	// record's effect cannot be told without its bytes, so applying the file
	// without it could serve what its loss, removal or clone changed, and
	// the file takes writes but never serves below it. The gate is retried
	// first — an unread record whose bytes read and verify is re-applied on
	// the spot (retryGatedUnread, unread_gate.go) — and a forget-shaped
	// record gates the share tag instead of a file. A content record's
	// own extent is refused by serveRecord, so an offloaded one resolves as
	// Remote; the file's other extents are gated below.
	if err := c.retryGatedUnread(ctx, id, s.Tag); err != nil {
		return 0, nil, nil, c.index.AsOf(id), err
	}
	if c.unread.FilesUnread(id) || c.unread.TagsUnread(s.Tag) {
		return 0, nil, nil, c.index.AsOf(id), fmt.Errorf("%w: file %x holds an unread record", core.ErrUnreadable, id.Bytes())
	}
	// A live unread content record makes its file unread the same way (RFC 28
	// section 3.3): every read of the file tries the record again, and fails
	// while it stays unread — except an offloaded one, which is below the
	// file's applied and resolves as Remote on its own extent.
	if gated, err := c.contentUnread(ctx, id, nil); err != nil {
		return 0, nil, nil, c.index.AsOf(id), err
	} else if gated {
		return 0, nil, nil, c.index.AsOf(id), fmt.Errorf("%w: file %x holds an unread record", core.ErrUnreadable, id.Bytes())
	}
	if c.beforeResolve != nil {
		c.beforeResolve()
	}
	var placedBuf [spanScratchPieces]index.Placed
	var (
		placed []index.Placed
		gaps   []core.Extent
	)
	placed, gaps, asOf = c.index.SpanAsOfInto(id, core.Extent{Off: off, Len: int64(len(p))}, placedBuf[:0], nil)
	if c.beforeRead != nil {
		c.beforeRead()
	}

	r := reading{c: c, ctx: ctx, id: id, st: c.streams.For(id), off: off, p: p, missing: gaps}
	err = r.serve(placed, true)
	slices.SortFunc(r.held, func(a, b core.Held) int { return cmp.Compare(a.Extent.Off, b.Extent.Off) })
	if err != nil {
		return r.n, nil, r.held, asOf, err
	}
	return r.n, coalesce(r.missing), r.held, asOf, nil
}

// reading is one ReadAt's progress: what it copied into p and what it found
// missing so far. It holds no lock.
type reading struct {
	c   *Core
	ctx context.Context
	id  core.FileID
	st  *segment.Stream
	off int64
	p   []byte

	n       int
	held    []core.Held
	missing []core.Extent
}

// recordPieces is the pieces of a span that one record backs.
type recordPieces struct {
	at     index.RecordAt
	pieces []index.Placed
}

// serve serves placed, reading each distinct record once. again allows one
// more resolve of the pieces of a record whose segment is gone.
func (r *reading) serve(placed []index.Placed, again bool) error {
	// A span one record backs, a point read's, is its own one group, served
	// without the grouping's map and slices.
	if len(placed) > 0 && !slices.ContainsFunc(placed[1:], func(pc index.Placed) bool { return pc.Record != placed[0].Record }) {
		return r.serveRecord(recordPieces{at: placed[0].Record, pieces: placed}, again)
	}
	for _, g := range byRecord(placed) {
		if err := r.serveRecord(g, again); err != nil {
			return err
		}
	}
	return nil
}

// serveRecord reads g's record, verifies it and copies its pieces into p, or
// hands it to Corrupt and serves what Corrupt answers. The record is read into
// a pooled buffer, handed back once on return, after every payload read into
// it was copied into p, or straight into p where readRecord can.
//
// The read goes through the journal's unread set (readRecordHeld): a record
// no read has returned the bytes of is held as unread, and the read answers
// ErrUnreadable over it — except where its own offloaded bit is set, when the
// read reports the extent missing, so it resolves as Remote, for its ref is
// the content the record holds.
func (r *reading) serveRecord(g recordPieces, again bool) error {
	bp := recordBufs.Get().(*[]byte)
	defer recordBufs.Put(bp)
	payload, h, _, verdict, err := r.c.readRecordHeld(r.ctx, r.st, r.id, g.at, g.pieces, bp, false, r.dst(g.pieces))
	switch {
	case segmentGone(err):
		return r.resolveAgain(g, again)
	case errors.Is(err, core.ErrUnreadable):
		if r.unreadOffloaded(g) {
			r.miss(g.pieces)
			return nil
		}
		return err
	case err != nil:
		// decision: any other I/O error — a short read among them — is not a
		// verification failure: it shows nothing about the record, so the
		// read returns it, serves nothing of the record, drops nothing and
		// hands nothing to Corrupt. Overturned by a ruling that a persistent
		// short read or EIO drops the extent, which would then hand it to
		// Corrupt.
		return err
	case verdict == recordVerifies:
		r.copyOut(payload, g.pieces)
		return nil
	}

	// decision: an index entry with sequence number 0 means damage the open
	// should have refused or an index bug: the journal issues every record a
	// number from 1, and no header can match 0. The read returns an error,
	// serves nothing, drops nothing and hands nothing to Corrupt, so the
	// missing number never becomes a recorded loss. Every piece of the record
	// is checked, since one with 0 fails the header check of the whole group
	// whatever the others carry. Overturned if 0 becomes a valid issued number.
	if slices.ContainsFunc(g.pieces, func(pc index.Placed) bool { return pc.Seq == 0 }) {
		return fmt.Errorf("journal: index entry of file %v at %+v carries no sequence number", r.id, g.at)
	}
	cr := r.corruption(g, h, verdict)
	// readRecord released its segment reference before it returned,
	// and the read holds no domain: Corrupt takes the file's append domain
	// itself.
	out, err := r.c.dur.Corrupt(r.ctx, cr)
	if err != nil {
		return err
	}
	if r.c.afterCorrupt != nil {
		r.c.afterCorrupt()
	}
	if out.Kind != durability.CorruptUseCopy {
		r.miss(g.pieces)
		return nil
	}

	// decision: a copy Corrupt verified is read again here and checked like
	// any record, and one that no longer verifies, or whose segment is gone,
	// is reported missing with no second Corrupt. Corrupt has repointed the
	// index to the copy, or serves it unrepointed while its segment's claim is
	// owed, so a later read finds the copy bad and hands it to Corrupt then;
	// this read only never serves a byte it did not verify. Overturned if a
	// copy that fails after its repoint must be dropped by the read that found
	// it.
	at := index.RecordAt{Segment: out.Copy.Segment, Offset: uint32(out.Copy.Off)}
	payload, _, _, verdict, err = r.c.readRecord(r.ctx, r.st, r.id, at, g.pieces, bp, false, nil)
	switch {
	case segmentGone(err):
		r.miss(g.pieces)
	case err != nil:
		return err
	case verdict == recordVerifies:
		r.copyOut(payload, g.pieces)
	default:
		r.miss(g.pieces)
	}
	return nil
}

// corruption names g's record for Corrupt. Its sequence number and version
// are the ones the index entries carry: the entry was made with the number of
// the record it names, and a copy the index was repointed to carries the
// same. Its extent and share come from the stream's ledger while it still
// holds the record, which is what the writer reported for that place and no
// damage on disk can change; otherwise from the header, when the header
// decodes and is still this record's; otherwise the extent is the pieces the
// read resolved and the share the file's owner.
//
// decision: a header's own sequence number is never handed to Corrupt. A
// header of another kind, file, version or number, verifying at this place,
// describes another record, and its number could find that record's copy and
// repoint this file's entries to it. Only the index entry names the record
// the read was sent to, so a record whose header cannot be trusted is dropped
// under that number, as one whose payload does not verify. The extent from
// the pieces can be narrower than the record's header extent, which only
// decides what the drop lifts of what the record superseded: nothing, once
// its sync completed, which is when the ledger no longer holds it. Overturned
// if a record can leave the ledger before what it superseded is lifted.
func (r *reading) corruption(g recordPieces, h format.RecordHeader, verdict recordVerdict) durability.Corruption {
	cr := durability.Corruption{
		File:    r.id,
		Record:  g.at,
		Seq:     g.pieces[0].Seq,
		Version: g.pieces[0].Version,
	}
	if w, ok := r.c.dur.Tracked(r.id, g.at); ok {
		cr.Share, cr.Extent = w.Tag, w.Extent
		return cr
	}
	ours := verdict != recordHeaderDamaged && (h.Kind == format.KindWrite || h.Kind == format.KindFill) &&
		h.File == r.id && h.Version == cr.Version && h.Seq == cr.Seq
	if ours {
		cr.Share, cr.Extent = h.Tag, h.Extent
		return cr
	}
	cr.Share, _ = r.c.index.Owner(r.id)
	lo, hi := g.pieces[0].Extent.Off, int64(0)
	for _, pc := range g.pieces {
		lo, hi = min(lo, pc.Extent.Off), max(hi, pc.Extent.Off+pc.Extent.Len)
	}
	cr.Extent = core.Extent{Off: lo, Len: hi - lo}
	return cr
}

// resolveAgain serves g's pieces from what the index names for them now,
// their record's segment having been retired after the read resolved them.
// It resolves once: when again is false the pieces are reported missing, and
// what the one resolve finds gone too is reported missing by serve.
//
// decision: the pieces of a record whose segment is gone are resolved again
// only once, and what that resolve names is read with no further resolve, so
// a read racing repeated retirements reports the extent missing rather than
// looping.
// A segment is retired only once the index names nothing in it, so one
// resolve finds where its pieces went. Overturned if a read must keep
// retrying.
func (r *reading) resolveAgain(g recordPieces, again bool) error {
	if !again {
		r.miss(g.pieces)
		return nil
	}
	var placed []index.Placed
	for _, pc := range g.pieces {
		p, gaps := r.c.index.Span(r.id, pc.Extent)
		placed = append(placed, p...)
		r.missing = append(r.missing, gaps...)
	}
	return r.serve(placed, false)
}

// dst is the part of p that pieces fill when they are one piece, and nil when
// one record backs several: it is read once, and p is not contiguous there.
func (r *reading) dst(pieces []index.Placed) []byte {
	if len(pieces) != 1 {
		return nil
	}
	return r.p[pieces[0].Extent.Off-r.off:][:pieces[0].Extent.Len]
}

// copyOut copies each piece's bytes of a verified payload into p and records
// the piece as held. A payload read straight into p is already in its place.
func (r *reading) copyOut(payload recordPayload, pieces []index.Placed) {
	for _, pc := range pieces {
		dst := r.p[pc.Extent.Off-r.off:][:pc.Extent.Len]
		if src := payload.slice(int64(pc.Skip), pc.Extent.Len); &src[0] != &dst[0] {
			copy(dst, src)
		}
		r.n += len(dst)
		r.held = append(r.held, core.Held{Extent: pc.Extent, Version: pc.Version})
	}
}

// miss reports each piece's extent missing.
func (r *reading) miss(pieces []index.Placed) {
	for _, pc := range pieces {
		r.missing = append(r.missing, pc.Extent)
	}
}

// unreadOffloaded answers whether every piece g's record holds is offloaded:
// a withheld unread record is then the content its ref names, so the read
// reports the extent missing rather than failing, and it resolves as Remote
// for as long as the device fails. A record the index holds nothing of, or
// one whose pieces are dirty, is not offloaded: its read fails as ErrUnreadable,
// for a missing report there would read as data loss over content whose
// only dirty copy is the record's own.
func (r *reading) unreadOffloaded(g recordPieces) bool {
	pieces := r.c.index.HeldAt(r.id, g.at)
	for _, p := range pieces {
		if !p.Offloaded {
			return false
		}
	}
	return len(pieces) > 0
}

// byRecord groups placed by the record each piece names, in the order each
// record first appears.
func byRecord(placed []index.Placed) []recordPieces {
	var groups []recordPieces
	at := map[index.RecordAt]int{}
	for _, pc := range placed {
		i, ok := at[pc.Record]
		if !ok {
			i = len(groups)
			at[pc.Record] = i
			groups = append(groups, recordPieces{at: pc.Record})
		}
		groups[i].pieces = append(groups[i].pieces, pc)
	}
	return groups
}

// coalesce sorts missing by offset and joins extents that touch or overlap,
// so a gap the index never held and a neighbouring extent a dropped record
// held are reported as one extent, as they would be had neither been held.
func coalesce(missing []core.Extent) []core.Extent {
	slices.SortFunc(missing, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	out := missing[:0]
	for _, m := range missing {
		if k := len(out) - 1; k >= 0 && m.Off <= out[k].Off+out[k].Len {
			out[k].Len = max(out[k].Off+out[k].Len, m.Off+m.Len) - out[k].Off
			continue
		}
		out = append(out, m)
	}
	return out
}
