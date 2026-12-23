package datapath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/capacity"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// Capture names one file to offload and Through, the version the caller's own
// existence commit for it covered. Nothing above Through is offered.
type Capture struct {
	ID      core.FileID
	Through core.Version
}

// OfferedExtent is one extent of an offer, with the content version of its
// bytes and the stamp of that version: the cut its existence commit read.
// Stamped is false only for a version whose stamp was lost, refused or never
// recorded; it is offered all the same.
//
// The stamp is read from the file's stamps when the offer assembles (RFC 1
// §3.11): the cut of the earliest stamp whose Through reaches the extent's
// version.
type OfferedExtent struct {
	Extent  core.Extent
	Version core.Version
	Cut     core.SnapshotCut
	Stamped bool
}

// Offer is a frozen view of one file's dirty content, as OffloadMany's
// callback sees it: the dirty extents offered each with its version, the
// offloaded neighbours widen asked for, the bounds of their versions, and the
// reader the callback reads offered bytes through. The journal package's
// Offer carries the public documentation; this one carries the placements
// that reader serves from.
type Offer struct {
	ID         core.FileID
	Dirty      []OfferedExtent
	Neighbours []core.Held
	Superseded []OfferedExtent
	Oldest     core.Version
	Newest     core.Version
	Offered    io.ReaderAt
}

// offerPins is the journal's book of the segments running offers pin, once per
// segment however many offers pin it, bounded by the RFC's fixed constants.
// Each pinned segment is held two ways beside this book: out of a repack
// pass's selection, through the selector's own pin set, and out of the
// retirement worker's reach, through a liveness pin, so a segment an offer
// reads from is neither moved nor unlinked while the callback runs.
//
// decision: mu is unranked, as the selector's pin set's own decision names: a
// pin asks, with mu held, whether a pass has already selected the segment, and
// that answer walks the selector's mutex. Nothing of this core holds a ranked
// lock while taking mu. Overturned by an offer whose pin must be taken from
// inside a ranked lock domain.
type offerPins struct {
	mu   sync.Mutex
	refs map[core.SegmentID]int
	// pins is the selector's pin set, wired by the core's constructor; nil
	// pins nothing and never refuses, the zero Core's own guard. tracker is
	// the liveness tracker of the same core, and may be nil for the same
	// reason.
	pins    *reclaim.Pins
	tracker *reclaim.Tracker
	// total is len(refs), published at each change so Stats reads no lock:
	// the gauge the RFC names PinnedSegments.
	total atomic.Int64
}

func newOfferPins(pins *reclaim.Pins, tracker *reclaim.Tracker) *offerPins {
	return &offerPins{refs: map[core.SegmentID]int{}, pins: pins, tracker: tracker}
}

// pin holds seg for one offer, counting it once per segment across every
// running offer, and answers whether the offer may take an extent from it.
// own says the offer already pinned seg, ownCount is the distinct segments it
// pinned so far, and first says the extent in hand is the call's first taken,
// which always fits. A repack pass that has selected the segment refuses the
// pin: the extent is left to a later call, or taken from the record's copy
// once the pass has repointed it.
//
// decision: the per-offer bound and the journal-wide one are constants of the
// implementation, not settings. The first lets one offer gather a default
// 4 MiB block of 64 KiB extents even when every extent sits in its own
// segment; the second lets four such offers run at once. Both measured, and
// kept, by BenchmarkJ4_PinsBesideRepack: over ten counts of a journal held at
// its six-segment limit with a repack pass between offers, the highest
// pinned-segments figure was 1 of the 64 the first bound allows and not one
// offer of any count gathered less than its limit, so in the natural layout
// an offer's 4 MiB of 64 KiB extents pins one segment and the bounds pinch
// nothing. Overturned by a workload whose offers gather short of their limit
// at these bounds, which the row's short-offers metric would show.
func (p *offerPins) pin(seg core.SegmentID, own bool, ownCount int, first bool) bool {
	if p == nil {
		return true // the zero Core's guard: nothing pins, everything fits
	}
	if own {
		// A segment the offer already pinned never counts against a bound.
		return true
	}
	if ownCount >= core.OfferPins {
		return false
	}
	p.mu.Lock()
	if n := p.refs[seg]; n > 0 {
		p.refs[seg] = n + 1
		p.mu.Unlock()
		return true
	}
	if !first && int(p.total.Load()) >= core.JournalPins {
		p.mu.Unlock()
		return false
	}
	selected := p.pins.Pin(seg)
	if !selected {
		p.mu.Unlock()
		return false
	}
	p.refs[seg]++
	p.total.Store(int64(len(p.refs)))
	p.mu.Unlock()
	// decision: the liveness pin is raised after the count, in a window in
	// which a retirement worker re-checking the segment finds the pin not yet
	// up. The index still counted the offer's records when the call
	// assembled, so the worker reaches that window only over a removal racing
	// the assembly, and the placements the offer then reads fail as a segment
	// gone — naming what the caller itself removed. Overturned by a caller
	// that deletes the file it offloads during the assembly often enough to
	// need the guarantee held, which would raise the pin under the counting
	// lock in place.
	if p.tracker != nil {
		p.tracker.Pin(seg)
	}
	return true
}

// unpin takes one offer's pin of seg back, whatever the pin was taken through.
// An unpinned segment changes nothing.
//
// decision: the selector pin is dropped under mu, at the same edge the count
// it guards leaves, so unpin is ordered against every pin of the same
// segment: a pin that found the segment already pinned joined its refcount
// and took no selector pin of its own, and it is only the count's last
// holder — whose critical section this is — that may drop the set's entry.
// Releasing the selector pin after mu instead let a second offer's pin
// interleave between the two, observe the segment still in the set, and be
// undone by the departing offer's drop, losing the running offer's pin to
// repack's selection: a journal must never put a segment a running offer
// holds among a pass's candidates. pin takes the set's own mutex inside
// mu, so unpin holding it there too changes no lock order. The tracker's
// unpin stays outside mu: its pin is counted, so no offer but the last can
// reach it, and the candidate the count's fall may fire runs under no
// lock of the book's.
func (p *offerPins) unpin(seg core.SegmentID) {
	if p == nil {
		return
	}
	p.mu.Lock()
	n, ok := p.refs[seg]
	if !ok || n <= 0 {
		p.mu.Unlock()
		return
	}
	if n > 1 {
		p.refs[seg] = n - 1
		p.mu.Unlock()
		return
	}
	delete(p.refs, seg)
	p.total.Store(int64(len(p.refs)))
	p.pins.Unpin(seg)
	p.mu.Unlock()
	if p.tracker != nil {
		p.tracker.Unpin(seg)
	}
}

// offerPlacement is one extent the offer reads through, frozen when the
// assembly gathered it: the file extent, the record holding its bytes, where
// in that record's payload the extent starts, and the version and sequence
// number the record's header must carry to serve it.
type offerPlacement struct {
	extent  core.Extent
	at      index.RecordAt
	skip    uint32
	version core.Version
	seq     core.Seq
	dirty   bool // a dirty offering, as against a widened neighbour
	// superseded says the dirty offering is content a live hold mark
	// keeps after a newer version superseded it, offered in Superseded.
	superseded bool
	// bad says the assembly read this placement's record whole and it did
	// not verify: the corruption rule has decided on it, and a read of it
	// fails with ErrCorrupt rather than serving a byte.
	bad bool
}

