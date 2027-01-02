package recovery

import (
	"bytes"
	"cmp"
	"container/heap"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/durability"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// OpenLoss is one loss record the open found on disk, decoded: its event,
// with AtOpen set and the number left for the open's publishing to assign, and the seq of
// the record it drops.
type OpenLoss struct {
	Ev      core.LossEvent
	Dropped core.Seq

	// Segments holds every segment holding a copy of the dropped record, the
	// liveness the copy that retires them empties by. Filled by the feed.
	Segments []core.SegmentID
}

// OpenForget is one share tag the forget records on disk forgot: the tag and
// the greatest seq its forgets reached, so no record of the tag below it
// feeds.
type OpenForget struct {
	Tag core.ShareTag
	Seq core.Seq

	// Segments holds every segment holding a record of the tag below Seq, the
	// liveness the copy that retires them empties by. Filled by the feed.
	Segments []core.SegmentID
}

// OpenHold is one effective hold record the pass decoded: the live-mark facts
// its header and body carried — the file and share tag the hold was raised
// on, the cut its body named, and the version its header says the file's
// existence had committed up to at the cut, the mark the retained-extent fold
// replays (RFC 1 §3.11). An unhold record of the same cut with a greater
// seq ends the mark at the fold; nothing else reads it here.
type OpenHold struct {
	File    core.FileID
	Tag     core.ShareTag
	Cut     core.SnapshotCut
	Version core.Version
	Seq     core.Seq
}

// OpenStamp is one effective stamp record the pass decoded: the file it
// names, the version its existence commit covered up to and the cut that
// commit read.
type OpenStamp struct {
	File    core.FileID
	Through core.Version
	Cut     core.SnapshotCut
	Seq     core.Seq
}

// ReadOnlyDrop is one record a read-only journal failed earlier in this
// process — a seq on the directory's failed list the feed finds on disk —
// withheld whole and owed the unsynced loss record a later open appends.
type ReadOnlyDrop struct {
	// Ev is built from the found record's own header: its file, extent,
	// version and share tag, with the reason a failed sync window takes.
	Ev      core.LossEvent
	Dropped core.Seq

	// Reported says the failing instance's report of this loss still
	// stands — it lives, its ring readable, or a reader reached the event
	// its failing Lose published — so the planner that re-appends the
	// record honours the suppression while it holds, and re-publishes the
	// loss while nothing at all answered for it.
	Reported bool

	// Segments holds every segment still holding the record. Filled by the
	// feed.
	Segments []core.SegmentID
}

// kindResults is the kinds pass's collected answer: the loss records found on
// disk, one per delivered piece; one forget per share tag, the greatest seq
// its records named; the read-only drops and the withheld numbers the
// feed computes over the same records; and the liveness and accounting facts
// the feed collects over every record the scans attached.
type kindResults struct {
	// Losses holds every verified loss record the pass collected, in the
	// order the pass read it, its events unfired until the open's own
	// wiring places them into its loss ring.
	Losses []OpenLoss

	// LossNames holds one entry per synced acknowledged loss record's
	// dropped piece: the open claims each as Named without publishing an
	// event, because a settlement under another dropped record may report
	// its bytes while the dropped record itself still answers loss planning.
	LossNames []OpenLoss

	// Forgets holds one entry per forgotten share tag, ascending by tag, the
	// greatest seq the tag's forget records name.
	Forgets []OpenForget

	// ReadOnlyDrops holds the records the journal failed to write the loss
	// record for that this open finds on disk, one per failed seq, filled by
	// the feed that withholds them.
	ReadOnlyDrops []ReadOnlyDrop

	// PastReserve holds the failed records the open reserve could not take,
	// each a record the loss pass appends nothing for: the loss pass fills
	// it, and the emptying empties the sealed or unsealed segments that
	// hold them.
	PastReserve []ReadOnlyDrop

	// ReserveDrawn counts the loss records the loss pass appended on the open
	// reserve: what an acknowledgement run before any share attaches finds
	// already drawn from it.
	ReserveDrawn int

	// Withheld is the numbers of the records the feed withholds whole — a
	// failed-list, whole-loss-named, forgotten or confined record, the ruler
	// of Rule 6 and the location rule — folded by their two axes, the
	// highest sequence number and the highest version among them
	// independently, so the counters open above every number the disk still
	// holds on both axes; a synced superseded cut leaves no residue to fold,
	// for its record fed. Zero until the feed computes it over the same
	// scans.
	Withheld index.Numbers

	// WithheldAt holds the locations of the records the rules named by
	// Withheld's failed-list, whole-loss and forget axes withheld — by their
	// numbers, wherever they sit — one entry per placement the feed served
	// nothing of. The confined copies stay out: the classing already carries
	// them as corrupt drops on their own scans. The tail's proof reads this
	// set so a record the feed withheld whole is proven, handed over and
	// re-placed nowhere.
	WithheldAt map[index.RecordAt]bool

	// Records holds one Rec per header-only record the scans attached — a
	// release, truncate, deallocate, delete, clone target, offloaded or
	// unmark record — filled by the feed, one entry per copy at the
	// placement its own slot spells, withheld copies included: every copy's
	// bytes keep its own segment held until its own release, whatever rule
	// withheld the record from the index. The aside kinds' own registrations
	// — a loss record, a forget — sit in LossRecs and ForgetRecs beside
	// these.
	Records []reclaim.Rec

	// LossRecs holds one Rec per attached loss record no rule covers,
	// filled by the decode pass per copy — the pieces it delivered once
	// each collect twice, for the two copies carry the record between them
	// — spelled from the record's own header and body the way the append
	// path registers the record it lands: the flags pick the loss's own
	// drop rule, and the placement names where the loss record's own bytes
	// sit, so a registration and its release key the same whole record.
	LossRecs []reclaim.Rec

	// ForgetRecs holds one Rec per attached forget record no rule covers,
	// per copy, spelled from the record's own header at the placement its
	// own slot gives: the tag is the one field its caller must spell out,
	// and a carried-forward forget registers in its own segment like any
	// other record.
	ForgetRecs []reclaim.Rec

	// Charging holds, per segment, per share tag, the record bytes of every
	// record the scans attached: each record's whole size and the same less
	// its payload, the two figures the journal's append charges the segment
	// and tag at the moment a record lands. The feed fills it over the
	// content records and the aside headers alike — the append charged each
	// of them, so the per-tag figures a reopen answers equal the running
	// journal's — withheld records included, for a record the rules
	// withhold stays on disk and stays charged. Nil until the feed runs.
	Charging map[core.SegmentID]map[core.ShareTag]Charge

	// MarkedOnDisk holds one entry per sequence number a caller's sync mark
	// names, a count of the walk-attached copies carrying the number that
	// the feed met — save one the payload fold confined, which raises
	// nothing: its payload failed the very read that would prove it, so it
	// verifies nowhere. Rule-withheld copies raise, for a record the failed
	// list, a loss or a forget withheld is as sound as any fed one, judged
	// by the header the walk verified. The tail's proof lowers the count by
	// one for each copy its first read judged bad, and its second rebuild
	// raises only the copies the excluded placements left, for a copy judged
	// rotten or torn holds nothing and its placement verifies the record
	// nowhere, the record's only honest copies being what raises the number.
	// The lost-tail check reads the map, with the aside headers and the
	// re-append set, as the answer to whether the number names a copy that
	// verifies anywhere; the aside kinds never feed, so their headers the
	// check answers from the scans themselves. Nil until the rebuild is
	// run under marks.
	MarkedOnDisk map[core.Seq]int

	// Duplicates holds, per record the feed fed in two or more copies — its
	// file and its seq — every placement a fed copy sits at, ascending. The
	// emptying looks a record's other copies up here instead of walking the
	// segments again; a record fed once is not listed, so the map is as
	// small as the duplicates on disk.
	Duplicates map[copyKey][]index.RecordAt

	// Ranges holds the counted ranges: one entry per range a
	// reconciled record names, ascending by segment then start, the
	// bounds a later open's classing reads so a range found again with
	// exactly them raises nothing — no loss generation, no damage
	// report, no Stats.Recovery entry.
	Ranges []core.NamedRange

	// Reconciles holds one entry per distinct sequence number a reconcile
	// record on disk carries, in the order the pass decoded them: the
	// dedup is by sequence number, for a copy carried forward answers the
	// same debt from a different segment. The flags below read it; the
	// registrations read every copy.
	Reconciles []format.RecordHeader

	// Holds holds one entry per effective hold record the pass decoded —
	// one no other rule on the same disk already drops (effectiveAsides),
	// whose header the walk verified — with the cut its body named. A hold
	// record's header carries the file, the share tag and the version its
	// existence had committed up to at the cut (RFC 1 §3.11); its body
	// carries the cut. They are the facts the retained-extent fold replays
	// a live mark from, and nothing else feeds them.
	Holds []OpenHold

	// Stamps holds one entry per effective stamp record the pass decoded,
	// in sequence order: the file, the version its header says the commit
	// covered up to, and the cut its body named. The open feeds them to the
	// index, whose offer carries each version's cut (RFC 1 §3.11).
	Stamps []OpenStamp

	// HoldRecs holds one reclaim.Rec per attached copy of an effective
	// hold, unhold or stamp record, per copy at the placement its own slot
	// spells, like ReconcileRecs: the registration the liveness reads, so
	// no retirement unlinks a segment whose hold record a later open would
	// fold a live mark from — or whose unhold record it would need to keep
	// the mark released, or whose stamp record an offer still reads its cut
	// from. Each carries its cut, the key the drop test reads: a hold
	// record drops once its mark no longer stands, an unhold once no other
	// segment holding a hold record of its cut remains, and a stamp record
	// once no version of its file at or below its Through remains.
	HoldRecs []reclaim.Rec

	// ReconcileRecs holds one reclaim.Rec per attached reconcile record no
	// settling record follows, per copy at the placement its own slot
	// spells: the registration the liveness reads, so no retirement
	// unlinks a segment whose unsettled reconcile record still owes its
	// debt — repack carries it forward like any live record.
	ReconcileRecs []reclaim.Rec

	// Owed says the metadata reconcile is owed: an unsettled reconcile
	// record on disk. It stands until a settling record is durable,
	// whatever later opens find; the figures the open serves read it as
	// the reason Recovery owes the reconcile.
	Owed bool

	// DebtKept says an unsettled reconcile record stands that no per-range
	// reconciled record follows — the state the one-append rule reads:
	// an open that counted ranges appends no second record while one
	// stands, for the record on disk keeps the same debt; where a
	// per-range record did follow it, the new range the open counted
	// owes a record of its own.
	DebtKept bool

	// offloadedMarks holds each file's effective offloaded, unmark and fill
	// marks from the final rebuild's scans, in sequence order, so the open
	// can compute the offloaded bit of every corrupt write or fill drop once
	// the tail's proof has added its own.
	offloadedMarks map[core.FileID][]payloadMark
}

// Charge is one share tag's record bytes on one segment: the whole sizes of
// everything the segment holds of the tag, and the same less the payloads the
// records carry — a payload only a write and a fill have. A reopen hands the
// two figures to the segment ledger beside its adopted segments, the same
// pair the append charges record by record.
type Charge struct {
	Bytes    int64
	Overhead int64
}

// kindState is the decoded aside records' whole state: the maps the feed
// filter withholds by, built over every fact the pass decoded, and the
// collected outputs the State carries.
type kindState struct {
	kindResults

	// whole holds every seq a loss record drops whole — one whose reason is
	// not superseded, or whose payload's synced bit says unsynced, the two
	// read independently.
	whole map[core.Seq]bool

	// superseded holds, per seq a synced loss record of the superseded
	// reason names, the extents its records feed clipped over and the synced
	// bit every such loss payload carried — constant true today, since only
	// a synced superseded loss reaches the map, kept a field so the drops a
	// confined remainder confines read the bit the records named.
	superseded map[core.Seq]supersededLoss

	// forget holds the greatest seq each share tag's forget records name.
	forget map[core.ShareTag]core.Seq

	// failed holds the seqs the open's failed-list data named, the records a
	// read-only journal failed earlier in this process.
	failed map[core.Seq]bool

	// failedReported holds, per failed seq, the registry's word on whether
	// the failing instance's report still stands — it lives, its ring
	// readable, or a reader reached the event its failing Lose published —
	// so the planner that owes the record honours the report while it
	// stands and re-publishes the loss while nothing answered for it.
	failedReported map[core.Seq]bool

	// pieces holds the (dropped, extent) pairs already delivered, so two
	// identical loss records — a copy carried forward — report one loss.
	pieces map[lossPiece]bool

	// confined holds, by location, the content records whose payload did not
	// verify: the feed withholds that exact copy — never its sequence
	// number, or a healthy equal-seq twin elsewhere would withhold with it —
	// and the corrupt drops its held runs became name the same place for the
	// classing and the append a later open makes.
	confined map[index.RecordAt]bool

	// subtracted holds, per segment, the byte spans of corrupt drops a
	// live twin or a dead record's cover accounted for, so the range needs
	// no loss record.
	subtracted map[core.SegmentID][][2]int64

	// payloadKnown holds per placement whether the payload verified (true)
	// or failed (false), so the second rebuild pass reuses the first pass's
	// reads and checks only candidates the exclusions exposed.
	payloadKnown map[index.RecordAt]bool

	// removedCorrupt holds the drops subtractCopies removed, so the first
	// rebuild pass can hand them to the second for reassessment.
	removedCorrupt []corruptRecord

	// copies holds, per fed record — its file and the seq every copy
	// carries — where the fed copies sit, for the repoint pass after the
	// cuts: a copy the collapse kept in a segment the open ends or saw fail
	// moves to the greatest copy a kept segment holds.
	copies map[copyKey][]index.RecordAt
}

// supersededLoss is the union of every synced-superseded loss record naming
// one seq: the extents its records feed clipped over and the synced bit the
// loss payloads carried.
type supersededLoss struct {
	extents []core.Extent
	synced  bool
}

// copyKey is one record across its copies: the file it belongs to and the
// sequence number every copy of it carries.
type copyKey struct {
	file core.FileID
	seq  core.Seq
}

// lossPiece is one extent of one dropped record, the key a loss record names.
type lossPiece struct {
	seq core.Seq
	ext core.Extent
}

// openLossEvent is the event the open publishes for one loss record found on
// disk, with every field read from the record.
func openLossEvent(d decoded) core.LossEvent {
	return core.LossEvent{
		Share:     d.h.Tag,
		File:      d.h.File,
		Extent:    d.h.Extent,
		Version:   d.h.Version,
		Reason:    fromFormat(d.l.Reason),
		Offloaded: d.l.Offloaded,
		Synced:    d.l.Synced,
		AtOpen:    true,
	}
}

// reconcileAckedLosses collects the events of the synced acknowledged loss
// records in header sequence order: a later record supersedes earlier ones
// over its extent for the same file and version, splitting what remains of
// them, so a settlement's corrected, split or copy report wins over an
// earlier placement record's bit whatever its dropped record.
func reconcileAckedLosses(acked []decoded) []OpenLoss {
	slices.SortStableFunc(acked, func(a, b decoded) int { return cmp.Compare(a.h.Seq, b.h.Seq) })
	type lossKey struct {
		file    core.FileID
		version core.Version
	}
	var order []lossKey
	groups := map[lossKey][]decoded{}
	for _, d := range acked {
		key := lossKey{d.h.File, d.h.Version}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], d)
	}
	var out []OpenLoss
	for _, key := range order {
		out = append(out, reconcileAckedGroup(groups[key])...)
	}
	return out
}

