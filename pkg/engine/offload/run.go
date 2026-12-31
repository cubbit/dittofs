package offload

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sort"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// Run takes one pass's files through the pipeline and answers one result per
// file of p.Files, in its order (RFC 8 §6.3, §6.1.1). A file is Done when
// every extent it was offered was reported offloaded, or left Dirty by rule:
// in the held last plan, or in a tail held at its young end. It is Retry with
// its own first failure, or Throttled when its only failures were throttled
// puts (O6) and the pass's failure, if any, stopped no byte of it before a
// plan took it, and
// Retry with the pass's failure, or no error, when anything
// else stays unreported: an extent a commit left out, an offer the limit may
// have cut, or the whole file when the offer left it out. A pass whose offered content was
// wholly removed ends every file Done. The pipeline retries nothing across
// passes itself. Every state after the capture runs inside the offer's
// callback, since the offered bytes are readable only there; the registry's
// release runs when Run returns.
//
// ctx must carry a deadline: the package bounds its metadata states but sets
// no deadline on the pass or its puts, so ctx's is what ends a running put
// and the wait for a worker, the longest put deadline a writer may use
// (RFC 8 §6.3 O1, RFC 9 §3.4).
//
// decision: only tests call Run until the binding's offload source runs
// passes through it; nothing else holds its signature until then.
func Run(ctx context.Context, d Deps, p Pass) []workqueue.Result {
	ctx, end := span(ctx, d)
	var t PipelineStats
	rs, err := run(ctx, d, p, &t)
	end(cmp.Or(err, firstErr(rs)))
	p.Failures.account(p.Files, rs)
	t.OffloadPasses = map[string]int64{passResult(rs): 1}
	p.Stats.addPipeline(t, p.Failures)
	return rs
}

// firstErr is the first file's error of rs that is no throttled put's, nil
// when none has one: the span's error for a pass that failed no state of its
// own. A store's backpressure is no failed pass (RFC 8 §6.3 O6). A pass its
// end cut while a put queued ends its span with that cut, errQueued: the
// pass itself failed to finish, whatever its files' counts.
func firstErr(rs []workqueue.Result) error {
	for _, r := range rs {
		if r.Err != nil && r.Outcome != workqueue.Throttled {
			return r.Err
		}
	}
	return nil
}

// passSpan is the name of a pass's root span.
const passSpan = "engine.offload_pass"

// span opens the pass's root span with no attribute: the attributes of a call
// through a function value escape, so even an unsampled span would allocate
// them.
func span(ctx context.Context, d Deps) (context.Context, func(error)) {
	return d.Tracer(ctx, passSpan)
}