// offerFile is one captured file's frozen offer, derived from its placements:
// the dirty extents offered and the neighbours widen asked for, both in offset
// order, with the bounds of their versions. The placements, not a later index
// answer, are what the reader honours while the callback runs: a write or a
// removal changes what ReadAt serves, never what a read over them returns.
type offerFile struct {
	id core.FileID
	// through is the capture's Through, the caller's word of the existence
	// its own commit covered, which the report hands the index.
	through        core.Version
	served         []offerPlacement
	oldest, newest core.Version
	// cover is served's byte coverage as disjoint, start-sorted intervals,
	// each naming the half-open range of placements that hold its bytes —
	// built once, by the assembly, so every report finds its span by one
	// binary search over intervals whose ends are as sound as their starts.
	// Overlapping placements — the widen walk's own decision names how —
	// share an interval, so no placement a report's byte lies in hides
	// behind the search.
	cover []servedSpan
}

// servedSpan is one interval of the offer's coverage: the bytes [off, end)
// that placements [from, to) of served hold. The intervals are disjoint and
// sorted by start, so a report finds its span in them by one binary search
// with starts and ends equally sound.
type servedSpan struct {
	off, end int64
	from, to int
}

// spansOf builds the offer's coverage: the union of the served placements,
// which are sorted by start, in one ascending pass. A placement that starts
// before the last interval's end joins it; any other opens a new one. The
// placements an interval covers are therefore a contiguous run of served,
// and the interval names that run.
func spansOf(served []offerPlacement) []servedSpan {
	var out []servedSpan
	for i := range served {
		p := &served[i]
		off, end := p.extent.Off, p.extent.Off+p.extent.Len
		if n := len(out); n > 0 && out[n-1].end > off {
			last := &out[n-1]
			last.end, last.to = max(last.end, end), i+1
			continue
		}
		out = append(out, servedSpan{off: off, end: end, from: i, to: i + 1})
	}
	return out
}

// offloadCall is one OffloadMany call: the bounds shared across its captured
// files and their frozen offers. It lives for the callback's lifetime alone;
// every segment it pinned is unpinned once the callback has returned.
type offloadCall struct {
	c   *Core
	s   *Share
	ctx context.Context
	// remaining is the dirty bytes the call may still offer; negative means
	// no bound, which is what a limit of zero or less reads as.
	remaining int64
	widen     int64
	// first says no extent was taken yet: the call's first always fits.
	first bool
	// pinned are the segments the call took first, one entry per segment.
	pinned []core.SegmentID
	ended  *atomic.Bool
	files  map[core.FileID]*offerFile
	// offered is the dirty bytes the call's offers carry, and marked the
	// bytes its reports have marked: the figures the pass's span names.
	// marked is atomic for the reports the callback may run concurrently.
	offered int64
	marked  atomic.Int64
}

// OffloadMany offers the dirty content of the captured files in one callback
// through s's share, and marks what the callback reports offloaded. It is the
// offer machinery of RFC 1 §3.3; the journal package's OffloadMany carries
// the full contract. Per captured file: only held extents whose offloaded bit
// is unset and whose version is at or below the capture's Through are
// offered, in offset order, the limit bounding the dirty bytes across the
// files, an extent larger than what remains offered as a prefix ending at the
// limit. A widen above zero carries the offloaded neighbours contiguous with
// an offered dirty extent, up to widen bytes each side.
//
// The offered records are synced before the callback is called, and the
// segments holding them pinned until it returns: no more than 64 a call, no
// more than 256 journal-wide among running calls, a segment a running repack
// pass has selected never pinned, and the call's first extent always fitting.
// A record the journal met unread is tried apart when the offer assembles: it
// is carried when it reads now and left to a later call when it does not,
// failing no other part. A file still gated by an unread content record above
// its Through — no existence commit reached it — is left out of the call
// whole: it assembles nothing, pins nothing, and the call syncs and offers
// the rest (RFC 28 section 3.3 stops the offload of the file, not the call).
func (c *Core) OffloadMany(ctx context.Context, s *Share, files []Capture, limit, widen int64, fn func(ctx context.Context, offers []Offer, report func(id core.FileID, offloaded []core.Extent) error) error) (err error) {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return err
	}
	defer exit()
	if err := c.strandRefusal(s); err != nil {
		return err
	}
	// The tag check runs over the whole call before anything is offered,
	// pinned or synced: a file of another share's is refused before the
	// call's own shape is looked at, claiming nothing.
	for _, f := range files {
		if err := c.checkTag(s, f.ID); err != nil {
			return err
		}
	}

	oc := &offloadCall{
		c: c, s: s, ctx: ctx, remaining: limit, widen: widen, first: true,
		ended: &atomic.Bool{}, files: map[core.FileID]*offerFile{},
	}
	if oc.remaining <= 0 {
		// decision: a limit of zero or less bounds nothing. A bound of zero
		// would empty every offer while dirty content remains, which no
		// caller of an offload wants read as "offer nothing": the caller
		// that wants nothing does not call.
		oc.remaining = -1
	}
	offers := make([]Offer, 0, len(files))
	syncIDs := make([]core.FileID, 0, len(files))
	throughs := make(map[core.FileID]core.Version, len(files))
	defer oc.release()
	for _, f := range files {
		// A file no existence commit reached — one holding a live unread
		// content record above its Through — is gated before it assembles,
		// so its offload stops alone (RFC 28 section 3.3): it carries no
		// offer, pins nothing, and fails no other file of the call. The gate
		// retries the record first, as every access does; one whose device
		// reads again clears its mark and the file flows on below.
		through := f.Through
		gated, err := c.contentUnread(ctx, f.ID, &through)
		if err != nil {
			return err
		}
		if gated {
			continue
		}
		of := oc.assemble(f)
		offers = append(offers, oc.public(of))
		throughs[f.ID] = f.Through
		if len(of.served) > 0 {
			syncIDs = append(syncIDs, f.ID)
		}
	}
	for i := range offers {
		for _, d := range offers[i].Dirty {
			oc.offered += d.Extent.Len
		}
		for _, d := range offers[i].Superseded {
			oc.offered += d.Extent.Len
		}
	}
	// The pass ends here whatever follows: the reader and every report left
	// refuse after, and the span carries the pass's figures with the error
	// it ended on.
	defer func() {
		oc.ended.Store(true)
		c.spanOffloadPass(ctx, oc, err)
	}()

	// The offered records are synced before the callback is called, so a
	// crash while the callback runs cannot lose the bytes it was offered.
	// The pass's sync takes the unread gate bounded by the capture's Through,
	// its own existence commit: the pass below has already tried apart every
	// record it met unread, and one whose bytes no read returned is dropped
	// with its extent left dirty, failing no other part (RFC 28 section 3.3),
	// so the sync of what it does carry is not a commit past it. The marks
	// this sync makes are the pass's own; none reach the caller, so its
	// applied rides no marker a record it could not read would pass.
	// offered_bytes is counted only once that sync returns: the sync is the
	// journal's own promise it handed the caller the bytes — a pass the sync
	// refused offered nothing its callback ever saw, so its bytes count
	// nowhere and its span carries the figures of a pass that never ran.
	if len(syncIDs) > 0 {
		if _, err := c.sync(ctx, s, throughs, syncIDs...); err != nil {
			return err
		}
	}
	if oc.offered > 0 {
		c.offeredBytes.Add(uint64(oc.offered))
	}
	// The callback takes control for seconds, so it is handed no lock:
	// no lock may be held across the offload callback (RFC 1 section 8.3),
	// checked the moment control passes. With no recorder installed —
	// production — the call costs one call and no allocation.
	//
	// decision: this check sees only this goroutine's own ranked locks, so a
	// lock another goroutine holds across the callback cannot be caught by it —
	// the callback blocking on such a lock is what makes that hold a deadlock.
	// The pass's segment pins are not locks the recorder knows at all: each
	// holds a segment out of a repack pass's selection and of the retirement
	// worker's reach, and nothing this core runs waits until an offer unpins,
	// so they cannot make the callback wait. Withdraw the pin's exemption if
	// any path ever blocks until an offer pin is released. The share's
	// in-flight call count also spans the callback, and holds nothing back
	// from it: only a Close waits for it, as the close's own decision on its
	// unbounded drain accepts.
	c.rec.AssertNoneHeld("offload callback")
	err = fn(ctx, offers, func(id core.FileID, offloaded []core.Extent) error {
		return oc.report(id, offloaded)
	})
	return err
}

