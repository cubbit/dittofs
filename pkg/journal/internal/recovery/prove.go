package recovery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// tailRecord is one record the tail proof hands to the re-append phase:
// Segment and At name where the record sits, Header the header the walk
// verified, and First the whole record — header and body both — exactly as
// the first read served it, so the re-append writes back the bytes the
// journal wrote.
type tailRecord struct {
	Segment core.SegmentID
	At      int64
	Header  format.RecordHeader
	First   []byte
}

// replacedRecord is one record the re-append phase wrote into its target:
// the copy's segment, end and sequence number, with the source the phase moved it from.
type replacedRecord struct {
	Source core.SegmentID
	Target core.SegmentID
	End    int64
	Seq    core.Seq
}

// proof is the tail proof's answer: the records the re-append phase takes,
// the segments whose proof sync failed, and — one entry per segment whose
// tail it actually read — the end of the last record that still held after
// its verdicts. The marks phase reads Reappends and HeldEnd for its
// lost-tail check: a record it tore or judged corrupt holds nothing, so the
// walk's own RecordsEnd — which counts a record by its header alone — would
// answer the check over a record that verifies nowhere.
type proof struct {
	Reappends     []tailRecord
	FailedWindows []core.SegmentID
	HeldEnd       map[core.SegmentID]int64

	// ReappendTarget is the segment the copier sealed the re-appended
	// records into — the one whose stale, all-zero rebuild scan seeds it an
	// active row the continuation must seal. Zero when nothing re-appended
	// or the copy failed; a failed target the fates name, ended whole.
	ReappendTarget core.SegmentID

	// Replaced holds, one per record the re-append wrote into its target
	// this run, the copy's own numbers: the target, the record's source —
	// the placement the device lost or the window failed — and the copy's
	// header offset, its end and its sequence number. The stream marks the
	// open reports read it: a re-appended record is the last verifying one
	// its stream has, and where its copy verifies is where the entry names.
	Replaced []replacedRecord

	// Superseded holds, one per record the re-append skipped for a sealed
	// copy that already verifies, the record's source and where that copy
	// sits — its segment, the end of its whole record, its sequence number.
	// The source's own scan keeps naming the old placement the open ends, so
	// the stream marks leave the source out as they do a Replaced one, and
	// credit the copy to the source's stream.
	Superseded []replacedRecord

	// ReappendedBytes is the record data bytes the re-append phase wrote
	// back, the figure the served journal's own syncs count beside theirs.
	ReappendedBytes int64

	// Excluded holds every placement the second rebuild left out, torn
	// records and corrupt records the proof confined alike, for the later
	// walks that must leave them out as the rebuild did.
	Excluded map[index.RecordAt]bool
}

// markerSync is the marker flow's answer for the one sync it made for a
// segment it opened: spent when its sync succeeded — the segment's bytes
// already reached the device, so the tail flow re-reads there without a
// second sync — and failed when its sync failed, when no later success this
// open stands in for it: the tail flow hands the window over without
// asking the device at all. It is none for every segment the marker flow
// never opened, whose one sync — where the flow makes any — is the tail
// flow's own.
type markerSync uint8

const (
	markerSyncNone markerSync = iota
	markerSyncSpent
	markerSyncFailed
)