// run is Run's pass, its series added to t, answering each file's result and
// the pass's own failure.
func run(ctx context.Context, d Deps, p Pass, t *PipelineStats) ([]workqueue.Result, error) {
	removed := false
	var a *assembly
	var byID map[journal.FileID]journal.Offer
	var cut map[journal.FileID]bool
	began := d.Clock.Now()
	c, err := capture(ctx, d.Clock, p)
	t.observe(stateCapture, d.Clock.Now().Sub(began))
	if err != nil {
		t.retry(stateCapture)
	}
	if err == nil {
		defer c.end()
		err = d.Offers.OffloadMany(ctx, c.throughs, p.Limit, p.Widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
			c.offered(p, offers)
			// Asked once, before the first block's intent: a pass whose
			// offered content was wholly removed puts nothing (RFC 8 §8.3).
			if removed = p.Removed(); removed {
				return nil
			}
			byID, cut = offersByID(offers), limitCut(p.Limit, offers)
			var err error
			if a, err = assemble(d, p, t, report, func(pl carver.BlockPlan) error {
				if len(pl.Carried) == 0 {
					return commit(ctx, d, p, byID, a, pl, entity.BlockName{}, nil)
				}
				return attempt(ctx, d, p, byID, a, pl)
			}); err != nil {
				return err
			}
			emit := func(ci carver.ChunkInfo) error {
				if p.carved != nil {
					if err := p.carved(ci); err != nil {
						return err
					}
				}
				return a.add(ci)
			}
			if err := carve(ctx, d, p, t, offers, emit, a.hold); err != nil {
				return err
			}
			return a.finish(d.Clock.Now())
		})
	}
	// decision: a pass whose offered content was wholly removed ends every
	// file Done, one the offer left out or the limit cut included, since a
	// removal leaves nothing of the offered files to offload. A file it did
	// not cover waits for its next age tick, no more. Answer such a file
	// Retry if removals are seen to strand dirty bytes past that tick.
	if removed {
		return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Done}}, len(p.Files)), nil
	}
	rs := slices.Repeat([]workqueue.Result{{Outcome: workqueue.Retry, Err: err}}, len(p.Files))
	if a == nil {
		return rs, err
	}
	t.observe(stateAssemble, a.folding)
	for i, f := range p.Files {
		switch o, offered := byID[journal.NewFileID(f.ID)]; {
		case a.failed[f.ID] != nil:
			rs[i].Err = a.failed[f.ID]
			// decision: any Upload that ends in remote.ErrThrottled is
			// Throttled, a store throttling every try past the syncer's
			// bound included, not only a full syncer queue: the syncer
			// reports both with the one error (RFC 3 §1.3), and O6 keeps a
			// store's trouble off its files' counts. Tell them apart if a
			// store that throttles for good is seen to keep its files from
			// ever being reported.
			if errors.Is(rs[i].Err, remote.ErrThrottled) {
				rs[i].Outcome = workqueue.Throttled
				// A pass failure that stopped bytes of the file before any
				// plan took them is a failure besides its throttled put. A
				// tail Carve held at the limit is in neither, so a pass
				// failure there turns the file Retry too, erring toward a
				// retry.
				if err != nil && (!offered || !covered(o.Dirty, slices.Concat(a.held[f.ID], a.taken[f.ID]))) {
					rs[i] = workqueue.Result{Outcome: workqueue.Retry, Err: err}
				}
			}
		case offered && !cut[o.ID] && covered(o.Dirty, slices.Concat(a.reported[f.ID], a.held[f.ID])):
			rs[i] = workqueue.Result{Outcome: workqueue.Done}
		}
	}
	return rs, err
}

// limitCut is the offers the limit may have cut: when the bytes offered reach
// limit, the last offer that holds any and every offer after it, which the
// journal assembles in order and stops filling once the limit is spent.
//
// decision: the limit is read as spent when the offered bytes reach it, so a
// pass whose dirty bytes land on it exactly ends its last files Retry, one
// pass more than they needed. Dirty bytes the journal leaves out of an offer
// without the offered sum showing it are not seen: those it passes over
// without spending the limit, in a segment a repack holds or past the pin
// bounds, and those it spent the limit on and then dropped as unreadable.
// Such a file is Done, its bytes still Dirty, and waits for the next
// offloadDue. Superseded versions count toward the sum though no pass
// carves them, so once snapshots place hold marks a file offered only them
// is Done under the limit and Retry at it, never offloaded; carve them then.
// Have the journal mark an offer it cut if any of these is seen to cost
// passes or to strand bytes.
func limitCut(limit int64, offers []journal.Offer) map[journal.FileID]bool {
	if limit <= 0 {
		return nil
	}
	var sum int64
	last := 0
	for i, o := range offers {
		for _, x := range o.Dirty {
			sum += x.Extent.Len
		}
		for _, x := range o.Superseded {
			sum += x.Extent.Len
		}
		if len(o.Dirty)+len(o.Superseded) > 0 {
			last = i
		}
	}
	if sum < limit {
		return nil
	}
	out := map[journal.FileID]bool{}
	for _, o := range offers[last:] {
		out[o.ID] = true
	}
	return out
}

// covered reports whether every byte of dirty lies in some extent of by.
func covered(dirty []journal.OfferedExtent, by []entity.Extent) bool {
	by = entity.MergeExtents(by)
	for _, d := range dirty {
		x := entity.Extent{Offset: d.Extent.Off, Length: d.Extent.Len}
		// The first merged extent ending past x's start is the only one
		// that can hold it.
		i := sort.Search(len(by), func(i int) bool { return by[i].End() > x.Offset })
		if i == len(by) || !by[i].Contains(x) {
			return false
		}
	}
	return true
}
