package model

import (
	"context"
	"errors"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
)

// enter checks the part every appending call shares: the model is not between
// a crash and its resolution, and the file's share allows the call. It returns
// the file, nil when the model has never seen it, and whether the call took
// effect. A call refused with ErrOtherShare, where that refusal is allowed,
// returns a nil mismatch and proceed false.
//
// decision: a refusal with ErrOtherShare is required while the file holds an
// extent or a marker under another share's tag, and allowed but not required
// once it holds neither: the journal keeps a file's tag while any segment
// holds a record of it, which the caller cannot see, so a call after the last
// record went may claim the file afresh or be refused. Require the refusal for
// longer if the journal ever reports when a file's last record leaves.
func (m *Model) enter(op string, tag shareTag, id fileID, err error) (f *file, proceed bool, mis error) {
	if mis := m.known(op, id); mis != nil {
		return nil, false, mis
	}
	f = m.files[id]
	other := f != nil && f.tag != tag
	if errors.Is(err, journal.ErrOtherShare) {
		if !other {
			return nil, false, m.mismatch(op, id, "refused with ErrOtherShare, but no other share holds the file")
		}
		return f, false, nil
	}
	if other && err == nil && f.holdsAnything() {
		return nil, false, m.mismatch(op, id, "accepted through share %d a file share %d holds", tag, f.tag)
	}
	return f, err == nil, nil
}

// claim returns the file, created if new, as belonging to tag: a call that
// appends a record of a file with no tag claims it.
func (m *Model) claim(f *file, tag shareTag, id fileID) *file {
	if f == nil {
		f = &file{id: id}
		m.files[id] = f
	}
	f.tag = tag
	return f
}

// issue checks a version the journal assigned: it exceeds every version issued
// before it, every version on disk, a fill's included, and the floor of the
// last reopen.
func (m *Model) issue(op string, id fileID, v version) error {
	if m.limited && v.Compare(m.limit) >= 0 {
		return m.mismatch(op, id, "assigned version %v, at or above the version limit %v: no version is issued there", v, m.limit)
	}
	if bound := m.Issued(); v.Compare(bound) <= 0 {
		return m.mismatch(op, id, "assigned version %v, not above %v, the highest version issued, on disk or in the floor: every version assigned must exceed them", v, bound)
	}
	m.issued = v
	m.maxSeen = maxVersion(m.maxSeen, v)
	// The first version issued after a crash bounds every record that crash
	// left uncertain: it exceeds every version on disk, so a record at or
	// above it did not survive. The bound outlives later crashes.
	for _, f := range m.files {
		for _, r := range f.recs {
			if r.uncertain && r.bound == (version{}) {
				r.bound = v
			}
		}
	}
	return nil
}

// cancelled reports whether err is a context's error: the journal checks a
// call's context before any refusal and any change, so a call that returns
// one changed nothing.
//
// decision: a call answered with a context's error is taken as having changed
// nothing, whatever the context was. The model never sees the caller's
// context, so a journal returning that error for a context that had not ended
// passes here; the caller, which holds the context, is the one to check it.
// Take the context into the model's operations if a caller ever needs the
// model to check it instead.
func cancelled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// readOnlyAnswer judges the answer of an appending call against the
// journal's read-only state, once the call's earlier refusals were judged:
// refused as read-only, it records the journal as read-only and, but for
// DropOlder's in-memory cut, the call changed nothing; accepted once the
// journal is read-only, it is a mismatch. It returns done when the answer is
// judged, with the mismatch if any.
//
// decision: the model takes the journal's word for the moment it turns
// read-only, and requires the refusal of every appending call from then on.
// The journal enters the state when a stream stops: a failure ends a segment
// that followed one a failure ended before any sync of it succeeded, a second
// segment in a row, or a write meets a read-only device, which no target
// injects. The entry is one-way until the journal is closed and opened again,
// whatever the restart, so Reopen clears it. Which segment a failure ends,
// and whether a roll left the one before it ended, is the journal's
// scheduling, which no caller sees, so the model cannot say when the entry
// comes. Predict it if the journal ever exposes a stream's stop to its caller.
func (m *Model) readOnlyAnswer(op string, id fileID, err error) (done bool, mis error) {
	switch {
	case m.refusedReadOnly(err):
		return true, nil
	case err == nil && m.readOnly:
		return true, m.mismatch(op, id, "accepted after the journal went read-only: it refuses every appending call until it is opened again")
	}
	return false, nil
}