// runTailProof proves on the device the things a crash could leave
// unproven: every seal marker no successor names, and the tail of every
// segment no header, seal or sync proves.
//
// The marks' half: a candidate whose first read fails BELOW the Through of
// the mark naming its segment is never classed by the tail rules below, for
// the mark is the caller's durable record that a sync covered its bytes — a
// sync the classing never read. It is corruption the mark names, a synced
// corrupt drop with its segment damaged and ended, a placement that raises
// the marks' presence map no more and a copy the re-append never keeps; the
// ended cut keeps the classing's floors and never crosses below the Through.
// A first-read failure at or above the Through, and every record of a
// segment no mark names, meet the tail rules as they always did.
//
// The marker half: the classing answered fateSealToProve for each unnamed
// sealed segment, its walk having seen the marker through the reader, in the
// bytes a live process serves; the proof takes the file, syncs it, and reads
// the marker's 32 bytes directly — what reached the device, never what the
// reader collected. A marker that verifies there seals the segment as a
// successor's name would; one that disagrees — short, rotted or written
// somewhere else — is treated as absent, and its segment is left the
// verdicts of an unsealed one: the corrupt drops and the damaged verdict the
// sealed classing raised on the seal's word alone are taken back, and the
// tail starts where an unsealed classing draws it, at the end of the last
// record that verified. The sync the marker half made is the segment's one
// sync when it succeeded, and its failure is the segment's one failure when
// it did not.
//
// The tail half: the newest segment of each stream — no own header names it
// as its predecessor, and no seal proves it — has each record past the
// highest synced-through its verifying records named read through the reader
// and checked whole, both checksums, its bytes kept as the first copy; the
// segment is then synced — save where the marker flow's sync already carried
// its bytes, or already failed, when no second sync is made — and each
// record that verified is re-read directly and checked again. A record that
// verifies there stays where it is; one the device does not hold — its
// re-read short, rotted, or refused — is lost by the device, handed to the
// re-append with its first copy, and the segment ended; one whose first
// read does not verify — no mark proving it synced, the marks' half above
// having judged its own — is torn — never written, so it is re-appended
// nowhere and reported nowhere. Every torn placement is collected across
// the whole phase, and once every fate is settled the phase re-runs the
// rebuild over the attached segments with each collected placement excluded
// from the feed, and the index, counters and kinds the second pass builds
// replace the first pass's wholesale — so the rebuilt state comes to hold
// nothing of a torn record, exactly as a rebuild never fed it would. A sync
// that fails hands every record that verified to the re-append the same way,
// as a failed window, and the open still succeeds: the re-append resolves
// it.
//
// The records the flow reads are every kind the walk attached — the content
// kinds the index was fed among them, and the aside kinds a later phase
// owns: a kind the proof excepts would leave its bytes unproven and its
// loss unreported, for the re-append's copier copies records whole and
// kind-blind.
//
// A segment the flow ends is ended at the END of the last record that held
// — verified on the device at its re-read, verified at its first read when
// it is handed to the re-append, or lying below the synced-through a sync
// proved whole — never at the first record that did not: a bad record
// before a later holding one is stepped over, exactly as a torn slot is,
// and a segment whose every bad record is its last still cuts past it; a
// lost record, a failed sync or a torn record below a holding one is what
// ends a segment. A segment whose every bad verdict is torn, with nothing
// holding past the first torn record, is cut at that record's own start
// and sealed instead — the torn tail's own rule, that a crash tearing a
// stream's last write costs a seal and never a segment's content. The
// synced-through raises either cut only where it names no record's
// interior — a point a stamping writer may leave inside the very record it
// follows, which is the one place the classing's floor would cut a record
// in half. The classing's own offset is never crossed, so a cut never
// breaks one of its floor rules, and a segment where nothing went wrong
// keeps the fate the classing wrote. Nothing is appended here: the phase's
// only writes reach storage through the rebuild's reads alone, and the cut
// its fates name is a later phase's.
func runTailProof(ctx context.Context, deps Deps, rd *reader, st *State, expect core.JournalID, floor core.Version, marks []core.SyncMark) error {
	// One scan per own segment, by id: every fate the loop proves owns one,
	// the classing having answered a fate per scan it was handed. Where the
	// proof judges a record torn, the second pass below replaces these scans
	// wholesale — what survives of this loop's work settles in the torn
	// placement set it reads, never in the scans themselves.
	st.Proof.FailedWindows = slices.Clone(deps.FailedWindows)
	slices.Sort(st.Proof.FailedWindows)
	scans := make(map[core.SegmentID]*segmentScan, len(st.Rebuilt.Scans))
	for i := range st.Rebuilt.Scans {
		scans[st.Rebuilt.Scans[i].ID] = &st.Rebuilt.Scans[i]
	}

	// The scans whose markers were treated as absent, held for the tail
	// flow below: the fate each was left is that flow's to keep or deepen,
	// never to clear. markerSyncOf holds each one's sync outcome, and every
	// segment the marker flow never opened answers none.
	var unsealed []core.SegmentID
	markerSyncOf := make(map[core.SegmentID]markerSync)

	// The unverified-header IDs, one set the unseal's reclassification
	// reads: a fate the proof settles keeps the header-slot rules the
	// classing of an unverified segment answers.
	unverified := unverifiedSet(st.Attached)

	for i := range st.Tails.Fates {
		fate := &st.Tails.Fates[i]
		if fate.Kind != fateSealToProve {
			continue // sealed by a successor's name, or no seal to prove
		}
		sc, ok := scans[fate.ID]
		if !ok {
			// The classing writes one fate per scan over the same segment
			// list the rebuild scanned: a fate naming a segment no scan
			// answers is a disagreement between the two phases of one run,
			// never a verdict on the directory's bytes.
			return fmt.Errorf("recovery: segment %d holds a seal-to-prove fate no scan answers", fate.ID)
		}

		f, err := rd.openSegment(fate.ID)
		if err != nil {
			// The house read rule: the refusal answers on the ranges the
			// reader collected, the segment whole among them, exactly as the
			// open's other reads answer.
			return refusedRead(rd, err)
		}

		// decision: bytes that read and disagree are judged by the marker's
		// decoder and never reported — the marker is treated as absent and
		// its segment is reclassified as the unsealed one it turned out to
		// be, never damaged on the seal's word alone. The one thing this
		// phase refuses is a read the bound did not complete, and that
		// refusal keeps read.go's own ceiling: a filesystem that refuses
		// direct reads holds its journal closed at an unnamed marker,
		// withdrawn only when an unread record can be held instead of
		// refusing, as read.go's read refusals are.
		unseal := func() {
			unsealByProof(&st.Tails, fate, sc, unverified, st.Marks.set)
			unsealed = append(unsealed, fate.ID)
		}

		// The sync carries the segment's bytes to the device before the
		// marker is read there; it is the segment's one sync, the tail flow
		// below never making a second. A context error answers the open;
		// any other failure is a failed window — the marker's own answer
		// and the tail flow's both, which joins it — and the marker's
		// absence, since the marker is never re-read after a failed sync:
		// a later one can succeed without writing the pages the failed one
		// dropped, so a later success stands in for nothing.
		if cerr := ctx.Err(); cerr != nil {
			_ = f.Close()
			return cerr
		}
		if serr := f.Sync(); serr != nil {
			_ = f.Close()
			if isContextErr(serr) {
				return serr
			}
			if !slices.Contains(st.Proof.FailedWindows, fate.ID) {
				st.Proof.FailedWindows = append(st.Proof.FailedWindows, fate.ID)
			}
			markerSyncOf[fate.ID] = markerSyncFailed
			unseal()
			continue
		}
		markerSyncOf[fate.ID] = markerSyncSpent

		// The marker read, taken straight off the device through the
		// reader's direct path and under the read bound, its range
		// collected when no bounded attempt completes — so the refusal it
		// answers names what the reader collected, as the open's other
		// reads do. Its bytes are never classed: a short file is its own
		// length, and the bytes either decode or they do not.
		buf := make([]byte, format.SealMarkerSize)
		n, refused, rerr := rd.ReadAtDirect(f, format.SegmentName(fate.ID), buf, sc.End)
		_ = f.Close()
		switch {
		case isContextErr(rerr):
			return rerr
		case refused:
			// A direct read no bounded attempt completed refuses the open
			// on the marker's own range, as read.go's read refusals refuse
			// on what the caller collects here: the marker names a seal no
			// successor proves, so no marker the device never showed may
			// seal one.
			rd.unreadable(core.SegmentRange{Segment: fate.ID, Off: sc.End, Len: int64(len(buf))})
			return refusedRead(rd, rerr)
		}

		if _, derr := format.DecodeSealMarker(buf[:n], expect, fate.ID, sc.End); derr == nil {
			fate.Kind = fateSealed // a marker proven on the device seals as a successor's name does
			continue
		}
		unseal()
	}

	// The tail-proof set: the newest segment of each stream — one no own
	// header names as a predecessor — that no seal proves. The marker flow
	// above queued its own unsealed scans here; every fate the classing left
	// short of fateSealed names the same segments, so the queue joins them
	// without a second pass. A zero-header segment reaches this proof like
	// any other, for the rebuild walks its records too: a record a sync
	// there proved whole is proven with its fellows, and a torn one is
	// dropped as never written. A segment in which no record header verifies
	// anywhere never takes a fate or a queue slot, so a spare stays
	// untouched.
	named := successorSet(st.Attached.Own)
	queued := make(map[core.SegmentID]bool, len(unsealed))
	var pending []core.SegmentID
	for _, id := range unsealed {
		if !queued[id] {
			queued[id] = true
			pending = append(pending, id)
		}
	}
	fateByID := make(map[core.SegmentID]*segmentFate, len(st.Tails.Fates))
	for i := range st.Tails.Fates {
		f := &st.Tails.Fates[i]
		fateByID[f.ID] = f
		if named[f.ID] || f.Kind == fateSealed || queued[f.ID] {
			continue
		}
		pending = append(pending, f.ID)
	}
	pending, globalCandAt := orderPendingTails(pending, scans, st.Kinds.WithheldAt)
	pendingSet := make(map[core.SegmentID]bool, len(pending))
	for _, id := range pending {
		pendingSet[id] = true
	}
	verifiedPlaces := make(map[index.RecordAt]bool)
	failedPlaces := make(map[index.RecordAt]bool)

	// The placements this proof left out of the feed, one added at each
	// verdict: a torn record is treated as never written, and a record the
	// first read found corrupt below a mark's Through is confined from the
	// index the read that would serve it must not find. Content and aside
	// kinds alike are excluded by placement, never by numbers, so a good copy
	// of the record elsewhere still feeds.
	skipSoFar := make(map[index.RecordAt]bool)

	// The marks' per-segment sync points, the same last-wins value the
	// raise's own set keeps: a first-read failure below one is never a
	// crash's tear, and no cut the proof answers crosses below it.
	throughOf := make(map[core.SegmentID]int64, len(marks))
	for _, m := range marks {
		throughOf[core.SegmentID(m.Segment)] = m.Through
	}

	for _, id := range pending {
		sc, ok := scans[id]
		if !ok {
			// The classing writes one fate per scan over the segment list
			// the rebuild scanned, so a fate no scan answers names a
			// disagreement between the two phases of one run — never a
			// corruption verdict on the directory's bytes.
			return fmt.Errorf("recovery: segment %d holds a fate no scan answers", id)
		}
		if err := proveTail(ctx, rd, st, expect, sc, fateByID[id], markerSyncOf[id], throughOf[id], skipSoFar, pendingSet, globalCandAt, verifiedPlaces, failedPlaces); err != nil {
			return err
		}
	}

	// The tail's one second pass: every fate is settled above, so the
	// exclusion runs over a state no later verdict can still change, and
	// the index, counters and scans the pass builds replace the
	// first rebuild's wholesale. A torn placement or a corrupt one the mark
	// proved both take it, for every record that must not feed the index.
	if len(skipSoFar) > 0 {
		if err := rebuildExcludingTorn(ctx, deps, rd, st, expect, floor, skipSoFar, marks); err != nil {
			return err
		}
		st.Proof.Excluded = skipSoFar
	}

	// The re-append takes the records in order, and the phases that re-prove
	// a failed window its segments in order, whatever order the fates were
	// visited in. The corrupt drops and damaged ids the proof added join the
	// sorted answers the raise left, so the state keeps the ordering its
	// contract names.
	slices.SortStableFunc(st.Proof.Reappends, func(a, b tailRecord) int {
		return cmp.Or(cmp.Compare(a.Segment, b.Segment), cmp.Compare(a.At, b.At))
	})
	slices.Sort(st.Proof.FailedWindows)
	sortTails(&st.Tails)
	markCorruptOffloaded(&st.Tails, st.Kinds.offloadedMarks)
	return nil
}

