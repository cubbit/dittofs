package index

import (
	"cmp"
	"math"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// marker is a removal marker: the extent a removal covers and the removal's
// version, holding no bytes and naming no record. Inside its extent, content
// with a version below the marker's is not held, and content at or above it
// is. A removal that runs to the end of the file, a truncate's or a delete's,
// has an extent ending at MaxInt64, never its record's length 0.
//
// A marker lives until the caller settles it at or above its version. Settling
// is not persisted: a rebuild makes every marker again from its removal
// record, unsettled.
type marker struct {
	extent  core.Extent
	version core.Version
	kind    core.ChangeKind // the removal that left it
	suspend core.TimeMask   // the times the removal left alone
	clone   *core.CloneSpec // a clone target's spec; nil for every other kind
}

// toEnd returns the extent from off to the end of the file.
func toEnd(off int64) core.Extent { return core.Extent{Off: off, Len: math.MaxInt64 - off} }

// extentEnd returns the offset just past e.
func extentEnd(e core.Extent) int64 { return e.Off + e.Len }

// truncate stops holding everything at or beyond size below v, narrowing a
// piece that straddles it, and leaves a marker from size to the end of the
// file carrying suspend.
func (f *file) truncate(size int64, v core.Version, suspend core.TimeMask) {
	f.remove(marker{extent: toEnd(size), version: v, kind: core.ChangeTruncate, suspend: suspend})
}

// deallocate stops holding e below v and leaves a marker over it carrying
// suspend. A zero-length e is refused with ErrZeroLength and changes nothing:
// its record's length 0 would read as a removal to the end of the file.
func (f *file) deallocate(e core.Extent, v core.Version, suspend core.TimeMask) error {
	if e.Len == 0 {
		return core.ErrZeroLength
	}
	f.remove(marker{extent: e, version: v, kind: core.ChangeDeallocate, suspend: suspend})
	return nil
}

// lose stops holding e below v and leaves a marker over it, for a synced
// write the journal lost. As a release record does, a synced loss outranks
// every record of the extent below its version, so a read of the extent
// finds nothing older there and a fill resolved below v is masked, until the
// caller settles the marker. A zero-length e is refused with ErrZeroLength
// and changes nothing.
func (f *file) lose(e core.Extent, v core.Version) error {
	if e.Len == 0 {
		return core.ErrZeroLength
	}
	f.remove(marker{extent: e, version: v, kind: core.ChangeLoss})
	return nil
}

// lose applies a synced loss of e at v to id as a delete is applied: under
// the file's lock, with no admission. A zero-length e is refused before
// anything changes.
//
// decision: a loss marker is never refused at the index bound, unlike a
// deallocate. The marker is the only thing that tells Since of a synced loss
// and masks content below its version, and a loss is not a request the
// caller can retry or trim, so a refusal would leave the loss invisible to
// the metadata. The split and the marker may add two entries past the
// ceiling; the commit's delta keeps the count exact, and the next admitted
// operation sees it. Withdraw this if the bound must hold against a burst
// of losses.
//
// It returns the held-state change the loss made, the zero HeldDelta when
// nothing was held over e or the loss was refused, and the ids of the
// segments whose held counters the marker's cut lowered, distinct and
// ascending, nil when it lowered none.
func (fs *files) lose(id core.FileID, e core.Extent, v core.Version) (HeldDelta, []core.SegmentID, error) {
	if e.Len == 0 {
		return HeldDelta{}, nil, core.ErrZeroLength
	}
	var m touched
	hd, err := fs.update(id, func(f *file) error {
		f.held.touched = &m
		defer func() { f.held.touched = nil }()
		return f.lose(e, v)
	})
	return hd, m.named(), err
}

// loseSuperseded applies a superseded synced loss of e at v to id, naming
// the record it dropped by its sequence number, under the file's lock, with
// no admission, returning the held-state change the loss made, the zero
// HeldDelta when nothing was held over e or the loss was refused, and — as
// every move that lowers a segment's counters does — the ids of the segments
// the cut lowered, distinct and ascending, nil when it lowered none. The cut
// is the removal's version rule widened by the loss's own: the named record
// is excluded over e whatever its version, by its sequence, and content
// unrelated to it at the loss's exact version stays. A zero-length e is
// refused with core.ErrZeroLength before anything changes.
//
// See the decision at file.loseSuperseded for why it leaves no marker.
func (fs *files) loseSuperseded(id core.FileID, e core.Extent, v core.Version, dropped core.Seq) (HeldDelta, []core.SegmentID, error) {
	if e.Len == 0 {
		return HeldDelta{}, nil, core.ErrZeroLength
	}
	var m touched
	hd, err := fs.update(id, func(f *file) error {
		f.held.touched = &m
		defer func() { f.held.touched = nil }()
		return f.loseSuperseded(e, v, dropped)
	})
	return hd, m.named(), err
}

// loseSuperseded stops holding, inside e, the parts the superseded loss's
// rule excludes — content below v and the named record over e, by its
// sequence number — for a synced loss record whose reason is that the content
// was superseded, and leaves no marker over it.
//
// decision: a superseded loss record on disk applies its cut with no unsettled
// marker — the caller settles nothing for a drop metadata asked for (RFC 1
// §3.8), so Since never yields it; overturned only if Since is ever asked to
// answer for superseded drops. The cut and the version raise are remove's
// minus the marker insert, kept here rather than a flag on remove so the
// markered path stays the only writer of f.markers.
func (f *file) loseSuperseded(e core.Extent, v core.Version, dropped core.Seq) error {
	if e.Len == 0 {
		return core.ErrZeroLength
	}
	f.held.cutSuperseded(e, v, dropped)
	if v.Compare(f.change) > 0 {
		f.change = v
	}
	return nil
}

// delete stops holding every extent of the file below v and leaves a marker
// over the whole file carrying suspend.
func (f *file) delete(v core.Version, suspend core.TimeMask) {
	f.remove(marker{extent: toEnd(0), version: v, kind: core.ChangeDelete, suspend: suspend})
}

// cloneTarget stops holding (spec.DstOff, spec.Len) below v as deallocate
// does, and leaves a marker keeping its own copy of spec and suspend, so a
// restart that learns of it from Since resumes the clone rather than applying
// a plain removal. A zero-length spec is refused with ErrZeroLength and
// changes nothing.
func (f *file) cloneTarget(spec core.CloneSpec, v core.Version, suspend core.TimeMask) error {
	if spec.Len == 0 {
		return core.ErrZeroLength
	}
	f.remove(marker{
		extent:  core.Extent{Off: spec.DstOff, Len: spec.Len},
		version: v,
		kind:    core.ChangeCloneTarget,
		suspend: suspend,
		clone:   &spec,
	})
	return nil
}

// remove applies m: content below its version inside its extent stops being
// held, whatever its offloaded bit, the marker is kept, and the change
// version is raised to m's, since a removal is versioned like a write.
//
// Markers are kept in version order, ties in arrival order. At run time a
// removal draws the newest version, so it is appended; a rebuild applies
// records in any order and inserts.
//
// ponytail: a file's markers are a slice in version order, so inserting out
// of order costs O(m), and a fill scans the markers above its version, O(m)
// for m unsettled markers of the file. Markers live only until the engine
// settles them, so m is small unless settling stalls. Upgrade to an interval
// structure keyed on offset when a fill's scan shows in a profile, as a trim
// pass of many punches left unsettled would make it.
//
// decision: removal offsets and lengths are trusted, as the held set's are:
// an offset is not negative and an extent's end does not overflow. A removal
// outside that range would store a marker whose end wraps negative, and a
// fill would then not be masked by it. Refusing such a range is the journal
// API's job, at the call that takes it from the caller, as it is for writes.
// A truncate to MaxInt64 removes nothing and keeps a marker of length 0,
// which Since still yields so metadata learns the size.
//
// A removal retains, KeptBySnapshot, the dirty content it cuts that a live rule keeps
// (RFC 1 §3.11: held content is not dropped when a truncate or a deallocate
// supersedes it, nor an existence-committed version before the removal's
// own existence commits), superseded by the removal's version; a loss
// retains nothing, for its content is gone.
func (f *file) remove(m marker) {
	if m.kind != core.ChangeLoss && (len(f.holds) > 0 || len(f.stamps) > 0) {
		f.held.visit(m.extent, func(p Piece) bool {
			if p.Version.Compare(m.version) < 0 && f.keeps(p.Version, m.version, p.Offloaded) {
				f.retained.add(Retained{Piece: clip(p, m.extent), By: m.version, KeptBySnapshot: true})
			}
			return true
		})
	}
	f.held.cutBelow(m.extent, m.version)
	// decision: a removal whose marker of the same version, extent, kind and
	// spec already stands updates that marker's suspended-times mask rather
	// than inserting a second one. Two synced loss records can leave the same
	// removal in one open — two losses of the same file, extent and version
	// naming different sequence numbers — and a second copy of the marker
	// would tell Since of one change twice while the two are settled together
	// anyway. An unread removal first fed from a catalog entry and later
	// re-applied from its verified header likewise replaces the catalog
	// entry's mask with the record's. A different removal at the same version
	// still reports. Overturned by a caller ruled to read a marker's copy
	// count.
	if i := slices.IndexFunc(f.markers, func(x marker) bool { return sameMarker(x, m) }); i >= 0 {
		f.markers[i].suspend = m.suspend
	} else {
		f.markers = slices.Insert(f.markers, f.firstAbove(m.version), m)
	}
	if m.version.Compare(f.change) > 0 {
		f.change = m.version
	}
}

// sameMarker reports whether x and m name the same removal: the same version,
// extent, kind and spec, whatever suspended-times mask each carries.
func sameMarker(x, m marker) bool {
	return x.version == m.version && x.extent == m.extent && x.kind == m.kind &&
		((x.clone == nil) == (m.clone == nil)) &&
		(x.clone == nil || *x.clone == *m.clone)
}

// firstAbove returns the index of the file's first marker whose version is
// above v, or len(f.markers) when none is.
func (f *file) firstAbove(v core.Version) int {
	i, _ := slices.BinarySearchFunc(f.markers, v, func(x marker, v core.Version) int {
		if x.version.Compare(v) > 0 {
			return 1
		}
		return -1
	})
	return i
}

// fillParts calls fn on each part of p a fill would hold: the sub-extents of
// p's extent no marker above p's version masks, as a fill of p would hold
// them, in offset order. One helper reads the parts for both the fill itself
// and the fill's entry pre-check, so the two cannot diverge.
func (f *file) fillParts(p Placed, fn func(Placed)) {
	above := f.markers[f.firstAbove(p.Version):]
	if len(above) == 0 {
		fn(p)
		return
	}
	var masks []core.Extent
	for _, m := range above {
		if lo, hi := max(m.extent.Off, p.Extent.Off), min(extentEnd(m.extent), extentEnd(p.Extent)); lo < hi {
			masks = append(masks, core.Extent{Off: lo, Len: hi - lo})
		}
	}
	slices.SortFunc(masks, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	cursor := p.Extent.Off
	part := func(lo, hi int64) {
		if lo >= hi {
			return
		}
		fn(Placed{
			Extent:  core.Extent{Off: lo, Len: hi - lo},
			Record:  p.Record,
			Skip:    p.Skip + uint32(lo-p.Extent.Off),
			Version: p.Version,
			Seq:     p.Seq,
			Tag:     p.Tag,
		})
	}
	for _, e := range masks {
		part(cursor, e.Off)
		cursor = max(cursor, extentEnd(e))
	}
	part(cursor, extentEnd(p.Extent))
}

// fill holds p for id under tag as a Fill does, claiming the file for tag and noting its record in the drop ranges, in
// the same update, so the delta it returns carries its owner and no fill's
// bytes are accounted under the zero tag. A file another tag owns is refused
// with the claim's OtherShareError, before the staleness check, as every
// journal call checks the tag first.
//
// A fill older than the file is refused with ErrStaleFill, which the caller
// matches with errors.Is: when the version id is checked against is above
// asOf, the change version a read of id reported before whatever change has
// happened since, it holds nothing. The comparison is on counter halves
// only: both sides of it come from this journal, whose versions carry no
// epoch, so an asOf that carries one anyway loses its epoch rather than
// winning the comparison. The checks and the insert run under the file's
// lock, in one update, whose delta it returns.
//
// The fill's record is held under seq, which is required: p.Seq is ignored,
// as WriteRetain ignores it. A record's seq is never 0, so an entry held under
// 0 would fail every read's header check.
//
// The entries the fill adds are admitted against the bound first, as a
// write's are, and committed in the same update; a refusal reserves nothing.
//
// A fill refused by the tag check changes nothing. A fill refused as stale or
// by the bound has its record in a segment already, so it still claims the
// file and notes the record in the file's drop ranges, holding nothing: on a
// file with no entry that leaves an entry, kept while a segment holds a record
// of it. CheckFill, the pre-check, changes nothing either way.
func (fs *files) fill(tag core.ShareTag, id core.FileID, p Placed, seq core.Seq, asOf core.Version) (HeldDelta, error) {
	var err error
	if fs.view(id, func(f *file) { err = f.check(tag, id) }) && err != nil {
		return HeldDelta{}, err
	}
	// The record is already in its segment, so it is noted before either
	// refusal: the file stays claimed and the record in its drop ranges.
	note := func(f *file) error {
		if err := f.check(tag, id); err != nil {
			return err
		}
		return f.recorded(p.Record.Segment, p.Extent, Numbers{Version: p.Version, Seq: seq}, tag, id)
	}
	// decision: the bound is checked before staleness, so a fill both stale and
	// over the bound is refused naming the index and is not counted as stale.
	// It is refused either way; only the label and the stale count differ.
	// Overturned by a measured stale-refusal rate that matters at the bound.
	adm, err := fs.admitFill(id, p)
	if err != nil {
		if _, nerr := fs.update(id, note); nerr != nil {
			return HeldDelta{}, nerr
		}
		return HeldDelta{}, err
	}
	return fs.commit(id, adm, func(f *file) error {
		if err := note(f); err != nil {
			return err
		}
		if fs.checkedAgainst(f, id).Counter > asOf.Counter {
			return core.ErrStaleFill
		}
		p.Seq = seq
		f.fill(p)
		return nil
	})
}

// applyRemoval applies a removal whose record is already in its segment,
// without asking the removal allowance: it notes the record, claims the file
// for tag, applies the removal and leaves its marker, all in one update under
// the file's lock, and returns the change it made to the held state. A file
// another tag owns is refused with the claim's OtherShareError and changes
// nothing.
//
// e is the extent the removal covers as a rebuild notes it, which is not what
// its record's header names for a truncate or a delete: both reach to the end
// of the file. spec is the clone target's spec, kept by its marker, and nil
// for every other kind.
//
// It asks the allowance no question because the record is on disk already:
// refusing it would leave a removal a rebuild applies while the caller was
// told it did not happen. CheckRemoval is the read-only twin the caller runs
// before its append, and it is where a removal that would split a held
// extent is refused.
//
// decision: a removal applied past the bound overruns the allowance by at
// most the entries it adds, as a loss does, and the commit's true delta keeps
// the count exact so the next admitted operation sees it. The alternative —
// leaving the record unapplied — fails open on a removal, which resurrects
// content the caller removed. Overturned by a bound that must hold against
// the records already written, which only reserving the bound before the
// append can give.
//
// It also returns the ids of the segments whose held counters the removal
// lowered, distinct and ascending, nil when it lowered none.
func (fs *files) applyRemoval(tag core.ShareTag, id core.FileID, k core.ChangeKind, e core.Extent, v core.Version, seq core.Seq, at RecordAt, spec *core.CloneSpec, suspend core.TimeMask) (HeldDelta, []core.SegmentID, error) {
	// The tag check runs first, as every journal call's does, before the
	// zero-length refusal and before anything is admitted or noted.
	var err error
	if fs.view(id, func(f *file) { err = f.check(tag, id) }) && err != nil {
		return HeldDelta{}, nil, err
	}
	switch k {
	case core.ChangeDeallocate, core.ChangeCloneTarget:
		// Refused before the record is noted and the file claimed: a record's
		// length 0 would read, after a restart, as a removal to the end of the
		// file.
		if e.Len == 0 {
			return HeldDelta{}, nil, core.ErrZeroLength
		}
	}
	var m touched
	hd, err := fs.commit(id, 0, func(f *file) error {
		f.held.touched = &m
		defer func() { f.held.touched = nil }()
		if err := f.recorded(at.Segment, e, Numbers{Version: v, Seq: seq}, tag, id); err != nil {
			return err
		}
		switch k {
		case core.ChangeTruncate:
			f.truncate(e.Off, v, suspend)
		case core.ChangeDeallocate:
			return f.deallocate(e, v, suspend)
		case core.ChangeDelete:
			f.delete(v, suspend)
		case core.ChangeCloneTarget:
			return f.cloneTarget(*spec, v, suspend)
		}
		return nil
	})
	return hd, m.named(), err
}

// fill holds p as a fill does, where nothing is held, except inside a marker
// above p's version: a removal newer than the fetched content excludes it,
// so while the marker is unsettled a cold read resolved against a ref older
// than the removal cannot bring the removed bytes back. A marker at p's
// version masks nothing, since only content below a marker's version is
// excluded.
//
// decision: only unsettled markers mask a fill. Once a removal is settled its
// marker is gone, and a fill resolved before the removal is no longer masked
// here: files.fill's staleness check refuses it instead, against the change
// version the removal raised or, once the entry has dropped, the bucket the
// drop raised.
func (f *file) fill(p Placed) {
	f.fillParts(p, f.held.fill)
}

// settleRemovals drops the markers at or below v: the caller's statement that
// metadata has recorded every removal of the file up to v. It appends nothing
// and is not persisted.
func (f *file) settleRemovals(v core.Version) {
	f.markers = slices.Delete(f.markers, 0, f.firstAbove(v))
	f.held.dropOver(v)
}

// settleRemovals settles id's markers at or below v. It claims nothing, and
// a file with no entry is left alone rather than given one to drop: Settle
// follows every metadata commit of a removal. A file that gains an entry
// between the two steps is settled under its lock like any other.
func (fs *files) settleRemovals(id core.FileID, v core.Version) {
	fs.settleFor(id, v, nil)
}

// settleFor is settleRemovals made for share owner when owner is non-nil: the
// tag check runs under the file's lock, so a file claimed by another share, or
// rivalled, between a caller's earlier check and this call is left untouched.
func (fs *files) settleFor(id core.FileID, v core.Version, owner *core.ShareTag) {
	if !fs.view(id, func(*file) {}) {
		return
	}
	_, _ = fs.update(id, func(f *file) error {
		if owner != nil && f.check(*owner, id) != nil {
			return nil
		}
		f.settleRemovals(v)
		return nil
	})
}
