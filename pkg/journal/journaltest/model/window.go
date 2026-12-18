package model

import (
	"errors"
	"fmt"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
)

// Lose applies one loss event the journal reported for a failed sync window:
// the records it names are dropped from what the journal holds, at once, and
// what they superseded is held again. A failed window drops exactly the
// unsynced content records of its segment, and each dropped piece is one
// event naming its extent and the version of its record.
//
// The model cannot see which records share a segment, so which of its
// unsynced writes and fills a window held is the journal's to say, through
// these events. Offloaded is checked against the dropped record's own bit, over
// bytes the file still holds, rather than the offloaded bit the file serves
// now, for a file the model still holds. What it checks is what the contract
// holds the journal to: a record that a Sync returned for is never lost, an
// event names bytes an unsynced record of that version holds, and no byte is
// lost twice. What the journal then serves is checked by Compare, byte by
// byte, so a record the journal dropped without an event, or an event for one
// it still serves, is seen there.
//
// A dropped record still counts in the file's change version, which a read
// reports and a stale fill is refused against: the journal does not lower it.
// The file is owed one report: the next Sync that names it returns the
// failure, even after the share's tag was forgotten, which drops the file's
// content and not what its writer is owed.
func (m *Model) Lose(ev journal.LossEvent) error {
	const op = "loss"
	f := m.files[ev.File]
	switch {
	case ev.Reason != journal.LossFailedWindow || ev.Synced:
		return m.misuse(op, ev.File, "a loss of reason %d, synced %t: the model decides failed windows only", ev.Reason, ev.Synced)
	case ev.Extent.Len <= 0:
		return m.mismatch(op, ev.File, "the journal reports an empty extent %s lost", fmtExtent(ev.Extent))
	}
	if held := m.forgotten[ev.File]; f == nil || !slices.ContainsFunc(f.recs, func(r *record) bool { return r.ver == ev.Version }) {
		var covered []extent
		for _, h := range held {
			if x, hit := intersect(h.ext, ev.Extent); hit && h.ver == ev.Version {
				covered = append(covered, x)
			}
		}
		if len(covered) > 0 {
			if got := merge(covered); len(got) != 1 || got[0] != ev.Extent {
				return m.mismatch(op, ev.File, "the journal reports %s at %v lost, but the forgotten file's unsynced write or fill at that version holds only %v: a byte is lost once, and only from a record that holds it", fmtExtent(ev.Extent), ev.Version, got)
			}
			// A forget drops a file from the index and not the records its segment
			// holds, so a window holding one drops it all the same, and the file is
			// owed the report as any other. The bytes are spent: a second event
			// for them is a byte lost twice.
			var rest []forgottenRec
			for _, h := range held {
				if h.ver != ev.Version {
					rest = append(rest, h)
					continue
				}
				if lo := (extent{Off: h.ext.Off, Len: min(end(h.ext), ev.Extent.Off) - h.ext.Off}); lo.Len > 0 {
					rest = append(rest, forgottenRec{h.ver, lo})
				}
				if hi := end(ev.Extent); end(h.ext) > hi {
					rest = append(rest, forgottenRec{h.ver, extent{Off: max(h.ext.Off, hi), Len: end(h.ext) - max(h.ext.Off, hi)}})
				}
			}
			m.forgotten[ev.File] = rest
			m.oweLoss(ev)
			return nil
		}
	}
	switch {
	case f == nil:
		return m.mismatch(op, ev.File, "the journal reports %s at %v lost, of a file the model never wrote", fmtExtent(ev.Extent), ev.Version)
	case ev.Share != f.tag:
		return m.mismatch(op, ev.File, "the journal reports %s at %v lost under share %d, the file's share is %d", fmtExtent(ev.Extent), ev.Version, ev.Share, f.tag)
	}
	var held, lossable []extent
	if ev.Offloaded {
		// A durable record survives a failed window, so bytes it holds over the
		// dropped record are not the dropped record's lost piece.
		for _, h := range m.current(ev.File).spans {
			held = append(held, h.ext)
			if !h.rec.durable {
				lossable = append(lossable, h.ext)
			}
		}
		if !coveredBy(ev.Extent, held) {
			return m.mismatch(op, ev.File, "the journal reports %s lost as offloaded, but the model does not hold those bytes", fmtExtent(ev.Extent))
		}
	}
	var recs []*record
	var covered []extent
	var durable *record
	var durableExtent extent
	for _, r := range f.recs {
		x, hit := intersect(r.ext, ev.Extent)
		if r.dropped || (r.kind != kindWrite && r.kind != kindFill) || len(r.data) == 0 || r.ver != ev.Version || !hit {
			recs = append(recs, r)
			continue
		}
		if r.durable {
			// A failed window drops unsynced records, whether their bytes are
			// also in the remote tier or not. A durable record at the same
			// extent and version is not the one the event names: a fill may have
			// re-placed the bytes there as a new unsynced record. Leave the
			// durable one and keep looking.
			if durable == nil {
				durable, durableExtent = r, x
			}
			recs = append(recs, r)
			continue
		}
		if ev.Offloaded && (!f.recordOffloaded(r, x) || !coveredBy(x, lossable)) {
			return m.mismatch(op, ev.File, "the journal reports %s lost as offloaded, but the model holds those bytes dirty", fmtExtent(ev.Extent))
		}
		lo, hi := int(x.Off-r.ext.Off), int(end(x)-r.ext.Off)
		if lo > 0 {
			recs = append(recs, r.piece(0, lo))
		}
		d := r.piece(lo, hi)
		d.dropped = true
		recs = append(recs, d)
		if hi < len(r.data) {
			recs = append(recs, r.piece(hi, len(r.data)))
		}
		covered = append(covered, x)
	}
	if len(covered) == 0 && durable != nil {
		return m.mismatch(op, ev.File, "the journal reports %s lost of a %s at %v that a Sync returned for: a window loses only what was not synced", fmtExtent(durableExtent), durable.kind, ev.Version)
	}
	if got := merge(covered); len(got) != 1 || got[0] != ev.Extent {
		return m.mismatch(op, ev.File, "the journal reports %s at %v lost, but the model holds an unsynced write or fill at that version only over %v: a byte is lost once, and only from a record that holds it", ev.Extent, ev.Version, got)
	}
	f.recs = recs
	m.oweLoss(ev)
	return nil
}