// spanOffloadPass ends one offload pass with its span, when a tracer is
// wired: one offload_pass naming the files the pass captured — empty
// offers included, the count of what it held in hand — beside the bytes it
// offered and the bytes its reports marked, ending with the error the pass
// returned.
//
// decision: like Repack's, the span opens with the pass's outcome rather
// than around its work, because a tracer takes its attributes at the span's
// start and the marked bytes exist only at the end. Overturned by a tracer
// whose ending carries its attributes, which would wrap the callback instead.
func (c *Core) spanOffloadPass(ctx context.Context, oc *offloadCall, err error) {
	if c.tracer == nil {
		return
	}
	_, end := c.tracer(ctx, core.SpanOffloadPass,
		slog.Int("files", len(oc.files)),
		slog.Int64("offered_bytes", oc.offered),
		slog.Int64("marked_bytes", oc.marked.Load()))
	end(err)
}

// assemble gathers one captured file's offer: the dirty extents at or below
// the capture's Through that the call's limit and pins still admit, the
// neighbours widen asks for beside them, and the placements they read
// through. It takes no lock: the entry read is a copy, and what races it — a
// write, a removal, a repack's repoint — changes what ReadAt serves, never
// this snapshot.
//
// A retained piece a write above Through superseded is offered too, as the
// file's live content at or below the caller's existence commit: the newer
// write's existence has not committed, so the older bytes still are the ones
// that count (RFC 1 §3.3). Its offloaded bit is the report's to set with the
// held pieces'.
func (oc *offloadCall) assemble(cap Capture) *offerFile {
	c := oc.c
	id, through := cap.ID, cap.Through
	f := &offerFile{id: id, through: through}
	held := c.index.Held(id)

	// The dirty extents: the held pieces whose offloaded bit is unset, and
	// the live content a write above Through superseded, reduced to one
	// disjoint set by newest content first (dirtyCandidates), and offered in
	// offset order until the limit is spent — so the limit's artificial end
	// is the offer's last extent in that order whichever kind it lands on
	// (RFC 1 s3.3). The limit's cut is taken only once the pin holds the
	// candidate: a segment a running repack pass has selected or a pin bound
	// refuses spends none of the budget, so later extents in offset order
	// that still fit ride what remains. A refused candidate is passed over
	// uncut for a later call; a prefix cut at the limit ends the offer and
	// its tail stays dirty.
	dirty := make([]offerPlacement, 0, 8)
	cut := false
	for _, cd := range dirtyCandidates(held, c.index.Retained(id), through) {
		if cut || oc.remaining == 0 {
			break // the limit is spent: the rest stays dirty for a later call
		}
		n := cd.at.Len
		if oc.remaining > 0 && n > oc.remaining {
			n = oc.remaining
		}
		if !oc.pin(cd.p.Record.Segment) {
			continue
		}
		if n < cd.at.Len {
			cd.at.Len, cut = n, true
		}
		if oc.remaining > 0 {
			oc.remaining -= cd.at.Len
		}
		dirty = append(dirty, offerPlacement{
			extent: cd.at, at: cd.p.Record,
			skip: cd.p.Skip + uint32(cd.at.Off-cd.p.Extent.Off), version: cd.p.Version, seq: cd.p.Seq, dirty: true,
		})
	}
	f.served = append(f.served, dirty...)

	// The widen: the offloaded neighbours contiguous with an offered dirty
	// extent, up to widen bytes each side of it, chained outward through
	// pieces that touch. A piece short of what remains of the budget is
	// taken as the part of it the budget still covers.
	//
	// decision: the walks take held pieces by contiguity, but the served
	// placements they build can still overlap: a held offloaded piece over a
	// retained dirty range of the same file answers both a neighbour walk
	// (its offloaded bit is set) and the dirty candidates (the retained set
	// holds pieces overlapping held extents), so the neighbour taken beside
	// a dirty extent can cover the dirty placement's own bytes. Nothing is
	// re-tiled here: the reader serves both placements' bytes identically,
	// the coverage joins overlapping placements into one interval whose run
	// a report walks, and a report naming only the overlapped bytes answers
	// touched and marks the dirty part — accepting rather than forbidding
	// the shape keeps the freeze (a caller that widens needs the bytes) at
	// the cost of a rare duplicated placement in the served set. Its
	// ceiling is the report's cost: a report inside a joined interval walks
	// the interval's whole run, so one long neighbour over many small
	// retained dirty pieces makes a one-piece report read every piece under
	// it. Overturned by a neighbour walk that reads the retained set for the
	// pieces it takes, which would keep the placements disjoint at the cost
	// of skipping a neighbour whose bytes a retained range reuses, or by an
	// index over a run's ends, once such an offer shows in a profile.
	//
	// A neighbour is frozen like the dirty bytes (RFC 1 s3.3), so the
	// segment holding it is pinned like one: it counts against the call's
	// bounds with the offer's own extents, because the bounds count pins and
	// a neighbour's pin is a pin. A pin a bound or a running repack pass
	// refuses drops the neighbour and ends the walk to its side: a neighbour
	// is carried up to widen and beside the offer, never past a piece it
	// could not take, and the pieces before it stay contiguous with
	// the dirt.
	neigh := map[int64]offerPlacement{}
	if oc.widen > 0 {
		for i := range dirty {
			d := &dirty[i]
			lo, hi := d.extent.Off, d.extent.Off+d.extent.Len

			// Left: the offloaded piece whose end is the dirty extent's
			// start, then the piece whose end starts that one.
			for budget := oc.widen; budget > 0; {
				var n index.Piece
				found := false
				for i := range held {
					e := &held[i]
					if !e.Offloaded || e.Extent.Len <= 0 || e.Extent.Off+e.Extent.Len != lo {
						continue
					}
					n, found = *e, true
					break
				}
				if !found {
					break
				}
				if !oc.pin(n.Record.Segment) {
					// A pin bound is spent or a pass has the segment: the
					// neighbour the budget reaches first is dropped, and the
					// walk stops here rather than chain on through it.
					break
				}
				take := min(n.Extent.Len, budget)
				sub := core.Extent{Off: n.Extent.Off + n.Extent.Len - take, Len: take}
				lo = sub.Off
				budget -= take
				addNeighbour(neigh, offerPlacement{
					extent: sub, at: n.Record,
					skip: n.Skip + uint32(sub.Off-n.Extent.Off), version: n.Version, seq: n.Seq,
				})
			}

			// Right: the offloaded piece whose start is the dirty extent's
			// end, outward the same way.
			for budget := oc.widen; budget > 0; {
				var n index.Piece
				found := false
				for i := range held {
					e := &held[i]
					if !e.Offloaded || e.Extent.Len <= 0 || e.Extent.Off != hi {
						continue
					}
					n, found = *e, true
					break
				}
				if !found {
					break
				}
				if !oc.pin(n.Record.Segment) {
					// A pin bound is spent or a pass has the segment: the
					// walk stops here rather than chain past the neighbour
					// it could not take.
					break
				}
				take := min(n.Extent.Len, budget)
				sub := core.Extent{Off: hi, Len: take}
				hi += take
				budget -= take
				addNeighbour(neigh, offerPlacement{
					extent: sub, at: n.Record,
					skip: n.Skip + uint32(sub.Off-n.Extent.Off), version: n.Version, seq: n.Seq,
				})
			}
		}
	}
	for _, n := range neigh {
		f.served = append(f.served, n)
	}
	f.served = append(f.served, oc.superseded(id, through, f.served)...)
	slices.SortFunc(f.served, func(a, b offerPlacement) int { return cmp.Compare(a.extent.Off, b.extent.Off) })

	// The version bounds over everything carried.
	for i := range f.served {
		v := f.served[i].version
		if i == 0 || v.Compare(f.oldest) < 0 {
			f.oldest = v
		}
		if v.Compare(f.newest) > 0 {
			f.newest = v
		}
	}

	// Every carried record's served bytes are read and verified here, before
	// the call syncs and calls the callback: a format-3 multi-piece record
	// verifies its checksum table and the pieces the placements cover, and
	// every other record verifies whole. A record that does not verify goes to
	// the corruption rule, and its placements are carried as bad ones a
	// read fails on, so no byte of it is ever served; a record the journal
	// met unread is tried apart, and one whose bytes no read returns is left
	// out of the offer with its bytes staying dirty. No other part of the
	// offer fails. The corruption rule runs before the call's sync, so the
	// loss it publishes is one the sync waits out and reads back once the
	// call returns.
	oc.verify(f)
	f.cover = spansOf(f.served)

	oc.files[id] = f
	return f
}