// refusedReadOnly reports whether err is the journal's read-only refusal, and
// records the journal as read-only when it is.
func (m *Model) refusedReadOnly(err error) bool {
	if errors.Is(err, journal.ErrJournalReadOnly) {
		m.readOnly = true
		m.marksUnrecorded = true
		return true
	}
	return false
}

func unexpected(m *Model, op string, id fileID, err error) error {
	return m.mismatch(op, id, "returned %v, which the model has no rule for", err)
}

// WriteAt applies a write of p at off through share tag, to which the journal
// returned v and err.
//
// A zero-length write may be accepted or refused with ErrZeroLength; accepted,
// it holds nothing, is not counted as a change of the file and answers the
// zero version.
func (m *Model) WriteAt(tag shareTag, id fileID, off int64, p []byte, mtime int64, v version, err error) error {
	return m.writeAt(m.heldVersions(), tag, id, off, p, mtime, v, err)
}

// writeAt is WriteAt for a write that may not spend held versions: the
// versions open reservations hold, or none for a write through one of them.
func (m *Model) writeAt(held uint64, tag shareTag, id fileID, off int64, p []byte, mtime int64, v version, err error) error {
	const op = "write"
	if cancelled(err) {
		return m.known(op, id)
	}
	f, proceed, mis := m.enter(op, tag, id, err)
	switch {
	case mis != nil:
		return mis
	case errors.Is(err, journal.ErrOtherShare):
		return nil
	case len(p) == 0 && (err == nil || errors.Is(err, journal.ErrZeroLength)):
		// Accepted, a zero-length write appends nothing and draws no version,
		// so nothing of its answer is applied; the journal returns exactly
		// the zero version for it, and any other version is a mismatch: a
		// caller might record it as this no-op's content version, so the
		// answer drew a version for a write that changed nothing.
		// Refused with ErrZeroLength it changes nothing either, and its
		// version is not checked, as no refused call's is.
		if err == nil && v.Compare(version{}) != 0 {
			return m.mismatch(op, id, "returned version %v for a zero-length write, not the zero version: no version is drawn for it", v)
		}
		return nil
	}
	if done, mis := m.readOnlyAnswer(op, id, err); done {
		return mis
	}
	switch {
	case len(p) > 0 && limitRefused(err):
		_, mis := m.versionAnswer(op, id, err, held, 1)
		return mis
	case !proceed:
		return unexpected(m, op, id, err)
	}
	if _, err := m.versionAnswer(op, id, nil, held, 1); err != nil {
		return err
	}
	if err := m.issue(op, id, v); err != nil {
		return err
	}
	f = m.claim(f, tag, id)
	m.append(f, &record{kind: kindWrite, ext: extent{Off: off, Len: int64(len(p))}, ver: v, data: slices.Clone(p), mtime: mtime})
	return nil
}

// Sync applies a Sync of ids through share tag, to which the journal returned
// err. Returned nil, every operation on those files that returned before it is
// durable. A Sync naming a file whose sync window failed returns that failure
// once, and makes nothing durable; any other error is one the model has no rule
// for.
func (m *Model) Sync(tag shareTag, ids []fileID, err error) error {
	const op = "sync"
	for _, id := range ids {
		if mis := m.known(op, id); mis != nil {
			return mis
		}
	}
	if cancelled(err) {
		// It stopped waiting, not the sync: the files may or may not be
		// durable, as they were before it.
		return nil
	}
	// Sync names files, so it is refused with ErrOtherShare, as every call
	// naming one is, when another share holds one of them.
	refused := errors.Is(err, journal.ErrOtherShare)
	for _, id := range ids {
		f := m.files[id]
		switch other := f != nil && f.tag != tag; {
		case other && refused:
			return nil
		case other && f.holdsAnything():
			return m.mismatch(op, id, "synced through share %d a file share %d holds", tag, f.tag)
		}
	}
	if failed, mis := m.reported(tag, ids, err); mis != nil || failed {
		// The Sync whose window failure stops a stream reports the window
		// with the read-only refusal as its cause.
		if mis == nil {
			m.refusedReadOnly(err)
		}
		return mis
	}
	for _, id := range ids {
		f := m.files[id]
		if f == nil || f.tag != tag {
			continue
		}
		for _, r := range f.recs {
			// A later sync never covers a write a failed window dropped, a
			// record the journal never wrote, or a mark an offload report
			// made while the journal was turning read-only, which may have
			// set its bit in memory alone.
			r.durable = r.durable || (!r.dropped && !r.unrecorded && (!m.marksUnrecorded || r.kind != kindMark))
		}
	}
	return nil
}