// recordOffloaded reports whether r's bytes inside x are all offloaded: a fill
// is offloaded by construction, and a write where a mark of its version covers
// the bytes.
func (f *file) recordOffloaded(r *record, x extent) bool {
	if r.kind == kindFill {
		return true
	}
	var marks []extent
	for _, mk := range f.recs {
		if mk.kind == kindMark && mk.ver == r.ver {
			marks = append(marks, mk.ext)
		}
	}
	return coveredBy(x, marks)
}

// forgottenRec is the version and extent of an unsynced write or fill of a
// forgotten file that no loss event has yet reported.
type forgottenRec struct {
	ver version
	ext extent
}

// owe makes the file owed the report of its failed window.
func (m *Model) owe(id fileID) {
	if m.unreported == nil {
		m.unreported = map[fileID]bool{}
	}
	m.unreported[id] = true
}

// oweLoss records a failed window against the state the journal was in when
// it failed: a SyncError before the read-only transition, a SyncError
// wrapping the refusal after it, or the bare refusal when an undone
// header-only record is named.
func (m *Model) oweLoss(ev journal.LossEvent) {
	if ev.ReadOnly {
		if m.roLosses == nil {
			m.roLosses = map[fileID]bool{}
		}
		m.roLosses[ev.File] = true
		return
	}
	m.owe(ev.File)
}