// rebuildExcludingTorn re-runs the rebuild's whole scan-and-feed over the
// attached segments with every excluded placement left out — one record
// never written, or one the mark proved corrupt and confined, held by no
// index entry, charged to no segment, folded by nothing — and replaces the
// first pass's rebuilt index and counters with the second pass's answer, the
// kinds state the new feed raised with them, while the settled fates, the
// proof's re-appends and the attach pass's answer stand: the index the open
// keeps from here is a rebuild's by construction, exactly the one a rebuild
// never fed the excluded records would hold. The fresh kinds pass's corrupt
// drops fold into the settled tails as it returns them, replacing the first
// pass's kinds drops so a record an excluded coverer had hidden is confined
// and a remainder an excluded loss had shaped is judged again.
//
// The marks-raise phase runs between the rebuild and the proof, so its two
// answers over the state the pass replaces are replayed over the fresh one
// here: each mark's sequence number is re-observed on the fresh counters —
// a drained directory still never reissues a number the caller's metadata
// names — and the marks' presence map is whatever the fresh feed raises over
// the records the excluded placements left, since no excluded placement
// feeds. Everything else the raise owns — the withheld segments it named, its
// corrupt folds and its verdicts — lives in st.Tails and st.Marks, which the
// pass keeps.
//
// The scans the first pass kept carry no converted records — nilled by the
// rebuild's own ponytail, kept so a journal of millions of records does not
// hold its index twice — so the second pass re-reads the attached segments
// from disk, the whole of what the torn tail costs an open. The phases after
// the proof — the spares, the re-append and the assembly — read the rebuilt
// state only below this pass, so nothing is left holding the pre-proof
// index.
//
// ponytail: a torn tail or a mark-proven corrupt record costs the open a
// second rebuild pass over the attached segments, excluding those
// placements, so the repaired index is a rebuild's by construction. Replace
// it with an incremental repair
// when an open's profile shows this pass, and keep the rebuild as that
// repair's test oracle.
func rebuildExcludingTorn(ctx context.Context, deps Deps, rd *reader, st *State, expect core.JournalID, floor core.Version, excluded map[index.RecordAt]bool, marks []core.SyncMark) error {
	out, kinds, tl, err := rebuildOver(ctx, deps, rd, st.Attached, expect, floor, excluded, &st.Tails, marks)
	if err != nil {
		return err
	}
	// The raise's counters half, replayed: the fresh counters observed only
	// the records the fresh feed took, so the marks' own numbers — the one
	// raise the pass drops — join them the same way the raise made them.
	for _, m := range marks {
		if err := out.Counters.Observe(index.Numbers{Seq: core.Seq(m.Sequence)}); err != nil {
			return err
		}
	}
	st.Rebuilt = out
	st.Kinds = kinds
	st.Tails = tl
	return nil
}

// sortTails orders the tails' mutable lists the way their contracts name
// them: the damaged ids ascending, the corrupt drops by segment then by the
// offset of the record each names. The classing and the raise sort their own
// answers; this sorts the state wherever a later phase added to them.
func sortTails(tl *tails) {
	slices.Sort(tl.Damaged)
	slices.SortStableFunc(tl.Corrupt, func(a, b corruptRecord) int {
		return cmp.Or(cmp.Compare(a.Segment, b.Segment), cmp.Compare(a.at(), b.at()))
	})
}