// superseded gathers the superseded content a live hold mark keeps that the
// offer carries beside the dirty extents (RFC 1 §3.11): each retained piece
// at or below through whose bit is unset, under a mark, superseded at or
// below through — content superseded above it is the file's live content,
// carried as dirty — newest version first. A piece is carried only over
// bytes no placement of served, and no newer superseded piece, already
// carries: the offer's reader and its report name bytes by offset alone,
// so one offer carries one version of each byte, and an older version under
// a newer offered one waits for a later call, once the newer is marked. The
// limit and the pins bound them as they bound the dirty extents.
func (oc *offloadCall) superseded(id core.FileID, through core.Version, served []offerPlacement) []offerPlacement {
	kept := oc.c.index.MarkKept(id)
	if len(kept) == 0 {
		return nil
	}
	blocked := make([]core.Extent, 0, len(served))
	for _, p := range served {
		blocked = append(blocked, p.extent)
	}
	blocked = unionOf(blocked)
	slices.SortStableFunc(kept, func(a, b index.Retained) int { return b.Version.Compare(a.Version) })
	var out []offerPlacement
	for _, r := range kept {
		if r.Version.Compare(through) > 0 || r.By.Compare(through) > 0 {
			continue
		}
		for _, at := range subtract(blocked, r.Extent) {
			if oc.remaining == 0 {
				return out // the limit is spent: the rest waits for a later call
			}
			if oc.remaining > 0 && at.Len > oc.remaining {
				at.Len = oc.remaining
			}
			if !oc.pin(r.Record.Segment) {
				continue
			}
			if oc.remaining > 0 {
				oc.remaining -= at.Len
			}
			out = append(out, offerPlacement{
				extent: at, at: r.Record,
				skip: r.Skip + uint32(at.Off-r.Extent.Off), version: r.Version, seq: r.Seq,
				dirty: true, superseded: true,
			})
			blocked = unionOf(append(blocked, at))
		}
	}
	return out
}

// unionOf returns the union of es as disjoint, offset-ordered extents.
func unionOf(es []core.Extent) []core.Extent {
	slices.SortFunc(es, func(a, b core.Extent) int { return cmp.Compare(a.Off, b.Off) })
	out := es[:0]
	for _, e := range es {
		if n := len(out); n > 0 && out[n-1].Off+out[n-1].Len >= e.Off {
			out[n-1].Len = max(out[n-1].Off+out[n-1].Len, e.Off+e.Len) - out[n-1].Off
			continue
		}
		out = append(out, e)
	}
	return out
}

