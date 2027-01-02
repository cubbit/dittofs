package reclaim

import (
	"maps"
	"math"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// Covered returns the extent rec's record covers, spelled the way the drop
// query keeps its ranges: a truncate covers everything past the size its
// header names, a delete the whole file, and every other kind the header's
// own extent. A header-only rec for a truncate or delete carries the length 0
// the format spells those removals with, which alone would cover no byte and
// every drop test on one would trivially pass. A loss of one carries its
// dropped record's header, length 0 included, so it covers what that covers.
func Covered(rec Rec) core.Extent {
	switch rec.Kind {
	case format.KindTruncate:
		return core.Extent{Off: rec.Ext.Off, Len: math.MaxInt64 - rec.Ext.Off}
	case format.KindDelete:
		return core.Extent{Off: 0, Len: math.MaxInt64}
	case format.KindLoss:
		if rec.Ext.Len == 0 {
			return core.Extent{Off: rec.Ext.Off, Len: math.MaxInt64 - rec.Ext.Off}
		}
		return rec.Ext
	default:
		return rec.Ext
	}
}

// Droppable answers whether rec's record can be dropped: dropped as dead
// weight by a repack pass, its count released by the re-test; false means
// the record still stands for something on disk and its segment is held by
// counting it. The answer reads the index and the tracker's registries only,
// never a segment, and compares by the pair the drop query keeps — version
// then sequence, per extent and per file — never by sequence alone, never
// against the whole file, never against the journal-wide lowest pair:
//
//   - a truncate, deallocate, delete or clone target record is droppable
//     once its removal marker is settled and nothing it may still outrank
//     remains in another segment;
//   - a release record is droppable once nothing it may still outrank
//     remains, and so is a synced loss whose reason is a superseding record,
//     which left no marker;
//   - another synced loss is droppable once Settle has covered its marker
//     — the marker its own version left — beside outranking nothing;
//   - an unsynced loss reaches only the record it names, so it is droppable
//     exactly when no live registration of the file carries the sequence
//     number it names and nothing it can outrank remains either;
//   - a stamp record is droppable once no version of its file at or below
//     its Through is held or retained;
//   - a hold record is droppable once the mark it records — its cut, under
//     its tag, on its file — no longer stands;
//   - an unhold record is droppable once every other segment a hold record
//     of its cut was registered in has left the journal, its unlink durable;
//   - an offloaded or unmark record is droppable once no piece of its file
//     over its extent, held or retained, is at or below its version;
//   - a reconcile record is droppable once a settling reconciled record
//     above it is durable; a reconciled record that names no range once
//     every segment a reconcile record below it sat in has left the disk
//     with its unlink or recycle durable, and one that names a range once
//     its range's segment has (RFC 1 §7.2);
//   - every other kind is never droppable.
//
// An unknown kind is never droppable either: what the tracker cannot name it
// keeps, the safe direction of a removal kept too long.
//
// It takes the registry lock for every kind, the forget and unsynced-loss
// rules read registries it guards; the re-test, which holds that lock across
// its walk, reaches the same answer through droppableLocked.
func (t *Tracker) Droppable(rec Rec) bool {
	t.rm.Lock()
	defer t.rm.Unlock()
	return t.droppableLocked(rec)
}

// hasLiveHeader reports whether seg holds a registered record a pass would
// carry: one Droppable does not answer for. A segment whose registrations are
// all droppable can be sealed and reclaimed without copying, so it does not
// hold a zero-scope seal back; one with a live record does, since the
// selector treats a live header-only record as live and would copy it into
// another repack segment every pass.
//
// ponytail: holds rm while copying the segment's files and walking each
// file's records in every segment so the droppable answers stay consistent;
// a file whose records fill a full headroom segment (~65k) blocks
// registrations and re-tests for that walk. Upgrade to a per-segment map of
// live registrations when a zero-scope pass on a full headroom segment shows
// here in a profile.
func (t *Tracker) hasLiveHeader(seg core.SegmentID) bool {
	t.rm.Lock()
	defer t.rm.Unlock()
	st := t.stateOf(seg)
	if st == nil {
		return false
	}
	st.mu.Lock()
	if len(st.files) == 0 {
		st.mu.Unlock()
		return false
	}
	files := make([]core.FileID, 0, len(st.files))
	for f := range st.files {
		files = append(files, f)
	}
	st.mu.Unlock()
	for _, f := range files {
		for rec := range t.recs[f] {
			if rec.Seg == seg && !t.droppableLocked(rec) {
				return true
			}
		}
	}
	return false
}

// droppableLocked is Droppable with the registry lock held by the caller, so
// the re-test's walk can ask after each record without taking the lock a
// second time.
//
// The per-kind reach below is mirrored by recovery.cutsCopiedWhole, which
// keeps a record whose bytes an emptying copies whole: a kind added here
// needs its guard there too.
func (t *Tracker) droppableLocked(rec Rec) bool {
	if t.forgetCoversLocked(rec) {
		return true
	}
	e := Covered(rec)
	switch rec.Kind {
	case format.KindTruncate, format.KindDeallocate, format.KindDelete, format.KindCloneTarget:
		return t.ix.MarkerSettled(rec.File, rec.Pair.Version) &&
			!t.ix.MayOutrank(rec.File, rec.Seg, e, rec.Pair)
	case format.KindRelease:
		return !t.ix.MayOutrank(rec.File, rec.Seg, e, rec.Pair)
	case format.KindLoss:
		if !rec.Synced {
			// An unsynced loss reaches only the record it names, by its
			// sequence number, wherever that record sits, so it is
			// droppable once nothing holds that record: no live
			// registration of the file carries the named number — the
			// records the segments hold of the file are the tracker's own
			// registrations, and the record the loss named was one of the
			// file's — and no holder of the loss's own presence marks
			// remains — the open-time answer to the same question, a
			// registry entry that holds nothing by itself — and once
			// nothing else it can outrank remains either.
			//
			// decision: the registry is trusted only beside an outranking
			// guard, and the answer fails closed on both. The registry
			// knows every record to answer the reach of the loss only if
			// every path that appends a record registers it — the open-time
			// registration of a rebuild's records included — and nothing
			// proves that yet, so a named record the registry never heard
			// of would turn the loss droppable while its bytes are still on
			// disk, and a crash would resurrect a record the loss says is
			// gone. The MayOutrank guard bounds that failure: a lower-pair
			// record of the file overlapping the loss's extent in another
			// segment keeps the loss whatever the registry says, and an
			// unregistered record can only be one more record below the
			// loss's pair inside its extent that the guard keeps the loss
			// for. Overturned by the registration being proven complete —
			// every append path registering, with a check that fails when
			// one does not — after which the guard only costs headroom and
			// may go.
			for r := range t.recs[rec.File] {
				if r.Seq == rec.Named {
					return false
				}
			}
			if len(t.marks[rec]) > 0 {
				return false
			}
			return !t.ix.MayOutrank(rec.File, rec.Seg, e, rec.Pair)
		}
		if rec.Superseded {
			return !t.ix.MayOutrank(rec.File, rec.Seg, e, rec.Pair)
		}
		return t.ix.MarkerSettled(rec.File, rec.Pair.Version) &&
			!t.ix.MayOutrank(rec.File, rec.Seg, e, rec.Pair)
	case format.KindStamp:
		// A stamp record is live while its stamp has a reader: a version
		// of the file at or below its Through, held or retained (RFC 1
		// §7.2). Once none is left no offer reads its cut, and the record
		// drops with its segment.
		return !t.ix.StampLive(rec.File, rec.Pair.Version)
	case format.KindForget:
		// A pending forget is never droppable: its Forget call has not
		// returned durable, so it may still fail and cannot be relied on
		// to cover what an older forget covers. Once complete, a forget
		// record is droppable exactly when its snapshot is gone: no
		// segment holding records of its tag below it remains in the set.
		// A record never registered with a snapshot — an empty one, or a
		// plain Register of one — answers droppable at once, and drops at
		// the next event of its file like any record registered already
		// droppable.
		if t.forgetPending[rec] {
			return false
		}
		return len(t.forgets[rec]) == 0
	case format.KindHold:
		// A hold record is live while its mark stands (RFC 1 §3.11). The
		// mark leaves only once an unhold of its cut is durable, or with its
		// tag's forget, each a record that outranks this one at a reopen, so
		// a crash after the drop folds no mark back.
		return !t.ix.HoldMarked(rec.File, rec.Tag, rec.Cut)
	case format.KindUnhold:
		// decision: an unhold record is live while any other segment a hold
		// record of its cut was registered in is still on disk — not only
		// while such a record is registered live — because a hold record the
		// re-test released keeps its bytes in its segment until the segment
		// retires, and an unhold dropped before that unlink is durable would
		// have a crash fold the hold back alone: a mark nothing releases,
		// keeping every superseded byte of its file for good. A hold record in
		// the unhold's own segment leaves the disk with it, so it keeps
		// nothing, and counting it would keep the segment for good. The rule
		// keys by the cut alone, not by the hold records below the unhold's
		// own sequence number, so a hold of the cut issued after the unhold
		// keeps it as long as that hold's segment stays — one header-only
		// record kept longer, the safe direction. Overturned by a per-record
		// index of the hold records' placements by sequence number, if
		// re-issued cuts ever keep unhold records in a profile.
		for s := range t.holdSegs[cutKey{tag: rec.Tag, cut: rec.Cut}] {
			if s != rec.Seg {
				return false
			}
		}
		return true
	case format.KindOffloaded, format.KindUnmark:
		// An offloaded or unmark record decides the bit of every piece of
		// its file over its extent at or below its version (the rebuild's
		// bit pass); once no such piece is held or retained it decides
		// nothing. A piece leaves the index only by a record that outranks
		// it at a reopen — its superseder synced, a release, a loss or a
		// removal, each kept while it may outrank — so no crash brings back
		// a piece whose bit this record alone decided.
		return !t.ix.BitDecided(rec.File, rec.Ext, rec.Pair.Version)
	case format.KindReconcile:
		return rec.Seq < t.settled
	case format.KindReconciled:
		// decision: a reconciled record waits on segments, not on
		// registrations (RFC 1 §7.2): one that names no range stays live
		// while any segment holds a reconcile record below it, and one that
		// names a range while its range's segment is on disk — each until
		// the unlink or recycle of the last such segment is durable. A
		// settle spends the reconcile records' registrations but leaves
		// their bytes in their segments, so the settling record dropped at
		// its own settle would let its segment retire and unlink while the
		// reconcile records it settled still sat on disk: a crash between
		// the two unlinks resurrects them unsettled, the open re-owes the
		// reconcile, recounts the ranges it had counted — the lost tail
		// counted twice, RFC 28 §3.3 — and re-runs steps whose records
		// already landed. The same shape the unhold rule keeps over its
		// hold records' segments (holdSegs): the waits end only at
		// RemovalDurable.
		//
		// decision: a reopen registers neither a settled reconcile record
		// nor any reconciled one, so this rule protects the settle's
		// ordering over the life of the process that settled it, and a
		// reopened journal rests on the records the fold read: a settle
		// record unlinking before the reconcile records it settled pays
		// the next open one more owed reconcile and one more Reconciled
		// walk — never a served byte, for the reconcile drops only content
		// still older. Overturned by a reopen that registers the reconciled
		// records it reads, which would carry this rule across the
		// process's end the way the hold kinds' registrations do.
		if rec.RangeSeg != 0 {
			if rec.RangeSeg == rec.Seg {
				// The range the record names rides its own segment:
				// one unlink ends both, and counting the segment would
				// keep it for good — the same shared fate the unhold rule
				// gives a hold record in its own segment.
				return true
			}
			_, waiting := t.rangeSegs[rec.RangeSeg]
			return !waiting
		}
		for seg, seqs := range t.reconSegs {
			if seg == rec.Seg {
				// A reconcile record the settling record shares its own
				// segment with leaves the disk with it, one unlink for
				// both, so it keeps the settling record nothing — the
				// unhold rule's own row, and counting it would keep the
				// segment for good (RFC 1 §7.2, §3.11).
				continue
			}
			for seq := range seqs {
				if seq < rec.Seq {
					return false
				}
			}
		}
		return true
	default:
		// The content kinds hold their segments through the index's byte
		// counts, and an unknown kind is kept: what the tracker cannot name
		// it keeps, the safe direction.
		return false
	}
}

// forgetCoversLocked reports whether a durable forget of rec's tag sits above
// rec's sequence number — or, for a loss record, above the sequence number it
// names. After a crash the forget withholds rec (and the record a loss names)
// whole, so nothing keeps rec live; a pending forget covers nothing yet. A
// forget record answers false: its own snapshot decides it, and t.lossSegs
// continues keeping any covering forget live until rec's segment retires. The
// caller holds rm.
func (t *Tracker) forgetCoversLocked(rec Rec) bool {
	if rec.Kind == format.KindForget || rec.Tag == 0 {
		return false
	}
	if len(t.durableNewerSegsLocked(rec.Tag, rec.Seq)) > 0 {
		return true
	}
	return rec.Kind == format.KindLoss && rec.Named != 0 &&
		len(t.durableNewerSegsLocked(rec.Tag, rec.Named)) > 0
}

// markTaken drops an unsynced loss record's presence marks once the
// registry has given up its registration, so a mark set exists only while
// its loss record counts live, exactly as forgetTaken treats a snapshot.
// The caller holds rm.
func (t *Tracker) markTaken(rec Rec) {
	if rec.Kind == format.KindLoss {
		delete(t.marks, rec)
	}
}

// retest walks the records registered live of files and, for each one the
// drop test now answers droppable, unregisters it — every registration the
// registry hands over is taken under the same rm the walk holds, one
// release per registration actually given up (a file named twice by files
// collects its records twice but the registry hands each registration to
// exactly one taker, so no count is lowered a second time), and two re-tests
// of one file racing each other can never collect a record twice. When the
// releases leave the segment holding nothing, the candidate fires as any
// release's does. It is the one place a registered record drops; every
// event below reaches it.
//
// ponytail: a file with many removal records re-tests them all at each
// event, O(records of the file) a walk that also holds rm across its index
// queries. Upgrade to an index of removal records by extent when a re-test
// of a heavy file shows in a profile, which also lifts rm off the walk's
// reads.
func (t *Tracker) retest(files ...core.FileID) {
	t.rm.Lock()
	rel := make([]spentRec, 0, 8)
	seen := make(map[core.FileID]struct{}, len(files))
	for _, f := range files {
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		for rec, n := range t.recs[f] {
			t.retested.Add(1)
			rel = t.takeDroppableLocked(rec, n, rel)
		}
	}
	// Every taken registration leaves the registry here, under the walk's
	// lock, before any count moves: the registry is the release's authority,
	// so a caller's paired Unregister after the re-test takes nothing from
	// it, and only a take that succeeded carries a count away — as many
	// units as the identity class it left standing alone was owed.
	t.rm.Unlock()
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
}

// takeDroppableLocked takes up to n registrations of rec, each one the drop
// test answers droppable when its turn comes, and appends each taken one to
// rel for the release the caller runs once rm is let go. The caller holds rm.
func (t *Tracker) takeDroppableLocked(rec Rec, n int, rel []spentRec) []spentRec {
	for range n {
		if !t.droppableLocked(rec) {
			continue
		}
		delta, taken := t.take(rec)
		if !taken {
			continue
		}
		t.forgetTaken(rec)
		t.markTaken(rec)
		t.releasedSpent(rec)
		rel = append(rel, spentRec{rec: rec, delta: delta})
	}
	return rel
}

// Drop answers whether rec's record is droppable, as Droppable does, and
// when it is takes every registration of rec still live, exactly as a
// re-test of its file would take them: the walk's race guard, which needs
// the drop of the one record it visits, not a re-test of the whole file. A
// registration an earlier event already took is not taken twice, and the
// file's other records are left to the events that move them, each of which
// carries its own re-test.
func (t *Tracker) Drop(rec Rec) bool {
	t.rm.Lock()
	if !t.droppableLocked(rec) {
		t.rm.Unlock()
		return false
	}
	rel := t.takeDroppableLocked(rec, t.recs[rec.File][rec], nil)
	t.rm.Unlock()
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	return true
}

// releasedSpent counts one registration of rec a re-test's release spent
// into the per-segment released set, the record the carry's prologue re-asks
// once the pass's copies are noted. The caller holds rm.
func (t *Tracker) releasedSpent(rec Rec) {
	if t.released == nil {
		t.released = make(map[core.SegmentID]map[Rec]int)
	}
	if t.released[rec.Seg] == nil {
		t.released[rec.Seg] = make(map[Rec]int)
	}
	t.released[rec.Seg][rec]++
}

// Retest re-tests the records registered live of each of files: each one the
// drop test now answers droppable stops counting live, exactly as Unregister
// releasing it would. It is the event a change of a file's state carries that
// the tracker has none of its own: a settle the caller ran straight through
// the index, a range retired the file's answers counted on, a pass's copies
// appended on disk below the removals that could outrank them — the test runs
// only once the pass's own copies are appended, its target segment's included.
func (t *Tracker) Retest(files ...core.FileID) { t.retest(files...) }

// MarkerSettled states that metadata has recorded every removal of file at
// or below v — the marker-covered state the index serves is settled with it
// — and re-tests the records registered live of the file: the markers at or
// below v leave the index, so a removal, a release or a loss record of the
// file whose only remaining reason to live was its marker may now be
// droppable.
func (t *Tracker) MarkerSettled(file core.FileID, v core.Version) {
	t.ix.Settle(file, v)
	t.retest(file)
}

// pruneMarks takes the retired segment out of every unsynced loss record's
// presence marks and returns the files of the losses whose mark sets
// emptied here: the marks hold nothing and lower no count, but a loss
// whose last holder left is one the re-test must now judge — through the
// same drop test every release reaches, with the registry walk and the
// outranking guard, never taken here — and the files returned are the
// entries the retirement's re-test needs to reach those losses even when
// the caller's files list names none of them. The caller holds rm.
func (t *Tracker) pruneMarks(seg core.SegmentID) []core.FileID {
	var files []core.FileID
	for rec, marks := range t.marks {
		if rec.Seg == seg {
			// The loss record counted in the retired segment; its marks
			// leave with its registration.
			delete(t.marks, rec)
			continue
		}
		if _, ok := marks[seg]; !ok {
			continue
		}
		delete(marks, seg)
		if len(marks) == 0 {
			delete(t.marks, rec)
			files = append(files, rec.File)
		}
	}
	return files
}

// SegmentRetired ends a segment's liveness: every record still registered
// live in seg stops counting — the registrations are taken from their
// files' registries under rm, then their counts lowered one by one through
// the same release path a record's own Unregister takes, so the candidate
// fires for the held-to-not-held transition the retirement crosses exactly
// as a release does — the segment's byte counters leave the index too
// (RetireSegment below, idempotent in the index, so a journal whose own
// retirement relays the same call meets it retired and retires nothing
// twice), and the files its records named are re-tested, their answers no
// longer kept by anything in seg. The drop ranges the segment holds of
// each named file do NOT leave with the retirement: the file list waits
// at pendingGone for RemovalDurable, the retirer's durable signal, so a
// removal record whose retention counted the segment answers not droppable
// until the unlink that retired it is durable — a drop that preceded the
// unlink's durability would have a crash bring the retired segment back
// without the removal record that covered it. Only the unlink's own path
// runs its hooks before the retiral's durability: its directory sync is the
// step the durable signal waits on, while a recycle's steps have already
// made the removal durable before its hooks run, so a recycle's pending
// entry lives only between its hooks and the durable signal that follows.
// The lists the union is drawn from — the caller's and the tracker's own
// registry of the segment's files — are joined, so the union names every
// file either source knows, whichever files each misses. A caller's list
// carries no burden of completeness: the index it is drawn from covers the
// content files no registration names, and the registry covers the carried
// records it holds whose index notes never landed. Every record registered
// live of the retired segment is taken, the walk over the union reaching
// each through the table entry its registration made — a forget record's
// zero file is one such, and a files list never names it. The
// holds citing seg as their copies are released with the retirement — the
// segment is gone, and a still-held record of the segment it held ended
// was carried to a copy durable before the hand-over — through the same
// once-per-hold lowering a mark or a seal takes, and the holds the retired
// segment itself was the keeping segment of leave the registry as its
// state leaves the tracker, so neither registration outlives the segment.
// The segment's state leaves the tracker with the segment, so a scan of
// the states never visits a retired one and Held of a retired segment
// answers from the index's counters alone, which the relay has emptied.
// The journal's own wiring hands the durable-retirement signal both halves
// of the gate: the call itself, carrying the index's files of the segment
// — the list that covers content-only files the tracker's registry never
// held, which a nil files list fills from the registry and so misses —
// and the RemovalDurable call that consumes the park that first call
// made, in the same delivery:
//
// decision: the set's retire observer — and the retirer's retired hook on
// the unlink's own path — fires once the segment has left the set, after
// the directory sync has returned but whatever it answered: only the
// durable-retirement signal carries the sync's success, and a crash that
// undoes the retirement must find the tracker's registrations intact — the
// surviving file rebuilds its records, and what a rebuild is owed cannot
// have been released on an unlink nothing made durable (a recycle has
// made its removal durable before its hooks run). A drop that rode the
// hook instead of the signal would bring the retired segment back without
// the removal record that covered it, and a failed directory sync reaches
// neither half. A caller wiring either signal-less hook instead owns a
// durability order the observer neither observes nor controls — safe only
// where that caller has made removal durable before the Retire it rides.
//
// Both walks the retirement runs are scoped to the segment: the records
// over the files the union named, the forgets over the segment's bucket
// of the forget index.
//
// ponytail: the records walk still ranges each union file's whole registry,
// so a retirement pays O(records of the segment's files) whatever the
// segment held of them. Index the records by segment too when a retirement
// of a journal whose files hold many records shows in a profile.
func (t *Tracker) SegmentRetired(seg core.SegmentID, files []core.FileID) {
	t.rm.Lock()
	// A re-append whose original never registers — its append failed —
	// leaves its handoff behind. Only the copy's segment retiring ends it:
	// the original's segment can retire while its caller is still between
	// the append and the registration, and that caller must still find the
	// handoff when it lands.
	var reappendUnpin []core.SegmentID
	for old, next := range t.pendingReappends {
		if next.Segment == seg {
			delete(t.pendingReappends, old)
			reappendUnpin = append(reappendUnpin, t.dropPendingChainLocked(next)...)
		}
	}
	for at := range t.abandonedReappends {
		if at.Segment == seg {
			delete(t.abandonedReappends, at)
		}
	}
	// The in-flight class gate's clear: this sweep is the end of the
	// hand-over the worker marked, and the takes below have re-held each
	// swept class's survivor or emptied it, so every mark naming this
	// segment goes with them and the classes' candidates answer from their
	// own holds again.
	wake := t.clearClassesInFlightLocked(seg)
	// The released set left with the segment's bytes: a record the re-test
	// spent is no longer recoverable once nothing holds the bytes its
	// release covered.
	delete(t.released, seg)
	st := t.stateOf(seg)
	if st != nil {
		st.mu.Lock()
		// The caller's list and the tracker's own registry are unioned
		// rather than the registry consulted only over an empty one: the
		// caller's source — the index — and the tracker's disagree by
		// design, each knowing files the other cannot (a content-only
		// file the index notes but nothing registers; a carried record
		// registered whose index note never landed), and the union makes
		// no caller's list carry the burden of completeness. A file named
		// twice is harmless: SegmentGone is idempotent and the re-test
		// keeps one entry per file.
		for f := range st.files {
			files = append(files, f)
		}
		st.mu.Unlock()
	}
	rel := make([]spentRec, 0, 8)
	// A file the union names twice is harmless, like a caller's list that
	// names one of its own twice: the take hands each registration to
	// exactly one taker, so a second walk of a file finds nothing.
	for _, f := range files {
		rs := t.recs[f]
		for rec := range rs {
			if rec.Seg != seg {
				continue
			}
			// take() until the registry holds no more of this record — one
			// collected entry per registration it actually handed over —
			// so the counts below lower for exactly the registrations that
			// were live: a take that refused (nothing left of the record)
			// releases nothing. The zero file a forget record registers
			// under is reached here like any other file of the table, its
			// entry made by the registration. A sweep that empties a
			// placement of an identity class another segment still holds
			// re-holds that one, by take() under this same lock.
			for {
				delta, taken := t.take(rec)
				if !taken {
					break
				}
				t.forgetTaken(rec)
				t.markTaken(rec)
				rel = append(rel, spentRec{rec: rec, delta: delta})
			}
		}
		if len(rs) == 0 {
			delete(t.recs, f)
		}
	}
	// The retired segment leaves every forget snapshot that names it, and
	// a forget record whose snapshot empties here — its last tag-record
	// bearing segment gone — is released exactly as the re-test would
	// release it: the take gates the count on the registry as any release
	// does, once per registration a doubled record holds. The walk runs
	// over the segment's bucket of the forget index, so it pays for the
	// forgets naming the segment alone; each entry it visits leaves the
	// bucket with the walk, and the bucket leaves the index with the
	// segment.
	for rec := range t.forgetSegs[seg] {
		if rec.Seg == seg {
			// The record counted in the retired segment; its snapshot
			// leaves with its registration.
			t.forgetTaken(rec)
			continue
		}
		snap := t.forgets[rec]
		if _, ok := snap[seg]; !ok {
			continue
		}
		delete(snap, seg)
		if len(snap) == 0 {
			if t.forgetPending[rec] {
				// A pending forget stays live with an empty snapshot:
				// its Forget call has not returned durable, and
				// CompleteForget still has to resolve it.
				continue
			}
			delete(t.forgets, rec)
			// take() until the registry holds no more of the record, like
			// the records walk above: a caller may have registered the
			// forget twice, and each live registration lowers one count.
			for {
				delta, taken := t.take(rec)
				if !taken {
					break
				}
				rel = append(rel, spentRec{rec: rec, delta: delta})
			}
		}
	}
	delete(t.forgetSegs, seg)
	for tag, bySeg := range t.lossSegs {
		delete(bySeg, seg)
		if len(bySeg) == 0 {
			delete(t.lossSegs, tag)
		}
	}
	// The retired segment leaves every mark set that names it: a mark
	// holds nothing, so its leaving lowers no count — but a loss record
	// whose marks empty here, its last holder gone, is NOT taken. It is
	// instead re-tested: its file joins files, and the drop test the
	// retirement's re-test runs judges it through the registry walk and
	// the outranking guard like any other record, so nothing releases
	// while the named record is still registered somewhere or something
	// lower-pair overlaps what the loss covers. The appended file also
	// covers a caller's list that names none of it. The loss records the
	// marks name sit in other segments — a segment holding a copy of what
	// a loss in it names is a reach the record the loss names does not
	// have — so the only marks of the retired segment's own records would
	// be a loss and its holder in one, whose registration the take above
	// has already released.
	files = append(files, t.pruneMarks(seg)...)
	// The retire's half of the durable-unlink gate: the file list waits
	// here for RemovalDurable, and the drop ranges it names stay in the
	// index until then, keeping every removal that counted on the segment
	// answering not droppable.
	if len(files) > 0 {
		if t.pendingGone == nil {
			t.pendingGone = make(map[core.SegmentID][]core.FileID)
		}
		// Accumulated per relay, never replaced: a second relay naming the
		// segment must not strand a first list's files. A file named twice
		// is harmless — RemovalDurable's SegmentGone is idempotent and
		// its re-test keeps one entry per file.
		t.pendingGone[seg] = append(t.pendingGone[seg], files...)
	}
	t.rm.Unlock()
	if wake {
		t.notifyClassMarksReleased(seg)
	}
	for _, unpin := range reappendUnpin {
		t.Unpin(unpin)
	}
	t.retireHolds(seg)
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	t.forget(seg)
	t.ix.RetireSegment(seg)
	t.retest(files...)
}

// RemovalDurable consumes the pending file list SegmentRetired stored for
// seg — the retirer's durable signal runs it once the directory sync after
// the unlink or recycle returned nil — relaying each named file's
// ix.SegmentGone(f, seg) and re-testing those files, so the index serves
// no drop query against the retired segment's records any more and a
// removal record whose retention counted the segment may drop at the next
// event of its file. The ranges' leaving lands here, never at the
// retirement itself: a retirement whose directory sync failed never reaches
// this call, and its entry stays where pendingGone's own decision names.
// A segment with no pending entry — one never retired, or one whose
// durability this call already consumed — releases nothing. The entry is
// consumed under the registry lock it was stored with, so a second call
// finds no list to relay a second time.
func (t *Tracker) RemovalDurable(seg core.SegmentID) {
	t.rm.Lock()
	files := t.pendingGone[seg]
	delete(t.pendingGone, seg)
	// The durable unlink takes the segment's hold records off the disk: a
	// cut it was the last segment of frees its unhold records, which live
	// under the journal's own zero file.
	//
	// ponytail: walks every cut with a hold record still on disk, O(cuts)
	// per durable unlink. Index the cuts by segment when a journal holding
	// many live cuts shows the walk in a profile.
	for k, segs := range t.holdSegs {
		if _, ok := segs[seg]; !ok {
			continue
		}
		delete(segs, seg)
		if len(segs) == 0 {
			delete(t.holdSegs, k)
			files = append(files, core.FileID{})
		}
	}
	// The durable unlink takes every reconcile record the segment held off
	// the disk for good (RFC 1 §7.2): the settling records that waited on
	// them, and the per-range records whose counted range names it, answer
	// the re-test the zero file below carries — the wait ends here, at the
	// durability the retirement's own relays waited on, never at the
	// retirement itself, whose unlink a crash can still undo.
	if _, ok := t.reconSegs[seg]; ok {
		delete(t.reconSegs, seg)
		files = append(files, core.FileID{})
	}
	if _, ok := t.rangeSegs[seg]; ok {
		delete(t.rangeSegs, seg)
		files = append(files, core.FileID{})
	}
	t.rm.Unlock()
	for _, f := range files {
		t.ix.SegmentGone(f, seg)
	}
	t.retest(files...)
}

// retireHolds clears the ended-hold registry along a retirement: the holds
// citing seg as their copies are released — a retired segment's proofs are
// closed, and the records a hold kept the citing segments holding were
// carried to a durable copy before the hand-over — and the holds seg itself
// was the keeping segment of leave the registry as its state leaves the
// tracker, their keeping segment gone: neither needs a lowering, and the
// registry entry is the leak this clears. Each other hold is lowered once,
// on the segment that keeps it.
func (t *Tracker) retireHolds(seg core.SegmentID) {
	t.hm.Lock()
	rel := t.holds[seg]
	delete(t.holds, seg)
	for copies, hs := range t.holds {
		kept := hs[:0]
		for _, h := range hs {
			if h.seg == seg {
				continue
			}
			kept = append(kept, h)
		}
		if len(kept) == 0 {
			delete(t.holds, copies)
			continue
		}
		t.holds[copies] = kept
	}
	t.hm.Unlock()
	for _, h := range rel {
		t.releaseHold(h)
	}
}

// forget removes the segment's state from the tracker's table, so the table
// keeps only the segments the journal still holds and the copy-per-creation
// table stays bounded by the live segments. A segment retired before any
// record of it was registered has no state and nothing to forget.
func (t *Tracker) forget(seg core.SegmentID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.m.Load()
	if m == nil {
		return
	}
	if _, ok := (*m)[seg]; !ok {
		return
	}
	copied := make(map[core.SegmentID]*segState, len(*m)-1)
	maps.Copy(copied, *m)
	delete(copied, seg)
	t.m.Store(&copied)
}

// ReconcileSettled states that a settling reconciled record of sequence
// number seq is durable, and re-tests the journal's own records: every
// reconcile record below seq is settled on disk — recovery asks only whether
// some settling record follows one — so the reconcile records drop, while
// the reconciled records keep their §7.2 waits: each of those leaves only at
// the durable unlink of the segments its rule names. A seq at or below an
// earlier call's changes nothing. The caller calls it once the record's
// sync returned nil, never at its append: a reconcile record dropped before
// its settle is durable would let a crash lose the debt with it.
func (t *Tracker) ReconcileSettled(seq core.Seq) {
	t.rm.Lock()
	if seq > t.settled {
		t.settled = seq
	}
	t.rm.Unlock()
	t.retest(core.FileID{})
}