// proveTail proves on the device every record of one segment the classing
// left unproven, and settles the segment's fate where a record did not
// prove. through is the point a sync mark names as reached in this segment,
// zero where no mark names it: a first-read failure below it is never a
// crash's tear — the mark is the caller's durable record that the sync
// covered the record's bytes, so the failure is corruption the mark names,
// and no cut the proof answers crosses below it. Nothing is appended: the
// flow's only reaches into storage are its reads and, where the marker flow
// made none, the one sync between the two of them.
//
// skipSoFar collects the placements the second rebuild pass leaves out: the
// torn ones and the corrupt mark-proven ones, content and aside alike.
// pendingSet names every segment the proof visits, so a dead record's
// first-pass coverer still pending is not trusted as a standing cover;
// globalCandAt names the unproven-tail candidates all pending segments hold,
// so a coverer below another pending segment's sync point is standing.
func proveTail(ctx context.Context, rd *reader, st *State, expect core.JournalID, sc *segmentScan, fate *segmentFate, marker markerSync, through int64, skipSoFar map[index.RecordAt]bool, pendingSet map[core.SegmentID]bool, globalCandAt map[index.RecordAt]bool, verifiedPlaces, failedPlaces map[index.RecordAt]bool) error {
	if skipSoFar == nil {
		skipSoFar = map[index.RecordAt]bool{}
	}
	if pendingSet == nil {
		pendingSet = map[core.SegmentID]bool{}
	}
	if globalCandAt == nil {
		globalCandAt = map[index.RecordAt]bool{}
	}
	if verifiedPlaces == nil {
		verifiedPlaces = map[index.RecordAt]bool{}
	}
	if failedPlaces == nil {
		failedPlaces = map[index.RecordAt]bool{}
	}
	if marker != markerSyncFailed && (sc.SyncedThrough >= sc.RecordsEnd || sc.RecordsEnd <= format.SegmentHeaderSize) {
		// No record can end past the synced-through the segment's own records
		// name when the point reaches the last record's end, and a segment
		// with no verifying record at all holds nothing to prove: the
		// classing's answer covers the segment, and the flow reaches no file.
		// Only a sync that already failed — a marker flow's — ends the
		// segment without records to prove.
		return nil
	}
	cands, heldBelow, err := tailCandidates(rd, expect, *sc, st.Kinds.WithheldAt)
	if err != nil {
		return err
	}
	candAt := make(map[index.RecordAt]bool, len(cands))
	for _, h := range cands {
		candAt[index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}] = true
	}
	sortTailCandidates(cands)

	// The first read of each proof record, payload included: the bytes the
	// reader serves are the only copy the re-append may keep a record's
	// numbers from, so they are read and verified whole and kept. Every read
	// goes through the reader, so a read the bound did not clear refuses the
	// open as the open's other reads do. Every verified record counts as
	// held wherever the flow lands — the device holds it, or the re-append
	// writes it back from the copy kept here — and a torn one never does:
	// treated as never written, its placement is collected for the second
	// rebuild pass, which is where the rebuilt state loses every hold of it.
	name := format.SegmentName(sc.ID)
	var verified []tailRecord
	verifiedAt := make(map[int64]bool, len(cands))
	heldEnd := heldBelow
	torn, tornAt := false, int64(0)
	syncedCorrupt := false // a first-read failure a mark proved synced
	// A take whose header slot is still zeros, with nothing proving a sync of
	// it, holds no record a Sync acknowledged: its header is written before
	// its first sync, and after the seal of the segment it names. Its
	// records may still have reached the device ahead of the predecessor's
	// last ones, a later piece of a split write without the piece before it,
	// so every one is torn, never read: what a split write keeps stays a
	// prefix of its pieces.
	headerless := slices.Contains(st.Attached.ZeroHeader, sc.ID) &&
		sc.SyncedThrough < format.SegmentHeaderSize && !sc.Sealed && through == 0
	// unreadCands holds the records whose first read failed: each is held as
	// unread and never torn, refused or re-appended from nothing, and the
	// flow re-reads it on the device after the segment's sync below.
	var unreadCands []format.RecordHeader
	// unreadRemains covers two sights of the same rule: any candidate still
	// unread after its device re-read, and any record an EARLIER phase of
	// this open already holds unread (the catalog's header hold, the kinds
	// fold's, the scan's aside bodies and clone specs). Either names a
	// segment no pass of this open may empty or cut — the emptying would
	// read a record its own buffered read could not and judge it a rot, and
	// no unread record may be appended a loss record or reported as damage.
	// selfHeld collects the placements this proof itself holds, so the
	// question below never mistakes its own candidates for an earlier
	// phase's record.
	var (
		unreadRemains bool
		selfHeld      = make(map[int64]bool, len(cands))
	)
	for _, h := range cands {
		place := index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}
		if (h.Kind == format.KindWrite || h.Kind == format.KindFill) &&
			!st.tailRecordLive(*sc, h, verifiedPlaces, failedPlaces, candAt, globalCandAt, pendingSet) {
			// decision: a dead write or fill is not read and counts as held
			// for the tail's cut, so a segment may seal over a dead record
			// whose own bytes were torn; the record is not held or served,
			// and only a later fault removing its coverer can expose it, when
			// the seal's proof reports it corrupt. Overturned by a rule that
			// keeps a dead placement's tear state without reading it.
			verifiedAt[h.Offset] = true // dead: not read, and never an unheld straddler
			continue
		}
		var rec tailRecord
		var ok bool
		var err error
		if !headerless {
			rec, ok, err = tailFirst(rd, expect, sc.ID, name, h.Offset)
		}
		if err == nil {
			// The first read answered the record — verified or torn — so any
			// hold an earlier phase left on it is settled and released.
			rd.releaseHeld(sc.ID, map[int64]bool{h.Offset: true})
		}
		if err != nil {
			if isContextErr(err) {
				return err
			}
			// A read that failed is not a record that does not verify: the
			// record is held unread, its extents held and its segment
			// suspect, and re-read on the device below. Never a torn verdict,
			// never a loss record, never a refusal of the open.
			rd.hold(proofUnread(h))
			selfHeld[h.Offset] = true
			unreadCands = append(unreadCands, h)
			continue
		}
		if !ok {
			// The feed raised the marks' map for this placement judged by
			// the header the walk verified and never the body; this read
			// judged the body, so the copy raises the map no more. Only
			// the content kinds feed, so only they ever raised it.
			if h.Kind <= format.KindUnmark {
				if m := st.Kinds.MarkedOnDisk[h.Seq]; m > 0 {
					st.Kinds.MarkedOnDisk[h.Seq] = m - 1
				}
			}
			if h.Offset < through {
				// A record the mark proves synced is never a crash's tear:
				// the sync covered its bytes, so a failure there is
				// corruption the mark names — a synced corrupt drop, its
				// segment damaged and ended below, never a torn tail whose
				// cut would seal a record the sync answered for. No copy
				// verifies, so nothing re-appends; the placement is excluded
				// from the second pass so the index does not keep the
				// corrupt record, and its drop stays in the settled tails.
				at := index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}
				skipSoFar[at] = true
				failedPlaces[place] = true
				st.Tails.Corrupt = append(st.Tails.Corrupt, corruptRecord{
					Segment: sc.ID,
					Drop: droppedRecord{Header: h, Synced: true, markProven: true,
						Err: fmt.Errorf("%w: segment %d: the %s at %d fails its read below a mark's sync through %d",
							core.ErrCorrupt, sc.ID, h.Kind, h.Offset, through)},
				})
				markDamaged(st, sc.ID)
				syncedCorrupt = true
				continue
			}
			// A record whose bytes read and do not verify is torn: never
			// re-appended, never reported, never damage, and held nowhere
			// once the second pass below scans without its placement —
			// content and aside kinds alike, so the fold, the charging and
			// the aside decode all come to hold nothing of a record the
			// journal never wrote.
			at := index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}
			skipSoFar[at] = true
			failedPlaces[place] = true
			if !torn || h.Offset < tornAt {
				tornAt = h.Offset
			}
			torn = true
			continue
		}
		verified = append(verified, rec)
		verifiedAt[h.Offset] = true
		verifiedPlaces[place] = true
		heldEnd = max(heldEnd, h.Offset+h.Size())
	}

	// resolveUnread re-reads each first-read-unread candidate on the device,
	// bypassing the page cache, as RFC 28 section 3.3's tail rule names: bytes
	// that verify re-append the record from them; bytes that read and do not
	// verify are torn — or, below a mark's Through, corruption the mark
	// proves; a read that fails again leaves the record unread, holding
	// nothing proven and judging nothing. Every resolved record leaves the
	// unread set; the ones still failing stay in it.
	resolveUnread := func(f storage.File) error {
		var resolved = make(map[int64]bool, len(unreadCands))
		// Only this proof's own holds resolve here: the question the fate
		// reads is whether an EARLIER phase — the catalog's header hold,
		// the kinds fold's, the scan's aside bodies — still holds a record
		// of this segment, for those are the ones the RFC bars this open's
		// emptying from touching. This proof's own candidates are judged
		// below, torn or re-appended. The heldAt keys recorded by this
		// phase of earlier holds: rd.holdsUnread reads every hold, so
		// re-read from the set minus the candidates.
		unreadRemains = rd.holdsUnreadExcept(sc.ID, selfHeld)
		for _, h := range unreadCands {
			place := index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}
			buf := make([]byte, h.Size())
			n, refused, rerr := rd.ReadAtDirect(f, name, buf, h.Offset)
			if isContextErr(rerr) {
				return rerr
			}
			if refused {
				// The device did not answer: the record stays unread, holding
				// nothing proven and judging nothing.
				unreadRemains = true
				continue
			}
			// Any bytes the device returned are judged — a re-read that runs
			// past the file's own end included, exactly as tailOnDevice's own
			// ruling does: the device answers a re-read with what it holds,
			// and a record it returns less than whole of read and did not
			// verify, so it is torn below.
			var (
				hd       format.RecordHeader
				verifies bool
			)
			if int64(n) >= format.RecordHeaderSize {
				if decoded, derr := format.DecodeRecordHeader(buf[:format.RecordHeaderSize], expect, sc.ID, h.Offset); derr == nil {
					end := format.RecordHeaderSize + decoded.DataSize()
					if int64(n) >= end {
						if _, verr := format.VerifyRecordBody(buf[format.RecordHeaderSize:end], expect, decoded); verr == nil {
							hd, verifies = decoded, true
						}
					}
				}
			}
			if verifies {
				// The record verified on the device: re-appended from these
				// bytes, its file serving once the re-append's copy is synced.
				//
				// decision: the record keeps its numbers and is re-appended
				// whole from these bytes, as RFC 28 section 3.3's tail rule
				// names; the re-append phase repoints the index to the synced
				// copy, so the file serves only once that copy is synced. The
				// segment's fate is left below (an unread record keeps it
				// intact); ending it would make the emptying read the very
				// record the buffered read could not. Overturned by a device
				// whose direct read verifies while a buffered read of the
				// same bytes never does.
				st.Proof.Reappends = append(st.Proof.Reappends, tailRecord{Segment: sc.ID, At: h.Offset, Header: hd, First: buf[:n]})
				verifiedAt[h.Offset] = true
				verifiedPlaces[place] = true
				heldEnd = max(heldEnd, h.Offset+h.Size())
				resolved[h.Offset] = true
				continue
			}
			resolved[h.Offset] = true
			if h.Offset < through {
				// Bytes that read and do not verify below a mark's Through are
				// corruption the mark proves, not a tear: a synced corrupt
				// drop, its segment damaged. The placement excludes from the
				// second pass so the index does not keep the corrupt record.
				skipSoFar[place] = true
				failedPlaces[place] = true
				st.Tails.Corrupt = append(st.Tails.Corrupt, corruptRecord{
					Segment: sc.ID,
					Drop: droppedRecord{Header: h, Synced: true, markProven: true,
						Err: fmt.Errorf("%w: segment %d: the %s at %d fails its re-read below a mark's sync through %d",
							core.ErrCorrupt, sc.ID, h.Kind, h.Offset, through)},
				})
				markDamaged(st, sc.ID)
				syncedCorrupt = true
				continue
			}
			// Torn: never written, no loss record, no damage. Its placement is
			// excluded from the feed so the rebuilt state holds nothing of it.
			skipSoFar[place] = true
			failedPlaces[place] = true
			if !torn || h.Offset < tornAt {
				tornAt = h.Offset
			}
			torn = true
		}
		rd.releaseHeld(sc.ID, resolved)
		return nil
	}

	lost := false
	windowFailed := false
	switch marker {
	case markerSyncFailed:
		// The window failed — at the marker flow, or at a sync whose failure
		// the marker flow's own already counts as once and once only:
		// nothing verified on the device, and no second sync this open
		// stands in for the one that failed. Each record that verified at
		// its first read joins the re-append from the copy kept there, and
		// the segment ends even when no record needed proving, for a
		// segment whose sync failed is a failed segment, never sealed.
		if !slices.Contains(st.Proof.FailedWindows, sc.ID) {
			// The marker flow may have named the segment already, when its
			// sync failed the marker's proof first: the window is one, not
			// two, and whether it failed at the marker or at the tail is
			// nothing the answer keeps.
			st.Proof.FailedWindows = append(st.Proof.FailedWindows, sc.ID)
		}
		st.Proof.Reappends = append(st.Proof.Reappends, verified...)
		windowFailed = true
		// A first-read-unread record is not part of the failed window — the
		// sync that failed is the open's own, not the one that may have
		// covered the record — so it is re-read on the device here and
		// re-appended only if those bytes verify, as the window never covered
		// it. When no candidate exists the earlier phases' holds still name
		// the segment, so the fate below reads their word: the resolve below
		// releases only the candidates' own.
		if len(unreadCands) > 0 {
			f, ferr := rd.openSegment(sc.ID)
			if ferr != nil {
				return refusedRead(rd, ferr)
			}
			rerr := resolveUnread(f)
			_ = f.Close()
			if rerr != nil {
				return rerr
			}
		} else {
			unreadRemains = rd.holdsUnreadExcept(sc.ID, selfHeld)
		}
	default:
		if len(cands) == 0 {
			// A segment with no proof records takes no second sync: the
			// marker flow's, where the segment had one, is the segment's
			// sync, and a segment with none is untouched. A segment an
			// earlier phase of this open holds a record unread on still gets
			// its intact verdict: no pass of this open may cut or empty it —
			// its copy would read the very record the buffered read could
			// not — and the emptying's refusal is not this open's to raise
			// over bytes the earlier phases could not return.
			if rd.holdsUnreadExcept(sc.ID, nil) {
				fate.Kind, fate.Offset = fateIntact, 0
			}
			return nil
		}

		f, ferr := rd.openSegment(sc.ID)
		if ferr != nil {
			// The house read rule, as the open's other opens take it: the
			// refusal answers on the ranges the reader collected, the
			// segment whole among them.
			return refusedRead(rd, ferr)
		}
		var serr error
		if marker == markerSyncNone {
			// The tail's own sync carries the records to the device before
			// they are re-read there. A spent marker flow's sync already
			// did, and a second one would stand in for nothing it could
			// name: the flow re-reads on what the first carried, the
			// success of its sync already spent.
			if cerr := ctx.Err(); cerr != nil {
				_ = f.Close()
				return cerr
			}
			serr = f.Sync()
		}
		if serr != nil && isContextErr(serr) {
			_ = f.Close()
			return serr
		}
		if serr != nil {
			// decision: a sync that fails hands the window over only through
			// the records whose first read verified — a record that failed
			// verification there has no copy the re-append could keep its
			// numbers from, so it is torn wherever the window lands, and only
			// the verified ones re-enter the journal as re-appends. Overturned
			// if the failed-window rule is ever ruled to re-append from an
			// unverifiable copy. A record whose first read failed is re-read on
			// the device here and re-appended only if those bytes verify, as
			// the window never covered it.
			if !slices.Contains(st.Proof.FailedWindows, sc.ID) {
				st.Proof.FailedWindows = append(st.Proof.FailedWindows, sc.ID)
			}
			st.Proof.Reappends = append(st.Proof.Reappends, verified...)
			windowFailed = true
			rerr := resolveUnread(f)
			_ = f.Close()
			if rerr != nil {
				return rerr
			}
		} else {
			// The sync carried the tail's bytes to the device: each record
			// that verified at the first read is re-read there and checked
			// again.
			for _, rec := range verified {
				holds, rerr := tailOnDevice(f, rd, expect, rec)
				if rerr != nil {
					_ = f.Close()
					return rerr
				}
				if !holds {
					// Lost by the device: the re-append writes the record
					// back from the copy its first read verified, and the
					// cut keeps its extent, for the re-append claims it.
					st.Proof.Reappends = append(st.Proof.Reappends, rec)
					lost = true
				}
			}
			rerr := resolveUnread(f)
			_ = f.Close()
			if rerr != nil {
				return rerr
			}
		}
	}

	// The proof's held end, judged over its own verdicts: the end of the
	// last record that still held. The lost-tail check reads it in place of
	// the walk's RecordsEnd, which counts a record the first read here
	// failed as if it held.
	if st.Proof.HeldEnd == nil {
		st.Proof.HeldEnd = make(map[core.SegmentID]int64)
	}
	st.Proof.HeldEnd[sc.ID] = heldEnd

	if !torn && !lost && !windowFailed && !syncedCorrupt {
		// Everything proved whole, the sync carried: zero changes — the
		// fate the classing wrote stands, save that a segment still holding
		// an unread record is left intact for the reason below.
		if unreadRemains {
			fate.Kind, fate.Offset = fateIntact, 0
		}
		return nil
	}

	// The fate, once per segment after the flow. A segment with nothing
	// holding past its first torn record — no record lost, no window failed,
	// no corruption a mark proved, every bad verdict torn and no record held
	// below a torn one — keeps the torn tail's own rule: the cut is the FIRST
	// torn record's start and the segment is cut there and sealed, never
	// emptied, for a crash that tore a stream's last write costs a seal, not
	// a segment's whole content. Any lost record, any failed sync, any
	// corruption a mark proved — its bytes were synced, and a seal over a cut
	// below them would never answer for the record the sync acknowledged —
	// and a torn record below one that held — torn-slot rule, what held past
	// it would be discarded by a cut at the torn one's start — end the
	// segment instead: a lost record is re-appended and its extent claimed,
	// and a failed sync leaves bytes the device may never have taken, so a
	// seal would prove nothing on it.
	//
	// The ended cut is the END of the last record that held, floored at the
	// segment's first record slot when none did, and the torn-tail cut keeps
	// the same floors and clamps: the synced-through the segment's records
	// named raises the cut only where it names no record's interior — every
	// record containing the point is one of the candidates, so a point inside
	// a record the flow did not hold would leave half a record below the cut,
	// and the cut stays at the record the straddler's rule names instead.
	// The point a mark names reached raises the cut the same way, for it is
	// one more sync the segment's bytes were proven whole by, this one the
	// caller's own answer. The cut never passes the file's size, and the
	// classing's own non-zero offset is never crossed, so neither of its floor
	// rules is broken.
	kind, off := fateEnded, heldEnd
	if !lost && !windowFailed && !syncedCorrupt && torn && heldEnd <= tornAt && fate.Kind != fateEnded {
		// The last term keeps the classing's own verdict: a segment it
		// ended — over a torn slot, a torn header — is ended whatever this
		// flow found in its tail, for a torn tail's cut and seal would
		// write the marker over the very bytes its ended fate answers for,
		// and the next open would read a seal above a tear as corruption.
		// It is the one check this flow keeps, never to clear: the ended
		// cut itself stays the flow's to deepen, at the end of the last
		// record that held.
		kind, off = fateTornTail, tornAt
	}
	if sc.SyncedThrough > off && !unheldStraddles(cands, verifiedAt, sc.SyncedThrough) {
		off = sc.SyncedThrough
	}
	if through > off && !unheldStraddles(cands, verifiedAt, through) {
		off = through
	}
	off = min(off, sc.Size)
	// decision: the classing's own non-zero offset is minned in although no
	// segment the classing and this flow read from one scan can ever name a
	// cut above it: every candidate ends at or below the VerifiedEnd and
	// RecordsEnd those offsets floor at, the synced-through a raise names is
	// minned the same way at the classing's side, and a torn record's start
	// lies below its own end, so the min holds the value it would hold
	// without it. It is kept for the day a classing rule floors a cut below
	// a candidate's end — a cut this flow answers may cross no floor it does
	// not know the reason for — and it is withdrawn the day such a rule is
	// shown, rather than tested around.
	if fate.Offset != 0 {
		off = min(off, fate.Offset)
	}
	fate.Kind, fate.Offset = kind, off
	// decision: a segment still holding an unread record is left intact —
	// never sealed (the seal would prove the record synced, which no read
	// did), never cut as a torn tail and never ended and emptied (a cut or
	// the emptying would take the unread record off, and a read of it may
	// yet return its bytes). The records the flow judged lost or torn in it
	// are still re-appended or excluded, and the re-append phase repoints
	// the index to their copies; the stream continues in a new segment, for
	// no stream appends into a scanned segment after open. Overturned by a
	// reconciling pass that can carry a segment forward around an unread
	// record.
	if unreadRemains {
		fate.Kind, fate.Offset = fateIntact, 0
	}
	return nil
}