// verify reads every record the offer carries whole, before the callback is
// called, through the held read (readRecordHeld): the attempts, the unread
// mark of a record whose bytes no attempt returned and the clear of one whose
// read verifies are that read's own rules (RFC 28 section 3.3), so the
// assembly inherits them rather than carrying a second bound of its own. A
// record that does not verify is handed to the corruption rule and its
// placements are marked bad, which a read fails on with ErrCorrupt. A record
// whose bytes no read returns — a marked one that fails its reads again, or a
// fresh one whose attempts all fail — is left out of the offer without being
// dropped as corrupt: its extent stays dirty for a later call, failing no
// other part. A record the tail proof held — a Direct ref — is dropped the
// same way before any read, verified or not: no run-time path may serve it,
// so none is tried and the hold's clear belongs to the next open. The
// version bounds follow the placements that stay.
func (oc *offloadCall) verify(f *offerFile) {
	c := oc.c
	st := c.streams.For(f.id)
	byRecord := map[index.RecordAt][]index.Placed{}
	for i := range f.served {
		p := &f.served[i]
		byRecord[p.at] = append(byRecord[p.at], placedOf(*p))
	}
	dropped := map[index.RecordAt]bool{}
	bad := map[index.RecordAt]bool{}
	for at, pieces := range byRecord {
		ref := unread.Ref{
			SegmentRange: core.SegmentRange{Segment: at.Segment, Off: int64(at.Offset), Len: format.RecordHeaderSize},
			Kind:         unread.Content, File: f.id,
		}
		// A record the tail proof may have met through the cache alone
		// answers the unread set's Direct flag, whether or not the device
		// has verified its bytes since: the record has no synced copy, so
		// the cache can hold whole the bytes the device dropped, and a
		// serving read would clear the hold the tail rule keeps against
		// exactly that. It is refused rather than probed, for a verifying
		// device read ends only the suspect state and the record still
		// awaits its re-append at the next open — the same refusal every
		// other run-time path answers it with. Its extent stays dirty for
		// a later call, failing no other part of the pass.
		//
		// decision: the offer refuses a Direct ref without reading it,
		// verified or not, rather than probing the device as the held
		// read does: the answer is a refusal either way, and the probe
		// would re-mark the record on a device that fails again while
		// costing two direct reads of the record — its header, then the
		// whole of it. Overturned by a run-time re-append that can serve a
		// tail-held record from its verifying device bytes once the copy's
		// own sync returns.
		if c.unread.Direct(ref) {
			dropped[at] = true
			continue
		}
		read := func() (recordPayload, error) {
			bp := recordBufs.Get().(*[]byte)
			defer recordBufs.Put(bp)
			return c.readOffered(oc.ctx, st, f.id, at, pieces, bp)
		}
		if _, err := read(); err != nil {
			if errors.Is(err, core.ErrCorrupt) {
				bad[at] = true
			} else {
				dropped[at] = true
			}
		}
	}
	if len(bad) == 0 && len(dropped) == 0 {
		return
	}
	f.served = slices.DeleteFunc(f.served, func(p offerPlacement) bool { return dropped[p.at] })
	for i := range f.served {
		if bad[f.served[i].at] {
			f.served[i].bad = true
		}
	}
	if len(f.served) == 0 {
		f.oldest, f.newest = core.Version{}, core.Version{}
		return
	}
	f.oldest, f.newest = f.served[0].version, f.served[0].version
	for i := range f.served {
		v := f.served[i].version
		if v.Compare(f.oldest) < 0 {
			f.oldest = v
		}
		if v.Compare(f.newest) > 0 {
			f.newest = v
		}
	}
}

// placedOf is the placement as readRecord's header check sees it.
func placedOf(p offerPlacement) index.Placed {
	return index.Placed{
		Extent: p.extent, Record: p.at, Skip: p.skip, Version: p.version, Seq: p.seq,
	}
}

// public is the frozen file as the callback sees it, reading through the
// places the offer gathered.
func (oc *offloadCall) public(f *offerFile) Offer {
	o := Offer{ID: f.id, Oldest: f.oldest, Newest: f.newest}
	stamps := oc.c.index.Stamps(f.id)
	for i := range f.served {
		p := &f.served[i]
		if p.dirty {
			cut, stamped := index.StampOf(stamps, p.version)
			oe := OfferedExtent{Extent: p.extent, Version: p.version, Cut: cut, Stamped: stamped}
			if p.superseded {
				o.Superseded = append(o.Superseded, oe)
			} else {
				o.Dirty = append(o.Dirty, oe)
			}
			continue
		}
		o.Neighbours = append(o.Neighbours, core.Held{Extent: p.extent, Version: p.version})
	}
	o.Offered = offerReader{
		c: oc.c, id: f.id, st: oc.c.streams.For(f.id), ctx: oc.ctx,
		served: f.served, ended: oc.ended,
	}
	return o
}

// dirtyCandidate is one piece the offer may carry, reduced to the bytes
// that survive newer candidates: at is the part of the piece's own extent
// these candidates leave it, and p is the piece as the index held it — at's
// first byte sits p.Skip+at.Off-Extent.Off into its record's payload.
type dirtyCandidate struct {
	at       core.Extent
	p        index.Piece
	retained bool
}

// dirtyCandidates reduces the file's dirty content to the disjoint extents an
// offer can carry: the held pieces whose offloaded bit is unset and whose
// version is at or below through, and the retained pieces a write above
// through superseded (the file's live content that needs no stamp). Content
// version decides first, over the whole set: the pieces are taken newest
// first and clipped against everything a newer candidate already took, so a
// retained piece over an older piece's bytes — the index allows retained
// pieces to overlap held extents and each other — contributes only the parts
// no newer content covers, wherever their start offsets lie. At an equal
// version a held piece goes first, because a read serves it, not the copy a
// retainer keeps. What returns is disjoint, sorted by offset, ready for the
// walk that spends the limit in offset order.
func dirtyCandidates(held []index.Piece, retained []index.Retained, through core.Version) []dirtyCandidate {
	type src struct {
		cd       dirtyCandidate
		retained bool
	}
	var cands []src
	for _, e := range held {
		if e.Extent.Len <= 0 || e.Offloaded || e.Version.Compare(through) > 0 {
			continue
		}
		cands = append(cands, src{cd: dirtyCandidate{at: e.Extent, p: e}})
	}
	for _, r := range retained {
		if r.Extent.Len <= 0 || r.Offloaded || r.Version.Compare(through) > 0 || r.By.Compare(through) <= 0 {
			continue
		}
		cands = append(cands, src{cd: dirtyCandidate{at: r.Extent, p: r.Piece, retained: true}, retained: true})
	}
	// With no retained candidate, nothing overlaps: the index keeps one
	// file's held pieces disjoint, so the reduction's clipping can found
	// nothing, and the newest-first walk with its blocked-list inserts —
	// quadratic in the file's piece count — is skipped for the offer over
	// plain dirty content, the shape most files carry.
	if !slices.ContainsFunc(cands, func(c src) bool { return c.retained }) {
		out := make([]dirtyCandidate, len(cands))
		for i := range cands {
			out[i] = cands[i].cd
		}
		slices.SortFunc(out, func(a, b dirtyCandidate) int { return cmp.Compare(a.at.Off, b.at.Off) })
		return out
	}
	// Newest content first, held before retained at an equal version.
	slices.SortStableFunc(cands, func(a, b src) int {
		if o := b.cd.p.Version.Compare(a.cd.p.Version); o != 0 {
			return o
		}
		switch {
		case a.retained == b.retained:
			return 0
		case b.retained:
			return -1
		}
		return 1
	})
	var out []dirtyCandidate
	var blocked []core.Extent
	// decision: bytes a newer candidate blocks stay withheld even when the
	// caller later pin-refuses that newer candidate, so the older overlap is
	// carried by nothing this call. The withheld bytes stay dirty and a
	// later call offers them, at whichever version leads then; carrying the
	// older piece's copy instead would fence the newer content out of every
	// later offer's byte range with a version the caller never chose.
	for _, cd := range cands {
		for _, at := range subtract(blocked, cd.cd.p.Extent) {
			out = append(out, dirtyCandidate{at: at, p: cd.cd.p, retained: cd.retained})
			i, _ := slices.BinarySearchFunc(blocked, at, func(c, x core.Extent) int { return cmp.Compare(c.Off, x.Off) })
			blocked = slices.Insert(blocked, i, at)
		}
	}
	slices.SortFunc(out, func(a, b dirtyCandidate) int { return cmp.Compare(a.at.Off, b.at.Off) })
	return out
}