// forget keeps the versions of the unsynced writes and fills of f, a file a
// forget drops, for the loss events a failed window may still report of them.
func (m *Model) forget(f *file) {
	for _, r := range f.recs {
		if !r.durable && !r.dropped && (r.kind == kindWrite || r.kind == kindFill) && len(r.data) > 0 {
			if m.forgotten == nil {
				m.forgotten = map[fileID][]forgottenRec{}
			}
			m.forgotten[f.id] = append(m.forgotten[f.id], forgottenRec{r.ver, r.ext})
		}
	}
}

// unreportedAmong returns the files among ids whose failed window no Sync has
// yet reported, in the order of ids, that share tag may name.
func (m *Model) unreportedAmong(tag shareTag, ids []fileID) []fileID {
	return m.owedAmong(m.unreported, tag, ids)
}

// roAmong returns the files among ids whose read-only-failed window no Sync
// has reported, in the order of ids, that share tag may name.
func (m *Model) roAmong(tag shareTag, ids []fileID) []fileID {
	return m.owedAmong(m.roLosses, tag, ids)
}

// owedAmong returns the files of set among ids, in their order, that share
// tag may name: not a file another share holds.
//
// decision: a file another share wrote but that holds nothing may be claimed
// again, as the claim rule lets any share write it, and a Sync through any
// share that names it is owed the report. Which of the two answers the
// journal gives is its own: once the file's entry settles away — no held
// content, no marker, no noted segment, no retained extent — no tag is left
// and its tag check passes any share, while a segment still noting the file
// keeps the entry tag-only and the journal refuses the other share with
// ErrOtherShare, which Sync's own rule accepts before this one runs. The
// report itself is per file, never per share. Overturned if the journal
// reports a failed window per share rather than per file.
func (m *Model) owedAmong(set map[fileID]bool, tag shareTag, ids []fileID) []fileID {
	var out []fileID
	for _, id := range ids {
		if f := m.files[id]; set[id] && (f == nil || f.tag == tag || !f.holdsAnything()) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// reported judges a Sync of ids through tag that returned err, for the files
// owed a report. The next Sync naming a file whose window failed returns the
// failure and names it, once: the Sync after it reports only what happened
// since, and a file the window did not hold is not told. So a Sync returns a
// SyncError naming exactly the files among its own that are owed one, or none
// when none is. A Sync that fails marks nothing durable, since what it
// returned does not say which of its files a sync reached.
func (m *Model) reported(tag shareTag, ids []fileID, err error) (failed bool, mis error) {
	const op = "sync"
	owed := m.unreportedAmong(tag, ids)
	ro := m.roAmong(tag, ids)
	var se *journal.SyncError
	switch {
	case err == nil && (len(owed) > 0 || len(ro) > 0):
		who := owed
		if len(who) == 0 {
			who = ro
		}
		return false, m.mismatch(op, who[0], "returned success, but the sync window of the file's writes failed and no Sync has reported it: the next Sync naming the file must")
	case err == nil:
		return false, nil
	case !errors.As(err, &se) || !errors.Is(err, journal.ErrSyncFailed):
		if !errors.As(err, &se) && m.refusedReadOnly(err) && len(owed) == 0 && m.readOnlyUndone(ids) {
			// RFC 1 §5.4: a Sync that waits on a header-only record the
			// read-only transition undid answers the bare refusal, and a
			// window that transition failed is reported by it.
			for _, id := range ids {
				delete(m.roLosses, id)
			}
			return true, nil
		}
		return false, m.mismatch(op, fileID{}, "returned %v, which the model has no rule for: no other share holds a file named, and a failed window is reported as a SyncError", err)
	case len(owed) == 0 && len(ro) == 0:
		return true, m.mismatch(op, fileID{}, "returned %v, but no file it names lost a write to a failed window", err)
	case len(owed) == 0 && !errors.Is(err, journal.ErrJournalReadOnly):
		return true, m.mismatch(op, ro[0], "returned %v, but the file's window was failed by the read-only transition, whose report is the bare refusal", err)
	}
	marked := slices.Clone(owed)
	for _, id := range ro {
		if !slices.Contains(marked, id) {
			marked = append(marked, id)
		}
	}
	named := slices.Clone(se.Files)
	for _, id := range marked {
		at := slices.Index(named, id)
		if at < 0 {
			return true, m.mismatch(op, id, "returned a SyncError that omits the file, whose window failed and was not yet reported: it names %d files", len(se.Files))
		}
		named = slices.Delete(named, at, at+1)
	}
	if len(named) > 0 {
		return true, m.mismatch(op, named[0], "returned a SyncError naming the file, which lost no write to a failed window or was already told")
	}
	for _, id := range owed {
		delete(m.unreported, id)
	}
	for _, id := range ids {
		delete(m.roLosses, id)
	}
	return true, nil
}

// readOnlyUndone reports whether any of ids holds a header-only record the
// read-only transition could have undone, or a forget dropped one that could.
//
// decision: a header-only record counts while the model has not seen it
// synced, though a seal or the sync timer may have synced it unasked, so the
// journal's bare refusal is taken as its word. Overturned if the journal
// answers it for a file whose header-only records were all synced.
func (m *Model) readOnlyUndone(ids []fileID) bool {
	for _, id := range ids {
		if m.forgottenUndone[id] || hasUndoable(m.files[id]) {
			return true
		}
	}
	return false
}

// hasUndoable reports whether f holds a header-only record the model has not
// seen synced: a content record is failed, not undone, a superseded cut's
// records are loss records, which the transition leaves standing, and an
// unrecorded mark was never written.
func hasUndoable(f *file) bool {
	if f == nil {
		return false
	}
	for _, r := range f.recs {
		if r.durable || r.dropped || r.unrecorded {
			continue
		}
		switch r.kind {
		case kindWrite, kindFill, kindSuperseded:
		default:
			return true
		}
	}
	return false
}

// IndexPiece is one held or retained entry of the journal's index: its file,
// the version and extent of its content, and whether its record is synced, so
// that no failure can take it.
type IndexPiece struct {
	File    journal.FileID
	Version journal.Version
	Extent  journal.Extent
	Synced  bool
}

// readOnlyOwed returns what a read-only journal, whose index pieces are
// given, still owes the model before the two can be compared, or "" when it
// owes nothing: a piece whose record is not synced, which the journal's
// read-only pass has yet to fail, or a byte the model holds of an unsynced
// write or fill that no piece of that version holds any more, whose loss the
// journal has yet to report.
//
// decision: a record the model took as unsynced that the journal synced
// unasked, by a seal or its timer, owes nothing: its index entries lie below
// their segment's synced point, the figure the read-only pass reads to choose
// what it fails (SegmentInfo.SyncedThrough), so no loss is due for it and the
// model keeps it held. Overturned if the read-only pass ever fails a record
// its segment's synced point covers.
func (m *Model) readOnlyOwed(pieces []IndexPiece) string {
	held := map[journal.FileID]map[version][]extent{}
	for _, p := range pieces {
		if !p.Synced {
			return fmt.Sprintf("file %x: the index still holds %s at %s, past its segment's synced point, which a read-only journal fails", p.File.Bytes(), fmtExtent(p.Extent), fmtVersion(p.Version))
		}
		if held[p.File] == nil {
			held[p.File] = map[version][]extent{}
		}
		held[p.File][p.Version] = append(held[p.File][p.Version], p.Extent)
	}
	for _, id := range sortedIDs(m) {
		f := m.files[id]
		if f.unresolved {
			continue
		}
		for _, s := range derive(f, all).spans {
			r := s.rec
			if r.durable || (r.kind != kindWrite && r.kind != kindFill) {
				continue
			}
			for off := s.ext.Off; off < end(s.ext); off++ {
				if !slices.ContainsFunc(held[id][r.ver], func(e extent) bool { return covers(e, off) }) {
					return fmt.Sprintf("file %x: byte %d, held by an unsynced %s at %s, is in no index entry of that version and no loss event names it", id.Bytes(), off, r.kind, fmtVersion(r.ver))
				}
			}
		}
	}
	return ""
}