// unheldStraddles reports whether the point lies strictly inside a candidate
// the first read did not verify. Every record containing the point ends past
// it, so every record containing it is a candidate; one that held has its
// end in the cut already, so only an unheld one can leave the point's floor
// inside a record.
func unheldStraddles(cands []format.RecordHeader, verifiedAt map[int64]bool, point int64) bool {
	for _, h := range cands {
		if h.Offset < point && point < h.Offset+h.Size() && !verifiedAt[h.Offset] {
			return true
		}
	}
	return false
}

// tailCandidates walks the segment's record headers again and returns the
// records the proof reads — each attached kind, content and aside both, whose
// end — the header's own size of itself and its body, never the index's — is
// past the highest synced-through the segment's verifying records named, a
// record that straddles the point included — together with heldBelow, the
// end of the last record lying at or below the point: the sync that named
// the point proved such a record whole, so the flow counts it held. A record
// the classing already dropped is out of the candidates — confined, or a
// clone target whose body failed: its torn-or-corrupt verdict is judged, not
// judged twice — while its end still counts toward heldBelow when it lies
// below the point, for the same proving sync names it. A record the feed
// withheld whole is out the same way and judged not at all — neither proven
// nor handed over: no first read, no sync because of it, no re-read, no
// re-append, no torn drop — so its fate follows the segment's, whatever the
// flow finds in the records around it; its end counts toward heldBelow below
// the point like a dropped record's, for the sync named those bytes whether
// or not the journal holds the record.
//
// ponytail: the rebuild holds nothing of the records it fed the index — the
// scans it keeps drop them, so a journal of millions of records does not
// carry an index record twice — so the proof walks the segment's headers
// again, one bounded read per record, on the one segment per stream whose
// tail is unproven. Keep the unproven tail's record offsets in the scan, set
// where the scan walks, when an open whose newest segments are long shows
// the re-walk in a profile.
func tailCandidates(rd *reader, expect core.JournalID, sc segmentScan, withheld map[index.RecordAt]bool) ([]format.RecordHeader, int64, error) {
	walk, werr := format.ScanSegmentHeaders(
		readerAt{rd: rd, name: format.SegmentName(sc.ID)}, sc.Size, expect, sc.ID)
	if werr != nil {
		// The open's walk of these same bytes already succeeded, so a walk
		// erroring here is a read the bound did not clear, and it refuses
		// the open as the open's own reads do.
		return nil, 0, refusedRead(rd, werr)
	}
	judged := make(map[int64]bool, len(sc.Dropped))
	for _, d := range sc.Dropped {
		judged[d.Header.Offset] = true
		if d.Entry.RecordOffset != 0 {
			judged[d.Entry.RecordOffset] = true
		}
	}
	out := make([]format.RecordHeader, 0, len(walk.Records))
	heldBelow := int64(format.SegmentHeaderSize)
	for _, r := range walk.Records {
		h := r.Header
		end := h.Offset + h.Size()
		if end <= sc.SyncedThrough {
			heldBelow = max(heldBelow, end)
			continue // held whole by the sync that named the point
		}
		if judged[h.Offset] {
			continue
		}
		if withheld[index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}] {
			continue // the feed withheld the record whole: its fate follows the segment's
		}
		out = append(out, h)
	}
	return out, heldBelow, nil
}