// subtract returns the parts of e that none of the disjoint, offset-ordered
// extents of carried covers.
func subtract(carried []core.Extent, e core.Extent) []core.Extent {
	var out []core.Extent
	at := e.Off
	end := e.Off + e.Len
	for _, c := range carried {
		if c.Off+c.Len <= at {
			continue
		}
		if c.Off >= end {
			break
		}
		if c.Off > at {
			out = append(out, core.Extent{Off: at, Len: c.Off - at})
		}
		at = max(at, c.Off+c.Len)
		if at >= end {
			break
		}
	}
	if at < end {
		out = append(out, core.Extent{Off: at, Len: end - at})
	}
	return out
}

// addNeighbour records a neighbour placement, unless its bytes overlap one
// already recorded: two dirty extents widening into one piece from its two
// sides can reach into it, and the union of one piece's bytes is carried once.
// A skipped trim loses nothing a later call cannot offer: widen offers up to
// its bound, never all of it.
func addNeighbour(neigh map[int64]offerPlacement, p offerPlacement) {
	for _, have := range neigh {
		if p.extent.Off < have.extent.Off+have.extent.Len && have.extent.Off < p.extent.Off+p.extent.Len {
			return
		}
	}
	neigh[p.extent.Off] = p
}

// pin asks the call's pin book whether the offer may take an extent of seg,
// and pins it when it may.
func (oc *offloadCall) pin(seg core.SegmentID) bool {
	if !oc.c.offerPins.pin(seg, slices.Contains(oc.pinned, seg), len(oc.pinned), oc.first) {
		return false
	}
	if !slices.Contains(oc.pinned, seg) {
		oc.pinned = append(oc.pinned, seg)
	}
	oc.first = false
	return true
}

// release unpins every segment the call pinned, once the callback has
// returned: the pin count falls back with them.
func (oc *offloadCall) release() {
	for _, seg := range oc.pinned {
		oc.c.offerPins.unpin(seg)
	}
	clear(oc.pinned)
	oc.pinned = oc.pinned[:0]
}

// report marks the extents it is given offloaded, as the callback's own
// statement of a landed block, by intersecting them with what the offer
// carries: the dirty extents at the versions they were offered at, the
// neighbours not at all — their bits are already set. An extent nothing of
// which the offer covers is rejected with ErrNotOffered, and the whole
// report is judged before it marks anything, so a refused one marks nothing
// and one accepted later does not depend on it. A report marking k extents
// costs O(k log n) over a file holding n extents, through the index, and
// finds each reported extent in the offer by a search of the placements it
// was given — never a walk of the offer's or the file's other extents. A
// placement whose record the assembly found corrupt answers unoffered, so no
// report ever marks it. Once the callback has returned it fails with
// ErrOfferEnded.
//
// Marking appends one offloaded record per extent it marks, naming the file,
// the extent and the newest version it marks there. The record is drawn on
// the reserved headroom and is not synced on write: a crash may lose it and
// the bits with it, the safe direction, the extents offered again. Below
// half the headroom it appends none and sets the bits in memory only, and so
// it does on a read-only journal, over which offload goes on uploading — an
// append the journal's turn to read-only fails takes that same path. Any
// other failed append answers its error and marks nothing.
//
// A report may name an extent an earlier report of the same pass already
// marked — the callback reports block by block, a list may hold overlapping
// extents, and the callback may report from several goroutines — and the
// offer is frozen, so the intersection alone cannot see it. The marks below
// first merge their own overlaps, then drop those whose bytes the index
// already holds marked at their version, and only what is left draws and
// appends: a record answers the bytes it will mark, never a block a repeat
// report names, which above half the headroom could be driven toward the
// drawing side with records that mark nothing.
func (oc *offloadCall) report(id core.FileID, offloaded []core.Extent) error {
	if oc.ended.Load() {
		return core.ErrOfferEnded
	}
	f, ok := oc.files[id]
	if !ok {
		return core.ErrNotOffered // a file the call never captured
	}
	marks, _, err := intersected(f, offloaded)
	if err != nil {
		return err
	}
	if oc.c.afterReportEntry != nil {
		oc.c.afterReportEntry()
	}
	c := oc.c
	// Marking holds the file's append domain, so the deltas of one file
	// apply in one order with its writes' and the dirty-file list keeps its
	// entry. No sync and no wait runs under the domain.
	unlock := c.domains.Lock(id)
	defer unlock()
	// The capture's Through is the caller's existence word: a version an
	// uncommitted successor kept stops being kept once the word reaches that
	// successor, as a stamp reaching it would — the end of the keep when the
	// stamp was lost or refused. Every report that reaches the file hands it
	// over, under this domain and before the unlock, whatever it marks —
	// never the offer, which takes no domain and must not wait on a repack
	// pass holding one.
	defer c.commitWord(id, f.through)
	if len(marks) == 0 {
		// Only neighbours: nothing to mark, but a report the pass outlived
		// still answers the refusal its rule names.
		if oc.ended.Load() {
			return core.ErrOfferEnded
		}
		return nil
	}

	marks = mergeMarks(marks)
	kept := marks[:0]
	for i := range marks {
		if !c.index.MarksNothing(id, marks[i].e, marks[i].v) {
			kept = append(kept, marks[i])
		}
	}
	// decision: a kept mark names its whole extent, which can double-name
	// bytes an earlier report of the same pass already recorded — a wider
	// report over a partially marked one whose record covers the shared
	// prefix too. The record is idempotent on recovery (the bits fold by
	// sequence and version, not by count) and the marking flips only the
	// bytes it would, so the cost is the one extra record per pass that
	// widens, never a wrong bit. Overturned by a caller that widens often
	// enough for the duplicate records to show in headroom_draws — the fix
	// is a record naming the unmarked sub-extents the guard measures, which
	// would cost the split it avoids today.
	if len(kept) == 0 {
		// Every mark the report makes would move no byte: an earlier report
		// of this pass marked its whole range, or a removal emptied it.
		// Nothing draws and nothing appends — the record of a mark is the
		// mark's alone, and a repeat report that appended anyway would spend
		// headroom its bits never return.
		//
		// decision: a mark that moves no byte appends no record, even when
		// its bits were set below half the headroom and carry none, so a
		// later report of the same pass does not persist them and a crash
		// loses them (a redundant upload, the safe direction). Overturned by
		// a caller seen retrying a below-half mark.
		if oc.ended.Load() {
			return core.ErrOfferEnded // a report the pass outlived
		}
		return nil
	}
	marks = kept

	// Every record is appended before any bit is set, so a report whose
	// append fails marks nothing, as its contract reads.
	//
	// decision: the records that landed before a later append failed stay
	// on disk with nothing marked in memory, and a crash folds them as
	// marks — the safe direction: the block had committed, or the callback
	// would not have reported it, so its extents become evictable rather
	// than lost. Overturned by a caller that re-uploads an extent whose
	// report failed and needs its re-offer to include what an earlier
	// failed report's records cover.
	recorded := make([]bool, len(marks))
	for i := range marks {
		ok, err := c.appendOffloaded(oc, id, marks[i])
		if err != nil {
			return err
		}
		recorded[i] = ok
	}
	// The ended flag is read once more here — the last moment the report
	// can still refuse whole, with every record appended and no bit set: a
	// report that passed the entry check before fn returned, on another
	// goroutine, crosses this point with the flag set and answers
	// ErrOfferEnded marking nothing — the report rule is "once fn has
	// returned fails and marks nothing", however far its appends ran.
	//
	// decision: the records a so-refused report already appended stay on
	// disk with their bits unset in memory — the same safe direction the
	// failed-append decision names: what they cover did commit, so a crash
	// that folds them marks the extents evictable rather than lost, and
	// the pass's answer to the caller is the refusal alone. Overturned by
	// a caller that needs the refused report's headroom draws returned too,
	// which would take the records' removal on refusal — a rollback the
	// journal's append path has no undo for. The check itself is the last
	// refusable moment, not the end of the marking: a report that crosses
	// it while its pass is returning completes its bits after OffloadMany
	// has answered, so a span read across them sees the pass's totals
	// without those bytes. The marking is genuine — the report passed
	// every refusal the pass owns — and the window is the marking loop's
	// own runtime; closing it would re-read the flag after every bit, a
	// cost nothing the record's own letter buys.
	if oc.ended.Load() {
		return core.ErrOfferEnded
	}
	var marked int64
	for i := range marks {
		hd, n, moved, err := c.index.MarkOffered(id, marks[i].e, marks[i].v, marks[i].v, recorded[i])
		if err != nil {
			return err // unreachable: the marking's update never refuses
		}
		c.Account(hd)
		marked += n
		// A retained piece only a hold kept leaves with its mark, the
		// hold's end for that version; a segment it emptied is offered to
		// the worker's own crossing, as a reconcile's cut offers one. A
		// reconcile-retained piece the mark reached stays until its loss
		// record lands: the next Reconciled or unhold records and drops it.
		for _, seg := range moved {
			if !c.liveness.Held(seg) {
				c.retiring.Emptied(seg, segment.Location{})
			}
		}
	}
	if marked > 0 {
		c.markedBytes.Add(uint64(marked))
		oc.marked.Add(marked)
	}
	return nil
}