// known returns why the model cannot take a call on file id now: it is
// between a crash and its reopen, or a crash left the file's state unknown
// until Compare finds it.
func (m *Model) known(op string, id fileID) error {
	if m.crashed {
		return m.misuse(op, id, "called between Crash and Reopen")
	}
	if f := m.files[id]; f != nil && f.unresolved {
		return m.misuse(op, id, "called on a file a crash left unknown; Compare its share first")
	}
	return nil
}

// Fill applies a fill of p at off at version v through share tag, made with
// the change version asOf a read returned, to which the journal returned err.
//
// The refusal is decided against the file's change version: newer than asOf,
// Fill must refuse with ErrStaleFill; asOf at or above every version issued,
// it must not; anywhere between, it may, because floor buckets are coarse and
// start at the highest version on disk after a reopen. Accepted, it holds the
// sub-extents absent at the call, offloaded, at version v.
func (m *Model) Fill(tag shareTag, id fileID, off int64, p []byte, asOf, v version, err error) error {
	const op = "fill"
	if cancelled(err) {
		return m.known(op, id)
	}
	f, proceed, mis := m.enter(op, tag, id, err)
	switch {
	case mis != nil:
		return mis
	case errors.Is(err, journal.ErrOtherShare):
		return nil
	case len(p) == 0 && (err == nil || errors.Is(err, journal.ErrZeroLength)):
		return nil
	}

	st := m.current(id)
	mustRefuse := st.change.Compare(asOf) > 0
	mustAccept := asOf.Compare(maxVersion(m.maxSeen, m.floor)) >= 0
	switch {
	case errors.Is(err, journal.ErrStaleFill):
		if mustAccept {
			return m.mismatch(op, id, "refused as stale a fill as of %v, at or above every version issued", asOf)
		}
		return nil
	case m.refusedReadOnly(err):
		// The journal judges a fill stale before it asks whether it is
		// read-only.
		if mustRefuse {
			return m.mismatch(op, id, "refused as read-only a fill as of %v of a file changed at %v: a stale fill is refused as stale first", asOf, st.change)
		}
		return nil
	case !proceed:
		return unexpected(m, op, id, err)
	case mustRefuse:
		return m.mismatch(op, id, "accepted a fill as of %v of a file changed at %v: a stale fill must be refused", asOf, st.change)
	}

	if r := droppableAbove(f, extent{Off: off, Len: int64(len(p))}, v); r != nil {
		return m.misuse(op, id, "fill at %v below a %s at %v over its bytes, which the model does not decide; fill at or above it", v, r.kind, r.ver)
	}
	// A fill with nothing to place appends nothing, so the journal accepts
	// it without asking whether it is read-only.
	if m.readOnly && fillsSomething(f, st, off, int64(len(p)), v) {
		return m.mismatch(op, id, "accepted a fill with bytes to place after the journal went read-only: it refuses every appending call until it is opened again")
	}

	f = m.claim(f, tag, id)
	for i := 0; i < len(p); {
		if _, held := st.cells()[off+int64(i)]; held {
			i++
			continue
		}
		j := i
		for j < len(p) {
			if _, held := st.cells()[off+int64(j)]; held {
				break
			}
			j++
		}
		m.append(f, &record{kind: kindFill, ext: extent{Off: off + int64(i), Len: int64(j - i)}, ver: v, data: slices.Clone(p[i:j])})
		m.maxSeen = maxVersion(m.maxSeen, v)
		i = j
	}
	return nil
}

// Truncate applies a truncate to size through share tag, to which the journal
// returned v and err. It stops holding every byte at or beyond size below v,
// and leaves a marker over [size, end of file).
func (m *Model) Truncate(tag shareTag, id fileID, size int64, v version, err error) error {
	return m.remove("truncate", kindTruncate, tag, id, extent{Off: size, Len: toEnd(size)}, v, err)
}

// Deallocate applies a deallocate of e through share tag, to which the journal
// returned v and err. A zero-length e must be refused with ErrZeroLength.
func (m *Model) Deallocate(tag shareTag, id fileID, e extent, v version, err error) error {
	return m.remove("deallocate", kindDeallocate, tag, id, e, v, err)
}