// orderPendingTails orders the pending segments so a coverer's segment is
// visited ahead of the segments holding the write or fill it covers, and
// answers the placements that are unproven-tail candidates so a coverer below
// a sync point is known as standing rather than pending. Cross-segment cover
// checks are grouped by file and queried through each segment's offset-sorted
// spans, so a file whose tail lives in one segment pays nothing and a sparse
// tail pays only the spans its writes overlap.
func orderPendingTails(pending []core.SegmentID, scans map[core.SegmentID]*segmentScan, withheld map[index.RecordAt]bool) ([]core.SegmentID, map[index.RecordAt]bool) {
	global := map[index.RecordAt]bool{}
	byFile := map[core.FileID]map[core.SegmentID][]index.Record{}
	for _, id := range pending {
		sc := scans[id]
		if sc == nil {
			continue // a fate no scan answers is refused by proveTail
		}
		judged := map[int64]bool{}
		for _, d := range sc.Dropped {
			judged[d.Header.Offset] = true
			if d.Entry.RecordOffset != 0 {
				judged[d.Entry.RecordOffset] = true
			}
		}
		for _, rec := range sc.TailContent {
			at := index.RecordAt{Segment: rec.Segment, Offset: rec.At}
			if judged[int64(rec.At)] || withheld[at] {
				continue
			}
			global[at] = true
			segs := byFile[rec.File]
			if segs == nil {
				segs = map[core.SegmentID][]index.Record{}
				byFile[rec.File] = segs
			}
			segs[id] = append(segs[id], rec)
		}
	}
	edges := map[core.SegmentID]map[core.SegmentID]bool{}
	indeg := map[core.SegmentID]int{}
	for _, id := range pending {
		indeg[id] = 0
	}
	addEdge := func(before, after core.SegmentID) {
		if before == after {
			return
		}
		if edges[before] == nil {
			edges[before] = map[core.SegmentID]bool{}
		}
		if !edges[before][after] {
			edges[before][after] = true
			indeg[after]++
		}
	}
	type tailSpan struct {
		rec        index.Record
		maxEnd     int64
		maxNumbers index.Numbers
	}
	for _, segs := range byFile {
		if len(segs) < 2 {
			continue // no other segment of the file to order against
		}
		spans := make(map[core.SegmentID][]tailSpan, len(segs))
		for seg, recs := range segs {
			if len(recs) == 0 {
				continue
			}
			sorted := slices.Clone(recs)
			slices.SortStableFunc(sorted, func(a, b index.Record) int {
				return cmp.Compare(a.Off, b.Off)
			})
			sp := make([]tailSpan, len(sorted))
			var maxEnd int64
			var maxNumbers index.Numbers
			for i, rec := range sorted {
				if end := rec.Off + rec.Reach().Len; end > maxEnd {
					maxEnd = end
				}
				if rec.Numbers.Compare(maxNumbers) > 0 {
					maxNumbers = rec.Numbers
				}
				sp[i] = tailSpan{rec: rec, maxEnd: maxEnd, maxNumbers: maxNumbers}
			}
			spans[seg] = sp
		}
		// ponytail: maxNumbers is a prefix maximum from index 0, so a higher
		// record before lo still starts the walk; range maxima over [lo, hi)
		// (a sparse table per span) close that if placement ever lets one
		// segment mix numbers against another. Unreachable today, since a
		// file's records sit on one stream whose later segments hold higher
		// numbers.
		covers := func(sp []tailSpan, lower index.Record) bool {
			end := lower.Off + lower.Len
			hi := sort.Search(len(sp), func(i int) bool { return sp[i].rec.Off >= end })
			lo := sort.Search(hi, func(i int) bool { return sp[i].maxEnd > lower.Off })
			if lo >= hi || sp[hi-1].maxNumbers.Compare(lower.Numbers) <= 0 {
				return false
			}
			for i := lo; i < hi; i++ {
				rec := sp[i].rec
				reach := rec.Reach()
				if reach.Len <= 0 || reach.Off+reach.Len <= lower.Off || reach.Off >= end {
					continue
				}
				if outranksRecord(rec, lower) {
					return true
				}
			}
			return false
		}
		for lowerSeg, lowers := range segs {
			for _, lower := range lowers {
				if (lower.Kind != index.RecWrite && lower.Kind != index.RecFill) || lower.Len <= 0 {
					continue
				}
				for higherSeg, higher := range spans {
					if higherSeg == lowerSeg || edges[higherSeg][lowerSeg] {
						continue
					}
					if covers(higher, lower) {
						addEdge(higherSeg, lowerSeg)
					}
				}
			}
		}
	}
	out := make([]core.SegmentID, 0, len(pending))
	done := map[core.SegmentID]bool{}
	for len(out) < len(pending) {
		pick := core.SegmentID(0)
		found := false
		for _, id := range pending {
			if done[id] || indeg[id] != 0 {
				continue
			}
			if !found || id < pick {
				pick, found = id, true
			}
		}
		if !found {
			// ponytail: a cycle of pending segments each covering a record
			// of the next falls back to segment-id order, so a lower record
			// may see its coverer unproven and be treated as live; upgrade
			// to record-order tail reads if a workload can form such cycles.
			break
		}
		done[pick] = true
		out = append(out, pick)
		for next := range edges[pick] {
			indeg[next]--
		}
	}
	for _, id := range pending {
		if !done[id] {
			out = append(out, id)
		}
	}
	return out, global
}