// mergeMarks joins the marks whose ranges overlap at one version into the
// one that covers them, and leaves touching ones apart — the distinction
// the join-after-a-close rule keeps elsewhere: marks that merely touch name
// a block's two ends, which one report may have reported as two, and the
// record each carries is its own. The list that names a block twice, or two
// blocks that overlap, answers with one mark per union: one record instead
// of one per part. Marks at other versions stay beside the union; the index
// clips each against everything an earlier or later one of the same marking
// leaves, however they overlap.
func mergeMarks(marks []reportMark) []reportMark {
	sorted := slices.Clone(marks)
	slices.SortFunc(sorted, func(a, b reportMark) int {
		if c := a.v.Compare(b.v); c != 0 {
			return c
		}
		return cmp.Compare(a.e.Off, b.e.Off)
	})
	out := sorted[:0]
	for _, m := range sorted {
		if n := len(out); n > 0 && out[n-1].v.Compare(m.v) == 0 {
			prev := out[n-1].e
			// Strict on both sides: touching marks stay separate, each
			// extent's record its own, the join-after-a-close rule the
			// marking shares with the index's joins.
			if m.e.Off < prev.Off+prev.Len && prev.Off < m.e.Off+m.e.Len {
				lo, hi := min(prev.Off, m.e.Off), max(prev.Off+prev.Len, m.e.Off+m.e.Len)
				out[n-1].e = core.Extent{Off: lo, Len: hi - lo}
				continue
			}
		}
		out = append(out, m)
	}
	return out
}

// appendOffloaded writes the offloaded record of one mark the report is about
// to apply: one extent of file id, at the version the mark names, on the
// caller's own stream. A headroom below half answers the admission with no
// record to append, and a read-only journal with its own refusal; both leave
// the bits to be set in memory alone, as the report's rule reads — the
// journal can turn read-only between the admission and this append too, an
// overlaps two calls cannot fence: a write failing EROFS on a call the
// storage wrap observes turns the journal, and the stopped stream the same
// failure leaves answers its own error, so a failed append whose journal is
// now read-only also answers the in-memory path. The record is
// registered with the liveness tracker at its placement, so a repack carries
// it forward while it decides the bit of a held or retained extent, and
// counts in its share's used bytes like any header-only record. A refused or
// failed append refunds what it drew and answers its error, having marked
// nothing: the caller has not set the bits yet. It answers whether a record
// landed, so the marking can tell a reconcile-retained piece's recorded
// ending from one that appended nothing.
func (c *Core) appendOffloaded(oc *offloadCall, id core.FileID, m reportMark) (bool, error) {
	draw, err := c.headroom.Admit(capacity.Offloaded)
	if err != nil {
		if errors.Is(err, core.ErrJournalReadOnly) {
			return false, nil // the bits in memory only: offload goes on read-only
		}
		return false, err
	}
	if !draw.Append {
		return false, nil // below half the headroom: no record, the bits in memory
	}
	seq, err := c.counters.NextSeq()
	if err != nil {
		c.headroom.Refund(draw)
		return false, err
	}
	pl, err := c.streams.For(id).AppendRoll(format.RecordHeader{
		Kind:    format.KindOffloaded,
		File:    id,
		Extent:  m.e,
		Seq:     seq,
		Version: m.v,
		Tag:     oc.s.Tag,
	}, format.RecordBody{}, segment.Roll{Pin: c.liveness})
	if err != nil {
		c.headroom.Refund(draw)
		if pl.Loc != (segment.Location{}) {
			c.liveness.AbandonReappend(pl.Loc)
		}
		if c.ReadOnlyRefusal() != nil {
			// The journal turned read-only while this marking was running —
			// the failed write met the EROFS the storage wrap observes, or
			// the stream stopped under the same failure, whose error is not
			// the read-only sentinel — so the same in-memory path follows:
			// one report that straddles the transition marks like one that
			// came after it, rather than failing having marked nothing. No
			// later append runs; each of them is refused at its admission.
			return false, nil
		}
		return false, err
	}
	c.headroom.Drawn(draw, pl.Loc.Segment)
	c.cap.Landed(oc.s.Tag, pl.Loc.Len)
	c.liveness.RegisterPublished(reclaim.Rec{
		Kind: format.KindOffloaded,
		File: id,
		Seg:  pl.Loc.Segment,
		Ext:  m.e,
		// The pair the drop test compares this record by, and its own
		// sequence number: the liveness of an offloaded record is its
		// deciding of a bit, and its registration reaches the copy a repack
		// carries through the place its append reported.
		Pair: index.Numbers{Version: m.v, Seq: seq},
		Seq:  seq,
		Tag:  oc.s.Tag,
		Loc:  pl.Loc,
	})
	return true, nil
}

// reportMark is one extent a report marks, at the version the offer carried
// where it lies.
type reportMark struct {
	e core.Extent
	v core.Version
}