// CloneTarget applies a clone target of spec through share tag, to which the
// journal returned v and err. It stops holding (spec.DstOff, spec.Len) below
// v as Deallocate does, and its marker keeps spec. A zero-length spec must be
// refused with ErrZeroLength.
//
// decision: the model decides only the specs a caller can make well-formed,
// the shapes the journal refuses with ErrInvalidExtent (a negative offset, an
// overflowing end, an AsOf carrying an epoch) are not driven, and neither the
// source nor its share is looked up: the journal keeps the spec for the
// engine to resume the clone from and never reads the source itself. Drive
// those refusals here if a caller ever builds a spec the journal can refuse.
func (m *Model) CloneTarget(tag shareTag, id fileID, spec journal.CloneSpec, v version, err error) error {
	return m.removeSpec("clone target", kindCloneTarget, tag, id, extent{Off: spec.DstOff, Len: spec.Len}, spec, v, err)
}

// Delete applies a delete through share tag, to which the journal returned v
// and err. It stops holding every byte of the file below v.
func (m *Model) Delete(tag shareTag, id fileID, v version, err error) error {
	return m.remove("delete", kindDelete, tag, id, extent{Off: 0, Len: toEnd(0)}, v, err)
}

// remove applies a removal. A removal is durable on return and never gated on
// the offloaded bit.
func (m *Model) remove(op string, kind recordKind, tag shareTag, id fileID, e extent, v version, err error) error {
	return m.removeSpec(op, kind, tag, id, e, journal.CloneSpec{}, v, err)
}

// removeSpec is remove for a removal that may carry a clone target's spec.
func (m *Model) removeSpec(op string, kind recordKind, tag shareTag, id fileID, e extent, spec journal.CloneSpec, v version, err error) error {
	if cancelled(err) {
		return m.known(op, id)
	}
	f, proceed, mis := m.enter(op, tag, id, err)
	zero := (kind == kindDeallocate || kind == kindCloneTarget) && e.Len == 0
	switch {
	case mis != nil:
		return mis
	case errors.Is(err, journal.ErrOtherShare):
		return nil
	case zero && errors.Is(err, journal.ErrZeroLength):
		return nil
	}
	// decision: a removal refused as read-only is taken as having changed
	// nothing. The journal also answers that refusal from a removal's own
	// durability wait, after its record was appended and applied, and its
	// index then keeps the removal's cut and marker until it undoes such
	// records. A removal meets that only when the journal turns read-only
	// during the removal's own wait, which takes a storage failure inside the
	// removal's call; the model-based targets fail storage only inside a
	// Sync or a write of their own handles, so no sequence reaches it. Decide
	// that answer as the removal kept if a target ever fails storage inside a
	// removal, or drop this once the journal undoes the record.
	if !zero {
		if done, mis := m.readOnlyAnswer(op, id, err); done {
			return mis
		}
	}
	switch {
	case !zero && limitRefused(err):
		_, mis := m.versionAnswer(op, id, err, m.heldVersions(), 1)
		return mis
	case !proceed:
		return unexpected(m, op, id, err)
	case zero:
		return m.mismatch(op, id, "accepted a zero-length extent")
	}
	if _, err := m.versionAnswer(op, id, nil, m.heldVersions(), 1); err != nil {
		return err
	}
	if err := m.issue(op, id, v); err != nil {
		return err
	}
	f = m.claim(f, tag, id)
	m.append(f, &record{kind: kind, ext: e, ver: v, clone: spec, durable: true})
	return nil
}

// Forget applies a forget of tag that the journal accepted: every file the tag
// claims is dropped whole, its records and its markers with it, and so is the
// offer running on it. Nothing is left to settle and Since never reports the
// drop, so the model keeps nothing of the file; a later call claims it afresh.
// The forget is durable on return, so a crash after it brings nothing back.
// It returns the files dropped.
func (m *Model) Forget(tag shareTag) []fileID {
	var dropped []fileID
	for id, f := range m.files {
		if f.tag == tag {
			dropped = append(dropped, id)
			if hasUndoable(f) {
				if m.forgottenUndone == nil {
					m.forgottenUndone = map[fileID]bool{}
				}
				m.forgottenUndone[id] = true
			}
			m.forget(f)
			delete(m.files, id)
			delete(m.offers, id)
		}
	}
	return dropped
}