// sortTailCandidates puts the kinds that can cover content ahead of the
// others, highest precedence first, so a lower write or fill meets its
// higher coverer's verdict before its liveness is decided.
func sortTailCandidates(cands []format.RecordHeader) {
	cover := func(h format.RecordHeader) bool { return coversKind(h.Kind) }
	slices.SortStableFunc(cands, func(a, b format.RecordHeader) int {
		ac, bc := cover(a), cover(b)
		if ac != bc {
			if ac {
				return -1
			}
			return 1
		}
		if !ac {
			return 0
		}
		return index.Numbers{Version: b.Version, Seq: b.Seq}.
			Compare(index.Numbers{Version: a.Version, Seq: a.Seq})
	})
}

// tailRecordLive reports whether an unproven write or fill is held in the
// rebuilt index or may be uncovered by a higher coverer the proof has not
// yet proven valid: a record held nowhere whose winning coverers are standing
// or verified covers is dead and is neither read nor reported.
func (st *State) tailRecordLive(sc segmentScan, h format.RecordHeader, verified, failed, candAt, globalCandAt map[index.RecordAt]bool, pending map[core.SegmentID]bool) bool {
	idx := st.Rebuilt.Index
	if idx == nil {
		return true
	}
	at := index.RecordAt{Segment: sc.ID, Offset: uint32(h.Offset)}
	if len(idx.HeldAt(h.File, at)) > 0 {
		return true
	}
	for _, other := range st.Kinds.Duplicates[copyKey{file: h.File, seq: h.Seq}] {
		if len(idx.HeldAt(h.File, other)) > 0 {
			return true
		}
	}
	placed, _ := idx.Span(h.File, h.Extent)
	for _, p := range placed {
		if p.Version == h.Version && p.Seq == h.Seq {
			return true
		}
		w := p.Record
		if !pending[w.Segment] {
			continue // standing cover, proven when it fed
		}
		if w.Segment == sc.ID {
			if !candAt[w] {
				continue // below the point the rebuild scanned, or dropped before the proof
			}
		} else if !globalCandAt[w] {
			continue // already proven when the segment fed, or dropped before the proof
		}
		if failed[w] || !verified[w] {
			return true // the coverer failed or has not been proven yet
		}
	}
	return false
}