// reconcileAckedGroup resolves acknowledged loss records of one file and
// version latest-wins per byte, sweeping the extents' endpoints with an
// active max-index heap so the cost is O(n log n) rather than quadratic in
// the records.
func reconcileAckedGroup(recs []decoded) []OpenLoss {
	if len(recs) == 0 {
		return nil
	}
	if len(recs) == 1 {
		d := recs[0]
		return []OpenLoss{{Ev: openLossEvent(d), Dropped: d.l.Dropped}}
	}
	coords := make([]int64, 0, len(recs)*2)
	type span struct {
		idx    int
		lo, hi int64
	}
	spans := make([]span, 0, len(recs))
	var zero []OpenLoss
	for i, d := range recs {
		if d.h.Extent.Len <= 0 {
			zero = append(zero, OpenLoss{Ev: openLossEvent(d), Dropped: d.l.Dropped})
			continue
		}
		lo, hi := d.h.Extent.Off, d.h.Extent.Off+d.h.Extent.Len
		spans = append(spans, span{idx: i, lo: lo, hi: hi})
		coords = append(coords, lo, hi)
	}
	if len(spans) == 0 {
		return zero
	}
	slices.Sort(coords)
	coords = slices.Compact(coords)
	starts := make([][]int, len(coords))
	ends := make([][]int, len(coords))
	for _, sp := range spans {
		si, _ := slices.BinarySearch(coords, sp.lo)
		ei, _ := slices.BinarySearch(coords, sp.hi)
		starts[si] = append(starts[si], sp.idx)
		ends[ei] = append(ends[ei], sp.idx)
	}
	active := make([]bool, len(recs))
	var h maxIndexHeap
	var out []OpenLoss
	last := -1
	for at := 0; at+1 < len(coords); at++ {
		for _, idx := range ends[at] {
			active[idx] = false
		}
		for _, idx := range starts[at] {
			active[idx] = true
			heap.Push(&h, idx)
		}
		for h.Len() > 0 && !active[h[0]] {
			heap.Pop(&h)
		}
		if h.Len() == 0 {
			continue
		}
		idx := h[0]
		lo, hi := coords[at], coords[at+1]
		if lo >= hi {
			continue
		}
		if last == idx && len(out) > 0 &&
			out[len(out)-1].Ev.Extent.Off+out[len(out)-1].Ev.Extent.Len == lo {
			out[len(out)-1].Ev.Extent.Len += hi - lo
			continue
		}
		d := recs[idx]
		ev := openLossEvent(d)
		ev.Extent = core.Extent{Off: lo, Len: hi - lo}
		out = append(out, OpenLoss{Ev: ev, Dropped: d.l.Dropped})
		last = idx
	}
	return append(out, zero...)
}

// maxIndexHeap is a max-heap of record indexes, so the active record with
// the greatest index is the latest writer over the current byte interval.
type maxIndexHeap []int

