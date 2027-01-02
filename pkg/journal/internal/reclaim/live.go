// Package reclaim tracks which journal segments still hold something, so
// reclamation asks Held and never reads a segment to learn it: beside the
// index's per-segment byte counters, the tracker counts the live header-only
// records a segment carries, the deferred losses and ended holds that keep
// a segment with no content, and answers from those counters alone.
package reclaim

import (
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Rec is one record as reclamation sees it: what the record is, the file it
// names, the segment carrying it, the extent it covers, the (version,
// sequence) pair the drop test compares records by, the record's own
// sequence number, and — for a loss record — the sequence number of the
// record it names, zero for every other kind, whether the record the loss
// dropped was synced when it was dropped, and whether it was dropped because
// metadata holds newer content under it (superseded): the flags that decide
// which rule the drop test applies to a loss — a synced loss leaves a
// removal marker, a superseded one does not, and an unsynced loss reaches
// only the record it names.
//
// A Rec names one record wherever its copies sit: the file, the extent and
// the pair identify it, so two Rec values of one kind with the same three
// are one record in two places. The pair alone would too — the journal
// issues one pair once — but the file and the extent make the re-test
// registries answer by key without reading the record back.
//
// Tag is the share the record's header names: part of the key of every
// registry keyed by Rec — the registrations, the forget snapshots and the
// loss marks alike — so a registration and its release must carry the same
// one, or the registry entry the pair disagrees on sits undropped. A content
// record's tag reads from its file; a forget record names no file, so its
// tag is the one field its caller must spell out, and a forget registered
// without its tag registers and releases like any other record but keys no
// tag's snapshot (RegisterForget names the rule).
type Rec struct {
	Kind       format.Kind
	File       core.FileID
	Seg        core.SegmentID
	Ext        core.Extent
	Pair       index.Numbers
	Seq        core.Seq
	Named      core.Seq
	Tag        core.ShareTag
	Synced     bool
	Superseded bool
	// Cut is the snapshot cut a hold or unhold record's body names, zero for
	// every other kind: the hold's key beside its file and tag, which the
	// drop test asks the index's marks and the registered holds by.
	Cut core.SnapshotCut
	// RangeSeg is the segment a per-range reconciled record's counted range
	// names, zero for the settling one and every other kind: the segment
	// whose unlink or recycle the per-range record waits on, which the drop
	// test reads from the segment registry the registration fills.
	RangeSeg core.SegmentID
	// Loc is where the record's own bytes sit, the placement its append
	// reported. Zero is tolerated — a registration without one keys,
	// releases and drops exactly like any other — and a carry reaching a
	// record with no place fails its unit, since it cannot read or move
	// the record. Loc is part of the key of every registry this type keys
	// by the whole Rec, Tag's own rule: a registration and its release
	// must spell the same one, or the entry twice-keyed sits undropped.
	Loc segment.Location
}

// recId is a record's identity: the registration without the two fields that
// name where the record sits, exactly the fields the Rec's own doc pins as
// identifying the record wherever its copies are. Two registrations whose
// identity matches are one record in two places — a removal and the carried
// copy of it — whatever their segments and locations spell.
type recId struct {
	Kind       format.Kind
	File       core.FileID
	Ext        core.Extent
	Pair       index.Numbers
	Seq        core.Seq
	Named      core.Seq
	Tag        core.ShareTag
	Synced     bool
	Superseded bool
	Cut        core.SnapshotCut
	RangeSeg   core.SegmentID
}

// identityOf returns rec's identity: the record wherever its copies sit.
func identityOf(rec Rec) recId {
	return recId{
		Kind:       rec.Kind,
		File:       rec.File,
		Ext:        rec.Ext,
		Pair:       rec.Pair,
		Seq:        rec.Seq,
		Named:      rec.Named,
		Tag:        rec.Tag,
		Synced:     rec.Synced,
		Superseded: rec.Superseded,
		Cut:        rec.Cut,
		RangeSeg:   rec.RangeSeg,
	}
}

// Tracker is one journal's segment liveness: per segment, beside the bytes
// the index counts, the records registered live, a deferred-loss flag and a
// count of ended holds — the things that keep a segment held with no
// content. It is safe for concurrent use: Held reads atomics alone and takes
// no lock; registrations, releases and re-tests take the registry lock rm, the
// ended-hold events take hm, and whatever moves a segment's counters also
// locks the one segment it names.
type Tracker struct {
	ix        *index.Index
	candidate func(core.SegmentID)

	// member answers whether id is still a segment of the set, the one
	// check a snapshot's segments are re-checked against: a retirement
	// that ran between the caller's snapshot and the registration lost its
	// SegmentRetired — before the tracker held the snapshot — so the
	// re-check catches it instead. It is set once, beside the tracker's
	// construction, before events run; nil treats every snapshot segment
	// as present and leaves the snapshot the caller's word alone.
	member func(core.SegmentID) bool

	// classMarksReleased, when set, is told after the last in-flight class
	// mark naming a segment is cleared: a hand-over waiting on that class's
	// marks looks again. It is set once, beside the tracker's construction;
	// nil wakes nobody.
	classMarksReleased func(core.SegmentID)

	// rm guards the re-test registry below. It is taken by the events, by
	// Droppable and by the registrations and releases that touch the
	// registry, never by a Held.
	//
	// decision: rm is unranked and not a leaf: a forget's re-check calls
	// the member callback while it is held, so that callback must not reach
	// back into the tracker's registry. The lock-order recorder never sees
	// it. Withdraw this once a ranked domain holds the registry.
	rm sync.Mutex
	// recs is one entry per file that holds registered records, every record
	// registered live under the file, keyed by the whole Rec and counted: a
	// record's entry leaves only when its last registration is released, so
	// the re-test walks exactly the records of the file nothing has released
	// yet. It is the registry the unsynced-loss rule reads too — a loss
	// reaches only the record it names, whose registrations sit here under
	// the sequence number the loss carries.
	recs map[core.FileID]map[Rec]int
	// recByLoc indexes the registered records that carry a placement by
	// that placement, so a failed window's re-append can find the original
	// Rec — with the flags a header-only record's drop rule needs — and
	// register its copy at the new place. A registration without a
	// placement (the open's plain records) is not indexed; a runtime
	// re-append's original always has one. Guarded by rm, like recs.
	recByLoc map[segment.Location]Rec
	// pendingReappends is a re-appended header-only record's new place,
	// keyed by its old one, waiting for the original append's registration
	// to land. A window can re-append a record between its Track and the
	// caller's Register, so the copy's registration waits for the Rec the
	// caller is about to hand over. Guarded by rm, like recByLoc.
	//
	// ponytail: an entry for a record that never registers stays for the
	// tracker's life. Every runtime append path registers, so this is
	// bounded by re-appends of unregistered kinds; drop entries at segment
	// retirement if a profile shows them.
	pendingReappends map[segment.Location]segment.Location
	// abandonedReappends marks the places of records whose append failed
	// after their bytes reached the stream. A window can still re-append
	// one, but no caller will ever register it, so the re-append is let
	// through without a handoff or a pin. Entries leave when their segment
	// retires. Guarded by rm, like pendingReappends.
	abandonedReappends map[segment.Location]struct{}
	// retested counts the records the re-test walks have visited, one per
	// registered record a walk asks the drop test of: the cost of the
	// re-tests, read from tests to bound how often a caller walks a file.
	//
	// decision: only tests read it, through export_test.go; it is one
	// atomic add per record a walk visits, cheap beside the drop test it
	// counts. Withdraw it, or export it as a metric, if the stats ever
	// report the re-tests' cost.
	retested atomic.Int64
	// underflows counts count releases that found their counter already at
	// zero, so a test can see a double release that the safe clamp would
	// otherwise hide.
	//
	// decision: tests read it through export_test.go; promote it into Stats
	// if a running journal should expose unpaired releases.
	underflows atomic.Uint64
	// segClasses indexes each segment's live registered identity classes by
	// their registration count in that segment, so the class gate reads a
	// segment's classes without walking every registered file. It moves only
	// where recs does and under the same rm lock. Guarded by rm.
	segClasses map[core.SegmentID]map[recId]int
	// identities is each registered record's set of live placements, keyed
	// by the record's identity (identityOf), then by the SEGMENT each
	// placement sits in — holding the whole Rec of every placement still
	// registered in it, so two copies of one record at two offsets of one
	// segment are two placements of the one segment, not two segments. It
	// is the index the class hold rule answers by: a record's identity
	// class carries its live count on one segment only while that segment
	// is the class's sole one — every placement in it counted, by each
	// placement's registration count — and counts nothing at all while the
	// class spans two or more distinct segments.
	//
	// decision: a header-only record holds its segment only as its identity
	// class's last SEGMENT — the moment a placement stands in a second
	// distinct segment, from a carried copy's registration or a rebuild
	// that finds the record in two segments, neither segment holds, and a
	// placement lost re-holds the surviving segment, by the sum of its
	// placements' counts — because a repack's carried copies keep both of
	// the record's numbers (RFC 1 §7.2), so the copy is the same identity
	// the original is, while a removal is droppable only once every other
	// segment holding an older overlapping record of the file is durably
	// retired (RFC 1 §4.3): with the hold kept per placement, the original
	// waits on its own copy's retirement and the copy on the original's, a
	// cycle no event closes and the journal wedges at capacity under
	// removal churn. Keying by segment is half the safety itself: two
	// copies of one record can land in the SAME segment — a carry whose unit
	// the segment's next carry supersedes, one unit over another — and a
	// class keyed by placement alone would read its one surviving segment
	// as holding nothing, letting it retire with the record's only copies
	// in it, undroppable. With the hold on the class's last segment alone,
	// each doubling frees the other segment for retirement, and each loss
	// errs safe by re-holding the survivor, so every crash window holds —
	// without any open-side or carry-side special case. The rule is exact
	// at two segments and stays the same beyond them: a third segment
	// spends nothing (the class holds nothing at two or more) and loses
	// nothing (whichever segments leave, a surviving one re-holds). A
	// content record's copy takes a fresh sequence number — a different
	// identity — so the rule reaches it by accident neither way: no kind is
	// special-cased anywhere, the identity fields carry it. Overturned by a
	// carry that renumbers the records it places, which would strand the
	// classes' pairings, or by a drop rule answer that depends on a
	// placement's location, which the class would have to ask per
	// placement. Guarded by rm, like recs: it moves only where recs does,
	// and the live counts a transition moves under it travel the segment
	// state's own lock, so a Held reads one consistent count.
	identities map[recId]map[core.SegmentID]map[Rec]struct{}
	// inflight is the identity classes whose retirement is in flight, one
	// entry per class naming the segment the worker handed over for it: the
	// state behind markClassesInFlight's gate, which refuses a hand-over
	// carrying a class already in flight — one retirement per class at a
	// time — because the class hold rule makes a two-placement class hold
	// neither placement, so a class's two segments can read not held at
	// once and nothing else keeps their retires from overlapping windows.
	// The mark is cleared by the named segment's own SegmentUnlinked and
	// SegmentRetired sweeps (which re-hold each swept class's survivor), by a
	// failed retirement that took its claim (the queued hand-over's failed
	// hook, or a direct caller's release before the claim release), when the
	// last hand-over that took the mark for the segment releases it, and, as
	// a janitor behind hand-overs a vanished segment leaked, by
	// pruneClassesInFlight, which asks for both the segment's leaving the
	// set and the registry's holding no placement of the class in it.
	// Guarded by rm, like the registries the gate reads.
	inflight map[recId]core.SegmentID
	// inflightOwners holds, per segment, the hand-over tokens of the flights
	// holding the marks naming it, each naming whether the hand-over was the
	// retirement worker's queued hand-over: a release gives back only its own
	// token, so a hand-over that never claimed the segment cannot take the
	// marks off a retirement that still owns them, and a failed queued
	// retirement releases the worker's token alone. Guarded by rm.
	inflightOwners map[core.SegmentID]map[uint64]bool
	// inflightFailed marks a segment whose retirement failed after removing
	// or renaming storage: its class marks stay until a retry completes, even
	// when an unmoved retry releases the last hand-over token, and a class-mate
	// waiting on them answers an error. Cleared with the marks on the
	// segment's own retirement sweep. Guarded by rm.
	inflightFailed map[core.SegmentID]bool
	// ownerSeq numbers the hand-over tokens. Guarded by rm.
	ownerSeq uint64
	// released keeps, per segment, the records a re-test's release spent:
	// one count per released registration, mirroring how recs counts the
	// live ones, so a release is recoverable by count. A re-test's release
	// spends the record's liveness, not its bytes: the record keeps its
	// place in its segment until the segment retires, and a pass that moves
	// what the record covered — the copies a pass notes under it — re-learns
	// it at its prologue with the pass's own copies counted, so the release
	// is recoverable exactly while the bytes remain: the same closed window
	// the durable-unlink gate keeps, seen from the other side. Only the
	// re-test's releases enter the set: an explicit Unregister is a caller
	// retiring the record by its own rules, and SegmentRetired clears the
	// segment's whole set — the bytes left with the segment, and the
	// recoverability with them. Guarded by rm, like recs.
	released map[core.SegmentID]map[Rec]int
	// forgets is each live forget record's snapshot, keyed by the whole Rec
	// like recs: the segments that held records of the record's share tag
	// when the forget was appended — the only ones that can hold a record
	// of the tag below it. Guarded by rm, so the drop test asks for it
	// with the lock the re-test already holds; an entry leaves when the
	// record's registration does, and a retired segment leaves every
	// snapshot that names it.
	forgets map[Rec]map[core.SegmentID]struct{}
	// forgetPending marks a forget record whose Forget call has not returned
	// durable yet. A pending record is never droppable, and its placement
	// segment stays in older same-tag snapshots until CompleteForget: the
	// record cannot be relied on to cover what an older forget covers until
	// then. Guarded by rm, like forgets.
	forgetPending map[Rec]bool
	// forgetConfirmed marks a placement whose own bytes are known durable.
	// A successful Forget confirms the one placement its wait followed;
	// repack confirms a carried copy after its wait. Only a confirmed
	// placement may stand as the primary that holds the identity's
	// unconfirmed homes, so an unsynced copy can never be the last one
	// left. Guarded by rm, like forgets.
	forgetConfirmed map[Rec]bool
	// forgetSegs is forgets indexed by snapshot segment: for each segment,
	// the live forget records whose snapshot names it, so a retirement
	// walks its own bucket instead of the whole registry. RegisterForget
	// fills one entry per snapshot segment its member re-check left —
	// never one for a segment the re-check pruned — and every path that
	// drops a forget record's snapshot prunes the record from the buckets
	// that snapshot named. A re-registration replaces a snapshot without
	// pruning the replaced snapshot's buckets, so a bucket keeps ghost
	// entries the bucket walk's re-read of the current snapshot skips.
	// Guarded by rm, like forgets.
	forgetSegs map[core.SegmentID]map[Rec]struct{}
	// lossSegs records, per share tag and segment, the lowest named sequence
	// number of any loss record registered in that segment, kept until
	// SegmentRetired removes the segment. A loss appended or carried after a
	// forget can still name a record below the forget's cut; keeping its
	// segment in every covering forget's snapshot ensures the forget stays on
	// disk until the loss's segment retires. Guarded by rm, like forgets.
	lossSegs map[core.ShareTag]map[core.SegmentID]core.Seq
	// marks is each live unsynced loss record's presence marks, keyed by
	// the whole Rec of the loss itself: the segments still holding copies
	// of the record it names, the only thing that keeps the loss from
	// answering droppable. A mark lives in the registry alone — it raises
	// no segment count and holds nothing — so a holder segment is held or
	// not by its own bytes and header-only records, never by the mark.
	// Two loss records naming one sequence number with different extents
	// keep their own mark sets, whatever holder they share, and each ends
	// with its own record's release. Guarded by rm, like forgets; an entry
	// leaves when the loss's registration does, and a retired holder
	// segment leaves every mark set that names it.
	marks map[Rec]map[core.SegmentID]struct{}
	// pendingGone is each retired segment's file list waiting for the
	// unlink that retired it to become durable: SegmentRetired fills it
	// with the files whose drop ranges name the segment, and RemovalDurable
	// — the retirer's durable signal — consumes it, relaying each file's
	// index drop of the segment's ranges. Between the two, no removal the
	// segment's records kept answers droppable, so a removal record never
	// leaves the journal before the unlink it counted on is durable. A
	// segment's relay may fire twice — the journal's own retirement beside
	// the retirer's hook — so the lists accumulate per segment, and a file
	// named twice reaches RemovalDurable twice, which SegmentGone and the
	// re-test both tolerate as the repeat it is.
	//
	// decision: an entry whose retirement's directory sync failed is never
	// consumed in this process — a failed sync is never re-reported durable
	// by a later one — so every removal the segment kept answers not
	// droppable until the process ends, the safe direction: a drop before
	// the unlink is durable would have a crash bring the retired segment
	// back without the removal record that covered it. The next open's
	// scan settles what the failed sync left on disk: a segment it finds
	// gone rebuilds no ranges of, and one it still finds named is retired
	// and dropped again there.
	pendingGone map[core.SegmentID][]core.FileID
	// holdSegs is, per cut of a share, the segments a hold record of the cut
	// was registered in, each kept until RemovalDurable reports its unlink
	// durable — the record's release leaves its bytes in place, so only the
	// durable unlink takes them off the disk. The unhold rule reads it: an
	// unhold record stays live while its cut names any segment here.
	// Guarded by rm, like recs.
	holdSegs map[cutKey]map[core.SegmentID]struct{}
	// reconSegs is, per segment, the sequence numbers of the reconcile
	// records registered in it, each kept until RemovalDurable reports the
	// segment's unlink or recycle durable — the settle that answered the
	// record drops its registration but not its bytes, so only the durable
	// unlink takes the record off the disk. The settling rule reads it: a
	// reconciled record that names no range stays live while any segment
	// here holds a reconcile record below it (RFC 1 §7.2). Guarded by rm,
	// like holdSegs.
	reconSegs map[core.SegmentID]map[core.Seq]struct{}
	// rangeSegs is the segments a live per-range reconciled record's counted
	// range names, each kept until RemovalDurable reports its unlink or
	// recycle durable: a per-range record is live while its range's segment
	// is on disk (RFC 1 §7.2), so the entry exists exactly while the open
	// that scanned that segment could count its range again. Guarded by rm,
	// like holdSegs.
	rangeSegs map[core.SegmentID]struct{}
	// settled is the highest sequence number of a settling reconciled record
	// ReconcileSettled reported durable, zero before any: the reconcile
	// records below it are settled on disk. Guarded by rm, like recs.
	settled core.Seq

	// mu serialises creating states: a leaf lock, held only while the state
	// table is copied, never across the index or a candidate call.
	//
	// decision: mu is a leaf.
	mu sync.Mutex
	// m is the table of the states, one per segment a record was registered
	// in. A segment's retirement removes its entry, so the table tracks the
	// live segments, but the removal is not this table's own: it is the
	// retired-segment step that takes the entry out.
	// ponytail: a copy-on-write map: the first record of a segment copies
	// the whole table, O(S) for the S live segments, once per segment
	// created — a table copy per new segment, fine while a journal holds a
	// few thousand segments at once; in exchange every later register and
	// every Held reads the table with no lock and no allocation. A journal
	// with unbounded live segments pays the copy on each creation, so
	// upgrade to a sharded map or a persistent structure once segment
	// creation shows in a profile.
	m atomic.Pointer[map[core.SegmentID]*segState]

	// hm guards the ended holds below. It is taken by HoldEnded,
	// MarksRecorded, SealObserved and retireHolds only — nothing that holds it calls
	// back into the tracker — so it joins no cycle and sits beside the
	// processing of the states, whose locks the releases take only after
	// hm is back down.
	//
	// decision: hm is a leaf: every critical section is map work.
	hm sync.Mutex
	// holds is the ended holds registered on each copies' segment, one
	// entry per HoldEnded that names it: a hold ends at the proof its
	// registration named — the seal of its copies' segment, seen through
	// SealObserved, or a recorded mark past the last copy, handed through
	// MarksRecorded — and the segment a hold keeps waits for its own
	// proof, untouched by the releases of another hold's copies.
	holds map[core.SegmentID][]endedHold
}

// cutKey names one snapshot cut of one share: the key every hold and unhold
// record of the cut carries beside its body.
type cutKey struct {
	tag core.ShareTag
	cut core.SnapshotCut
}

// endedHold is one hold registered on an ended segment: the segment the
// hold keeps, and the position of its last copy, the point a recorded mark
// must pass to prove the copies.
type endedHold struct {
	seg  core.SegmentID
	last int64
}

// ForgetSet is one forget record of an open's rebuild with its snapshot:
// the segments that held records of the record's tag below it when the
// journal appended it, collected per tag and segment by the rebuild's
// feed — the set the forget's registration re-checks against the set's own
// member answer.
type ForgetSet struct {
	Rec  Rec
	Segs []core.SegmentID
}

// UnsyncedLoss is one unsynced loss record of an open's rebuild with the
// segments still holding copies of the record it names: the reach of an
// unsynced loss is the record it names alone, so its liveness ends when the
// last of these segments retires, and the registration below reads the
// list exactly the forget's snapshot reads its own.
type UnsyncedLoss struct {
	Rec    Rec
	HeldBy []core.SegmentID
}

// New returns a tracker that answers Held from ix's per-segment bytes,
// firing candidate with the id of each segment whose last thing left through
// the tracker's own calls. A nil candidate fires nothing; a nil index is a
// caller bug and panics.
//
// The candidate is a prompt, never a fact, and it must not mutate the
// segment set: the tracker fires it from inside its own release paths, and
// wired to the set as a retire observer the set holds its delivery lock
// across the whole callback — a candidate that itself sealed, retired or
// otherwise changed the set would self-deadlock on that lock. A consumer
// claims the segment its own way and re-checks Held under the claim before
// retiring anything, because a candidacy is only the tracker's word that
// the crossing happened, and the crossing can always race back.
func New(ix *index.Index, candidate func(core.SegmentID)) *Tracker {
	if ix == nil {
		panic("reclaim: a tracker needs its index")
	}
	return &Tracker{ix: ix, candidate: candidate}
}

// SetMember names the tracker's answer for whether a segment is still in
// the set, consulted by the forget registration to re-check a caller's
// snapshot against the registry the retirements keep: the production value
// answers from the segment ledger, a segment being a member exactly while
// it is. It must be set beside the tracker's construction, before events
// run; a tracker left without one treats every snapshot segment as
// present.
func (t *Tracker) SetMember(member func(core.SegmentID) bool) { t.member = member }

// SetClassMarksReleased registers fn, called with the segment id after the
// last in-flight class mark naming it is cleared, with no lock held. Nil
// wakes nobody; a second call replaces the first; set it beside the
// tracker's construction, before events run.
func (t *Tracker) SetClassMarksReleased(fn func(core.SegmentID)) { t.classMarksReleased = fn }

func (t *Tracker) notifyClassMarksReleased(seg core.SegmentID) {
	if t.classMarksReleased != nil {
		t.classMarksReleased(seg)
	}
}

// MarkRetirementFailed records that seg's retirement failed after removing or
// renaming storage, so its class marks stay until a retry completes.
func (t *Tracker) MarkRetirementFailed(seg core.SegmentID) {
	t.rm.Lock()
	defer t.rm.Unlock()
	if t.inflightFailed == nil {
		t.inflightFailed = make(map[core.SegmentID]bool)
	}
	t.inflightFailed[seg] = true
}

// RetirementFailed reports whether seg's in-flight class marks stand over a
// retirement that failed after removing or renaming storage.
func (t *Tracker) RetirementFailed(seg core.SegmentID) bool {
	t.rm.Lock()
	defer t.rm.Unlock()
	return t.inflightFailed[seg]
}

// GateQueuedHandover is the queued retirement's gate, run under the
// segment's claim: it walks the segment's current identity classes and takes
// the queued class marks unless a class-mate's flight refuses, refusing a
// segment held again so its retry does not unlink the class's last
// placement. The walk runs on every pass because a repack may have
// re-registered a class in the segment since the worker's own mark. Any
// refusal after the marks were taken is released by the failed hook before
// the claim goes.
func (t *Tracker) GateQueuedHandover(seg core.SegmentID) error {
	busy, release := t.takeClassesInFlight(seg, true)
	if busy != nil {
		return segment.ErrClassInFlight
	}
	if t.Held(seg) {
		release()
		return segment.ErrHeld
	}
	return nil
}

// ValidateDirectHandover re-walks the current identity classes of seg under
// the claim a direct hand-over took, marking any class registered since its
// pre-claim mark under the hand-over's standing token, then re-reads Held. It
// answers segment.ErrClassInFlight when a class-mate's flight refuses and
// segment.ErrHeld when the segment is held again. The caller's token must
// already stand from MarkClassesInFlight; this adds no token of its own.
func (t *Tracker) ValidateDirectHandover(seg core.SegmentID) error {
	t.rm.Lock()
	classes, busy := t.classesOfLocked(seg)
	if len(busy) > 0 {
		t.rm.Unlock()
		return segment.ErrClassInFlight
	}
	if len(classes) > 0 {
		if t.inflight == nil {
			t.inflight = make(map[recId]core.SegmentID)
		}
		for _, id := range classes {
			t.inflight[id] = seg
		}
	}
	t.rm.Unlock()
	if t.Held(seg) {
		return segment.ErrHeld
	}
	return nil
}

// inSet answers the member check, or true when none was set: without one
// nothing may be assumed gone, so a snapshot is taken as it was given.
func (t *Tracker) inSet(seg core.SegmentID) bool {
	if t.member == nil {
		return true
	}
	return t.member(seg)
}

// Newest returns the live registered record of file with the greatest
// sequence number, breaking a tie by place (segment then offset), and true;
// false when the file has no placed registered record. The tracker registers
// header-only records, so a removal is named here when the index, which names
// content alone, cannot. A registration with no placement is skipped: the
// open registers some header-only records before their slots are known.
func (t *Tracker) Newest(file core.FileID) (Rec, bool) {
	t.rm.Lock()
	defer t.rm.Unlock()

	var best Rec
	found := false
	for rec := range t.recs[file] {
		if rec.Loc.Segment == 0 || rec.Loc.Len == 0 {
			continue
		}
		if !found || rec.Seq > best.Seq ||
			(rec.Seq == best.Seq && (rec.Loc.Segment > best.Loc.Segment ||
				(rec.Loc.Segment == best.Loc.Segment && rec.Loc.Off > best.Loc.Off))) {
			best, found = rec, true
		}
	}
	return best, found
}

// Held reports whether seg still holds anything: bytes of held or retained
// extents, a live header-only record — the last placement of one, by the
// identities rule: a record its class holds in two or more places holds
// nothing — a deferred loss, or an ended hold. No byte the index counts and
// no registration the tracker keeps, and the two flags a segment carries
// beside them, are ever released by anything but the events below. Held
// reads the index's counters and the tracker's atomics, taking no lock,
// allocating nothing and never reading the segment.
func (t *Tracker) Held(seg core.SegmentID) bool {
	return t.isHeld(seg, t.stateOf(seg))
}

// Register counts rec's record live in its segment, whatever its kind: what
// keeps it is decided where its liveness can change, not here — beside the
// class hold rule, which applies it here: a registration of a placement
// whose identity class was standing alone moves the class's weight onto
// this placement's segment, while one that stands a second placement beside
// a first ends both placements' holds (the identities rule, and the class's
// re-hold once either is lost). The record's file is kept under the segment
// whatever the record goes on to hold, so a segment that leaves the set can
// still name the files its records touched. A registration ends a hold only
// through the class rule — the original's, when its copy lands — and the
// crossing it makes fires like any release's; no other registration does.
//
// decision: the record is counted live unconditionally, even where the drop
// test would already answer droppable. The drops belong to the re-test
// events, the one place liveness changes: a record registered already
// droppable — a marker settled before its registration reaches the tracker,
// a caller registering straight from an index a settle already covered —
// drops at the next event of its file or at its segment's retirement,
// exactly like one that turned droppable later. Unregister stays paired
// one-to-one with whatever registered, without asking the drop test, so a
// release never races a re-test over one count.
//
// Every registration also enters the file's re-test registry, keyed by the
// whole record with a count of its live registrations — the one table the
// events and Droppable consult. The segment's count is raised before the
// registry entry is inserted: a release or re-test racing the register in
// that window takes only what the registry already holds, so it cannot
// spend this registration's count, and a Held read in it errs on the held
// side — the safe direction, a segment kept a moment past its last record.
//
// The caller's contract: every append path calls Register exactly once per
// header-only record the path appends, before the segment carrying the
// record can seal — the re-test events answer from the registry alone, so
// a record nothing registered is one no re-test can release — and pairs it
// with Unregister only for records the path unregisters by its own rules,
// letting the registry own every re-test release instead: a caller's
// Unregister of what a re-test already took answers nothing, by design.
// The registration path that must not be missed is a failed window's
// re-append of a header-only record, which RegisterReappend registers at
// its new home, and the registration of a rebuilt journal's records at
// open, which must have run before the retirement worker starts — a rebuild
// that registered nothing leaves its segments answering not held and hands
// them straight to retirement. The journal's settle path does re-test live
// records: it
// relays a settle into the tracker's re-test of the settled file, so a
// registered removal or loss record's liveness ends with its marker's
// settle, and only a record whose settle never comes stays counted until
// its segment retires.
func (t *Tracker) Register(rec Rec) {
	t.rm.Lock()
	// An explicit registration supersedes what a re-test released at the
	// same placement, so a carry cannot relearn one record twice.
	if rel := t.released[rec.Seg]; rel != nil {
		delete(rel, rec)
		if len(rel) == 0 {
			delete(t.released, rec.Seg)
		}
	}
	first, reappend := t.takePendingReappendLocked(rec.Loc)
	var crossed []core.SegmentID
	var rel []spentRec
	var unpin []core.SegmentID
	retest := false
	file := rec.File
	if reappend {
		if rec.Kind == format.KindLoss && rec.Tag != 0 && rec.Named != 0 {
			t.noteLossSegmentLocked(rec.Tag, rec.Seg, rec.Named)
		}
		unpin = append(unpin, first.Segment)
		cp := rec
		cp.Seg = first.Segment
		cp.Loc = first
		crossed = append(crossed, t.addLocked(cp)...)
		c, r, u, rt, f := t.followReappendsLocked(cp)
		crossed = append(crossed, c...)
		rel = append(rel, r...)
		unpin = append(unpin, u...)
		retest = retest || rt
		file = f
	} else {
		crossed = append(crossed, t.addLocked(rec)...)
	}
	t.rm.Unlock()
	// The class's doubling lowers another segment's count under rm; its
	// crossing fires only here, once the registry lock is down, like every
	// release's candidate does.
	t.fireCrossed(crossed)
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	if retest {
		t.retest(file)
	}
	for _, seg := range unpin {
		t.Unpin(seg)
	}
}

// RegisterPublished registers rec with the tracker and releases the pin its
// append raised on rec.Seg, the pair every datapath append path runs once its
// record is named. Call it only for a record whose AppendRoll pinned its
// segment; a refused append owes both nothing.
func (t *Tracker) RegisterPublished(rec Rec) {
	t.Register(rec)
	t.Unpin(rec.Seg)
}

// AbandonReappend records that the record at oldLoc will never be
// registered: its append failed after the bytes reached the stream. Any
// handoff already made for it is dropped, and a later re-append of the
// record or of one of its copies is let through without a pin.
func (t *Tracker) AbandonReappend(oldLoc segment.Location) {
	if oldLoc == (segment.Location{}) {
		return
	}
	t.rm.Lock()
	segs := t.abandonReappendsLocked(oldLoc)
	t.rm.Unlock()
	for _, seg := range segs {
		t.Unpin(seg)
	}
}

// abandonReappendsLocked marks seed and every handoff connected to it as
// abandoned, removes those entries, and returns the copy segments whose pins
// the caller releases. The caller holds rm.
func (t *Tracker) abandonReappendsLocked(seed segment.Location) []core.SegmentID {
	if t.abandonedReappends == nil {
		t.abandonedReappends = make(map[segment.Location]struct{})
	}
	t.abandonedReappends[seed] = struct{}{}
	var segs []core.SegmentID
	for {
		changed := false
		for old, next := range t.pendingReappends {
			_, oldGone := t.abandonedReappends[old]
			_, newGone := t.abandonedReappends[next]
			if !oldGone && !newGone {
				continue
			}
			delete(t.pendingReappends, old)
			t.abandonedReappends[old] = struct{}{}
			t.abandonedReappends[next] = struct{}{}
			segs = append(segs, next.Segment)
			changed = true
		}
		if !changed {
			return segs
		}
	}
}

// dropPendingChainUntilLocked removes the handoff chain from loc up to, but
// not including, stop, and returns the copy segments whose pins the caller
// must release. A chain that never reaches stop is removed whole. The caller
// holds rm.
func (t *Tracker) dropPendingChainUntilLocked(loc, stop segment.Location) []core.SegmentID {
	var segs []core.SegmentID
	seen := make(map[segment.Location]bool)
	for loc != stop && !seen[loc] {
		seen[loc] = true
		next, ok := t.pendingReappends[loc]
		if !ok {
			break
		}
		delete(t.pendingReappends, loc)
		segs = append(segs, next.Segment)
		loc = next
	}
	return segs
}

// dropPendingChainLocked removes the handoff chain that starts at loc and
// returns the copy segments whose pins the caller must release. The caller
// holds rm.
func (t *Tracker) dropPendingChainLocked(loc segment.Location) []core.SegmentID {
	return t.dropPendingChainUntilLocked(loc, segment.Location{})
}

// dropPendingReappendsLocked removes every pending re-append that names loc
// as its old or new place, and the chains those entries lead, and returns the
// copy segments whose hold the caller must release once rm is down. The
// caller holds rm.
func (t *Tracker) dropPendingReappendsLocked(loc segment.Location) []core.SegmentID {
	var segs []core.SegmentID
	for old, next := range t.pendingReappends {
		if old != loc && next != loc {
			continue
		}
		delete(t.pendingReappends, old)
		segs = append(segs, next.Segment)
		segs = append(segs, t.dropPendingChainLocked(next)...)
	}
	return segs
}

// takePendingReappendLocked returns and clears the re-appended place waiting
// on loc's registration, if one raced ahead of it. The entry's pin on the
// copy's segment stays until the caller has registered the copy and calls
// Unpin. The caller holds rm.
func (t *Tracker) takePendingReappendLocked(loc segment.Location) (segment.Location, bool) {
	if loc == (segment.Location{}) || t.pendingReappends == nil {
		return segment.Location{}, false
	}
	next, ok := t.pendingReappends[loc]
	if ok {
		delete(t.pendingReappends, loc)
	}
	return next, ok
}

// RegisterReappend registers the copy of a header-only record that a failed
// window re-appended from oldLoc to newLoc. The original registration carries
// the flags the record's drop rule needs — a loss's named sequence and synced
// state, a hold's cut — so the copy is cloned from it rather than rebuilt
// from the header. The live registration moves to the copy: the failed
// original is not a fallback, and leaving both would let the identity class's
// two-segment rule make the durable copy weightless while the failed one
// survives. A confirmed forget source is the exception, since it is already
// durable and can safely stay beside its unconfirmed copy. When the original
// append's registration has not landed yet, the new place waits in
// pendingReappends and the registration picks it up.
func (t *Tracker) RegisterReappend(oldLoc, newLoc segment.Location) {
	if oldLoc == newLoc {
		return
	}
	t.rm.Lock()
	src, ok := t.recByLoc[oldLoc]
	if !ok {
		// The append's caller has not registered the original yet. If the
		// append already failed, no registration is coming: let the copy
		// through without a handoff or a pin, and remember its place so a
		// chained re-append is let through too.
		if t.abandonedReappends != nil {
			_, oldGone := t.abandonedReappends[oldLoc]
			_, newGone := t.abandonedReappends[newLoc]
			if oldGone || newGone {
				t.abandonedReappends[oldLoc] = struct{}{}
				t.abandonedReappends[newLoc] = struct{}{}
				t.rm.Unlock()
				return
			}
		}
		// If a re-test already released oldLoc, its registration already landed
		// and will not arrive again. Track the moved copy in released (without
		// leaving a stranded pendingReappends pin) and still note a loss copy's
		// segment for covering forgets whose snapshots track on-disk bytes.
		for relRec := range t.released[oldLoc.Segment] {
			if relRec.Loc != oldLoc {
				continue
			}
			cp := relRec
			cp.Seg = newLoc.Segment
			cp.Loc = newLoc
			t.releasedSpent(cp)
			if cp.Kind == format.KindLoss && cp.Tag != 0 && cp.Named != 0 {
				t.noteLossSegmentLocked(cp.Tag, cp.Seg, cp.Named)
			}
			var unpin []core.SegmentID
			for {
				next, hasNext := t.takePendingReappendLocked(cp.Loc)
				if !hasNext {
					break
				}
				unpin = append(unpin, next.Segment)
				if next == cp.Loc {
					break
				}
				cp.Seg = next.Segment
				cp.Loc = next
				t.releasedSpent(cp)
				if cp.Kind == format.KindLoss && cp.Tag != 0 && cp.Named != 0 {
					t.noteLossSegmentLocked(cp.Tag, cp.Seg, cp.Named)
				}
			}
			t.rm.Unlock()
			for _, seg := range unpin {
				t.Unpin(seg)
			}
			return
		}
		// Leave the new place for the registration to pick up, and pin
		// the copy's segment so it cannot retire before the caller lands.
		if t.pendingReappends == nil {
			t.pendingReappends = make(map[segment.Location]segment.Location)
		}
		replaced, had := t.pendingReappends[oldLoc]
		var drop []core.SegmentID
		if had && replaced != newLoc {
			drop = t.dropPendingChainUntilLocked(replaced, newLoc)
		}
		t.pendingReappends[oldLoc] = newLoc
		t.Pin(newLoc.Segment)
		t.rm.Unlock()
		if had {
			t.Unpin(replaced.Segment)
		}
		for _, seg := range drop {
			t.Unpin(seg)
		}
		return
	}
	cp, crossed, rel, retest, moved := t.reappendLocked(src, newLoc)
	var unpin []core.SegmentID
	file := src.File
	if moved {
		var c []core.SegmentID
		var r []spentRec
		var rt bool
		c, r, unpin, rt, file = t.followReappendsLocked(cp)
		crossed = append(crossed, c...)
		rel = append(rel, r...)
		retest = retest || rt
	}
	t.rm.Unlock()
	t.fireCrossed(crossed)
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	if retest {
		t.retest(file)
	}
	for _, seg := range unpin {
		t.Unpin(seg)
	}
}

// reappendLocked moves src's live registration to newLoc under rm, cloning
// the Rec's flags into the copy. It returns the copy, the class crossings,
// the releases, whether a re-test is owed, and whether the move happened.
func (t *Tracker) reappendLocked(src Rec, newLoc segment.Location) (Rec, []core.SegmentID, []spentRec, bool, bool) {
	cp := src
	cp.Seg = newLoc.Segment
	cp.Loc = newLoc
	if cp.Kind == format.KindForget {
		crossed, rel, retest, moved := t.moveForgetReappendLocked(src, cp)
		return cp, crossed, rel, retest, moved
	}
	// The old place is a failed window's copy: it is not a fallback for the
	// re-appended record. Move the live registration rather than leave two
	// placements whose class weight can let the durable copy retire while
	// the failed one survives.
	delta, taken := t.take(src)
	if !taken {
		return cp, nil, nil, false, false
	}
	marks := maps.Clone(t.marks[src])
	delete(marks, cp.Seg)
	t.markTaken(src)
	rel := []spentRec{{rec: src, delta: delta}}
	crossed := t.addLocked(cp)
	if len(marks) > 0 {
		if t.marks == nil {
			t.marks = make(map[Rec]map[core.SegmentID]struct{})
		}
		t.marks[cp] = marks
	}
	return cp, crossed, rel, false, true
}

// followReappendsLocked moves src through every re-append handoff already
// waiting on its current place, under one rm hold, so a chain of copies is
// registered at its final home before any sweep can take an intermediate
// one. It returns the segments whose handoff pins the caller releases after
// unlocking. The caller holds rm.
func (t *Tracker) followReappendsLocked(src Rec) ([]core.SegmentID, []spentRec, []core.SegmentID, bool, core.FileID) {
	var crossed []core.SegmentID
	var rel []spentRec
	var unpin []core.SegmentID
	retest := false
	file := src.File
	for {
		next, ok := t.takePendingReappendLocked(src.Loc)
		if !ok {
			break
		}
		unpin = append(unpin, next.Segment)
		if next == src.Loc {
			break
		}
		cp, c, r, rt, moved := t.reappendLocked(src, next)
		if !moved {
			break
		}
		crossed = append(crossed, c...)
		rel = append(rel, r...)
		retest = retest || rt
		file = cp.File
		src = cp
	}
	return crossed, rel, unpin, retest, file
}

// fireCrossed fires the candidate for each segment a class transition
// crossed to not held under the registry lock: the callback can re-enter
// that registry — a consumer claiming the crossing reaches back through the
// tracker's own events — so it never runs under rm.
func (t *Tracker) fireCrossed(crossed []core.SegmentID) {
	for _, seg := range crossed {
		if t.candidate != nil {
			t.candidate(seg)
		}
	}
}

// count raises rec's segment count: the half of a registration that
// precedes its registry entry. The raise errs on the held side — a Held read
// before the registry holds the registration must answer by what is held —
// and runs only for the registrations the class hold rule gives weight to, so
// a registration of a placement in one class of two or more raises nothing it
// would have to take back. The segment's files table is not raised here:
// addLocked enters it for every registration, so the table is complete over
// registered records while the weight is not.
func (t *Tracker) count(rec Rec) {
	st := t.entry(rec.Seg)
	st.mu.Lock()
	st.live.Add(1)
	st.mu.Unlock()
}

// addLocked inserts one registration of rec into the file's registry and
// moves the live counts the class hold rule crosses: a registration of a
// placement in its class's sole segment adds to that segment's weight —
// count(), raised under the same rm so no release can interleave the raise
// and the entry — while a registration that first stands a second SEGMENT of
// the class doubles it and spends the sole segment's whole weight, the
// transition that frees it for retirement. A registration inside one of the
// class's already-standing segments — a second copy at another offset —
// moves nothing, for the class holds nothing while it spans two or more.
// The placement enters the registry before any mate's count goes, so a Held
// read between errs on the held side. Each lower that crosses a segment
// returns it in crossed, for the caller to fire the candidate on once rm is
// down: the candidate can re-enter the registry, so it never runs under the
// lock. The caller holds rm.
func (t *Tracker) addLocked(rec Rec) (crossed []core.SegmentID) {
	if t.recs == nil {
		t.recs = make(map[core.FileID]map[Rec]int)
	}
	if t.recs[rec.File] == nil {
		t.recs[rec.File] = make(map[Rec]int)
	}
	if t.identities == nil {
		t.identities = make(map[recId]map[core.SegmentID]map[Rec]struct{})
	}
	if rec.Loc != (segment.Location{}) {
		if t.recByLoc == nil {
			t.recByLoc = make(map[segment.Location]Rec)
		}
		t.recByLoc[rec.Loc] = rec
	}
	// The files table names every file the segment holds a registered record
	// of, weightless or not, so a walk scoped to it reaches them all.
	st := t.entry(rec.Seg)
	st.mu.Lock()
	st.files[rec.File] = struct{}{}
	st.mu.Unlock()
	if rec.Kind == format.KindHold {
		k := cutKey{tag: rec.Tag, cut: rec.Cut}
		if t.holdSegs == nil {
			t.holdSegs = make(map[cutKey]map[core.SegmentID]struct{})
		}
		if t.holdSegs[k] == nil {
			t.holdSegs[k] = make(map[core.SegmentID]struct{})
		}
		t.holdSegs[k][rec.Seg] = struct{}{}
	}
	// A reconcile record's placement enters reconSegs whatever its own drop
	// rule later answers of it — settled or not, its bytes keep the segment
	// on disk until the durable unlink, and the settling records above it
	// wait on that (RFC 1 §7.2), not on the registration its settle spent.
	if rec.Kind == format.KindReconcile {
		if t.reconSegs == nil {
			t.reconSegs = make(map[core.SegmentID]map[core.Seq]struct{})
		}
		if t.reconSegs[rec.Seg] == nil {
			t.reconSegs[rec.Seg] = make(map[core.Seq]struct{})
		}
		t.reconSegs[rec.Seg][rec.Seq] = struct{}{}
	}
	// A per-range reconciled record's range names the one segment whose
	// unlink or recycle it waits on (RFC 1 §7.2), an entry held past the
	// record's own release like every wait the durable unlinks end. A
	// segment whose removal is already durable — the range's segment can
	// leave between the open that counted it and the record this
	// registration answers — enters nothing, exactly as RegisterForget prunes
	// a snapshot of a segment already gone: the wait it would name has no
	// second durable unlink to end it, and the record registers already
	// droppable instead.
	if rec.Kind == format.KindReconciled && rec.RangeSeg != 0 && t.inSet(rec.RangeSeg) {
		if t.rangeSegs == nil {
			t.rangeSegs = make(map[core.SegmentID]struct{})
		}
		t.rangeSegs[rec.RangeSeg] = struct{}{}
	}
	if rec.Kind == format.KindLoss && rec.Tag != 0 && rec.Named != 0 {
		t.noteLossSegmentLocked(rec.Tag, rec.Seg, rec.Named)
	}
	id := identityOf(rec)
	t.addSegClassLocked(rec.Seg, id)
	if t.identities[id] == nil {
		t.identities[id] = make(map[core.SegmentID]map[Rec]struct{})
	}
	class := t.identities[id]
	before := len(class)
	if before == 0 || (before == 1 && class[rec.Seg] != nil) {
		// The class's sole segment — standing, or as of this registration
		// — holds the class's weight, and this registration adds a unit to
		// it, whatever placement inside the segment it names.
		t.count(rec)
		if class[rec.Seg] == nil {
			class[rec.Seg] = make(map[Rec]struct{})
		}
		class[rec.Seg][rec] = struct{}{}
		t.recs[rec.File][rec]++
		return nil
	}
	// The class spans two or more distinct segments — already, or as of
	// this registration — so it carries no weight: no count is raised, and
	// the placement enters the registry before any mate's count goes, so a
	// Held read between errs on the held side.
	if class[rec.Seg] == nil {
		class[rec.Seg] = make(map[Rec]struct{})
	}
	class[rec.Seg][rec] = struct{}{}
	t.recs[rec.File][rec]++
	if before == 1 {
		// The registration stands the class's second segment beside a sole
		// one: the class holds nothing from here, so that sole segment's
		// whole weight — the sum over its placements' counts — goes with
		// the doubling.
		for other := range class {
			if other == rec.Seg {
				continue
			}
			if t.lowerDeferred(other, t.segWeight(class, other)) {
				crossed = append(crossed, other)
			}
		}
	}
	return crossed
}

// segWeight returns the registration count a class's placements in seg
// carry — summed over every placement still registered in the segment — the
// weight the class's rule holds on its sole segment and re-holds on a
// surviving one. The caller holds rm.
func (t *Tracker) segWeight(class map[core.SegmentID]map[Rec]struct{}, seg core.SegmentID) int64 {
	var n int64
	for rec := range class[seg] {
		n += int64(t.recs[rec.File][rec])
	}
	return n
}

// Unregister stops counting rec's record live in its segment — one
// registration taken from the file's registry, and the count lowered only
// for one the registry held: a record already dropped by a re-test or by
// its segment's retirement releases nothing a second time, so a caller
// whose paired release arrives after a re-test cannot take another
// record's count. A release of what nothing counted changes nothing, and
// one of a record carried in two places releases that one registration
// only — the other placement's registration is not the release's to take,
// and the release ends the class's hold only by leaving the class one
// placement wide, whose re-hold take() owns. When the release leaves the
// segment holding nothing, the candidate fires once with the segment's id,
// after every lock of the tracker's is released.
//
// The tracker's own releases are the only thing that fires the candidate;
// nothing here watches the index. A segment that goes not held by its bytes
// leaving alone — a release, a loss, a retirement of its ranges — is covered
// where those counters move: the index delta path re-asks the segments its
// update named, and a candidacy scan over the sealed segments catches what
// no event did. A consumer of the candidate treats it as a prompt, never as
// a fact: it claims the segment and re-checks Held under the claim before
// retiring anything.
func (t *Tracker) Unregister(rec Rec) {
	t.rm.Lock()
	delta, held := t.take(rec)
	if held {
		t.forgetTaken(rec)
		t.markTaken(rec)
	}
	t.rm.Unlock()
	if !held {
		return
	}
	t.releaseCount(rec, delta)
}

// take removes one registration of rec from its file's registry, reporting
// whether one was there and how much live count its release owes rec's own
// segment: one registration of an identity class standing in its sole
// segment, none for one a class spans two or more segments in — the class
// holds nothing in them, by the identities rule — and none for a placement
// whose segment the class no longer spans, an unlinked one whose weight the
// unlinked report re-attributed to the survivor. A take that empties the
// placement's own segment, leaving its class one segment wide, re-holds the
// surviving segment by the sum of its placements' counts before the
// registration goes — under the same rm the take runs in, so no Held reader
// can see the class holding a record while the survivor's segment reads
// not held. The registry is the authority a release answers by, so only a
// record the registry holds may lower a segment's count. The caller holds
// rm.
func (t *Tracker) take(rec Rec) (delta int64, taken bool) {
	rs, ok := t.recs[rec.File]
	if !ok {
		return 0, false
	}
	n, ok := rs[rec]
	if !ok || n <= 0 {
		return 0, false
	}
	id := identityOf(rec)
	t.takeSegClassLocked(rec.Seg, id)
	class := t.identities[id]
	delta = 1
	if class != nil {
		if _, mine := class[rec.Seg]; !mine {
			// The placement's segment left the class at its unlink — the
			// unlinked report re-held the survivor for the whole class
			// there — so this take owes the gone segment's own count
			// nothing. A class the unlink emptied reads nil here and keeps
			// its weight to spend: that one was never re-attributed.
			delta = 0
		}
	}
	if len(class) > 1 {
		// The class spans two or more distinct segments, so this
		// placement's own segment carries none of its weight. The take
		// that empties this placement's segment — its segment's last
		// placement, this registration its last unit — is the transition
		// that re-holds the surviving segment, by the sum of its
		// placements' counts, and it is raised before the registry entry
		// goes, so the class never holds a record no segment counts.
		delta = 0
		last := false
		if ps := class[rec.Seg]; ps != nil {
			_, in := ps[rec]
			last = n == 1 && in && len(ps) == 1
		}
		if last && len(class) == 2 {
			for other := range class {
				if other != rec.Seg {
					t.raiseDeferred(class, other)
				}
			}
		}
	}
	if n > 1 {
		rs[rec] = n - 1
		return delta, true
	}
	if rec.Loc != (segment.Location{}) {
		if indexed, ok := t.recByLoc[rec.Loc]; ok && indexed == rec {
			delete(t.recByLoc, rec.Loc)
		}
	}
	delete(rs, rec)
	if len(rs) == 0 {
		delete(t.recs, rec.File)
	}
	if class != nil {
		if ps := class[rec.Seg]; ps != nil {
			delete(ps, rec)
			if len(ps) == 0 {
				delete(class, rec.Seg)
			}
		}
		if len(class) == 0 {
			delete(t.identities, id)
		}
	}
	return delta, true
}

// raiseDeferred re-adds the survivor's weight to its segment's live count,
// under the same rm the take that empties its class's other placement runs
// in: the class held nothing while two placements stood, and its last
// placement holds again — by that placement's registration count — the
// moment the other goes. The raised placements' files enter the survivor's
// files table beside the count: the carry's walk enumerates a segment's
// registrations through that table alone, and a survivor whose placements
// all arrived as the carry's own copies, which enter no file, would answer
// held over records no walk can reach. A raise makes no segment less held,
// so it fires no candidacy and reads no crossing.
func (t *Tracker) raiseDeferred(class map[core.SegmentID]map[Rec]struct{}, seg core.SegmentID) {
	by := t.segWeight(class, seg)
	if by <= 0 {
		return
	}
	st := t.stateOf(seg)
	if st == nil {
		// A class collapses only over records its segments registered, and
		// every registration enters its segment's files table — the head
		// of addLocked, before the doubling branch — so the survivor
		// reaches the raise holding the state its own registrations made.
		// No path a live class stands on meets this branch: it stays for a
		// registry that has drifted, weight standing over a segment no
		// registration created state for, and makes that segment's state
		// here rather than losing the class's weight with the raise.
		st = t.entry(seg)
	}
	st.mu.Lock()
	for rec := range class[seg] {
		st.files[rec.File] = struct{}{}
	}
	st.live.Add(by)
	st.mu.Unlock()
}

// lowerDeferred takes by units from the live count of seg's state while the
// registry lock is still up — count()'s raise coming back, a sole
// placement's weight spent when its class doubles — reporting whether the
// removal crossed seg to not held, for the caller to fire the candidate once
// rm is down: the candidate can re-enter the registry, so it never runs under
// it. Clamped at zero like lowerCount, from the same defensive floor: a
// registry no transition should have made spends no other record's count.
func (t *Tracker) lowerDeferred(seg core.SegmentID, by int64) bool {
	if by <= 0 {
		return false
	}
	st := t.stateOf(seg)
	if st == nil {
		return false
	}
	st.mu.Lock()
	if st.live.Load() <= 0 {
		st.mu.Unlock()
		return false
	}
	wasHeld := t.isHeld(seg, st)
	if by > st.live.Load() {
		by = st.live.Load()
	}
	st.live.Add(-by)
	held := t.isHeld(seg, st)
	st.mu.Unlock()
	return wasHeld && !held
}

// spentRec is one registration a release path has taken from the registry —
// the re-test's release, a caller's Unregister, a retirement's sweep — with
// the live count its release owes the record's own segment: one unit for a
// registration of an identity class standing alone, none for one a class
// holds in two or more places.
type spentRec struct {
	rec   Rec
	delta int64
}

// markClassesInFlight answers the retirement gate's question for seg's
// hand-over: every identity class with a registration still live in seg is
// collected under the registry lock and, unless one of them is already in
// flight, marked in flight by seg all in the same critical section — a
// sweep or another hand-over cannot interleave the decision, whatever
// goroutines run it — and the hand-over is refused while any of the classes
// is. The caller holds the segment's claim; nothing here hands over, so the
// mark a refusal leaves belongs to the flight the refused candidate waits
// on, and a refused candidate is its caller's to requeue: its next pass
// finds the mark gone only after the flight's sweep re-held the survivor or
// emptied the class, so the answer asks for nothing but the gate's own
// state. A segment carrying no registered record has no class to mark and
// no flight to owe, whatever else it holds.
//
// A mark naming the candidate itself is not busy for it: a hand-over that
// never reached its sweep — a retirer's re-check finding the segment held
// again, a pass whose carry kept it — leaves its own marks standing while
// the segment stays a member, and a segment refused by them would never be
// reclaimed again. Re-handing the same segment adds this hand-over's token
// to the marks' owners, which its own release gives back while another
// hand-over's token still holds the marks.
//
// The walk reads segClasses[seg], the per-segment class index kept in step
// with recs under rm, so its cost is the segment's classes rather than every
// registered record.
func (t *Tracker) markClassesInFlight(seg core.SegmentID) (refused bool) {
	refused, _ = t.markClassesInFlightOwned(seg)
	return refused
}

// markClassesInFlightOwned is markClassesInFlight with the release of the
// hand-over's token, for a caller that hands the marks back on a refusal it
// answers itself.
func (t *Tracker) markClassesInFlightOwned(seg core.SegmentID) (refused bool, release func()) {
	busy, rel := t.takeClassesInFlight(seg, false)
	return busy != nil, rel
}

// markClassesInFlightQueued is markClassesInFlightOwned for the retirement
// worker's queued hand-over, whose token a failed queued retirement gives
// back through ReleaseQueuedClassesInFlight.
func (t *Tracker) markClassesInFlightQueued(seg core.SegmentID) (refused bool, release func()) {
	busy, rel := t.takeClassesInFlight(seg, true)
	return busy != nil, rel
}

// addSegClassLocked counts one registration of id in seg. The caller holds
// rm.
func (t *Tracker) addSegClassLocked(seg core.SegmentID, id recId) {
	if t.segClasses == nil {
		t.segClasses = make(map[core.SegmentID]map[recId]int)
	}
	if t.segClasses[seg] == nil {
		t.segClasses[seg] = make(map[recId]int)
	}
	t.segClasses[seg][id]++
}

// takeSegClassLocked releases one registration of id in seg, dropping the
// class and segment entries once empty. The caller holds rm.
func (t *Tracker) takeSegClassLocked(seg core.SegmentID, id recId) {
	set := t.segClasses[seg]
	if set == nil {
		return
	}
	if set[id]--; set[id] <= 0 {
		delete(set, id)
		if len(set) == 0 {
			delete(t.segClasses, seg)
		}
	}
}

// classesOfLocked returns the distinct identity classes registered live in
// seg and the segments their flights name, other than seg itself. The caller
// holds rm.
func (t *Tracker) classesOfLocked(seg core.SegmentID) (classes []recId, busy []core.SegmentID) {
	for id := range t.segClasses[seg] {
		classes = append(classes, id)
		if other, inFlight := t.inflight[id]; inFlight && other != seg && !slices.Contains(busy, other) {
			busy = append(busy, other)
		}
	}
	return classes, busy
}

// MarkClassesInFlight takes the in-flight marks of every identity class with
// a registration live in seg under this hand-over's own token, and answers
// the segments whose flights refuse it and the release that gives the token
// back: no busy segments and a release when the marks were taken, else the
// busy segments and a release that does nothing, with no mark taken. A mark
// naming seg itself is not busy.
func (t *Tracker) MarkClassesInFlight(seg core.SegmentID) ([]core.SegmentID, func()) {
	return t.takeClassesInFlight(seg, false)
}

func (t *Tracker) takeClassesInFlight(seg core.SegmentID, queued bool) (busy []core.SegmentID, release func()) {
	t.rm.Lock()
	defer t.rm.Unlock()
	classes, busy := t.classesOfLocked(seg)
	if len(busy) > 0 {
		return busy, func() {}
	}
	if t.inflight == nil {
		t.inflight = make(map[recId]core.SegmentID)
	}
	if t.inflightOwners == nil {
		t.inflightOwners = make(map[core.SegmentID]map[uint64]bool)
	}
	for _, id := range classes {
		t.inflight[id] = seg
	}
	t.ownerSeq++
	owner := t.ownerSeq
	if t.inflightOwners[seg] == nil {
		t.inflightOwners[seg] = make(map[uint64]bool)
	}
	t.inflightOwners[seg][owner] = queued
	return nil, func() {
		t.rm.Lock()
		wake := t.releaseClassesInFlightLocked(seg, owner)
		t.rm.Unlock()
		if wake {
			t.notifyClassMarksReleased(seg)
		}
	}
}

// ClassesInFlight reports the segments whose in-flight retirements hold an
// identity class registered in seg, nil when none; it takes no mark.
func (t *Tracker) ClassesInFlight(seg core.SegmentID) []core.SegmentID {
	t.rm.Lock()
	defer t.rm.Unlock()
	_, busy := t.classesOfLocked(seg)
	return busy
}

// ReleaseQueuedClassesInFlight releases the retirement worker's queued
// hand-over token for seg when a queued retirement failed after taking its
// claim: a direct hand-over's token stays, its caller releasing it after its
// own retirement answers. The marks go once no token remains, unless the
// segment is marked failed after moving storage, when they stay for a retry.
func (t *Tracker) ReleaseQueuedClassesInFlight(seg core.SegmentID) {
	t.rm.Lock()
	owners := t.inflightOwners[seg]
	if owners == nil {
		t.rm.Unlock()
		return
	}
	for owner, queued := range owners {
		if queued {
			delete(owners, owner)
		}
	}
	wake := false
	if len(owners) == 0 {
		delete(t.inflightOwners, seg)
		if !t.inflightFailed[seg] {
			wake = t.clearClassesInFlightLocked(seg)
		}
	}
	t.rm.Unlock()
	if wake {
		t.notifyClassMarksReleased(seg)
	}
}

// clearClassesInFlightLocked drops every mark and owner naming seg and
// answers whether any stood. The caller holds rm.
func (t *Tracker) clearClassesInFlightLocked(seg core.SegmentID) bool {
	had := false
	for id, retiring := range t.inflight {
		if retiring == seg {
			delete(t.inflight, id)
			had = true
		}
	}
	if _, ok := t.inflightOwners[seg]; ok {
		delete(t.inflightOwners, seg)
		had = true
	}
	if t.inflightFailed[seg] {
		delete(t.inflightFailed, seg)
		had = true
	}
	return had
}

// releaseClassesInFlightLocked gives back one hand-over's token for seg's
// marks and clears the marks once no token remains, unless the segment is
// marked failed after moving storage, when they stay for a retry. It answers
// whether the marks were cleared. A token already cleared with its segment
// does nothing. The caller holds rm.
func (t *Tracker) releaseClassesInFlightLocked(seg core.SegmentID, owner uint64) bool {
	owners := t.inflightOwners[seg]
	if owners == nil {
		return false
	}
	if _, ok := owners[owner]; !ok {
		return false
	}
	delete(owners, owner)
	if len(owners) > 0 {
		return false
	}
	delete(t.inflightOwners, seg)
	if t.inflightFailed[seg] {
		return false
	}
	return t.clearClassesInFlightLocked(seg)
}

// pruneClassesInFlight is the in-flight gate's janitor: a mark is cleared
// only when both of its hand-over's ends lie behind it — the retiring
// segment answers gone from the set, and the registry holds no placement of
// the class in it any more. Both are the sweep's after-effects, so the clear
// is a defensive floor like lowerCount's clamp, unreachable while every
// retirement relays the sweep; the membership leg alone must not clear, for
// a retirement leaves the set before its sweep re-holds the class, a gap in
// which a mark is the only thing keeping a mate's hand-over out. A mark
// whose segment stays a member and a mark whose registrations the registry
// still holds are kept, whichever way they leaked in.
func (t *Tracker) pruneClassesInFlight() {
	t.rm.Lock()
	wake := map[core.SegmentID]bool{}
	for id, retiring := range t.inflight {
		if t.inSet(retiring) {
			continue
		}
		if ps := t.identities[id][retiring]; len(ps) == 0 {
			delete(t.inflight, id)
			wake[retiring] = true
			owned := false
			for _, s := range t.inflight {
				if s == retiring {
					owned = true
					break
				}
			}
			if !owned {
				delete(t.inflightOwners, retiring)
				delete(t.inflightFailed, retiring)
			}
		}
	}
	t.rm.Unlock()
	for seg := range wake {
		t.notifyClassMarksReleased(seg)
	}
}

// SegmentUnlinked reports the unlink of seg, durable or not: the segment
// leaves its classes' span and each class that spanned seg and exactly one
// other segment re-holds that one, by the sum of its placements' counts.
// It releases no registration, lowers no count, and clears the marks and
// owners naming seg alone: the durable signal alone owns the releases (the
// Registrer-forget gate's own decision), and a crash that undoes the unlink
// must find every registration intact — this errs held, adding holds a
// rebuild cannot be owed but can never lose a record to. Whichever of this
// call and the durable sweep runs first performs the transition: the sweep's
// takes find the class already collapsed — one segment, no re-hold — and
// this call finds the placements already released. A failed directory sync,
// whose SegmentRetired never runs, keeps the survivor held through it — the
// one hand-over path that consults no in-flight gate (the open's emptying
// of a recovery-ended segment, which runs alone) would otherwise retire a
// two-wide class's survivor while its unlink is not durable, destroying a
// removal record's last live placements; the pass's own hand-over goes
// through the gate.
func (t *Tracker) SegmentUnlinked(seg core.SegmentID) {
	t.rm.Lock()
	wake := t.clearClassesInFlightLocked(seg)
	defer func() {
		t.rm.Unlock()
		if wake {
			t.notifyClassMarksReleased(seg)
		}
	}()
	// The hand-over's flight ends at the unlink: the class's survivors are
	// re-held below, so its marks go with the landing whether or not the
	// directory sync proved the removal.
	for id := range t.segClasses[seg] {
		class := t.identities[id]
		if class == nil {
			continue
		}
		if _, gone := class[seg]; !gone {
			continue
		}
		if len(class) == 2 {
			// The class spans this segment and exactly one other:
			// removing this side leaves the class one segment wide,
			// which holds from here, by all its placements' counts.
			for other := range class {
				if other != seg {
					t.raiseDeferred(class, other)
				}
			}
		}
		// The placements' REGISTRATIONS stay — the durable signal alone
		// releases them — but the class's span must not claim the gone
		// segment any longer, or a later take of the survivor would
		// compute a two-wide class's delta.
		delete(class, seg)
		if len(class) == 0 {
			delete(t.identities, id)
		}
	}
}

// releaseCount lowers the segment's live count for delta registrations the
// registry has given up — the caller has taken them — with the transition
// logic every release shares: the candidate fires exactly once for the
// held-to-not-held crossing, whichever concurrent release is the one that
// crosses it. delta is zero for the registrations of an identity class held
// in two or more places: their own segments carry none of the class's weight.
// The count never goes below zero: a release with no count left is a pairing
// the registries did not make, and changing nothing is safer than taking a
// count that is not this record's.
func (t *Tracker) releaseCount(rec Rec, delta int64) {
	if delta <= 0 {
		return
	}
	st := t.stateOf(rec.Seg)
	if st == nil {
		return
	}
	t.lowerCount(rec.Seg, st, &st.live)
}

// HasRegistration reports whether the registry holds a live registration of
// rec's identity, in any segment.
func (t *Tracker) HasRegistration(rec Rec) bool {
	t.rm.Lock()
	defer t.rm.Unlock()
	return len(t.identities[identityOf(rec)]) > 0
}

// LiveRecords reports the number of registrations the registry holds live —
// every header-only record currently kept for its own liveness, summed over
// the registry under its lock. It is a read-out for callers that must see a
// registration a settle's relay or a release was to spend, where the index's
// own counters cannot tell a spent registration from the marker that
// covered it.
//
// decision: exported for the journal's inspection surface, whose conformance
// rows read it — the liveness a settle was to end shows in none of the
// index's counters. Withdraw it when the inspection read-out grows the
// registrations themselves.
func (t *Tracker) LiveRecords() int {
	t.rm.Lock()
	defer t.rm.Unlock()
	n := 0
	for _, rs := range t.recs {
		for _, c := range rs {
			n += c
		}
	}
	return n
}

// lowerCount takes one unit from the counter n of seg's state — a released
// registration, a released ended hold — with the transition logic every
// release shares: the candidate fires exactly once for the held-to-not-held
// crossing, whichever concurrent release is the one that crosses it. The
// two isHeld reads span the change under the state's lock, so two releases
// of one segment's last registrations still answer one candidacy. The caller
// has found the state.
//
// The clamp at zero is a defensive floor, unreachable while every release is
// take-gated: the registry hands over one registration per count, so a
// release with no count left is a pairing the registries did not make. It
// stays because a negative count would offset the next live records and make
// Held answer false over them, so changing nothing is the safe direction.
func (t *Tracker) lowerCount(seg core.SegmentID, st *segState, n *atomic.Int64) {
	st.mu.Lock()
	if n.Load() <= 0 {
		t.underflows.Add(1)
		st.mu.Unlock()
		return
	}
	wasHeld := t.isHeld(seg, st)
	n.Add(-1)
	held := t.isHeld(seg, st)
	st.mu.Unlock()
	if wasHeld && !held && t.candidate != nil {
		t.candidate(seg)
	}
}

// SetDeferred counts on the segment one record loss whose dropped record it
// holds: raised when a deferral starts — the record is owed to the copy
// that retires this segment, so the segment stays held while one stands —
// and lowered when a deferral ends, once the copy that writes the loss
// record has it durable. The registry of deferred losses lives with the
// durability layer (loss.go's deferred registry): a deferred Lose stores
// each entry against the segment holding the dropped record, and the pass
// that retires the segment reads them through DeferredAgainst and ends
// each with EndDeferral and SetDeferred(seg, false) once the record's
// place is durable. The open raises the count once per registry entry the
// emptying leaves standing, before the retirement worker starts, and lowers
// it through the deferral's end. The count clamps at zero: an end
// without a start, or a repeated end, lowers nothing. The last end on a
// segment holding nothing else crosses to not held and fires the candidate,
// exactly as any release does.
//
// A segment named here is not re-created for the set's word alone: with a
// member check set, a segment the set no longer holds answers nothing, for
// the same reason a retirement releases before it forgets — without one,
// the caller must not name a segment already retired.
func (t *Tracker) SetDeferred(seg core.SegmentID, on bool) {
	st := t.entryIfLive(seg)
	if st == nil {
		return
	}
	st.mu.Lock()
	wasHeld := t.isHeld(seg, st)
	if on {
		st.deferred.Add(1)
	} else if st.deferred.Load() > 0 {
		st.deferred.Add(-1)
	}
	held := t.isHeld(seg, st)
	st.mu.Unlock()
	if wasHeld && !held && t.candidate != nil {
		t.candidate(seg)
	}
}

// entryIfLive returns the segment's state, making one only when the
// segment can still hold one: with a member check set, a segment the set
// no longer names has no state to make, so a call late on a retired
// segment resurrects nothing and lowers no count. A tracker without a
// membercheck has only the caller's word, and serves it.
func (t *Tracker) entryIfLive(seg core.SegmentID) *segState {
	if !t.inSet(seg) {
		return nil
	}
	return t.entry(seg)
}

// RegisterForget counts rec's record live in its segment beside what every
// registration keeps: a forget record ends what its share tag held below it,
// so it stays live while any of segs — the segments holding records of the
// tag when the forget was appended, the snapshot its caller takes once the
// forget's barrier and re-append ledger have placed every record in flight
// — remains in the set. The record's own segment is excluded, because the
// record retires with it, and no other placement of the same forget
// identity enters the snapshot, so two copies cannot hold each other live.
// A durable newer forget's placement is excluded too, because that forget
// covers a superset of this one; a pending newer forget's placement stays
// until CompleteForget makes it durable.
// A segment of the snapshot already retired before this call — between the
// caller's snapshot and here — is pruned the same way a later retirement
// prunes it, so one hold of rm closes both races without a second registry:
// the registration and the snapshot enter the tracker's tables under it, so
// no re-test of the zero file can see the record without its snapshot and
// drop it, then each segment is re-checked against the member check and one
// already gone leaves now; a retirement that runs after the hold finds the
// snapshot there and prunes it itself. An empty remaining snapshot names a barrier that
// released everything below the forget: the record is droppable the moment
// it is registered, and the registration itself carries the re-test that
// drops it — the zero file a forget record registers under is one no later
// event of the journal reaches, so waiting for one would pin the record's
// own segment for the segment's life. A segment
// pruned by the re-check or by a retirement is gone from the set for good —
// a retired id is never drawn again — so a snapshot never names one twice.
//
// decision: the snapshot is the whole rule and no per-record scan runs: at
// the forget, only the segments whose record bytes of the tag are non-zero
// can hold a record of the tag below the forget's sequence number, because
// every later record of the tag is appended above it. The barrier places
// the records that append inside the file append domains, and the
// durability layer's re-append ledger places the failed-window and
// held-copy re-appends that run outside them: BeginForget drains the ones
// already in their check-and-append section before the snapshot, and
// CompleteForget adds the ones that land before NoteForgotten. A carry
// under the old sequence number counts in its new segment, in the snapshot
// too. The upgrade is a scan of the snapshot's segments for records of the
// tag at each retirement.
//
// decision: the Rec handed here must name its tag: Tag is part of the key of
// every registry this registration enters, so the registration and the
// Unregister that releases it must carry the same one, or the entry sits.
// The registration is the forget's liveness snapshot and nothing more — what
// keeps the record's segment held until every segment that held the tag's
// records below it leaves the set — since the forgetting mark the copy pass
// consults is the share registry the Forget path writes before its barrier,
// not this one. The Forget that appends the record and the open's rebuild
// that reads it back build the Rec from the record's own header, which names
// the tag; nothing else carries it, so the tag is the one field the caller
// must not invent its own value for. The rule holds while a forget record
// names exactly one tag; one that ever carries a second tag identity the
// journal must distinguish overturns it, for the registry key would then
// have to name both.
func (t *Tracker) RegisterForget(rec Rec, segs []core.SegmentID) {
	t.registerForget(rec, segs, false)
}

// RegisterForgetPending registers a forget record whose Forget call has not
// returned durable yet. It keeps the record live with an empty snapshot and
// holds its placement segment in older same-tag snapshots until
// CompleteForget, because a forget that may still fail cannot be relied on
// to cover what an older forget covers.
func (t *Tracker) RegisterForgetPending(rec Rec, segs []core.SegmentID) {
	t.registerForget(rec, segs, true)
}

// registerForget is RegisterForget and RegisterForgetPending. The caller's
// barrier has placed every record of the tag in flight, so the snapshot is
// complete; the record's own segment is excluded because the record retires
// with it, and a durable newer forget's home is excluded because that
// forget covers a superset of this one. A pending newer forget's home stays
// until its completion makes it durable.
func (t *Tracker) registerForget(rec Rec, segs []core.SegmentID, pending bool) {
	t.rm.Lock()
	first, reappend := t.takePendingReappendLocked(rec.Loc)
	placed := rec
	var unpin []core.SegmentID
	if reappend {
		unpin = append(unpin, first.Segment)
		placed.Seg = first.Segment
		placed.Loc = first
	}
	crossed, rel, retest := t.registerForgetLocked(placed, segs, pending, !pending)
	file := rec.File
	if reappend {
		c, r, u, rt, f := t.followReappendsLocked(placed)
		crossed = append(crossed, c...)
		rel = append(rel, r...)
		unpin = append(unpin, u...)
		retest = retest || rt
		file = f
	}
	t.rm.Unlock()
	t.fireCrossed(crossed)
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	if retest {
		t.retest(file)
	}
	for _, seg := range unpin {
		t.Unpin(seg)
	}
}

// registerForgetLocked is registerForget's registry half. It returns the
// crossings to fire, the releases to run, and whether the now-empty completed
// snapshot needs a re-test, all once the caller has dropped rm.
func (t *Tracker) registerForgetLocked(rec Rec, segs []core.SegmentID, pending, confirmed bool) (crossed []core.SegmentID, rel []spentRec, retest bool) {
	crossed = t.addLocked(rec)
	if t.forgets == nil {
		t.forgets = make(map[Rec]map[core.SegmentID]struct{})
	}
	newer := t.durableNewerSegsLocked(rec.Tag, rec.Seq)
	snap := make(map[core.SegmentID]struct{}, len(segs))
	for _, s := range segs {
		if t.keepForgetSegmentLocked(rec, s, newer) {
			snap[s] = struct{}{}
		}
	}
	for s, minNamed := range t.lossSegs[rec.Tag] {
		if minNamed < rec.Seq && t.keepForgetSegmentLocked(rec, s, newer) {
			snap[s] = struct{}{}
		}
	}
	if pending {
		if t.forgetPending == nil {
			t.forgetPending = make(map[Rec]bool)
		}
		t.forgetPending[rec] = true
	} else {
		delete(t.forgetPending, rec)
	}
	if confirmed {
		if t.forgetConfirmed == nil {
			t.forgetConfirmed = make(map[Rec]bool)
		}
		t.forgetConfirmed[rec] = true
	} else {
		delete(t.forgetConfirmed, rec)
	}
	t.forgets[rec] = snap
	t.indexForgetSnapshotLocked(rec, snap)
	t.refreshSameForgetSnapshotsLocked(rec.Tag, rec.Seq)
	if !pending && len(t.forgets[rec]) == 0 {
		delete(t.forgets, rec)
		rel = t.removeFromOlderForgetsLocked(rec.Tag, rec.Seq, rec.Seg)
		return crossed, rel, true
	}
	if !pending {
		rel = append(rel, t.removeFromOlderForgetsLocked(rec.Tag, rec.Seq, rec.Seg)...)
	}
	return crossed, rel, false
}

// refreshSameForgetSnapshotsLocked applies the one-primary rule for a forget
// identity's placements: the confirmed placement with the lowest location
// holds every unconfirmed placement's home, and every other placement holds
// no same-identity home. One durable copy therefore keeps an unsynced copy's
// home alive until it retires, while no two placements hold each other. The
// caller holds rm.
func (t *Tracker) refreshSameForgetSnapshotsLocked(tag core.ShareTag, seq core.Seq) {
	same := t.sameForgetSegsLocked(tag, seq)
	unconfirmed := make(map[core.SegmentID]struct{})
	var primary Rec
	havePrimary := false
	for rec := range t.forgets {
		if rec.Tag != tag || rec.Seq != seq {
			continue
		}
		if t.forgetConfirmed[rec] {
			if !havePrimary || forgetLess(rec, primary) {
				primary, havePrimary = rec, true
			}
		} else {
			unconfirmed[rec.Seg] = struct{}{}
		}
	}
	for rec := range t.forgetPending {
		if rec.Tag == tag && rec.Seq == seq {
			unconfirmed[rec.Seg] = struct{}{}
		}
	}
	for rec, snap := range t.forgets {
		if rec.Tag != tag || rec.Seq != seq {
			continue
		}
		for s := range same {
			if _, ok := snap[s]; ok {
				delete(snap, s)
				t.unindexForgetSegmentLocked(rec, s)
			}
		}
		if !havePrimary || rec != primary {
			continue
		}
		for s := range unconfirmed {
			if s == rec.Seg || !t.inSet(s) {
				continue
			}
			if _, ok := snap[s]; ok {
				continue
			}
			snap[s] = struct{}{}
			t.indexForgetSegmentLocked(rec, s)
		}
	}
}

// forgetLess orders placements for the primary choice: the lowest location,
// then the segment, so the choice is stable across map iterations.
func forgetLess(a, b Rec) bool {
	if a.Loc.Segment != b.Loc.Segment {
		return a.Loc.Segment < b.Loc.Segment
	}
	if a.Loc.Off != b.Loc.Off {
		return a.Loc.Off < b.Loc.Off
	}
	return a.Seg < b.Seg
}

// hasConfirmedForgetLocked reports whether any placement of the identity is
// known durable. The caller holds rm.
func (t *Tracker) hasConfirmedForgetLocked(tag core.ShareTag, seq core.Seq) bool {
	for rec := range t.forgets {
		if rec.Tag == tag && rec.Seq == seq && t.forgetConfirmed[rec] {
			return true
		}
	}
	return false
}

// keepForgetSegmentLocked reports whether s belongs in rec's snapshot: never
// rec's own placement, never one a durable newer forget covers, and never one
// already retired. The caller holds rm.
func (t *Tracker) keepForgetSegmentLocked(rec Rec, s core.SegmentID, newer map[core.SegmentID]struct{}) bool {
	if s == rec.Seg {
		return false
	}
	if _, ok := newer[s]; ok {
		return false
	}
	// The re-check runs under the registry's own lock, so a SegmentRetired
	// pruning this snapshot waits it out and finds what is left; one that
	// already ran is answered here by the member check.
	return t.inSet(s)
}

// indexForgetSnapshotLocked enters rec in the snapshot-segment index for
// every segment of snap. The caller holds rm.
func (t *Tracker) indexForgetSnapshotLocked(rec Rec, snap map[core.SegmentID]struct{}) {
	for s := range snap {
		t.indexForgetSegmentLocked(rec, s)
	}
}

// indexForgetSegmentLocked enters rec in seg's snapshot bucket. The caller
// holds rm.
func (t *Tracker) indexForgetSegmentLocked(rec Rec, seg core.SegmentID) {
	if t.forgetSegs == nil {
		t.forgetSegs = make(map[core.SegmentID]map[Rec]struct{})
	}
	if t.forgetSegs[seg] == nil {
		t.forgetSegs[seg] = make(map[Rec]struct{})
	}
	t.forgetSegs[seg][rec] = struct{}{}
}

// unindexForgetSegmentLocked removes rec from seg's snapshot bucket. The
// caller holds rm.
func (t *Tracker) unindexForgetSegmentLocked(rec Rec, seg core.SegmentID) {
	rs := t.forgetSegs[seg]
	if rs == nil {
		return
	}
	delete(rs, rec)
	if len(rs) == 0 {
		delete(t.forgetSegs, seg)
	}
}

// noteLossSegmentLocked records that seg holds a loss record of tag naming
// named and adds seg to every live forget snapshot of tag above named. A loss
// record emitted or carried after Forget may carry Seq > forget.Seq while
// still naming a pre-forget record (Named < forget.Seq); keeping seg in the
// forget's snapshot keeps the forget record on disk until seg retires so
// recovery continues to withhold the forgotten generation's claim. The caller
// holds rm.
func (t *Tracker) noteLossSegmentLocked(tag core.ShareTag, seg core.SegmentID, named core.Seq) {
	if !t.inSet(seg) {
		return
	}
	if t.lossSegs == nil {
		t.lossSegs = make(map[core.ShareTag]map[core.SegmentID]core.Seq)
	}
	bySeg := t.lossSegs[tag]
	if bySeg == nil {
		bySeg = make(map[core.SegmentID]core.Seq)
		t.lossSegs[tag] = bySeg
	}
	if cur, ok := bySeg[seg]; !ok || named < cur {
		bySeg[seg] = named
	}
	for fo, snap := range t.forgets {
		if fo.Tag != tag || named >= fo.Seq {
			continue
		}
		same := t.sameForgetSegsLocked(fo.Tag, fo.Seq)
		if _, ok := same[seg]; ok {
			continue
		}
		newer := t.durableNewerSegsLocked(fo.Tag, fo.Seq)
		if !t.keepForgetSegmentLocked(fo, seg, newer) {
			continue
		}
		if _, ok := snap[seg]; ok {
			continue
		}
		snap[seg] = struct{}{}
		t.indexForgetSegmentLocked(fo, seg)
	}
}

// AbandonForget drops every placement of the failed forget named by rec's
// tag and sequence: the record will not become durable, so no placement of
// it may stay live. Older same-tag snapshots are deliberately left alone:
// the failed record's home may still hold records below an older forget,
// and that older forget must keep the home until it retires. The caller
// holds no tracker lock.
func (t *Tracker) AbandonForget(rec Rec) {
	t.rm.Lock()
	seen := make(map[Rec]struct{})
	for existing := range t.recs[rec.File] {
		if existing.Kind == format.KindForget && existing.Tag == rec.Tag && existing.Seq == rec.Seq {
			seen[existing] = struct{}{}
		}
	}
	for existing := range t.forgets {
		if existing.Tag == rec.Tag && existing.Seq == rec.Seq {
			seen[existing] = struct{}{}
		}
	}
	for pending := range t.forgetPending {
		if pending.Tag == rec.Tag && pending.Seq == rec.Seq {
			seen[pending] = struct{}{}
			delete(t.forgetPending, pending)
		}
	}
	var rel []spentRec
	var unpin []core.SegmentID
	for existing := range seen {
		t.forgetTaken(existing)
		unpin = append(unpin, t.dropPendingReappendsLocked(existing.Loc)...)
		for {
			delta, taken := t.take(existing)
			if !taken {
				break
			}
			rel = append(rel, spentRec{rec: existing, delta: delta})
		}
	}
	t.rm.Unlock()
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	for _, seg := range unpin {
		t.Unpin(seg)
	}
}

// CompleteForget resolves the pending placements of the forget record named
// by rec's tag and sequence. durableLoc is the place the caller's durability
// wait followed, and becomes the identity's confirmed primary; the pending
// holds clear, every placement's snapshot gains the segments the re-append
// ledger collected, and the now durable placements leave older same-tag
// snapshots. The primary holds the unconfirmed homes, and a placement left
// with an empty snapshot is released. It reports whether a durable placement
// was confirmed; false leaves every placement pending and the caller must
// not acknowledge the forget. The caller holds no tracker lock.
func (t *Tracker) CompleteForget(rec Rec, segs []core.SegmentID, durableLoc segment.Location) bool {
	t.rm.Lock()
	// A pending-only placement has no snapshot entry, but its completion
	// still has to clear the hold and release its home from older forgets.
	var placements []Rec
	for pending := range t.forgetPending {
		if pending.Tag != rec.Tag || pending.Seq != rec.Seq {
			continue
		}
		placements = append(placements, pending)
		delete(t.forgetPending, pending)
	}
	for existing := range t.forgets {
		if existing.Tag != rec.Tag || existing.Seq != rec.Seq {
			continue
		}
		placements = append(placements, existing)
		delete(t.forgetPending, existing)
	}
	if !t.confirmForgetAtLocked(rec.Tag, rec.Seq, durableLoc) && !t.hasConfirmedForgetLocked(rec.Tag, rec.Seq) {
		// No placement is known durable, so none can be named the
		// primary. Keep every placement pending rather than let the
		// record drop with no durable copy behind it.
		for _, p := range placements {
			t.forgetPending[p] = true
		}
		t.rm.Unlock()
		return false
	}
	t.refreshSameForgetSnapshotsLocked(rec.Tag, rec.Seq)
	newer := t.durableNewerSegsLocked(rec.Tag, rec.Seq)
	add := make(map[core.SegmentID]struct{}, len(segs))
	for _, s := range segs {
		add[s] = struct{}{}
	}
	same := t.sameForgetSegsLocked(rec.Tag, rec.Seq)
	var rel []spentRec
	var empty []Rec
	for existing := range t.forgets {
		if existing.Tag != rec.Tag || existing.Seq != rec.Seq {
			continue
		}
		snap := t.forgets[existing]
		if snap == nil {
			snap = make(map[core.SegmentID]struct{})
			t.forgets[existing] = snap
		}
		for s := range add {
			if _, ok := same[s]; ok {
				continue
			}
			if !t.keepForgetSegmentLocked(existing, s, newer) {
				continue
			}
			if _, ok := snap[s]; ok {
				continue
			}
			snap[s] = struct{}{}
			t.indexForgetSegmentLocked(existing, s)
		}
		if len(snap) == 0 {
			empty = append(empty, existing)
		}
	}
	for _, existing := range empty {
		delete(t.forgets, existing)
		rel = t.takeDroppableLocked(existing, t.recs[existing.File][existing], rel)
	}
	for _, placement := range placements {
		rel = append(rel, t.removeFromOlderForgetsLocked(rec.Tag, rec.Seq, placement.Seg)...)
	}
	t.rm.Unlock()
	for _, s := range rel {
		t.releaseCount(s.rec, s.delta)
	}
	return true
}

// confirmForgetAtLocked marks the placement at loc as the identity's durable
// primary candidate and reports whether one was found. The caller holds rm.
func (t *Tracker) confirmForgetAtLocked(tag core.ShareTag, seq core.Seq, loc segment.Location) bool {
	for rec := range t.forgets {
		if rec.Tag != tag || rec.Seq != seq {
			continue
		}
		if rec.Loc == loc || (rec.Loc.Segment == loc.Segment && rec.Loc.Off == loc.Off) {
			if t.forgetConfirmed == nil {
				t.forgetConfirmed = make(map[Rec]bool)
			}
			t.forgetConfirmed[rec] = true
			return true
		}
	}
	return false
}

// ConfirmForgetAt marks the placement of tag and seq at loc as durable, so
// the identity's primary rule can hold the remaining unconfirmed homes. It
// is the repack's signal that a carried forget copy's wait completed. The
// caller holds no tracker lock.
func (t *Tracker) ConfirmForgetAt(tag core.ShareTag, seq core.Seq, loc segment.Location) {
	t.rm.Lock()
	if !t.confirmForgetAtLocked(tag, seq, loc) {
		t.rm.Unlock()
		return
	}
	t.refreshSameForgetSnapshotsLocked(tag, seq)
	t.rm.Unlock()
}

// forgetPendingOf reports whether rec's forget is still pending.
func (t *Tracker) forgetPendingOf(rec Rec) bool {
	t.rm.Lock()
	defer t.rm.Unlock()
	return t.forgetPending[rec]
}

// ForgetLive reports whether any placement of tag's forget record is still
// registered. A pending forget is live even with an empty snapshot; a
// completed one is live only while its snapshot names a segment in the set.
func (t *Tracker) ForgetLive(tag core.ShareTag) bool {
	t.rm.Lock()
	defer t.rm.Unlock()
	for rec := range t.forgets {
		if rec.Tag == tag {
			return true
		}
	}
	return false
}

// durableNewerSegsLocked returns the placement segments of forgets of tag
// with a greater sequence whose pending hold has cleared. The caller holds
// rm.
func (t *Tracker) durableNewerSegsLocked(tag core.ShareTag, seq core.Seq) map[core.SegmentID]struct{} {
	out := make(map[core.SegmentID]struct{})
	for rec := range t.forgets {
		if rec.Tag == tag && rec.Seq > seq && !t.forgetPending[rec] {
			out[rec.Seg] = struct{}{}
		}
	}
	return out
}

// sameForgetSegsLocked returns every placement segment of the forget
// identity (tag, seq), pending or durable. A placement never holds another
// placement of its own record: the record retires with whichever home goes
// first, and a survivor covers the same records. The caller holds rm.
func (t *Tracker) sameForgetSegsLocked(tag core.ShareTag, seq core.Seq) map[core.SegmentID]struct{} {
	out := make(map[core.SegmentID]struct{})
	for rec := range t.forgets {
		if rec.Tag == tag && rec.Seq == seq {
			out[rec.Seg] = struct{}{}
		}
	}
	for rec := range t.forgetPending {
		if rec.Tag == tag && rec.Seq == seq {
			out[rec.Seg] = struct{}{}
		}
	}
	return out
}

// removeFromOlderForgetsLocked removes seg, the home of a now-durable newer
// forget, from every older same-tag snapshot. A pending older forget stays
// registered with an empty snapshot; a closed one it empties is taken and
// returned for the caller to release after rm is let go. The caller holds
// rm.
func (t *Tracker) removeFromOlderForgetsLocked(tag core.ShareTag, seq core.Seq, seg core.SegmentID) []spentRec {
	var rel []spentRec
	for rec, snap := range t.forgets {
		if rec.Tag != tag || rec.Seq >= seq {
			continue
		}
		if _, ok := snap[seg]; !ok {
			continue
		}
		delete(snap, seg)
		t.unindexForgetSegmentLocked(rec, seg)
		if len(snap) != 0 || t.forgetPending[rec] {
			continue
		}
		delete(t.forgets, rec)
		for {
			delta, taken := t.take(rec)
			if !taken {
				break
			}
			t.forgetTaken(rec)
			rel = append(rel, spentRec{rec: rec, delta: delta})
		}
	}
	return rel
}

// forgetTaken drops a forget record's snapshot and pending hold once the
// registry has given up its registration, so the snapshot exists only while
// the record counts live, and with it the index entries the snapshot filled
// — a segment whose bucket holds a record no registration backs would meet
// a ghost at its own retirement otherwise. The caller holds rm.
func (t *Tracker) forgetTaken(rec Rec) {
	if rec.Kind != format.KindForget {
		return
	}
	snap := t.forgets[rec]
	delete(t.forgets, rec)
	delete(t.forgetPending, rec)
	delete(t.forgetConfirmed, rec)
	for s := range snap {
		t.unindexForgetSegmentLocked(rec, s)
	}
	t.refreshSameForgetSnapshotsLocked(rec.Tag, rec.Seq)
}

// RegisterAtOpen is the registration the rebuild at an open hands its
// records to, so the tracker the journal opens with answers as one fed the
// same records as they were appended would: every header-only record
// counts live exactly as Register counts it, whatever its kind — one the
// drop test would already answer droppable included, which the open's own
// OpenDone drops — each forget record registers with the snapshot
// its caller collected (RegisterForget's own rule), and each unsynced
// loss record beside a presence mark of the record it names in every
// segment holding one (registerMark), so the loss's drop query finds the
// named record through the marks until the last holder retires. An
// unknown or unsupported kind registers live: what the tracker cannot
// answer about it keeps, the safe direction.
//
// RegisterAtOpen must be called with SetMember wired to the segment
// ledger. A forget's snapshot was collected while the open scanned, and
// its registration re-checks each of its segments against the member
// answer; without one — nil treats every snapshot segment as present — a
// segment the open retired between the collection and this call stays in
// the snapshot, keeping the forget record live past the last segment that
// held the tag's records.
//
// The lists carry no order between them and concurrent callers register
// concurrently — a rebuild whose segment scans run in parallel feeds
// shards of its records — so the result depends on neither: plain
// registrations commute by their own locks, a forget's snapshot and a
// loss's marks are keyed by the whole record, and a loss whose named
// copies the same feed also registers stays undroppable until their
// holder leaves either way. Registering a record twice counts it twice,
// as Register itself does: an open hands each attached record exactly
// once, whatever its copies. The open ends its registration with one
// OpenDone call, after every RegisterAtOpen and after SetMember.
//
// The plain records carry no location. The tracker keys a record by the
// fields the drop test reads, so a registration without its place works —
// but a carry reaching one fails its unit, since it can no longer read the
// record: the open's feed must hand each record its placement once the pass
// that runs the carry lands.
func (t *Tracker) RegisterAtOpen(recs []Rec, forgets []ForgetSet, unsynced []UnsyncedLoss) {
	for _, r := range recs {
		t.Register(r)
	}
	for _, f := range forgets {
		t.RegisterForget(f.Rec, f.Segs)
	}
	for _, u := range unsynced {
		t.Register(u.Rec)
		for _, seg := range u.HeldBy {
			t.registerMark(u.Rec, seg)
		}
	}
}

// OpenDone re-tests every file with registered records, once each: it is
// the close of the open's registration window, called once after every
// RegisterAtOpen call — concurrent feeders included — and after SetMember,
// so the re-test reads a registry no feeder is still filling. Every record
// the open left in the registry is reached, a forget record's zero file
// included, because the zero file holds the record's registration.
//
// The re-test is the open's own event, and it exists because a record the
// drop test already answers droppable at registration — a marker settled
// before the open read it, a release over nothing — would otherwise wait
// for the next event of its file, and a file whose records all resolved at
// the open may see no event for the journal's whole life: the track would
// pin the record's segment until the segment retired, and retirement takes
// the registration anyway — but the segment's bytes stay gone and a
// candidate never fires for the crossing. RegisterAtOpen itself runs no
// re-test, deliberately: a feeder's shard is not the whole attached set, so
// a re-test inside it could drop an unsynced loss — which stays live while
// any record of its file is registered — while the loss's own feed, or the
// record it names, was still in another feeder's shard. The one re-test,
// over the whole registry, is safe here.
//
// Calling it more than once is harmless: a re-test over a settled registry
// drops what an earlier one left and nothing else.
func (t *Tracker) OpenDone() {
	t.rm.Lock()
	files := make([]core.FileID, 0, len(t.recs))
	for f := range t.recs {
		files = append(files, f)
	}
	t.rm.Unlock()
	if len(files) == 0 {
		return
	}
	t.retest(files...)
}

// registerMark keeps one presence mark of the unsynced loss record rec: a
// registry-only entry naming a segment still holding a copy of the record
// rec.Named names. The mark is what the loss's drop query reads — no live
// registration of the file carries the named sequence number while one
// stands — and it holds nothing: the holder segment answers Held by its
// own bytes and counts alone, is a candidacy exactly when it would be
// without the mark, and its retirement takes the mark from the registry
// alone, lowering no count, because the mark raised none.
//
// decision: the mark makes the loss live without pinning its holder,
// because the holder's retirement — the one path that ends a segment's
// holding of a record — is what ends the loss, and a mark counted as a
// live record would hold the holder itself, so the retirement the loss
// waits for would wait on a segment the tracker pins: a wait with no end.
// The rule holds while a holder segment leaves the set only through
// SegmentRetired, the single retirement path, whose take below reaches the
// marks; a path that emptied or unlinked a holder without it would leave
// the loss undroppable for ever — a record kept too long, the safer
// direction — until that path reached the marks too.
func (t *Tracker) registerMark(rec Rec, seg core.SegmentID) {
	if seg == rec.Seg {
		// The loss record's own segment retires with the record itself, so
		// it cannot be a holder the record waits on.
		return
	}
	t.rm.Lock()
	defer t.rm.Unlock()
	if t.marks == nil {
		t.marks = make(map[Rec]map[core.SegmentID]struct{})
	}
	if t.marks[rec] == nil {
		t.marks[rec] = make(map[core.SegmentID]struct{})
	}
	t.marks[rec][seg] = struct{}{}
}

// HoldEnded registers one hold on an ended segment: the copies of its
// still-held records were re-appended into copies, and the ended segment
// stays held until something proves them — a recorded mark of the copies'
// segment past last, handed through MarksRecorded, that segment's seal, seen
// through SealObserved, or its retirement, whose release of the holds
// citing it SegmentRetired carries. The hold is not the window
// resolution's, the caller's releases or the copies' sync to release, and
// it ends without touching the segment's records. The registration belongs
// before the copies sync — the path's own ordering, the condition that
// overturns this rule — so the seal it waits for is a seal to come: a
// registration late on a copies segment already sealed missed its seal
// event and is released only by a mark, or by the copies' retirement. A
// segment named here is not re-created for the set's word alone, as
// SetDeferred's ruling names.
//
// decision: the hold ends only at the proof named here, and a mark reaching
// exactly the last copy proves the copies but not that they are recorded —
// through must pass last. An ended segment whose records no path
// re-appended holds nothing on this account, which is safe only while no
// path re-appends the records of an ended segment without registering the
// hold: the re-append path must call HoldEnded before its copies sync, and
// it owns the seal bound — the copies' segment is sealed within thirty
// seconds of the copies syncing, so the hold cannot outlast its proof. That
// path's arrival overturns this reasoning. SegmentRetired's release of the
// holds citing a copies segment is safe only while a retired segment's
// still-held records were carried durably first — a segment is retired
// once nothing holds it, and a hold ends with the seg its copies proved;
// overturned if a retirement can ever run without that durable carry.
func (t *Tracker) HoldEnded(seg, copies core.SegmentID, last int64) {
	st := t.entryIfLive(seg)
	if st == nil {
		return
	}
	// The count rises before the registry entry is inserted, so a
	// concurrent release in that window finds the registration absent and
	// lowers nothing, and a Held read in it errs on the held side — the
	// safe direction, a segment kept past its proof's arrival.
	st.holds.Add(1)
	t.hm.Lock()
	defer t.hm.Unlock()
	if t.holds == nil {
		t.holds = make(map[core.SegmentID][]endedHold)
	}
	t.holds[copies] = append(t.holds[copies], endedHold{seg: seg, last: last})
}

// MarksRecorded hands the tracker a recorded mark of the copies' segment,
// covering the segment's recorded marks through the position through: a
// mark past its hold's last copy proves that hold's copies, so each such
// hold is released, and the holds whose last copy sits above through stand.
// A mark short of a hold's last copy, or reaching exactly it, releases
// nothing — the copies' sync alone proves none of them.
func (t *Tracker) MarksRecorded(copies core.SegmentID, through int64) {
	t.hm.Lock()
	hs := t.holds[copies]
	if len(hs) == 0 {
		t.hm.Unlock()
		return
	}
	var rel []endedHold
	n := 0
	for _, h := range hs {
		if through > h.last {
			rel = append(rel, h)
			continue
		}
		hs[n] = h
		n++
	}
	if n == 0 {
		delete(t.holds, copies)
	} else {
		t.holds[copies] = hs[:n]
	}
	t.hm.Unlock()
	for _, h := range rel {
		t.releaseHold(h)
	}
}

// SealObserved reports that a segment of the set was sealed, and releases
// every hold naming it as its copies: a seal closes the segment to further
// appends and proves its records, so the ended segments that copied their
// records into it hold nothing on this account any more. It is the call
// the wiring hands the set's seal observer — set.OnSeal(tracker.SealObserved)
// — and it runs wherever its caller does: the observer's delivery holds
// its lock across the whole callback, so the candidate it fires must claim
// without mutating the set, which a candidate is asked to do anyway: it is
// a prompt, and the retirement that answers it is the caller's own.
// A seal of a segment no hold names releases nothing.
func (t *Tracker) SealObserved(seg core.SegmentID) {
	t.hm.Lock()
	hs := t.holds[seg]
	delete(t.holds, seg)
	t.hm.Unlock()
	for _, h := range hs {
		t.releaseHold(h)
	}
}

// releaseHold takes one ended hold from the segment it kept — the caller
// has taken the registration out of the holds table — through the same
// count-lowering transition every release shares.
func (t *Tracker) releaseHold(h endedHold) {
	st := t.stateOf(h.seg)
	if st == nil {
		return
	}
	t.lowerCount(h.seg, st, &st.holds)
}

// Pin keeps seg held for one record appended to it that neither the index nor
// the tracker names yet, until the Unpin that pairs it. A record is named
// after its append — a write's or fill's piece published after its append, a
// repack copy noted and repointed later, a header-only record registered
// after it lands — so without the pin a segment its roll already sealed reads
// as nothing held and can be retired under the record.
//
// decision: the stream calls Pin under its append lock, while the record's
// append is still in flight and its segment is still Active, so the pin is
// raised before a seal can complete and before any retirement can judge the
// segment: the record is counted here first, which is what keeps isHeld's rule
// true for a record published into a sealed segment. Pin therefore asks the
// set nothing, for the segment is open and a set query would run under the
// stream's lock against the lock order. Overturned by a publish that names a
// record the append did not pin.
func (t *Tracker) Pin(seg core.SegmentID) {
	t.entry(seg).pins.Add(1)
}

// Pinned reports whether seg holds any liveness pin: an append not yet named,
// an offer reading it, or a carried record's handoff.
func (t *Tracker) Pinned(seg core.SegmentID) bool {
	if st := t.stateOf(seg); st != nil {
		return st.pins.Load() > 0
	}
	return false
}

// Unpin releases the pin of one record: the index or the tracker now names
// it, or the write was refused and the record is dead weight the segment may
// now drop. The last release on a segment holding nothing else fires the
// candidate.
func (t *Tracker) Unpin(seg core.SegmentID) {
	st := t.stateOf(seg)
	if st == nil {
		return
	}
	t.lowerCount(seg, st, &st.pins)
}

// isHeld reports whether seg holds anything once its state is known: the
// index's bytes beside the state's records and flags. A segment with no
// state holds only what the index counts.
//
// decision: the answer is exact only while nothing adds extents or records
// to a segment that is already counting down. The bytes and the record
// count are read without a guard between them, so a write adding extents
// concurrent with the release of the last record can be missed by both
// reads and the segment answers not held while it holds something. The rule
// holds because a segment is a candidacy only once sealed or ended, and no
// path appends to a sealed or ended segment: its records and extents only
// leave. Paths do add extents or records to a sealed segment after the
// append that wrote them — the cases Pin names — and stay inside the rule
// through pins, which count each such record here before the segment can
// seal and until the index or tracker names it. Overturned by a path that
// adds extents to a segment retirement
// is already judging without that pin — a publish naming a record its
// append did not pin — which needs a guarded or versioned read in its
// place. A consumer of the candidate must also re-check Held under the
// claim its own retirement takes, never act on the callback alone.
func (t *Tracker) isHeld(seg core.SegmentID, st *segState) bool {
	b := t.ix.SegmentBytes(seg)
	if b.Held > 0 || b.Retained > 0 {
		return true
	}
	return st != nil && (st.live.Load() > 0 || st.deferred.Load() > 0 || st.holds.Load() > 0 || st.pins.Load() > 0)
}

// stateOf returns the segment's state, or nil when none was made yet.
func (t *Tracker) stateOf(seg core.SegmentID) *segState {
	if m := t.m.Load(); m != nil {
		return (*m)[seg]
	}
	return nil
}

// entry returns the segment's state, making one when the segment has none.
// Only the making takes the table lock; an existing state is found without
// it.
func (t *Tracker) entry(seg core.SegmentID) *segState {
	if st := t.stateOf(seg); st != nil {
		return st
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.stateOf(seg); st != nil {
		return st
	}
	st := &segState{files: make(map[core.FileID]struct{})}
	copied := map[core.SegmentID]*segState{seg: st}
	if m := t.m.Load(); m != nil {
		maps.Copy(copied, *m)
	}
	t.m.Store(&copied)
	return st
}

// segState is one segment's liveness beside the index's byte counters: the
// count of its live header-only records, the flags that hold a segment
// with no content, and the files its records named.
type segState struct {
	// mu serialises the record count, the files table and the release
	// decision. Held reads none of it, only the atomics.
	//
	// decision: mu is unranked and not a leaf: the release decision reads
	// the index's segment counters while it is held. The lock-order
	// recorder never sees it. Withdraw this once a ranked domain holds the
	// tracker's per-segment state.
	mu sync.Mutex
	// live counts the records registered and not yet released.
	live atomic.Int64
	// deferred counts the record losses whose record a segment holds and
	// the durability layer still defers — one per loss that started, taken
	// back per loss that ended. SetDeferred raises and lowers it, and the
	// registry of deferred losses reaches the tracker through that call
	// alone, the pass ending each deferral the registry gives up once the
	// copy's record is durable.
	deferred atomic.Int64
	// Holds is the count of ended holds registered on the segment — one per
	// HoldEnded — each released at the proof its registration named, a mark
	// past the last copy or the copies' segment's seal. Nothing sets it
	// while no path re-appends an ended segment's records, so it reads
	// zero; Held consults it for the day one does.
	holds atomic.Int64
	// pins counts the records appended to the segment that neither the index
	// nor the tracker names yet: a record is published after its append, so
	// it can sit in a segment already sealed with nothing counting it. Pin
	// raises it and Unpin lowers it.
	pins atomic.Int64
	// files are the files the segment's registered records named. Entries
	// are never removed; the state leaves the tracker with the segment, and
	// SegmentRetired reads them when its caller carried no list.
	files map[core.FileID]struct{}
}