// proofUnread spells the unread ref of a proof record whose first read
// failed. Only a write or a fill holds its extent content; every other kind
// — the removals, the marks, a clone target's spec, an aside, a forget —
// gates its file (or, for a forget, its tag) until the record reads.
func proofUnread(h format.RecordHeader) unread.Ref {
	// The zero-body removals were fed by the scan their header verified —
	// the walk itself reads their whole record, body and all, so the
	// candidate's hold is on a record the open already registered: the
	// runtime re-apply must not register it twice. A clone target whose
	// spec read is the one that failed was fed nowhere.
	openFed := h.Kind == format.KindTruncate || h.Kind == format.KindDeallocate ||
		h.Kind == format.KindDelete
	return unread.Ref{
		SegmentRange: core.SegmentRange{Segment: h.Segment, Off: h.Offset, Len: h.Size()},
		Kind:         unreadKindFor(h.Kind),
		File:         h.File,
		Tag:          h.Tag,
		// The unproven tail's first read is the buffered one, so only the
		// device's own bytes — a direct read — may clear or re-apply the
		// record (RFC 28 section 3.3's tail rule).
		Direct:  true,
		OpenFed: openFed,
		Record:  h.Kind,
		Seq:     h.Seq,
		Version: h.Version,
	}
}

// tailFirst reads one proof record's whole bytes through the open's reader —
// the header at the record's own offset to learn the body's length, then the
// body, both checksums checked — and keeps them as the copy a later re-append
// writes back from. It reports whether the record verified whole (a record
// whose bytes read and do not verify is torn). A read no bounded attempt
// completes returns as itself and holds nothing and judges nothing: the
// caller holds the record as unread (the RFC 28 section 3.3 tail rule) and
// re-reads it on the device, for a read that failed is not a record that
// does not verify. Only a cancellation is the caller's own answer.
func tailFirst(rd *reader, expect core.JournalID, seg core.SegmentID, name string, at int64) (rec tailRecord, verified bool, err error) {
	head := make([]byte, format.RecordHeaderSize)
	n, rerr := rd.readBody(name, head, at)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		// A short read is a read to the file's own end: its bytes go to the
		// decoders, which judge them; every other error is a read that
		// failed, answered as itself for the caller to hold unread.
		return tailRecord{}, false, rerr
	}
	h, derr := format.DecodeRecordHeader(head[:n], expect, seg, at)
	if derr != nil {
		return tailRecord{}, false, nil
	}
	body := make([]byte, h.DataSize())
	nb, rerr := rd.readBody(name, body, at+format.RecordHeaderSize)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return tailRecord{}, false, rerr
	}
	if _, verr := format.VerifyRecordBody(body[:nb], expect, h); verr != nil {
		return tailRecord{}, false, nil
	}
	first := make([]byte, 0, format.RecordHeaderSize+h.DataSize())
	first = append(first, head[:n]...)
	first = append(first, body[:nb]...)
	return tailRecord{Segment: seg, At: at, Header: h, First: first}, true, nil
}

// tailOnDevice re-reads one record the first read verified — whole, in one
// direct read of the bytes the first read measured, for the record's length
// is known and no blind block is opened — through the open file's direct
// read, the device's own bytes and never the page the cache holds, under the
// read bound. It reports whether the device holds the record's verifying
// bytes.
//
// decision: a re-read that fails — a filesystem's refusal included — is not
// a refusal of the open, for the record below it already verified at its
// first read and its copy is kept: the record is lost by the device, and the
// re-append writes it back. This is the one read at open whose refusal does
// not keep the journal closed, so its range is collected nowhere — no bytes
// it reached reach the open's end check — and the ruling lives here with
// the readers' refusal decisions, withdrawn with theirs when an unread
// record can be held instead of refused. A short read is the same verdict
// as disagreeing bytes: the device answered with what it holds. Only the
// context's error comes back as itself, answered by the caller, so a
// cancelled open is never taken for a lost record.
func tailOnDevice(f storage.File, rd *reader, expect core.JournalID, rec tailRecord) (holds bool, err error) {
	// The whole record, header and body, at the offset its header named: one
	// read answers the device's copy of the record the first read kept. The
	// refusal the read answers is not the caller's here, whatever the
	// verdict below makes of its err — the rule under which it goes
	// uncollected is the ruling above.
	whole := make([]byte, len(rec.First))
	n, _, rerr := rd.ReadAtDirect(f, format.SegmentName(rec.Segment), whole, rec.At)
	if isContextErr(rerr) {
		return false, rerr
	}
	if rerr != nil {
		return false, nil // the device refused the read, or answered short of the file's end: lost, never a verdict
	}
	if n < format.RecordHeaderSize {
		return false, nil // the device answered short of the record's own header
	}
	h, derr := format.DecodeRecordHeader(whole[:format.RecordHeaderSize], expect, rec.Segment, rec.At)
	if derr != nil {
		return false, nil // bytes that read and do not agree are lost with the record whole
	}
	if _, verr := format.VerifyRecordBody(whole[format.RecordHeaderSize:n], expect, h); verr != nil {
		return false, nil
	}
	return true, nil
}
