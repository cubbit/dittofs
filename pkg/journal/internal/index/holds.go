package index

import (
	"cmp"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// HoldMark is one live snapshot hold mark on a file: the share whose hold
// raised it, the cut the hold was raised for and the version the hold
// record's header says the file's existence had committed up to at the cut
// (RFC 1 §3.11). Content at or below the mark whose offloaded bit is unset is
// kept — retained, never served — whatever supersedes it, until the hold
// ends.
//
// The marks are the file entry's plain data, under the file's lock: fed to
// the rebuilder (Rebuilder.HoldMark) by the open that folded them, raised by
// a hold (AddHoldMark) and dropped by an unhold (ReleaseCut) and by the
// tag's forget (ForgetFile). A stamp ends no piece a mark keeps: the mark's
// version is the hold record's own word about committed existence, and the
// stamps' own keeping is the other rule, keepsRetained's.
type HoldMark struct {
	Tag     core.ShareTag
	Cut     core.SnapshotCut
	Version core.Version
}

// compareHoldMark orders marks by tag, then cut: a file keeps one mark per
// (tag, cut), the one the latest hold record of the cut raised, as the
// open's fold keys its holds.
func compareHoldMark(a, b HoldMark) int {
	return cmp.Or(cmp.Compare(a.Tag, b.Tag), cmp.Compare(a.Cut, b.Cut))
}

// markCovers reports whether one of the file's live hold marks covers
// content of version v: a mark names the version the file's existence had
// committed up to, and the content it holds is at or below it.
func (f *file) markCovers(v core.Version) bool {
	return slices.ContainsFunc(f.holds, func(m HoldMark) bool {
		return v.Compare(m.Version) <= 0
	})
}

// markKeeps reports whether a live mark keeps retained piece r: its content
// is at or below a mark and its offloaded bit is unset. It is the whole rule
// for a reconcile-retained piece, which no stamp keeps or ends (RFC 1 §3.3).
func (f *file) markKeeps(r Retained) bool {
	return !r.Offloaded && f.markCovers(r.Version)
}

// stamped reports whether a stamp records version v's existence committed:
// some stamp's Through reaches it. Only a stamp starts a keep — a record the
// reopen's fold reads too — so memory never keeps what the fold drops.
func (f *file) stamped(v core.Version) bool {
	return slices.ContainsFunc(f.stamps, func(s Stamp) bool { return v.Compare(s.Through) <= 0 })
}

// committed reports whether version v's existence has committed for the
// purpose of ending a keep: a stamp reaches it, or the caller's word does
// (word, RecordCommitted). The word only ever ends a keep, never starts one.
//
// decision: the word only ever ends a keep, never starts one — a keep it
// started would have no record the fold reads, so a crash would return it
// while no stamp kept it, and the word stays in memory alone
// (RecordCommitted) to keep what memory holds traced to stamps. Overturned
// by a durable record of the word.
func (f *file) committed(v core.Version) bool {
	return v.Compare(f.word) <= 0 || f.stamped(v)
}

// keeps reports whether content of version v that a change of version by
// superseded must stay retained (RFC 1 §3.11): its offloaded bit is unset,
// and a live mark covers it, or a stamp records its existence committed
// while by's has not committed — an existence-committed version is
// superseded only once its successor's existence commits, which a stamp or
// the caller's word reaching by says.
//
// decision: only a stamp starts a keep; the caller's word only ends one.
// The reopen's fold reads stamps alone, so memory never keeps what disk
// drops. Ceiling: a version whose stamp was lost or refused is not kept
// for its successor, and a hold raised at it after the successor syncs
// finds no content. Overturned by a durable record of the word.
func (f *file) keeps(v, by core.Version, offloaded bool) bool {
	if offloaded {
		return false
	}
	return f.markCovers(v) || (f.stamped(v) && !f.committed(by))
}

// keepsRetained is keeps over retained piece r, the mark's rule alone for a
// reconcile-retained piece.
func (f *file) keepsRetained(r Retained) bool {
	if r.Reconcile {
		return f.markKeeps(r)
	}
	return f.keeps(r.Version, r.By, r.Offloaded)
}

// HoldMarks returns a copy of id's live hold marks, in tag and cut order. It
// takes the file's lock shared and creates no entry.
func (ix *Index) HoldMarks(id core.FileID) []HoldMark {
	var out []HoldMark
	ix.fs.view(id, func(f *file) {
		out = append(out, f.holds...)
	})
	slices.SortFunc(out, compareHoldMark)
	return out
}

// AddHoldMark raises mark m on id, replacing the mark of the same tag and cut
// — a second hold of a cut is the newer word, as the open's fold keeps the
// latest record's. It moves no piece: content the mark covers that a later
// write, removal or failed window supersedes is kept by the consults those
// paths make, and content already dropped is not brought back. It creates the
// entry when the file has none, and the mark keeps that entry alive.
func (ix *Index) AddHoldMark(id core.FileID, m HoldMark) error {
	_, err := ix.fs.update(id, func(f *file) error {
		i, found := slices.BinarySearchFunc(f.holds, m, compareHoldMark)
		if found {
			f.holds[i] = m
			return nil
		}
		f.holds = slices.Insert(f.holds, i, m)
		return nil
	})
	return err
}

// HeldFiles returns the files carrying a live mark of tag's cut, in no
// order: the files an unhold of the cut releases.
//
// ponytail: walks every entry of the index under its shared lock, O(files),
// once per Unhold. Keep a per-(tag, cut) file list beside the marks when an
// unhold over a journal of many files shows the walk in a profile.
func (ix *Index) HeldFiles(tag core.ShareTag, cut core.SnapshotCut) []core.FileID {
	var out []core.FileID
	ix.fs.walk(func(id core.FileID, f *file) {
		if slices.ContainsFunc(f.holds, func(m HoldMark) bool { return m.Tag == tag && m.Cut == cut }) {
			out = append(out, id)
		}
	})
	return out
}

// ReleaseCut drops tag's mark of cut from id and stops retaining what only
// that mark kept: the pieces whose own retention already ended (KeptBySnapshot) and
// that no surviving mark, and no uncommitted successor, keeps. A reconcile-retained piece is left as it
// stands — its ending owes a loss record first (EndedReconcile) — and so is
// a piece whose superseding record has not synced yet, which its own lift
// drops. It returns the change to the file's held state and the segments
// whose retained counters fell, distinct and ascending. A file with no such
// mark changes nothing.
func (ix *Index) ReleaseCut(id core.FileID, tag core.ShareTag, cut core.SnapshotCut) (HeldDelta, []core.SegmentID, error) {
	return ix.dropMarks(id, func(h HoldMark) bool { return h.Tag == tag && h.Cut == cut })
}

// dropMarks drops the marks of id that gone selects, then every KeptBySnapshot piece
// no surviving mark keeps, under one exclusive hold of the file's lock.
func (ix *Index) dropMarks(id core.FileID, gone func(HoldMark) bool) (HeldDelta, []core.SegmentID, error) {
	var m touched
	hd, err := ix.fs.noted(id, func(f *file) error {
		n := len(f.holds)
		f.holds = slices.DeleteFunc(f.holds, gone)
		if len(f.holds) == n {
			return nil
		}
		f.retained.touched = &m
		defer func() { f.retained.touched = nil }()
		f.retained.drop(whole, func(r Retained) bool {
			return r.KeptBySnapshot && !r.Reconcile && !f.keepsRetained(r)
		}, nil)
		return nil
	})
	return hd, m.named(), err
}

// EndedReconcile returns id's reconcile-retained pieces whose hold has
// ended: no live mark keeps them any more, or their offload commit was
// reported with its offloaded record — one reported with none is the next
// open's (RFC 1 §3.3: an ending that appends no record leaves the reconcile
// owed until the next open runs it again). Each owes a superseded loss record, durable before the piece
// leaves (DropReconcile), so a crash never rebuilds it held with the hold
// gone and the debt settled. It takes the file's lock shared and creates no
// entry.
func (ix *Index) EndedReconcile(id core.FileID) []Retained {
	var out []Retained
	ix.fs.view(id, func(f *file) {
		for _, r := range f.retained.pieces {
			if r.Reconcile && !r.LossUnrecorded && !f.markKeeps(r) {
				out = append(out, r)
			}
		}
	})
	return out
}

// DropReconcile stops retaining the reconcile-retained parts of id that ps
// name — each by its record, version and extent — once their loss records
// are durable. A mark raised since EndedReconcile answered does not keep
// them: the loss record is durable and says they are gone, and a reopen
// folds them dropped, so memory follows disk. It returns the change to the
// file's held state and the segments whose retained counters fell,
// distinct and ascending.
func (ix *Index) DropReconcile(id core.FileID, ps []Retained) (HeldDelta, []core.SegmentID, error) {
	if len(ps) == 0 {
		return HeldDelta{}, nil, nil
	}
	var m touched
	hd, err := ix.fs.noted(id, func(f *file) error {
		f.retained.touched = &m
		defer func() { f.retained.touched = nil }()
		for _, p := range ps {
			f.retained.drop(p.Extent, func(r Retained) bool {
				return r.Reconcile && r.Record == p.Record && r.Version == p.Version
			}, nil)
		}
		return nil
	})
	return hd, m.named(), err
}

// ReconcileState answers, over the whole index, whether a live mark still
// keeps some reconcile-retained piece, and whether some piece's ending
// appended no record (LossUnrecorded): the two reasons a debt held by its
// pieces is owed. It walks every entry under its shared lock.
//
// ponytail: O(files), read by WhyOwed alone, beside ReconcileHeldFiles' own
// walk; the same counter that ponytail names answers both.
func (ix *Index) ReconcileState() (held, unrecorded bool) {
	ix.fs.walk(func(_ core.FileID, f *file) {
		for _, r := range f.retained.pieces {
			if !r.Reconcile {
				continue
			}
			held = held || f.markKeeps(r)
			unrecorded = unrecorded || r.LossUnrecorded
		}
	})
	return held, unrecorded
}

// MarkKept returns id's retained pieces a live mark keeps, in offset,
// version and superseder order: the content an offer carries as superseded.
// It takes the file's lock shared and creates no entry.
func (ix *Index) MarkKept(id core.FileID) []Retained {
	var out []Retained
	ix.fs.view(id, func(f *file) {
		for _, r := range f.retained.pieces {
			if f.markKeeps(r) {
				out = append(out, r)
			}
		}
	})
	return out
}

// HoldCovers reports whether a live hold mark of id covers content of
// version v: the question a drop of content asks before it names the file
// to the snapshot holding it. It takes the file's lock shared and creates
// no entry.
func (ix *Index) HoldCovers(id core.FileID, v core.Version) bool {
	var covers bool
	ix.fs.view(id, func(f *file) { covers = f.markCovers(v) })
	return covers
}

// Stamp is one stamp record's fact: every version of the file at or below
// Through had its existence committed by a commit that read Cut.
type Stamp struct {
	Through core.Version
	Cut     core.SnapshotCut
}

// AddStamp records stamp s on id, after the stamps already recorded: the
// file's existence commits are serialised, so its stamps arrive in commit
// order. A KeptBySnapshot piece kept only until its successor's existence committed
// leaves once s reaches that successor (RFC 1 §3.11), and the stamps no
// version the file still holds can read are dropped, so the list stays as
// long as the commits its live content spans. It returns the change to the
// file's held state and the segments whose retained counters fell. It
// creates no entry: a file holding nothing has no version to stamp.
//
// ponytail: the prune walks the file's held and retained pieces for their
// oldest version, O(n) per stamp. Keep the oldest live version in the
// entry when a stamp per commit over a file of many extents shows the walk
// in a profile.
func (ix *Index) AddStamp(id core.FileID, s Stamp) (HeldDelta, []core.SegmentID, error) {
	var m touched
	hd, err := ix.fs.noted(id, func(f *file) error {
		f.stamps = append(f.stamps, s)
		f.retained.touched = &m
		defer func() { f.retained.touched = nil }()
		f.retained.drop(whole, func(r Retained) bool {
			return r.KeptBySnapshot && !r.Reconcile && !f.keepsRetained(r)
		}, nil)
		oldest, any := f.oldestVersion()
		if !any {
			return nil
		}
		// The first stamp whose Through reaches the oldest live version is
		// the earliest any lookup can answer; every stamp before it is dead.
		if first := slices.IndexFunc(f.stamps, func(x Stamp) bool { return oldest.Compare(x.Through) <= 0 }); first > 0 {
			f.stamps = slices.Delete(f.stamps, 0, first)
		}
		return nil
	})
	return hd, m.named(), err
}

// RecordCommitted records through, the version the caller's own existence
// commit covered (RFC 1 §3.3), as the file's word of committed existence, and
// ends what only an uncommitted successor kept that the word now reaches — as
// a stamp reaching it would, and in its place when that stamp was lost or
// refused (RFC 1 §3.11). The word lives in memory alone: a crash rebuilds the
// keep from the stamps on disk, and the next report's word ends it again. It
// returns the change to the file's held state and the segments whose retained
// counters fell, and creates no entry.
func (ix *Index) RecordCommitted(id core.FileID, through core.Version) (HeldDelta, []core.SegmentID, error) {
	var m touched
	hd, err := ix.fs.noted(id, func(f *file) error {
		if through.Compare(f.word) > 0 {
			f.word = through
		}
		f.retained.touched = &m
		defer func() { f.retained.touched = nil }()
		f.retained.drop(whole, func(r Retained) bool {
			return r.KeptBySnapshot && !r.Reconcile && !f.keepsRetained(r)
		}, nil)
		return nil
	})
	return hd, m.named(), err
}

// RaiseCommitted records through as id's word of committed existence, as
// RecordCommitted does, but moves no byte: it answers whether a KeptBySnapshot piece
// now owes its drop, which RecordCommitted, under the file's append domain,
// then makes. A lift or any other drop that runs first reads the word too.
// It creates no entry.
func (ix *Index) RaiseCommitted(id core.FileID, through core.Version) (owed bool) {
	_, _ = ix.fs.noted(id, func(f *file) error {
		if through.Compare(f.word) > 0 {
			f.word = through
		}
		owed = slices.ContainsFunc(f.retained.pieces, func(r Retained) bool {
			return r.KeptBySnapshot && !r.Reconcile && !f.keepsRetained(r)
		})
		return nil
	})
	return owed
}

// StampLive reports whether a stamp of id through version through still has
// a reader: some version the file holds or retains is at or below it. A
// stamp record is live exactly while its stamp has one (RFC 1 §7.2). It
// takes the file's lock shared and creates no entry; a file with no entry
// holds nothing.
func (ix *Index) StampLive(id core.FileID, through core.Version) bool {
	var live bool
	ix.fs.view(id, func(f *file) {
		oldest, any := f.oldestVersion()
		live = any && oldest.Compare(through) <= 0
	})
	return live
}

// HoldMarked reports whether id carries the hold mark of cut under tag: a
// hold record is live exactly while the mark it records stands (RFC 1
// §3.11). It takes the file's lock shared and creates no entry.
func (ix *Index) HoldMarked(id core.FileID, tag core.ShareTag, cut core.SnapshotCut) bool {
	var marked bool
	ix.fs.view(id, func(f *file) {
		marked = slices.ContainsFunc(f.holds, func(m HoldMark) bool { return m.Tag == tag && m.Cut == cut })
	})
	return marked
}

// BitDecided reports whether an offloaded or unmark record of id over e at
// version v still decides a bit: some piece the file holds or retains over
// e is at or below v, the pieces the rebuild's bit pass applies such a
// record to. Once none is, the record decides nothing a reopen would fold.
// It takes the file's lock shared and creates no entry.
func (ix *Index) BitDecided(id core.FileID, e core.Extent, v core.Version) bool {
	var decided bool
	ix.fs.view(id, func(f *file) {
		f.held.visit(e, func(p Piece) bool {
			decided = p.Version.Compare(v) <= 0
			return !decided
		})
		if decided {
			return
		}
		end := e.Off + e.Len
		decided = slices.ContainsFunc(f.retained.pieces, func(r Retained) bool {
			return r.Extent.Off < end && e.Off < r.Extent.Off+r.Extent.Len && r.Version.Compare(v) <= 0
		})
	})
	return decided
}

// oldestVersion returns the oldest content version the file holds or
// retains, and false when it holds nothing.
func (f *file) oldestVersion() (core.Version, bool) {
	var oldest core.Version
	any := false
	f.held.visit(whole, func(p Piece) bool {
		if !any || p.Version.Compare(oldest) < 0 {
			oldest, any = p.Version, true
		}
		return true
	})
	for _, r := range f.retained.pieces {
		if !any || r.Version.Compare(oldest) < 0 {
			oldest, any = r.Version, true
		}
	}
	return oldest, any
}

// Stamps returns a copy of id's stamps, in the order they were recorded. It
// takes the file's lock shared and creates no entry.
func (ix *Index) Stamps(id core.FileID) []Stamp {
	var out []Stamp
	ix.fs.view(id, func(f *file) { out = slices.Clone(f.stamps) })
	return out
}

// StampOf answers the cut of version v among stamps — the earliest-recorded
// stamp whose Through reaches v, the commit that made v exist — and false
// when none does: a version whose stamp was lost, refused or not yet
// recorded.
func StampOf(stamps []Stamp, v core.Version) (core.SnapshotCut, bool) {
	for _, s := range stamps {
		if v.Compare(s.Through) <= 0 {
			return s.Cut, true
		}
	}
	return 0, false
}