// DropOlder applies a DropOlder through share tag, to which the journal
// answered err: the held content of e strictly below below stops being held,
// markerless, and Since never yields it — no client wrote it away, metadata
// holds newer content under it (RFC 1 section 3.3). The call draws no version
// and settles nothing, so the model applies it as a cut record below below
// alone. A read-only journal drops in memory alone, so its cut is
// unrecorded.
func (m *Model) DropOlder(tag shareTag, id fileID, e extent, below version, err error) error {
	if cancelled(err) {
		return m.known("drop older", id)
	}
	f, proceed, mis := m.enter("drop older", tag, id, err)
	switch {
	case mis != nil:
		return mis
	case errors.Is(err, journal.ErrOtherShare):
		return nil
	case e.Len == 0 && errors.Is(err, journal.ErrZeroLength):
		return nil
	case e.Len == 0:
		return m.mismatch("drop older", id, "accepted a zero-length extent")
	}
	// decision: the model's targets gate their faults to Sync and WriteAt
	// steps, so no failure lands inside a DropOlder and the journal cannot
	// turn read-only part-way through one: the cut is wholly unrecorded.
	// Overturned by a target that can fail a DropOlder's own appends or syncs.
	unrecorded := false
	if done, mis := m.readOnlyAnswer("drop older", id, err); done {
		if mis != nil {
			return mis
		}
		unrecorded = true
	} else if !proceed {
		return unexpected(m, "drop older", id, err)
	}
	f = m.claim(f, tag, id)
	m.append(f, &record{kind: kindSuperseded, ext: e, ver: below, durable: !unrecorded, unrecorded: unrecorded})
	return nil
}

// Reconciled appends loss records, so a read-only journal refuses it.
func (m *Model) Reconciled(err error) error {
	const op = "reconciled"
	if done, mis := m.readOnlyAnswer(op, fileID{}, err); done {
		return mis
	}
	if err != nil {
		return m.mismatch(op, fileID{}, "returned %v", err)
	}
	return nil
}

// Settle applies the caller's statement that metadata has recorded every
// removal of file id at or below v: their markers are dropped. Settling is not
// persisted, so a crash brings the markers back. The journal's Settle returns
// nothing; an error here is the model's, for a file whose state it does not
// know yet.
func (m *Model) Settle(tag shareTag, id fileID, v version) error {
	if mis := m.known("settle", id); mis != nil {
		return mis
	}
	f := m.files[id]
	if f == nil || f.tag != tag {
		return nil
	}
	for _, r := range f.recs {
		if r.kind.removal() && r.ver.Compare(v) <= 0 {
			r.settled = true
		}
	}
	return nil
}

// fillsSomething reports whether a fill of n bytes at off at version v
// certainly places content: one of its bytes is held by nothing, and no
// removal marker above v covers it, neither a live one nor a settled one a
// crash may have brought back.
func fillsSomething(f *file, st *fileState, off, n int64, v version) bool {
	for at := off; at < off+n; at++ {
		if _, held := st.cells()[at]; held {
			continue
		}
		masked := f != nil && slices.ContainsFunc(f.recs, func(r *record) bool {
			return (r.hasMarker() || r.markerOptional) && r.ver.Compare(v) > 0 && covers(r.ext, at)
		})
		if !masked {
			return true
		}
	}
	return false
}

func changeKind(k recordKind) journal.ChangeKind {
	switch k {
	case kindTruncate:
		return journal.ChangeTruncate
	case kindDeallocate:
		return journal.ChangeDeallocate
	case kindDelete:
		return journal.ChangeDelete
	case kindCloneTarget:
		return journal.ChangeCloneTarget
	}
	return journal.ChangeWrite
}

// droppableAbove returns a record over e with a version above v that the
// running journal no longer keeps in its index, nil when there is none: a
// release, which leaves no marker, or a removal whose marker was settled,
// including one whose marker did not come back after a crash.
//
// decision: a fill never carries a version below a release, a settled
// removal or a DropOlder cut over its bytes. The running journal fills every
// sub-extent its index holds nothing for, so it holds such a fill; after a
// restart the record's precedence hides it again, or repack has dropped the
// record, so the model does not decide it. A fill carries its ref's version:
// a release's content was offloaded at the released version, and a DropOlder
// cut says metadata holds newer content, so a caller never fetches an older
// ref there. Model the index apart from the records if one ever does.
func droppableAbove(f *file, e extent, v version) *record {
	if f == nil {
		return nil
	}
	for _, r := range f.recs {
		if _, ok := intersect(r.ext, e); !ok || r.ver.Compare(v) <= 0 {
			continue
		}
		if r.kind == kindRelease || r.kind == kindSuperseded || r.kind.removal() && r.settled {
			return r
		}
	}
	return nil
}