// intersected returns the marks a report of offloaded makes over the
// offer's served placements beside the number of placements the answer's
// walks read, or core.ErrNotOffered for an extent none of them covers: the
// parts of each reported extent that overlap a dirty placement, at that
// placement's version.
//
// Where a report looks is the offer's coverage, f's spans: disjoint
// start-sorted intervals the assembly built over the served placements,
// each naming the placement run that holds its bytes — overlapping
// neighbours share an interval, so no placement a report's byte lies in
// hides behind a search keyed on ends the slice's own start order never
// promised. The search over the intervals is one binary descent, at most
// the log2 of the offer's intervals; the walk reads the placement runs the
// report's span covers, never the offer's other extents. visited counts
// both: every interval the search probes and every placement the walk
// reads.
//
// A placement whose record did not verify is passed over as unoffered: no
// byte of it was ever served, and no report may mark it.
func intersected(f *offerFile, offloaded []core.Extent) (marks []reportMark, visited uint64, err error) {
	for _, r := range offloaded {
		if r.Len <= 0 {
			continue // nothing to mark: the caller's own tautology
		}
		end := r.Off + r.Len
		i, _ := slices.BinarySearchFunc(f.cover, r.Off, func(sp servedSpan, off int64) int {
			visited++
			return cmp.Compare(sp.end, off)
		})
		touched := false
		for ; i < len(f.cover) && f.cover[i].off < end; i++ {
			sp := &f.cover[i]
			for j := sp.from; j < sp.to; j++ {
				visited++
				p := &f.served[j]
				if p.bad {
					continue // unoffered: the record does not verify
				}
				lo, hi := max(r.Off, p.extent.Off), min(end, p.extent.Off+p.extent.Len)
				if lo >= hi {
					continue // the placement holds none of the report's bytes
				}
				touched = true
				if !p.dirty {
					continue // a neighbour: touched but never marked
				}
				marks = append(marks, reportMark{e: core.Extent{Off: lo, Len: hi - lo}, v: p.version})
			}
		}
		if !touched {
			return nil, visited, core.ErrNotOffered
		}
	}
	return marks, visited, nil
}

// PinnedSegments is the number of segments running offers pin, once per
// segment however many offers pin it: the gauge Stats serves. It reads a
// maintained count, never a walk.
func (c *Core) PinnedSegments() int {
	return c.offerPins.PinnedSegments()
}

// PinnedSegments is the number of segments running offers pin, once per
// segment however many offers pin it: the gauge Stats serves, read from the
// maintained count.
func (p *offerPins) PinnedSegments() int {
	if p == nil {
		return 0
	}
	return int(p.total.Load())
}

// offerReader is the Offered reader of one file's offer: the frozen
// placements, read through the records they name, for as long as the
// callback runs. A read outside the offered extents fails with ErrNotOffered
// and one after the callback returned with ErrOfferEnded, rather than
// returning other bytes. It returns no byte it has not verified: before any
// byte of a record is copied out, the byte's piece (or the whole record when
// it has no checksum table) has been read and verified by this read, and a
// record that does not verify fails the read with ErrCorrupt, after the
// corruption rule has had its word, whatever the rule decided.
type offerReader struct {
	c      *Core
	id     core.FileID
	st     *segment.Stream
	ctx    context.Context
	served []offerPlacement
	ended  *atomic.Bool
}

func (r offerReader) ReadAt(p []byte, off int64) (int, error) {
	if r.ended.Load() {
		return 0, core.ErrOfferEnded
	}
	if len(p) == 0 {
		return 0, nil
	}
	end := off + int64(len(p))
	if !covered(r.served, off, end) {
		return 0, core.ErrNotOffered
	}
	// The distinct records the read touches, read and verified before any
	// byte is copied out, each once per read.
	pieces := map[index.RecordAt][]index.Placed{}
	for i := range r.served {
		p := &r.served[i]
		if p.extent.Off < end && off < p.extent.Off+p.extent.Len {
			if p.bad {
				// The assembly read the record whole and it did not verify:
				// the corruption rule has decided on it and no byte of it is
				// served by this offer.
				return 0, core.ErrCorrupt
			}
			pieces[p.at] = append(pieces[p.at], placedOf(*p))
		}
	}
	if len(pieces) == 0 {
		return 0, core.ErrNotOffered
	}
	bps := make([]*[]byte, 0, len(pieces))
	defer func() {
		for _, bp := range bps {
			recordBufs.Put(bp)
		}
	}()
	payloads := make(map[index.RecordAt]recordPayload, len(pieces))
	for at, ps := range pieces {
		bp := recordBufs.Get().(*[]byte)
		bps = append(bps, bp)
		payload, err := r.c.readOffered(r.ctx, r.st, r.id, at, ps, bp)
		if err != nil {
			return 0, err
		}
		payloads[at] = payload
	}
	n := 0
	for i := range r.served {
		pl := &r.served[i]
		lo, hi := max(off, pl.extent.Off), min(end, pl.extent.Off+pl.extent.Len)
		if lo >= hi {
			continue
		}
		payload := payloads[pl.at]
		dst := p[lo-off : hi-off]
		n += copy(dst, payload.slice(int64(pl.skip)+lo-pl.extent.Off, hi-lo))
	}
	return n, nil
}

// covered reports whether the placements tile [off, end) whole, with no byte
// outside them.
func covered(served []offerPlacement, off, end int64) bool {
	at := off
	for i := range served {
		e := &served[i].extent
		if e.Off+e.Len <= at {
			continue
		}
		if e.Off > at {
			return false
		}
		at = e.Off + e.Len
		if at >= end {
			return true
		}
	}
	return false
}

// readOffered reads one offered record's served bytes and verifies them
// through the held read (readRecordHeld): a v3 multi-piece record verifies
// only its table and served pieces, and every other record verifies whole. A
// read that fails takes that read's attempts and marks its record unread,
// its segment suspect, and a read that returns bytes clears the mark (RFC 28
// section 3.3 — the offer is one of the paragraph's own sites). One that
// fails a check is handed to the corruption rule a read hands such a record
// to, under the sequence number the offer's placements carry. It answers the
// record's payload, aliasing bp, or an error: ErrUnreadable for a record no
// attempt read, a segment gone, or ErrCorrupt for a record the corruption
// rule has decided on — dropped or served from a copy, this read still
// fails, so the callback abandons that part of the pass, as the offer's own
// contract reads.
func (c *Core) readOffered(ctx context.Context, st *segment.Stream, id core.FileID, at index.RecordAt, pieces []index.Placed, bp *[]byte) (recordPayload, error) {
	payload, h, _, verdict, err := c.readRecordHeld(ctx, st, id, at, pieces, bp, false, nil)
	switch {
	case err != nil:
		return recordPayload{}, err
	case verdict == recordVerifies:
		return payload, nil
	}
	if slices.ContainsFunc(pieces, func(pc index.Placed) bool { return pc.Seq == 0 }) {
		return recordPayload{}, fmt.Errorf("datapath: index entry of file %v at %+v carries no sequence number", id, at)
	}
	r := reading{c: c, ctx: ctx, id: id, st: st}
	cr := r.corruption(recordPieces{at: at, pieces: pieces}, h, verdict)
	if _, cerr := c.dur.Corrupt(ctx, cr); cerr != nil {
		return recordPayload{}, cerr
	}
	return recordPayload{}, core.ErrCorrupt
}