func (h maxIndexHeap) Len() int           { return len(h) }
func (h maxIndexHeap) Less(i, j int) bool { return h[i] > h[j] }
func (h maxIndexHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxIndexHeap) Push(x any)        { *h = append(*h, x.(int)) }
func (h *maxIndexHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// decodeAsides decides the aside records the rebuild set aside against the
// kinds' own rules, over the scans the rebuild answered in. The pass reads
// nobody's bytes: the header walk read and verified each loss, hold, unhold
// and stamp body already — the catalogue's read of the same kinds is the
// same one, so a record whose body does not verify confines as a corrupt
// drop on its own scan whatever its segment's source, and never reaches
// this pass — and each aside carries the body that read decoded, which the
// pass consumes. The collected losses land in State.Kinds.Losses and go no
// further here: the open's own wiring places them into its loss ring once
// the journal serves, so an open that refuses carries them nowhere — the
// run returns no state at all — and the pieces stay unreported for the
// retry. The failed list the pass withholds by is plain data the caller
// hands over, empty for none.
//
// A loss record whose header names a zero-length extent, or one that names
// no file, refuses the open naming its segment and its offset. The one
// zero-length loss the journal writes is an unsynced one of a failed window:
// it names a truncate or a delete a read-only journal failed, whose own
// header has length 0, and drops that record whole by its sequence number. A body that
// fails its checksum never reached the pass: a lost loss record errs toward
// fetching the extent again.
func decodeAsides(rd *reader, identity core.JournalID, failed []durability.Failed, scs []segmentScan) (kindState, error) {
	ks := kindState{
		whole:          map[core.Seq]bool{},
		superseded:     map[core.Seq]supersededLoss{},
		forget:         map[core.ShareTag]core.Seq{},
		failed:         map[core.Seq]bool{},
		failedReported: map[core.Seq]bool{},
		pieces:         map[lossPiece]bool{},
		confined:       map[index.RecordAt]bool{},
		copies:         map[copyKey][]index.RecordAt{},
		kindResults:    kindResults{WithheldAt: map[index.RecordAt]bool{}},
	}
	for _, f := range failed {
		ks.failed[f.Seq] = true
		ks.failedReported[f.Seq] = f.Reported
	}

	var (
		dl []decoded // the loss records that decoded
		df []decoded // the forget records, headerborne facts alone
		dh []decoded // the hold, unhold and stamp records
		dr []decoded // the reconcile and reconciled records that decoded
	)
	for i := range scs {
		sc := &scs[i]
		for _, a := range sc.Aside {
			h := a.Header
			switch h.Kind {
			case format.KindLoss:
				// decision: the kind of the record it names is not checked: this
				// pass reads loss records before any record they name, which
				// may be gone. The checksum covers the flags read here. Check
				// it if the journal ever writes such a loss of another kind.
				if h.Extent.Len == 0 && (a.Body.Loss.Synced || a.Body.Loss.Reason != format.LossFailedSync) {
					return ks, fmt.Errorf("%w: segment %d: the loss record at %d names a zero-length extent",
						core.ErrZeroLength, h.Segment, h.Offset)
				}
				// A loss record must name the file of the record it drops.
				// The header's own field rules already refuse one naming no
				// file, so this backstop keeps the pass whole should that
				// rule ever lift.
				if h.File == (core.FileID{}) {
					return ks, fmt.Errorf("%w: segment %d: the loss record at %d names no file",
						core.ErrCorrupt, h.Segment, h.Offset)
				}
				// The body reached the scan verified: the walk confined one
				// that did not verify as a corrupt drop, so every record
				// here crosses with a whole claim of its flags.
				dl = append(dl, decoded{sc: sc, h: h, l: a.Body.Loss})
			case format.KindForget:
				df = append(df, decoded{h: h})
			case format.KindHold, format.KindUnhold, format.KindStamp:
				// The cut the record is for rides its body — the one fact
				// the mark fold reads beside the header's file, tag and
				// committed version.
				dh = append(dh, decoded{sc: sc, h: h, b: a.Body})
			case format.KindReconcile, format.KindReconciled:
				// The reconcile kinds' facts are decided by their own pass
				// over what the records carry: a reconcile record's seq
				// against the settling record that follows it, and a
				// reconciled's 16-byte body as the counted range it names.
				// All copy sites decode identically here, at every segment
				// the record sits in, for the aside kinds never feed: their
				// claims ask the records themselves.
				dr = append(dr, decoded{sc: sc, h: h, b: a.Body})
			}
		}
	}

	// The cover maps are built from every fact the pass decoded, before any
	// aside's own effect is decided, so whether an aside is covered never
	// depends on the order its segment was scanned in. Which of the decoded
	// loss and forget records hold an effect at all is decided first, by
	// effectiveAsides below, and every map the pass builds — the names the
	// feed withholds by, the forget cover both covered() and the feed read,
	// and the collected open losses and forgets — builds from the effective
	// alone: a covered record holds no effect anywhere, its withhold and its
	// cover of another aside together or neither, so a rule that withholds
	// nothing of its own covers nothing either. A record that another rule
	// drops is covered only by that record, never by its own name.
	effLoss, effForget := ks.effectiveAsides(dl, df)
	for i := range df {
		if !effForget[i] {
			continue
		}
		h := df[i].h
		ks.ForgetRecs = append(ks.ForgetRecs, reclaim.Rec{
			Kind: format.KindForget,
			Seg:  h.Segment,
			Pair: index.Numbers{Seq: h.Seq},
			Seq:  h.Seq,
			Tag:  h.Tag,
			Loc:  segment.Location{Segment: h.Segment, Off: h.Offset, Len: h.Size()},
		})
		if f, ok := ks.forget[h.Tag]; !ok || h.Seq > f {
			ks.forget[h.Tag] = h.Seq
		}
	}
	for i := range dl {
		if !effLoss[i] {
			continue
		}
		if dl[i].l.Synced && dl[i].l.Reason == format.LossSuperseded {
			sup := ks.superseded[dl[i].l.Dropped]
			sup.extents = append(sup.extents, dl[i].h.Extent)
			sup.synced = true
			ks.superseded[dl[i].l.Dropped] = sup
		} else {
			ks.whole[dl[i].l.Dropped] = true
		}
	}

	var acked []decoded
	for i := range dl {
		if !effLoss[i] {
			continue
		}
		d := dl[i]
		// One registration per attached copy, before the piece it names is
		// delivered once: a carried-forward copy's bytes keep its own segment
		// held exactly as the record the copy carries does.
		ks.LossRecs = append(ks.LossRecs, reclaim.Rec{
			Kind:  format.KindLoss,
			File:  d.h.File,
			Seg:   d.h.Segment,
			Ext:   d.h.Extent,
			Pair:  index.Numbers{Version: d.h.Version, Seq: d.h.Seq},
			Seq:   d.h.Seq,
			Named: d.l.Dropped,
			Tag:   d.h.Tag,
			// The flags that pick the loss's own drop rule.
			Synced:     d.l.Synced,
			Superseded: d.l.Reason == format.LossSuperseded,
			Loc:        segment.Location{Segment: d.h.Segment, Off: d.h.Offset, Len: d.h.Size()},
		})
		if d.l.Synced && d.l.Reason == format.LossAcknowledged {
			acked = append(acked, d)
			continue
		}
		piece := lossPiece{seq: d.l.Dropped, ext: d.h.Extent}
		if ks.pieces[piece] {
			continue // the piece is delivered: a carried-forward copy reports once
		}
		ks.pieces[piece] = true
		ks.Losses = append(ks.Losses, OpenLoss{Ev: openLossEvent(d), Dropped: d.l.Dropped})
	}
	names := map[lossPiece]OpenLoss{}
	var nameOrder []lossPiece
	for _, d := range acked {
		piece := lossPiece{seq: d.l.Dropped, ext: d.h.Extent}
		if _, ok := names[piece]; !ok {
			names[piece] = OpenLoss{Ev: openLossEvent(d), Dropped: d.l.Dropped}
			nameOrder = append(nameOrder, piece)
		}
	}
	for _, piece := range nameOrder {
		ks.LossNames = append(ks.LossNames, names[piece])
	}
	for _, lo := range reconcileAckedLosses(acked) {
		piece := lossPiece{seq: lo.Dropped, ext: lo.Ev.Extent}
		if ks.pieces[piece] {
			continue
		}
		ks.pieces[piece] = true
		ks.Losses = append(ks.Losses, lo)
	}

	// The forget map above is the tag maxima over the effective forgets
	// alone; the collected answer reads it rather than re-maxing the same
	// records a second map in, so the pass holds the forget facts once.
	for _, tag := range slices.Sorted(maps.Keys(ks.forget)) {
		ks.Forgets = append(ks.Forgets, OpenForget{Tag: tag, Seq: ks.forget[tag]})
	}

	// The reconcile kinds' own pass: the records' settling, by sequence
	// number, then the counted ranges. A reconcile record is settled by a
	// reconciled record naming no range whose sequence number is above it,
	// and is live until then; a per-range reconciled above it neither
	// settles it nor, in the one-append rule's own wording, keeps its debt:
	// an open appends no second record while an unsettled one stands "that
	// no per-range reconciled record follows, which keeps the same debt",
	// and appends one where a per-range record did follow, for the new
	// range the open counted owes a record of its own. Every copy of a
	// record decodes the same here, judged once over the seq it carries: a
	// repack copy never reads as a second debt.
	slices.SortStableFunc(dr, func(a, b decoded) int { return cmp.Compare(a.h.Seq, b.h.Seq) })
	// copies holds every reconcile record header the scans attached, one
	// entry per copy at the placement it verified at.
	var settles, perRanges []core.Seq
	var copies []format.RecordHeader
	for _, d := range dr {
		switch d.h.Kind {
		case format.KindReconcile:
			if d.h.Tag != 0 || d.h.File != (core.FileID{}) {
				return ks, fmt.Errorf("%w: segment %d: the reconcile record at %d names a share or a file",
					core.ErrCorrupt, d.h.Segment, d.h.Offset)
			}
			copies = append(copies, d.h)
			if !slices.ContainsFunc(ks.Reconciles, func(r format.RecordHeader) bool { return r.Seq == d.h.Seq }) {
				ks.Reconciles = append(ks.Reconciles, d.h)
			}
		case format.KindReconciled:
			if r := d.b.Reconciled; r.Segment != 0 || r.Start != 0 || r.End != 0 {
				kr := core.NamedRange{Segment: r.Segment, Start: int64(r.Start), End: int64(r.End)}
				if !slices.ContainsFunc(ks.Ranges, func(x core.NamedRange) bool { return x == kr }) {
					ks.Ranges = append(ks.Ranges, kr)
				}
				perRanges = append(perRanges, d.h.Seq)
			} else {
				settles = append(settles, d.h.Seq)
			}
		}
	}
	slices.Sort(settles)
	slices.Sort(perRanges)
	// The binary folds: a reconcile record is settled when any settling
	// record's seq is above its own, and followed when any per-range
	// reconciled's seq is.
	settled := func(seq core.Seq) bool {
		return slices.ContainsFunc(settles, func(s core.Seq) bool { return s > seq })
	}
	followed := func(seq core.Seq) bool {
		return slices.ContainsFunc(perRanges, func(s core.Seq) bool { return s > seq })
	}
	for _, h := range ks.Reconciles {
		if settled(h.Seq) {
			continue // a settled record holds no debt and pins no segment
		}
		ks.Owed = true
		if !followed(h.Seq) {
			ks.DebtKept = true
		}
	}
	// The liveness of an unsettled record, one registration per copy — a
	// copy carried forward keeps its sequence number, and the bytes of
	// every copy keep the segment holding them held while the debt stands,
	// so the settle's take-away must reach each.
	for _, h := range copies {
		if settled(h.Seq) {
			continue
		}
		ks.ReconcileRecs = append(ks.ReconcileRecs, reclaim.Rec{
			Kind: format.KindReconcile,
			Seg:  h.Segment,
			Pair: index.Numbers{Seq: h.Seq},
			Seq:  h.Seq,
			Loc:  segment.Location{Segment: h.Segment, Off: h.Offset, Len: h.Size()},
		})
	}
	slices.SortFunc(ks.Ranges, func(a, b core.NamedRange) int {
		if a.Segment != b.Segment {
			return cmp.Compare(a.Segment, b.Segment)
		}
		return cmp.Compare(a.Start, b.Start)
	})

	// The hold-kind fold, by sequence number over the effective records
	// alone — covered() dropped the rest, the failed list, a loss naming
	// the record and a forget of its tag above it alike, and a covered
	// play-record holds no marks: a hold record raises its file's mark
	// for the cut its body names, at the version its header says the
	// file's existence had committed up to at the cut (the hold mark's
	// own definition, RFC 1 §3.11), and an unhold record of the same cut
	// above it releases it. A stamp record moves no mark: it records the
	// cut an existence commit read, collected for the index beside the
	// marks, and the mark's version is the hold record's own word about
	// committed existence. This fold's answer is what every later rule
	// reads.
	events := make([]decoded, 0, len(dl)+len(dh))
	for i, d := range dh {
		if ks.covered(d.h.Seq, d.h.Tag) || ks.failed[d.h.Seq] {
			continue // dropped by another rule; a covered record holds no marks
		}
		switch d.h.Kind {
		case format.KindHold, format.KindUnhold:
			// The liveness of an effective hold or unhold, one registration
			// per attached copy: the record's bytes keep its own segment
			// held while the marks its fold spells ride it, for a retired
			// segment's unlink would leave a hold a later open folds as live
			// with no unhold to release it — or an unhold alone,
			// resurrecting nothing, but costing the fold its word the same
			// way. The registration carries the cut, the key both kinds'
			// drop rules read.
			ks.HoldRecs = append(ks.HoldRecs, reclaim.Rec{
				Kind: d.h.Kind,
				File: d.h.File,
				Seg:  d.h.Segment,
				Pair: index.Numbers{Version: d.h.Version, Seq: d.h.Seq},
				Seq:  d.h.Seq,
				Tag:  d.h.Tag,
				Cut:  d.b.Cut,
				Loc:  segment.Location{Segment: d.h.Segment, Off: d.h.Offset, Len: d.h.Size()},
			})
			events = append(events, dh[i])
		case format.KindStamp:
			// A stamp moves no mark; its cut is what the offer carries,
			// and its existence word is what keeps a committed version
			// past an uncommitted successor. Its record registers live
			// like a hold's, under its own rule: live while a version of
			// its file at or below its Through remains (RFC 1 §7.2), so
			// no repack or retirement loses a stamp an offer still reads.
			ks.Stamps = append(ks.Stamps, OpenStamp{File: d.h.File, Through: d.h.Version, Cut: d.b.Cut, Seq: d.h.Seq})
			ks.HoldRecs = append(ks.HoldRecs, reclaim.Rec{
				Kind: d.h.Kind,
				File: d.h.File,
				Seg:  d.h.Segment,
				Pair: index.Numbers{Version: d.h.Version, Seq: d.h.Seq},
				Seq:  d.h.Seq,
				Tag:  d.h.Tag,
				Loc:  segment.Location{Segment: d.h.Segment, Off: d.h.Offset, Len: d.h.Size()},
			})
		}
	}
	slices.SortFunc(ks.Stamps, func(a, b OpenStamp) int { return cmp.Compare(a.Seq, b.Seq) })
	slices.SortStableFunc(events, func(a, b decoded) int { return cmp.Compare(a.h.Seq, b.h.Seq) })
	for _, d := range events {
		switch d.h.Kind {
		case format.KindHold:
			// One entry per (file, tag, cut): the greatest seq's, so a
			// re-issued hold of a cut replaces the first's mark. The key a
			// hold folds by names its own file; an unhold of the cut below
			// matches it by the tag alone, which every hold of the cut
			// shares.
			at := -1
			for j, h := range ks.Holds {
				if h.File == d.h.File && h.Tag == d.h.Tag && h.Cut == d.b.Cut {
					at = j
					break
				}
			}
			if at < 0 {
				ks.Holds = append(ks.Holds, OpenHold{File: d.h.File, Tag: d.h.Tag, Cut: d.b.Cut, Version: d.h.Version, Seq: d.h.Seq})
				continue
			}
			if d.h.Seq > ks.Holds[at].Seq ||
				(d.h.Seq == ks.Holds[at].Seq && d.h.Version.Compare(ks.Holds[at].Version) > 0) {
				ks.Holds[at] = OpenHold{File: d.h.File, Tag: d.h.Tag, Cut: d.b.Cut, Version: d.h.Version, Seq: d.h.Seq}
			}
		case format.KindUnhold:
			// The cut is the share's, not one file's: every mark of the
			// cut below the unhold goes, keeping what another live cut's
			// mark still covers (RFC 1 §3.11's Unhold rule).
			kept := ks.Holds[:0]
			for _, h := range ks.Holds {
				if h.Tag == d.h.Tag && h.Cut == d.b.Cut && d.h.Seq > h.Seq {
					continue
				}
				kept = append(kept, h)
			}
			clear(ks.Holds[len(kept):])
			ks.Holds = kept
		}
	}
	slices.SortFunc(ks.Holds, func(a, b OpenHold) int {
		ab, bb := a.File.Bytes(), b.File.Bytes()
		if c := bytes.Compare(ab[:], bb[:]); c != 0 {
			return c
		}
		return cmp.Compare(a.Cut, b.Cut)
	})
	return ks, nil
}

// decoded is one aside record the scan carried: its header, the scan it
// sits on — nil for a forget, whose facts are headerborne alone — and the
// body the walk read and verified, decoded, body and header both whole.
// The loss flag word reads l for a loss record and the full body b for the
// reconcile kinds, whose counted range lives in b.Reconciled.
type decoded struct {
	sc *segmentScan
	h  format.RecordHeader
	l  format.Loss
	b  format.RecordBody
}

// effectiveAsides decides which of the decoded loss and forget records hold
// an effect at all — the ones no effective rule drops. Rule 6 is uniform: a
// covered record has no effect anywhere, its name, its cover of another
// aside and its hold on the feed together or neither, so the maps the feed
// withholds by, the forget map covered() reads and the collected open
// forgets build from the answer here, and a rule that withholds nothing of
// its own covers nothing either.
//
// Every cover runs from a higher sequence number to a lower one: a loss
// names a record the journal appended before itself, a forget covers seqs
// below its own, and the failed list names the records of a read-only
// window earlier than the open. One pass over the asides merged by seq
// descending therefore judges each record before the cover it could carry of
// others exists, against the names and the forget maxima the effective
// records of higher seq already built — so a rule another rule covers
// covers nothing: its own name is cancelled before the records it would
// name are judged, and they keep their covers. No record is ever judged
// against its own name, which enters the maps only after it. A loss naming
// a record of a higher seq is damage the journal never appends, and it
// covers nothing under this pass either; an equal seq between two asides is
// damage too — the journal issues one number once — and the pass keeps its
// own order among them, losses before forgets, so the answer stays
// deterministic whatever the damage.
func (ks *kindState) effectiveAsides(dl, df []decoded) (effLoss, effForget []bool) {
	effLoss, effForget = make([]bool, len(dl)), make([]bool, len(df))
	// named holds every seq an effective loss record names, whole or
	// superseded — covered answers by presence alone — and forgot each
	// tag's greatest effective forget seq. Both grow as the pass descends.
	named := map[core.Seq]bool{}
	forgot := map[core.ShareTag]core.Seq{}
	covered := func(seq core.Seq, tag core.ShareTag) bool {
		if ks.failed[seq] || named[seq] {
			return true
		}
		if f, ok := forgot[tag]; ok && seq < f {
			return true
		}
		return false
	}
	// order walks every aside once, highest seq first, keeping its own
	// index so the answer stays in the pass's decode order; the loss
	// records precede the forget records at an equal seq, the pass's tie.
	type asideAt struct {
		d      decoded
		forget bool
		i      int
	}
	order := make([]asideAt, 0, len(dl)+len(df))
	for i, d := range dl {
		order = append(order, asideAt{d: d, i: i})
	}
	for i, d := range df {
		order = append(order, asideAt{d: d, forget: true, i: i})
	}
	slices.SortStableFunc(order, func(a, b asideAt) int {
		return cmp.Compare(b.d.h.Seq, a.d.h.Seq)
	})
	for _, a := range order {
		if covered(a.d.h.Seq, a.d.h.Tag) {
			continue // another effective rule drops this record whole
		}
		if a.forget {
			if f, ok := forgot[a.d.h.Tag]; !ok || a.d.h.Seq > f {
				forgot[a.d.h.Tag] = a.d.h.Seq
			}
			effForget[a.i] = true
			continue
		}
		named[a.d.l.Dropped] = true
		effLoss[a.i] = true
	}
	return effLoss, effForget
}

// withheldWhole reports whether a rule drops rec whole, whatever a
// superseded loss names over an extent beside it: a seq on the failed
// list, a whole loss name, or a forget of the record's tag above its seq.
// The feed's whole-withhold and the payload fold's skip read this one
// answer, so a record one rule drops whole is never read back at open — its
// held runs confine nowhere while it withholds anyway, and a rotten record
// another rule already holds whole would otherwise confine fresh at every
// open, its corrupt drop naming a record the feed serves nothing of.
func (ks *kindState) withheldWhole(rec index.Record) bool {
	seq := rec.Numbers.Seq
	if ks.failed[seq] || ks.whole[seq] {
		return true
	}
	if f, ok := ks.forget[rec.Tag]; ok && seq < f {
		return true
	}
	return false
}

// covered reports whether another rule the pass decoded already drops the
// aside whose numbers are named: a loss record naming its seq — whole or over
// an extent, whichever rule it carries — the failed list, or a forget of its
// own tag above it. Such a record has no effect on any phase.
func (ks *kindState) covered(seq core.Seq, tag core.ShareTag) bool {
	if ks.whole[seq] || ks.failed[seq] {
		return true
	}
	if _, held := ks.superseded[seq]; held {
		return true
	}
	if f, ok := ks.forget[tag]; ok && seq < f {
		return true
	}
	return false
}

// fromFormat maps a decoded loss reason to the reason the event it names
// carries. The panics on a reason that names none are chosen over refusing
// because no decoded body can hold one — the format's decoder already
// refused it before the body reached this converter.
func fromFormat(r format.LossReason) core.LossReason {
	switch r {
	case format.LossCorrupt:
		return core.LossCorrupt
	case format.LossStale:
		return core.LossStale
	case format.LossFailedSync:
		return core.LossFailedWindow
	case format.LossSuperseded:
		return core.LossSuperseded
	case format.LossAcknowledged:
		return core.LossAcknowledged
	}
	panic(fmt.Sprintf("recovery: loss reason %d names no reason", uint8(r)))
}

// keptRuns returns the runs of e the cuts leave, in offset order: the runs of
// a record a synced superseded loss names that the loss's own cut does not
// take, its extent minus the union of every extent the loss records naming
// it cover. The record feeds whole and the cut splits it after the rebuild
// finishes; this shape is the payload fold's remainder check alone — what it
// verifies and what a rotten record's confinements name — never the feed's.
func keptRuns(e core.Extent, cuts []core.Extent) []core.Extent {
	cs := slices.Clone(cuts)
	slices.SortFunc(cs, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	end := e.Off + e.Len
	var out []core.Extent
	cursor := e.Off
	for _, c := range cs {
		// A cut that does not overlap the record clips nothing of it, its
		// clamped run empty: asking it for a run would feed a bogus piece
		// from the record's start up to the cut's own off, past the
		// record's end or before its start.
		lo, hi := max(c.Off, e.Off), min(c.Off+c.Len, end)
		if lo >= hi {
			continue
		}
		if lo > cursor {
			out = append(out, core.Extent{Off: cursor, Len: lo - cursor})
		}
		cursor = max(cursor, hi)
	}
	if cursor < end {
		out = append(out, core.Extent{Off: cursor, Len: end - cursor})
	}
	return out
}

// payloadCandidate is one write or fill record a scanned segment's open may
// hold, with the runs of its extent no higher-precedence record or synced
// loss covers. It is live while any run remains. A record a synced
// superseded loss names starts with the runs that loss leaves.
type payloadCandidate struct {
	rec            index.Record
	scan           *segmentScan
	rem            []core.Extent
	fromSuperseded bool
	synced         bool
}

// splitOverlap splits e around its overlap with cover: the parts before and
// after it, the overlapping span, and whether they overlap at all.
func splitOverlap(e, cover core.Extent) (before, over, after core.Extent, ok bool) {
	end, coverEnd := e.Off+e.Len, cover.Off+cover.Len
	lo, hi := max(e.Off, cover.Off), min(end, coverEnd)
	if lo >= hi {
		return core.Extent{}, core.Extent{}, core.Extent{}, false
	}
	if e.Off < lo {
		before = core.Extent{Off: e.Off, Len: lo - e.Off}
	}
	over = core.Extent{Off: lo, Len: hi - lo}
	if hi < end {
		after = core.Extent{Off: hi, Len: end - hi}
	}
	return before, over, after, true
}

// subtract removes cover from the candidate's remaining runs.
func (c *payloadCandidate) subtract(cover core.Extent) {
	if len(c.rem) == 0 {
		return
	}
	out := make([]core.Extent, 0, len(c.rem)+1)
	for _, r := range c.rem {
		before, _, after, ok := splitOverlap(r, cover)
		if !ok {
			out = append(out, r)
			continue
		}
		if before.Len > 0 {
			out = append(out, before)
		}
		if after.Len > 0 {
			out = append(out, after)
		}
	}
	c.rem = out
}

// payloadCover holds one file's byte spans already covered for the
// candidates still to be judged, over the compressed endpoints of every
// extent the file's pass touches. Covers only accumulate: a covered range is
// set once, a fully covered extent answers no runs without descending, and a
// candidate gets back only its uncovered runs.
type payloadCover struct {
	coords []int64
	full   []bool
}

func newPayloadCover(edges []int64) *payloadCover {
	slices.Sort(edges)
	edges = slices.Compact(edges)
	c := &payloadCover{coords: edges}
	if len(edges) > 1 {
		// Four slots per leaf is the usual bound for a recursive segment
		// tree indexed from one.
		const slotsPerLeaf = 4
		c.full = make([]bool, slotsPerLeaf*(len(edges)-1))
	}
	return c
}

func (c *payloadCover) add(e core.Extent) {
	if e.Len <= 0 || len(c.coords) < 2 {
		return
	}
	lo := sort.Search(len(c.coords), func(i int) bool { return c.coords[i] >= e.Off })
	hi := sort.Search(len(c.coords), func(i int) bool { return c.coords[i] >= e.Off+e.Len })
	if lo >= hi {
		return
	}
	c.cover(1, 0, len(c.coords)-1, lo, hi)
}

func (c *payloadCover) cover(node, l, r, ql, qr int) {
	if c.full[node] || qr <= l || r <= ql {
		return
	}
	if ql <= l && r <= qr {
		c.full[node] = true
		return
	}
	mid := (l + r) / 2
	c.cover(node*2, l, mid, ql, qr)
	c.cover(node*2+1, mid, r, ql, qr)
	if c.full[node*2] && c.full[node*2+1] {
		c.full[node] = true
	}
}

// remaining answers the runs of runs that no covered span overlaps,
// ascending.
func (c *payloadCover) remaining(runs []core.Extent) []core.Extent {
	if len(c.coords) < 2 {
		return runs
	}
	var out []core.Extent
	for _, e := range runs {
		if e.Len <= 0 {
			continue
		}
		lo := sort.Search(len(c.coords), func(i int) bool { return c.coords[i] >= e.Off })
		hi := sort.Search(len(c.coords), func(i int) bool { return c.coords[i] >= e.Off+e.Len })
		if lo < hi {
			c.collect(1, 0, len(c.coords)-1, lo, hi, &out)
		}
	}
	return out
}

func (c *payloadCover) collect(node, l, r, ql, qr int, out *[]core.Extent) {
	if c.full[node] || qr <= l || r <= ql {
		return
	}
	if r-l == 1 {
		e := core.Extent{Off: c.coords[l], Len: c.coords[r] - c.coords[l]}
		if n := len(*out); n > 0 && (*out)[n-1].Off+(*out)[n-1].Len == e.Off {
			(*out)[n-1].Len += e.Len
			return
		}
		*out = append(*out, e)
		return
	}
	mid := (l + r) / 2
	c.collect(node*2, l, mid, ql, qr, out)
	c.collect(node*2+1, mid, r, ql, qr, out)
}

// payloadMark is one record that sets or clears a content piece's offloaded
// bit: an offloaded record, an unmark, or a fill's own mark.
type payloadMark struct {
	kind    index.RecordKind
	numbers index.Numbers
	extent  core.Extent
	segment core.SegmentID
	at      uint32
}

func comparePayloadMarks(a, b payloadMark) int {
	return cmp.Or(cmp.Compare(a.numbers.Seq, b.numbers.Seq),
		cmp.Compare(a.segment, b.segment), cmp.Compare(a.at, b.at))
}

func sortPayloadMarks(marks []payloadMark) {
	slices.SortStableFunc(marks, comparePayloadMarks)
}

// offloadedRun is a span of a record's extent with one offloaded bit.
type offloadedRun struct {
	extent    core.Extent
	offloaded bool
}

// setOffloaded sets runs' bit over cover.
func setOffloaded(runs []offloadedRun, cover core.Extent, offloaded bool) []offloadedRun {
	out := make([]offloadedRun, 0, len(runs)+2)
	for _, r := range runs {
		before, over, after, ok := splitOverlap(r.extent, cover)
		if !ok {
			out = append(out, r)
			continue
		}
		if before.Len > 0 {
			out = append(out, offloadedRun{extent: before, offloaded: r.offloaded})
		}
		out = append(out, offloadedRun{extent: over, offloaded: offloaded})
		if after.Len > 0 {
			out = append(out, offloadedRun{extent: after, offloaded: r.offloaded})
		}
	}
	return out
}

// recordOffloaded answers whether every byte of extent at version is
// offloaded after its file's marks: marks whose version is at or above
// version apply in sequence order, and lower-version marks are skipped.
func recordOffloaded(extent core.Extent, version core.Version, marks []payloadMark) bool {
	runs := []offloadedRun{{extent: extent}}
	for _, m := range marks {
		if m.numbers.Version.Compare(version) < 0 {
			continue
		}
		runs = setOffloaded(runs, m.extent, m.kind != index.RecUnmark)
	}
	for _, r := range runs {
		if !r.offloaded {
			return false
		}
	}
	return true
}

// collectOffloadedMarks records every effective offloaded, unmark and fill
// mark of the scans in sequence order, per file, before the feed drops the
// content records.
func (ks *kindState) collectOffloadedMarks(scans []segmentScan) {
	marks := map[core.FileID][]payloadMark{}
	for i := range scans {
		if scans[i].Gone {
			continue
		}
		for _, rec := range scans[i].Records {
			switch rec.Kind {
			case index.RecOffloaded, index.RecUnmark, index.RecFill:
			default:
				continue
			}
			at := index.RecordAt{Segment: rec.Segment, Offset: rec.At}
			if ks.withheldWhole(rec) || ks.confined[at] {
				continue
			}
			marks[rec.File] = append(marks[rec.File], payloadMark{
				kind: rec.Kind, numbers: rec.Numbers, extent: rec.Reach(),
				segment: rec.Segment, at: rec.At,
			})
		}
	}
	for _, ms := range marks {
		sortPayloadMarks(ms)
	}
	ks.offloadedMarks = marks
}

// ponytail: dropOffloaded clones and re-sorts the file's whole mark list for
// each fill drop and recordOffloaded folds every mark for each drop; upgrade
// to a per-file mark structure when a damage-heavy open shows it.
//
// dropOffloaded computes the offloaded bit of a corrupt write or fill drop
// from the file's effective marks in sequence order: an unmark clears what an
// offloaded record or a fill's own mark set. A fill drop's own mark is added
// because the confined or dropped fill was filtered out of the collected
// marks.
func dropOffloaded(h format.RecordHeader, segment core.SegmentID, at int64, marks map[core.FileID][]payloadMark) bool {
	fileMarks := marks[h.File]
	if h.Kind == format.KindFill {
		fileMarks = slices.Clone(fileMarks)
		fileMarks = append(fileMarks, payloadMark{
			kind:    index.RecFill,
			numbers: index.Numbers{Version: h.Version, Seq: h.Seq},
			extent:  h.Extent, segment: segment, at: uint32(at),
		})
		sortPayloadMarks(fileMarks)
	}
	return recordOffloaded(h.Extent, h.Version, fileMarks)
}

// markCorruptOffloaded fills the offloaded bit of every corrupt write or fill
// drop once the tail proof has collected all of them.
func markCorruptOffloaded(tl *tails, marks map[core.FileID][]payloadMark) {
	for i := range tl.Corrupt {
		c := &tl.Corrupt[i]
		h := c.header()
		if !knownLoss(h) {
			continue
		}
		c.Drop.Offloaded = dropOffloaded(h, c.Segment, h.Offset, marks)
	}
}

// coversKind reports whether a record of format kind k can cover, cut or
// remove content.
func coversKind(k format.Kind) bool {
	switch k {
	case format.KindWrite, format.KindFill, format.KindRelease, format.KindTruncate,
		format.KindDeallocate, format.KindDelete, format.KindCloneTarget:
		return true
	}
	return false
}

// coversContent reports whether a fed record of kind k can cover, cut or
// remove content.
func coversContent(k index.RecordKind) bool {
	if k < index.RecWrite || k > index.RecUnmark {
		return false
	}
	return coversKind(fedFormatKind(k))
}

// outranksRecord reports whether rec hides other's bytes in the rebuilt
// index: a write, fill or release outranks by its full numbers pair, while a
// removal or clone target masks content strictly below its version.
func outranksRecord(rec, other index.Record) bool {
	switch rec.Kind {
	case index.RecWrite, index.RecFill, index.RecRelease:
		return rec.Numbers.Compare(other.Numbers) > 0
	default:
		return rec.Numbers.Version.Compare(other.Numbers.Version) > 0
	}
}

// syncedAtOpen reports whether the segment proves an ordinary write or fill
// synced: a named or sealed scanned segment proves all its records, while the
// newest unsealed segment proves only the records its synced-through reaches.
func syncedAtOpen(sc *segmentScan, rec index.Record) bool {
	if !sc.Newest || sc.Sealed {
		return true
	}
	end := int64(rec.At) + format.RecordSizeForLayout(rec.Layout, fedFormatKind(rec.Kind), rec.Len)
	return end <= sc.SyncedThrough
}

// filePayloads holds one file's records for the payload pass: its write and
// fill candidates, the records that stand as covers without a payload check,
// and the synced losses naming pieces of the file.
type filePayloads struct {
	cands    []*payloadCandidate
	standing []index.Record
	losses   []OpenLoss
}

// verifyPayloads is the open's content-payload check over the segments it
// scans (never a catalogued segment's ordinary content, whose payloads stay
// for the serving read; a superseded loss's kept remainder is still checked
// wherever it sits). It reads every live write and fill at open: a record a
// synced superseded loss names starts with the runs that loss leaves, and
// every other record starts with its whole extent wherever the segment
// proves it synced. A record wholly covered by a higher-precedence write,
// fill, release, removal or synced loss is not held and is neither read nor
// reported. Records are judged highest precedence first, so a record that
// fails confines only the runs still held; its synced loss cuts those runs
// from records of strictly lower version.
//
// A record whose payload fails its checksum confines its held runs as
// corrupt drops on its own scan — one per run, each carrying the run's
// extent over the record's own header, with the synced bit the proof carried
// — so the tail's classing judges them like any other dropped record and
// the filter withholds that exact copy by location, never the seq it shares
// with a healthy twin elsewhere. A read no bounded attempt cleared refuses
// the open on the ranges the reader collected, never as a corrupt verdict.
//
// decision: a partly-superseded record's kept run still verifies the
// record's whole payload, even under format 3's piece checksums, because
// recovery verifies whole records; a serving read is the path that verifies
// only the pieces it serves. A record its loss extents cover whole, one
// another rule withholds whole, or one a removal, release or mark names is
// verified not at all.
//
// ponytail: each file's records sort once and meet a segmented cover set
// whose spans only grow, so a live candidate costs one O(log n) query plus
// the covered gaps it returns and the reads verify each live candidate's
// whole body. Corrupt records add their held runs as a cut for lower
// versions only, so a pile of corrupt same-version records over one extent
// can still re-query its shared uncovered runs per record, and N corrupt
// records of one version over N uncovered gaps can emit O(n²) runs and
// drops. The body I/O is bounded by the segments the open scans, never by
// the catalogued history. The upgrade verifies each record lazily on its
// first read past the open when a profile shows the open's body pass in
// one.
func (ks *kindState) verifyPayloads(rd *reader, identity core.JournalID, scans []segmentScan, known map[index.RecordAt]bool) error {
	files := map[core.FileID]*filePayloads{}
	getFile := func(id core.FileID) *filePayloads {
		f := files[id]
		if f == nil {
			f = &filePayloads{}
			files[id] = f
		}
		return f
	}
	candidateAt := map[index.RecordAt]bool{}
	total := 0
	for i := range scans {
		sc := &scans[i]
		if sc.Gone {
			continue
		}
		for _, rec := range sc.Records {
			if rec.Kind != index.RecWrite && rec.Kind != index.RecFill {
				continue
			}
			if rec.Len <= 0 {
				continue
			}
			if ks.withheldWhole(rec) {
				continue
			}
			at := index.RecordAt{Segment: rec.Segment, Offset: rec.At}
			if ks.confined[at] {
				continue
			}
			c := &payloadCandidate{rec: rec, scan: sc, synced: true}
			base := core.Extent{Off: rec.Off, Len: rec.Len}
			sup, named := ks.superseded[rec.Numbers.Seq]
			if sc.SealedByCatalog && !named {
				continue
			}
			if named {
				c.rem = keptRuns(base, sup.extents)
				c.fromSuperseded, c.synced = true, sup.synced
				if len(c.rem) == 0 {
					continue
				}
			} else {
				if !syncedAtOpen(sc, rec) {
					continue
				}
				c.rem = []core.Extent{base}
			}
			f := getFile(rec.File)
			f.cands = append(f.cands, c)
			candidateAt[at] = true
			total++
		}
	}
	if total == 0 {
		return nil
	}

	// Records that are not candidates still change what the index holds:
	// releases and removals cut lower content, and write/fill copies the
	// open leaves unverified (catalogued segments, unproven tails, records
	// their own loss cut away whole) stand as the index they feed.
	for i := range scans {
		sc := &scans[i]
		if sc.Gone {
			continue
		}
		for _, rec := range sc.Records {
			if !coversContent(rec.Kind) || rec.Reach().Len <= 0 {
				continue
			}
			if ks.withheldWhole(rec) {
				continue
			}
			at := index.RecordAt{Segment: rec.Segment, Offset: rec.At}
			if ks.confined[at] || candidateAt[at] {
				continue
			}
			if f := files[rec.File]; f != nil {
				f.standing = append(f.standing, rec)
			}
		}
	}
	for _, lo := range ks.Losses {
		if !lo.Ev.Synced || lo.Ev.Extent.Len <= 0 {
			continue
		}
		if f := files[lo.Ev.File]; f != nil {
			f.losses = append(f.losses, lo)
		}
	}

	ids := slices.Collect(maps.Keys(files))
	slices.SortFunc(ids, func(a, b core.FileID) int {
		ab, bb := a.Bytes(), b.Bytes()
		return bytes.Compare(ab[:], bb[:])
	})
	for _, id := range ids {
		if err := ks.verifyFilePayloads(rd, identity, files[id], known); err != nil {
			return err
		}
	}
	return nil
}

// payloadEvent is one write, fill or release of a file's payload pass: a
// candidate to judge, or a standing copy that covers lower numbers.
type payloadEvent struct {
	version core.Version
	seq     core.Seq
	cand    *payloadCandidate
	cover   *index.Record
}

// payloadCut is a span that covers candidates of a strictly lower version
// only, flushed once the version's candidates have all been judged.
type payloadCut struct {
	version core.Version
	extent  core.Extent
}

// verifyFilePayloads runs the payload pass for one file's records, in
// precedence order: a record's cover applies to every record of strictly
// lower numbers, while a removal, synced loss or corrupt record's runs cut
// only records of strictly lower version.
func (ks *kindState) verifyFilePayloads(rd *reader, identity core.JournalID, f *filePayloads, known map[index.RecordAt]bool) error {
	events := make([]payloadEvent, 0, len(f.cands)+len(f.standing))
	for _, c := range f.cands {
		events = append(events, payloadEvent{version: c.rec.Numbers.Version, seq: c.rec.Numbers.Seq, cand: c})
	}
	var cuts []payloadCut
	for i := range f.standing {
		rec := f.standing[i]
		switch rec.Kind {
		case index.RecWrite, index.RecFill, index.RecRelease:
			events = append(events, payloadEvent{version: rec.Numbers.Version, seq: rec.Numbers.Seq, cover: &rec})
		default:
			cuts = append(cuts, payloadCut{version: rec.Numbers.Version, extent: rec.Reach()})
		}
	}
	for _, lo := range f.losses {
		cuts = append(cuts, payloadCut{version: lo.Ev.Version, extent: lo.Ev.Extent})
	}
	slices.SortStableFunc(events, func(a, b payloadEvent) int {
		if c := b.version.Compare(a.version); c != 0 {
			return c
		}
		if c := cmp.Compare(b.seq, a.seq); c != 0 {
			return c
		}
		if (a.cand == nil) != (b.cand == nil) {
			if a.cand != nil {
				return -1
			}
			return 1
		}
		if a.cand == nil {
			return 0
		}
		return cmp.Or(
			cmp.Compare(b.cand.rec.Segment, a.cand.rec.Segment),
			cmp.Compare(b.cand.rec.At, a.cand.rec.At),
		)
	})
	slices.SortStableFunc(cuts, func(a, b payloadCut) int {
		return b.version.Compare(a.version)
	})

	var edges []int64
	addEdges := func(e core.Extent) {
		if e.Len > 0 {
			edges = append(edges, e.Off, e.Off+e.Len)
		}
	}
	for _, c := range f.cands {
		addEdges(core.Extent{Off: c.rec.Off, Len: c.rec.Len})
		for _, r := range c.rem {
			addEdges(r)
		}
	}
	for i := range f.standing {
		addEdges(f.standing[i].Reach())
	}
	for _, lo := range f.losses {
		addEdges(lo.Ev.Extent)
	}
	cover := newPayloadCover(edges)

	ci := 0
	flushAbove := func(v core.Version) {
		for ci < len(cuts) && cuts[ci].version.Compare(v) > 0 {
			cover.add(cuts[ci].extent)
			ci++
		}
	}
	flushAt := func(v core.Version, pending []core.Extent) {
		for _, e := range pending {
			cover.add(e)
		}
		for ci < len(cuts) && cuts[ci].version.Compare(v) == 0 {
			cover.add(cuts[ci].extent)
			ci++
		}
	}
	for start := 0; start < len(events); {
		v := events[start].version
		end := start
		for end < len(events) && events[end].version.Compare(v) == 0 {
			end++
		}
		flushAbove(v)
		var pending []core.Extent
		for g := start; g < end; {
			seq := events[g].seq
			ge := g
			for ge < end && events[ge].seq == seq {
				ge++
			}
			// Equal numbers do not cover each other, so every candidate in
			// the group queries the covers of strictly higher numbers first.
			for k := g; k < ge; k++ {
				if c := events[k].cand; c != nil {
					c.rem = cover.remaining(c.rem)
				}
			}
			var full []index.Record
			for k := g; k < ge; k++ {
				c := events[k].cand
				if c == nil {
					full = append(full, *events[k].cover)
					continue
				}
				if len(c.rem) == 0 {
					// The record is not held, so it is not read; it still
					// feeds and masks lower content over its reach where its
					// own loss cut leaves no piece for the coverage above to
					// record.
					full = append(full, c.rec)
					continue
				}
				rec := c.rec
				at := index.RecordAt{Segment: rec.Segment, Offset: rec.At}
				verified, ok := known[at]
				if !ok {
					var err error
					verified, err = verifyContentBody(rd, identity, rec)
					if err != nil {
						return err
					}
				}
				if ks.payloadKnown == nil {
					ks.payloadKnown = map[index.RecordAt]bool{}
				}
				ks.payloadKnown[at] = verified
				if verified {
					full = append(full, rec)
					continue
				}
				kind := fedFormatKind(rec.Kind)
				ks.confined[at] = true
				msg := fmt.Errorf("%w: segment %d: the %s at %d fails its payload checksum at open",
					core.ErrCorrupt, rec.Segment, kind, rec.At)
				if c.fromSuperseded {
					msg = fmt.Errorf("%w: segment %d: the %s at %d fails its own verification over the run its loss did not supersede",
						core.ErrCorrupt, rec.Segment, kind, rec.At)
				}
				for _, run := range c.rem {
					if run.Len <= 0 {
						continue
					}
					c.scan.Dropped = append(c.scan.Dropped, droppedRecord{
						Header: format.RecordHeader{
							Kind: kind, Segment: rec.Segment, File: rec.File, Extent: run,
							Seq: rec.Numbers.Seq, Version: rec.Numbers.Version, Tag: rec.Tag,
							Offset: int64(rec.At), Layout: rec.Layout,
						},
						Synced:    c.synced,
						Err:       msg,
						fromKinds: true,
						recordLen: rec.Len,
					})
					pending = append(pending, run)
				}
			}
			for _, rec := range full {
				cover.add(rec.Reach())
			}
			g = ge
		}
		flushAt(v, pending)
		start = end
	}
	return nil
}

// applyCuts is each synced loss record's release into the index the rebuild
// finished: the losses' whole pass over every file, where each cut lands
// over the index Finish built. The extent and the version come from the
// loss record's own header — the version of the record the journal dropped
// — and a superseded one cuts with no marker, as its own rule decides,
// while every other reason leaves one, unsettled until the caller settles
// at or above its version. The cuts apply in the decode's read order, and
// markers insert by version, so the order the cuts apply in decides
// nothing the rebuilt state shows.
//
// decision: an unsynced loss record applies no cut — the record it names was
// never proven whole, and a cut would drop, as lost, content the journal
// that crashed before the sync may still write again over the same extent.
// Overturned by a rule that makes the sync's proof depend on nothing later.
func (ks *kindState) applyCuts(ix *index.Index) error {
	for _, lo := range ks.Losses {
		if !lo.Ev.Synced {
			continue
		}
		if cut, ok := ks.forget[lo.Ev.Share]; ok && lo.Dropped != 0 && lo.Dropped < cut {
			continue
		}
		// The segments the cuts lower are discarded: the open has no
		// worker that retires a segment over them, so the ids would name
		// work nothing does.
		var err error
		if lo.Ev.Reason == core.LossSuperseded {
			_, _, err = ix.LoseSuperseded(lo.Ev.File, lo.Ev.Extent, lo.Ev.Version, lo.Dropped)
		} else {
			_, _, err = ix.Lose(lo.Ev.File, lo.Ev.Extent, lo.Ev.Version)
			if err == nil {
				ix.ClaimTag(lo.Ev.Share, lo.Ev.File)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// keptHome is the open's home policy as one predicate: whether the record
// at off in segment id survives the open — any segment in a fate the
// classing names except an ending; a segment no fate names keeps, for only
// the classing names an ending and nothing else ends one; an ended segment
// keeps none of its records; and a torn tail takes only the records at or
// above its cut, the ones below surviving with the segment it seals. The
// subtraction over the corrupt drops and the repoint over the fed copies
// both judge a home by this, so the policy is written once.
func keptHome(tl tails) func(core.SegmentID, int64) bool {
	fates := make(map[core.SegmentID]segmentFate, len(tl.Fates))
	for _, f := range tl.Fates {
		fates[f.ID] = f
	}
	return func(id core.SegmentID, off int64) bool {
		f, judged := fates[id]
		if !judged {
			return true
		}
		switch f.Kind {
		case fateEnded:
			// decision: every record of an ended segment is a bad home
			// whatever its place, for the phase that ends it truncates it
			// and then empties it — a fate with no cut still ends the
			// whole segment. Overturned by an ended fate that leaves any
			// record behind.
			return false
		case fateTornTail, fateZeroTail:
			// decision: only the records at or above a torn or zero tail's
			// cut go with it — the tail truncates the segment at the cut and
			// then seals it, so a record whose slot starts below the cut
			// survives with the segment the open keeps. Overturned by a
			// torn-tail fate that drops a record below its cut.
			return off < f.Offset
		default:
			return true
		}
	}
}

// dropIdentity names one corrupt drop by the record it reports and the extent
// it drops, so a second pass can tell a fresh kinds drop from a drop another
// phase already added for the same record.
type dropIdentity struct {
	segment core.SegmentID
	at      int64
	kind    format.Kind
	file    core.FileID
	extent  core.Extent
	seq     core.Seq
	version core.Version
	tag     core.ShareTag
}

func dropIdentityOf(c corruptRecord) dropIdentity {
	h := c.header()
	return dropIdentity{
		segment: c.Segment, at: h.Offset, kind: h.Kind, file: h.File, extent: h.Extent,
		seq: h.Seq, version: h.Version, tag: h.Tag,
	}
}

// mergeKindsDrops folds a second rebuild pass's corrupt drops into the
// settled tails. Kept drops the marks phase added stay; the first pass's
// kinds drops are replaced by the fresh ones; classing drops the first pass's
// copy subtraction removed are restored for the fresh copy subtraction; and
// mark-proven proof drops are re-judged by that subtraction too, so a drop
// whose justifying twin is excluded comes back while Covered is rebuilt from
// the surviving verdicts. A drop another phase already reported is not added
// twice, and each added drop's segment joins the damaged set.
func mergeKindsDrops(settled tails, scans []segmentScan, ks *kindState) tails {
	out := make([]corruptRecord, 0, len(settled.Corrupt))
	seen := map[dropIdentity]bool{}
	markDamaged := func(id core.SegmentID) {
		if !slices.Contains(settled.Damaged, id) {
			settled.Damaged = append(settled.Damaged, id)
			slices.Sort(settled.Damaged)
		}
	}
	var evaluate []corruptRecord
	for _, c := range settled.Corrupt {
		if c.Drop.fromKinds {
			continue
		}
		k := dropIdentityOf(c)
		if c.Drop.markProven || c.Drop.fromMarks {
			if seen[k] {
				continue
			}
			seen[k] = true
			evaluate = append(evaluate, c)
			markDamaged(c.Segment)
			continue
		}
		out = append(out, c)
		seen[k] = true
	}
	for _, c := range settled.removed {
		if c.Drop.fromKinds {
			continue
		}
		k := dropIdentityOf(c)
		if seen[k] {
			continue
		}
		seen[k] = true
		evaluate = append(evaluate, c)
		markDamaged(c.Segment)
	}
	for i := range scans {
		if scans[i].Gone {
			continue
		}
		for _, d := range scans[i].Dropped {
			if !d.fromKinds {
				continue
			}
			c := corruptRecord{Segment: scans[i].ID, Drop: d}
			k := dropIdentityOf(c)
			if seen[k] {
				continue
			}
			seen[k] = true
			evaluate = append(evaluate, c)
			markDamaged(scans[i].ID)
		}
	}
	if len(evaluate) > 0 {
		evaluate, _ = ks.removeDeadContentDrops(scans, evaluate)
		evaluate = ks.subtractCopies(scans, tails{Fates: settled.Fates, Corrupt: evaluate})
	}
	settled.Corrupt = append(out, evaluate...)
	settled.Covered = ks.subtracted
	settled.removed = nil
	return settled
}

// removeDeadContentDrops takes out every non-mark-proven write or fill
// corrupt drop whose record a higher-precedence record, removal or synced
// loss wholly covers in the scans, one an effective whole loss names whose
// append did not fail, or one a later forget covers; a removed drop's slot
// joins the covered spans so its range still tiles, and it returns the kept
// and dead drops so the second rebuild pass can reconsider the dead under
// the fresh scans.
// ponytail: each non-kinds drop walks every scan's records of its file and
// each fill drop folds the file's whole mark list, so a damage-heavy open
// pays drops × records or marks; upgrade to a per-file offset index and a
// per-file mark sweep when a profile shows it.
func (ks *kindState) removeDeadContentDrops(scans []segmentScan, drops []corruptRecord) (kept, dead []corruptRecord) {
	markCovered := func(c corruptRecord) {
		start, end := c.span()
		if ks.subtracted == nil {
			ks.subtracted = map[core.SegmentID][][2]int64{}
		}
		ks.subtracted[c.Segment] = append(ks.subtracted[c.Segment], [2]int64{start, end})
	}
	for _, c := range drops {
		h := c.header()
		if c.Drop.fromKinds || c.Drop.markProven || !knownLoss(h) || h.Extent.Len <= 0 {
			kept = append(kept, c)
			continue
		}
		if f, ok := ks.forget[h.Tag]; ok && h.Seq < f {
			dead = append(dead, c)
			markCovered(c)
			continue
		}
		if ks.whole[h.Seq] && !ks.failed[h.Seq] {
			dead = append(dead, c)
			markCovered(c)
			continue
		}
		cand := payloadCandidate{rem: []core.Extent{{Off: h.Extent.Off, Len: h.Extent.Len}}}
		for _, lo := range ks.Losses {
			if !lo.Ev.Synced || lo.Ev.File != h.File {
				continue
			}
			if (lo.Ev.Reason == core.LossSuperseded && lo.Dropped == h.Seq) ||
				h.Version.Compare(lo.Ev.Version) < 0 {
				cand.subtract(lo.Ev.Extent)
			}
			if len(cand.rem) == 0 {
				break
			}
		}
		target := index.Record{File: h.File, Numbers: index.Numbers{Version: h.Version, Seq: h.Seq}}
		for i := range scans {
			if scans[i].Gone || len(cand.rem) == 0 {
				continue
			}
			for _, rec := range scans[i].Records {
				if len(cand.rem) == 0 {
					break
				}
				if !coversContent(rec.Kind) || rec.File != h.File {
					continue
				}
				if ks.withheldWhole(rec) || ks.confined[index.RecordAt{Segment: rec.Segment, Offset: rec.At}] {
					continue
				}
				if !outranksRecord(rec, target) {
					continue
				}
				if reach := rec.Reach(); reach.Len > 0 {
					cand.subtract(reach)
				}
			}
		}
		if len(cand.rem) == 0 {
			dead = append(dead, c)
			markCovered(c)
			continue
		}
		kept = append(kept, c)
	}
	return kept, dead
}

// subtractCopies is the bad-copy half of the copies rule, run once the tail's
// classing has judged every drop: a corrupt drop an equal-sequence record
// another scan holds in a home the open keeps — keptHome's one policy, which
// keeps a record below a torn tail's cut like any intact segment's — or in a
// home the open ends, whose every fed record the emptying copies out whole
// to a home it keeps, is removed from Corrupt, for the live or carried copy
// serves what the drop guarded and the loss record a later open would append
// for it would drop a record a twin contradicts. Damaged is not touched: the
// classing's verdict on the segment stands whatever serves in its place, and
// the tail phases cut and report by it.
func (ks *kindState) subtractCopies(scans []segmentScan, tl tails) []corruptRecord {
	kept := keptHome(tl)
	// lives is every segment the open empties whole: each record of it
	// that feeds is carried to the copy the emptying writes, whatever its
	// home's own fate.
	lives := map[core.SegmentID]bool{}
	for _, f := range tl.Fates {
		if f.Kind == fateEnded {
			lives[f.ID] = true
		}
	}
	// live is every seq a surviving home holds a FED record of, in
	// whichever segment: the one membership test below, not one per drop.
	// A location the payload fold confined never joins, for the open
	// itself found that copy rotten: two rotten twins would each count the
	// other live, both would subtract and neither drop would ever reach the
	// loss record a later open appends for it — the very copy the open
	// found dead counts only against itself. A record a loss, the failed
	// list or a forget withholds whole never joins either, for the feed
	// serves nothing of it: a withheld twin is no live copy, and counting
	// it would subtract a corrupt drop whose effect nothing else carries.
	var live map[core.Seq][]core.SegmentID
	for i := range scans {
		for _, rec := range scans[i].Records {
			if !kept(rec.Segment, int64(rec.At)) && !lives[rec.Segment] {
				continue // the open keeps neither this record's home nor a carry of it
			}
			if ks.confined[index.RecordAt{Segment: rec.Segment, Offset: rec.At}] {
				continue // the open confined this copy: it fed nothing
			}
			if ks.withheldWhole(rec) {
				continue // a loss, the failed list or a forget withholds this copy whole: it feeds nothing
			}
			if live == nil {
				live = map[core.Seq][]core.SegmentID{}
			}
			live[rec.Numbers.Seq] = append(live[rec.Numbers.Seq], rec.Segment)
		}
		for _, a := range scans[i].Aside {
			if !kept(a.Header.Segment, a.Header.Offset) && !lives[a.Header.Segment] {
				continue // the open keeps neither this record's home nor a carry of it
			}
			if ks.covered(a.Header.Seq, a.Header.Tag) {
				continue // a loss, the failed list or a forget already drops this copy's effect
			}
			if live == nil {
				live = map[core.Seq][]core.SegmentID{}
			}
			live[a.Header.Seq] = append(live[a.Header.Seq], a.Header.Segment)
		}
	}
	if live == nil {
		return tl.Corrupt
	}
	out := tl.Corrupt[:0]
	for _, c := range tl.Corrupt {
		h := c.header()
		for _, s := range live[h.Seq] {
			if s != c.Segment {
				// A bad copy does not mask the good one that replaced it.
				start, end := c.span()
				if ks.subtracted == nil {
					ks.subtracted = map[core.SegmentID][][2]int64{}
				}
				ks.subtracted[c.Segment] = append(ks.subtracted[c.Segment], [2]int64{start, end})
				ks.removedCorrupt = append(ks.removedCorrupt, c)
				goto subtract
			}
		}
		out = append(out, c)
	subtract:
	}
	return out
}

// repointCopies is the copy preference the deliverable spells out, run after
// the cuts over the finished index: for every sequence number fed with two or
// more copies, the rebuild's collapse keeps the one at the greatest
// (segment, offset); where that keeps a copy in a home the open ends — an
// ended segment, or a record at or above a torn tail's cut — while another
// fed copy sits in a surviving home, the piece moves to the greatest
// surviving copy — a read then names a home the open keeps. Copies the
// repoint leaves note like today: the collapse's word stands.
func (ks *kindState) repointCopies(ix *index.Index, tl tails) {
	if len(ks.copies) == 0 {
		return
	}
	kept := keptHome(tl)
	greatest := func(cps []index.RecordAt) int {
		best := 0
		for i := 1; i < len(cps); i++ {
			if cps[i].Segment > cps[best].Segment ||
				(cps[i].Segment == cps[best].Segment && cps[i].Offset > cps[best].Offset) {
				best = i
			}
		}
		return best
	}
	for _, k := range sortedCopyKeys(ks.copies) {
		cps := ks.copies[k]
		if len(cps) < 2 {
			continue
		}
		keep := greatest(cps)
		if kept(cps[keep].Segment, int64(cps[keep].Offset)) {
			continue // the collapse's word stands: the kept copy survives the open
		}
		// The greatest copy among the surviving homes' own.
		best := -1
		for i, at := range cps {
			if !kept(at.Segment, int64(at.Offset)) {
				continue
			}
			if best < 0 || at.Segment > cps[best].Segment ||
				(at.Segment == cps[best].Segment && at.Offset > cps[best].Offset) {
				best = i
			}
		}
		if best < 0 {
			continue
		}
		// decision: a repoint that fails is dropped, not surfaced: the
		// piece still serves from the end the collapse kept until the tail's
		// cut empties it, so a failure here loses a preference, not the
		// read, and refusing the open would drop a journal that serves.
		// Overturned by a failure that leaves the piece unreachable instead.
		_, _, _ = ix.RepointRecord(k.file, cps[keep], cps[best])
	}
}

// keepDuplicates hands the records fed in two or more copies to the results,
// each one's placements ascending, so the emptying reads a record's other
// copies without a second walk; the rest of the copies map goes with the
// kinds state.
func (ks *kindState) keepDuplicates() {
	for k, cps := range ks.copies {
		if len(cps) < 2 {
			continue
		}
		if ks.Duplicates == nil {
			ks.Duplicates = map[copyKey][]index.RecordAt{}
		}
		cps = slices.Clone(cps)
		slices.SortFunc(cps, func(a, b index.RecordAt) int {
			return cmp.Or(cmp.Compare(a.Segment, b.Segment), cmp.Compare(a.Offset, b.Offset))
		})
		ks.Duplicates[k] = cps
	}
}

// sortedCopyKeys orders the fed-copy keys, by seq then file, so the repoint
// pass runs one deterministic order over the copies on disk.
func sortedCopyKeys(m map[copyKey][]index.RecordAt) []copyKey {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b copyKey) int {
		x, y := a.file.Bytes(), b.file.Bytes()
		return cmp.Or(cmp.Compare(a.seq, b.seq), bytes.Compare(x[:], y[:]))
	})
	return keys
}

// verifyContentBody reads one buffered content record's header and whole body
// through the open's bound and verifies both. verifyPayloads reads the one
// payload a superseded record keeps feeding and each live write and fill of
// the segments the open scans, and every catalogued content payload is
// verified by the read that hands it out.
//
// It answers whether the record may stand as the fold found it: true when the
// body verified, and also true when no read returned the body — the record is
// then held as unread (reader.hold), not confined as a corrupt drop, for a
// read that failed is not a record that does not verify, and its extents
// stay held for the journal the open serves to retry. A read no bounded
// attempt cleared but a cancellation ended returns as its own error and
// never as a verdict.
func verifyContentBody(rd *reader, identity core.JournalID, rec index.Record) (bool, error) {
	name := format.SegmentName(rec.Segment)
	hb := make([]byte, format.RecordHeaderSize)
	n, rerr := rd.readBody(name, hb, int64(rec.At))
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		if isContextErr(rerr) {
			return false, rerr
		}
		rd.hold(unread.Ref{
			SegmentRange: core.SegmentRange{Segment: rec.Segment, Off: int64(rec.At),
				Len: format.RecordSizeForLayout(rec.Layout, fedFormatKind(rec.Kind), rec.Len)},
			Kind: unreadKindFor(fedFormatKind(rec.Kind)), File: rec.File, Tag: rec.Tag,
		})
		return true, nil // the record is held unread, never judged
	}
	h, derr := format.DecodeRecordHeader(hb[:n], identity, rec.Segment, int64(rec.At))
	if derr != nil {
		return false, nil // the bytes changed under the open: verification fails
	}
	if h.Kind != fedFormatKind(rec.Kind) || h.File != rec.File ||
		h.Extent != (core.Extent{Off: rec.Off, Len: rec.Len}) ||
		h.Seq != rec.Numbers.Seq || h.Version != rec.Numbers.Version ||
		h.Tag != rec.Tag || h.Offset != int64(rec.At) {
		return false, nil // a different record sits where rec did
	}
	body := make([]byte, h.DataSize())
	bn, berr := rd.readBody(name, body, h.Offset+format.RecordHeaderSize)
	if berr != nil && !errors.Is(berr, io.EOF) {
		if isContextErr(berr) {
			return false, berr
		}
		rd.hold(unread.Ref{
			SegmentRange: core.SegmentRange{Segment: rec.Segment, Off: int64(rec.At),
				Len: format.RecordSizeForLayout(rec.Layout, fedFormatKind(rec.Kind), rec.Len)},
			Kind: unreadKindFor(fedFormatKind(rec.Kind)), File: rec.File, Tag: rec.Tag,
		})
		return true, nil // the record is held unread, never judged
	}
	if _, verr := format.VerifyRecordBody(body[:bn], identity, h); verr != nil {
		return false, nil
	}
	return true, nil
}

// refusedRead answers a read no bounded attempt cleared: as itself when the
// reader collected no range — a cancellation the open itself caused — and as
// the collected ranges otherwise, so the open's refusal names every range the
// device did not answer, never a verdict on bytes the bound never returned.
func refusedRead(rd *reader, err error) error {
	if isContextErr(err) {
		return err
	}
	if ranges := rd.Unreadable(); len(ranges) > 0 {
		return &core.UnreadableRangesError{Ranges: ranges}
	}
	return err
}

// feedFilter is the serial feed's per-record decision, built once over the
// kinds the decode pass collected before a single record is fed. Each
// buffered record meets every on-disk aside rule in the fixed order below —
// withheld records' segments and fed copies are collected as the feed runs,
// so the liveness the State carries and the repoint pass reads are answers
// over the records that actually sat on the segments the open scanned; the
// header-only records' Recs and every record's charge collect beside them,
// before any rule withholds anything, so the assembly reads answers over
// every record the scans attached.
type feedFilter struct {
	ks *kindState
	// losses indexes, per named seq, the collected losses naming it;
	// forgets, per tag, the collected forgets of the tag; drops, per failed
	// seq, the collected read-only note of the seq; marked is the marked-seq
	// count map the feed raises — nil until the marks' sequence numbers
	// reach it.
	losses  map[core.Seq][]int
	forgets map[core.ShareTag][]int
	drops   map[core.Seq]int
	marked  map[core.Seq]int
	// notes are the withheld records whose segment, tag and range are still
	// noted in the rebuilt index, so a file's tag outlives the content drop
	// while the segment holds the record.
	notes []index.Record
}

// newFeedFilter makes the filter's lookups over the collected losses,
// forgets and read-only drops, in collection order, and the charge table the
// feed fills through it.
func (ks *kindState) newFeedFilter() *feedFilter {
	ks.Charging = make(map[core.SegmentID]map[core.ShareTag]Charge)
	f := &feedFilter{ks: ks,
		losses:  make(map[core.Seq][]int, len(ks.Losses)),
		forgets: make(map[core.ShareTag][]int, len(ks.Forgets)),
		drops:   make(map[core.Seq]int, len(ks.ReadOnlyDrops)),
		marked:  ks.MarkedOnDisk,
	}
	for i := range ks.Losses {
		f.losses[ks.Losses[i].Dropped] = append(f.losses[ks.Losses[i].Dropped], i)
	}
	for i := range ks.Forgets {
		f.forgets[ks.Forgets[i].Tag] = append(f.forgets[ks.Forgets[i].Tag], i)
	}
	for i := range ks.ReadOnlyDrops {
		f.drops[ks.ReadOnlyDrops[i].Dropped] = i
	}
	return f
}

// appendSeg joins id to the tail of segs once, so one record seen twice in
// one segment names it once.
func appendSeg(segs []core.SegmentID, id core.SegmentID) []core.SegmentID {
	if !slices.Contains(segs, id) {
		segs = append(segs, id)
	}
	return segs
}

// feed judges one buffered record against every rule the decoded asides
// carry, and feeds what survives to do — the serial feed drives a whole scan
// by it, so this is the only path a converted record reaches the builder
// through. A nil do notes the record's liveness and numbers without feeding
// its effect, for a record held unread whose cut waits for a read or an
// acknowledgement. The rules decide, in feed order:
//
//   - a seq on the failed list, a forget of the record's tag above its seq,
//     or a loss record naming the seq whole withholds the record whole, and
//     a withheld record keeps its tag and drop range over the segment holding
//     it unless a forget of its tag withheld it;
//   - a location the payload fold confined withholds that exact copy — by
//     where it sits, never by its seq, or a healthy equal-seq twin elsewhere
//     would withhold with it;
//   - a synced superseded loss naming the record shapes nothing here: the
//     record feeds whole, and the loss's own cut splits it where the
//     rebuild has finished, so the runs the loss leaves hold with the
//     record's own single place and skip and no run is silently lost;
//   - everything else feeds, and every fed location joins the copies the
//     repoint pass reads.
//
// Every rule that names the record — a loss whole or superseded, a forget of
// the tag, the failed list — collects the segment the record sits in,
// whatever the decision was: withheld records' homes included, for a withheld
// record stays on disk until the same copy that retires it does, and the
// liveness the State carries is what names when that may be.
//
// A withheld record's numbers fold into Withheld, so the counters a later
// pass raises open above the numbers the feed never saw.
//
// Before any rule decides anything, the record raises the marks' own note:
// a walk-attached copy carrying a sequence number a caller's sync mark names
// sets that number's entry, save where the payload fold confined this copy —
// its payload failed the one read an open makes, so the record verifies
// nowhere and no mark may lean on it. A rule-withheld copy
// raises like a fed one, for its bytes are as sound as any attached
// record's judged by every check the format makes at open.
func (f *feedFilter) feed(rec index.Record, do func(index.Record) error) error {
	f.note(rec)
	if _, named := f.marked[rec.Numbers.Seq]; named &&
		!f.ks.confined[index.RecordAt{Segment: rec.Segment, Offset: rec.At}] {
		f.marked[rec.Numbers.Seq]++
	}
	ks := f.ks
	seq := rec.Numbers.Seq
	for _, i := range f.losses[seq] {
		ks.Losses[i].Segments = appendSeg(ks.Losses[i].Segments, rec.Segment)
	}
	for _, i := range f.forgets[rec.Tag] {
		if seq < ks.Forgets[i].Seq {
			ks.Forgets[i].Segments = appendSeg(ks.Forgets[i].Segments, rec.Segment)
		}
	}
	if ks.failed[seq] {
		if cut, ok := ks.forget[rec.Tag]; !ok || seq >= cut {
			if i, ok := f.drops[seq]; ok {
				ks.ReadOnlyDrops[i].Segments = appendSeg(ks.ReadOnlyDrops[i].Segments, rec.Segment)
			} else {
				// One note per seq, its event the first record the feed finds
				// answers with — the feed runs in one deterministic order, so
				// the note names the same record whatever segment holds a copy.
				ks.ReadOnlyDrops = append(ks.ReadOnlyDrops, ReadOnlyDrop{
					Ev: core.LossEvent{
						Share:   rec.Tag,
						File:    rec.File,
						Extent:  core.Extent{Off: rec.Off, Len: rec.Len},
						Version: rec.Numbers.Version,
						Reason:  core.LossFailedWindow,
					},
					Dropped:  seq,
					Reported: ks.failedReported[seq],
					Segments: []core.SegmentID{rec.Segment},
				})
				f.drops[seq] = len(ks.ReadOnlyDrops) - 1
			}
		}
	}

	withheld := ks.withheldWhole(rec) ||
		ks.confined[index.RecordAt{Segment: rec.Segment, Offset: rec.At}]
	if withheld || do == nil {
		if rec.File != (core.FileID{}) && rec.Tag != 0 {
			// A record withheld for a reason other than a forget of its tag
			// still notes its segment, tag and range, so the file's tag lasts
			// while the segment holds the record, as the running journal's
			// entry did before the record was withheld.
			if cut, ok := ks.forget[rec.Tag]; !ok || rec.Numbers.Seq >= cut {
				f.notes = append(f.notes, rec)
			}
		}
		if withheld && ks.withheldWhole(rec) {
			// The location joins the withheld set the later phases read: a
			// record the rules drop whole is judged nowhere past this feed.
			// The confined copies stay out, for the classing already names
			// them as corrupt drops where they sit.
			ks.WithheldAt[index.RecordAt{Segment: rec.Segment, Offset: rec.At}] = true
		}
		// The withheld numbers fold by their two axes, the highest sequence
		// number and the highest version among the withheld independently:
		// no one record need carry both, and the counters a later pass
		// raises must open above every number the feed never saw on both
		// axes, so the pair the fold answers with may be one no record held.
		if rec.Numbers.Seq > ks.Withheld.Seq {
			ks.Withheld.Seq = rec.Numbers.Seq
		}
		if rec.Numbers.Version.Compare(ks.Withheld.Version) > 0 {
			ks.Withheld.Version = rec.Numbers.Version
		}
		return nil
	}
	if err := do(rec); err != nil {
		return err
	}
	f.noteCopy(rec)
	return nil
}

// noteCopy joins where rec sits to the copies of its seq, one entry per fed
// record.
func (f *feedFilter) noteCopy(rec index.Record) {
	k := copyKey{file: rec.File, seq: rec.Numbers.Seq}
	at := index.RecordAt{Segment: rec.Segment, Offset: rec.At}
	if !slices.Contains(f.ks.copies[k], at) {
		f.ks.copies[k] = append(f.ks.copies[k], at)
	}
}

// note collects one attached record's liveness and accounting facts, before
// any rule decides anything about it: the record charges its segment and
// tag its whole size and the same less its payload, withheld records among
// them — the append charged each record at the moment it landed, whatever
// followed — and a record of one of the header-only kinds notes one Rec at
// the placement its own slot spells, per copy, for every copy's bytes keep
// its own segment held until its own release.
func (f *feedFilter) note(rec index.Record) {
	size := format.RecordSizeForLayout(rec.Layout, fedFormatKind(rec.Kind), rec.Len)
	payload := int64(0)
	if rec.Kind == index.RecWrite || rec.Kind == index.RecFill {
		payload = rec.Len
	}
	f.charge(rec.Segment, rec.Tag, size, payload)
	if k, headerOnly := fedHeaderOnlyKind(rec.Kind); headerOnly {
		f.ks.Records = append(f.ks.Records, reclaim.Rec{
			Kind: k,
			File: rec.File,
			Seg:  rec.Segment,
			Ext:  core.Extent{Off: rec.Off, Len: rec.Len},
			Pair: rec.Numbers,
			Seq:  rec.Numbers.Seq,
			Tag:  rec.Tag,
			Loc:  segment.Location{Segment: rec.Segment, Off: int64(rec.At), Len: size},
		})
	}
}

// charge adds one record's figures to the segment and tag it sits in: the
// whole size of its slot, and the same less its payload. Everything a scan
// attached charges alike — the rules below decide what the index holds, not
// what the segment's storage holds — so the charge answers the pair the
// append charged, and a reopen hands the ledger the same figures back.
func (f *feedFilter) charge(seg core.SegmentID, tag core.ShareTag, size, payload int64) {
	tags := f.ks.Charging[seg]
	if tags == nil {
		tags = make(map[core.ShareTag]Charge)
		f.ks.Charging[seg] = tags
	}
	c := tags[tag]
	c.Bytes += size
	c.Overhead += size - payload
	tags[tag] = c
}

// chargeAsides charges every aside record one scan set aside to the segment
// and tag its own header names — the whole size of its slot, no payload —
// beside the content records the feed charges: the append charged each of
// them too, so a segment holding nothing but asides still answers the
// figures the running journal left on it. It also records any segment holding
// a tag's aside covered by a forget — including a loss record appended after
// the forget that names a record below it — in that forget's snapshot, so the
// forget stays live until those segments retire.
//
// decision: a record the walk confined as a corrupt drop — a clone target
// whose body did not verify, an aside body that failed — charges nothing,
// for it was never attached and the segment that holds it waits on the tail
// phases' re-append and emptying, which charge what they re-append. The
// figures of a reopened journal therefore miss only bytes that are on their
// way out; overturned by a tail phase that ever leaves a confined record's
// bytes on the segment it keeps.
func (f *feedFilter) chargeAsides(sc *segmentScan) {
	for _, a := range sc.Aside {
		h := a.Header
		f.charge(h.Segment, h.Tag, h.Size(), 0)
		if h.Kind == format.KindForget {
			continue
		}
		for _, i := range f.forgets[h.Tag] {
			cut := f.ks.Forgets[i].Seq
			if h.Seq < cut || (h.Kind == format.KindLoss && a.Body.Loss.Dropped != 0 && a.Body.Loss.Dropped < cut) {
				f.ks.Forgets[i].Segments = appendSeg(f.ks.Forgets[i].Segments, h.Segment)
			}
		}
	}
}

// fedFormatKind maps the kind of a record the rebuild feeds back to the
// format kind its header carried — the inverse of contentRecord's per-kind
// conversion — so the facts a collected record owes can ask the format its
// own size rules. Every attached record's kind is one of the nine.
func fedFormatKind(k index.RecordKind) format.Kind {
	switch k {
	case index.RecWrite:
		return format.KindWrite
	case index.RecFill:
		return format.KindFill
	case index.RecRelease:
		return format.KindRelease
	case index.RecTruncate:
		return format.KindTruncate
	case index.RecDeallocate:
		return format.KindDeallocate
	case index.RecDelete:
		return format.KindDelete
	case index.RecCloneTarget:
		return format.KindCloneTarget
	case index.RecOffloaded:
		return format.KindOffloaded
	case index.RecUnmark:
		return format.KindUnmark
	}
	panic(fmt.Sprintf("recovery: record kind %d names no fed kind", uint8(k)))
}

// fedHeaderOnlyKind answers the format kind one of the header-only content
// kinds maps to — release through unmark, the seven the liveness tracker
// registers — and false for the two that carry a payload.
func fedHeaderOnlyKind(k index.RecordKind) (format.Kind, bool) {
	switch k {
	case index.RecRelease:
		return format.KindRelease, true
	case index.RecTruncate:
		return format.KindTruncate, true
	case index.RecDeallocate:
		return format.KindDeallocate, true
	case index.RecDelete:
		return format.KindDelete, true
	case index.RecCloneTarget:
		return format.KindCloneTarget, true
	case index.RecOffloaded:
		return format.KindOffloaded, true
	case index.RecUnmark:
		return format.KindUnmark, true
	}
	return 0, false
}
