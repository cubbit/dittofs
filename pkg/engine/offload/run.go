package offload

import (
	"cmp"
	"context"
	"errors"
	"slices"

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
// its pass's first failure, or Throttled when its only failures were
// throttled puts (O6), and Retry with the pass's failure, or no error, when
// anything else stays unreported: an extent a commit left out, a tail held at
// the limit, or the whole file when the offer left it out. A pass whose offered content was
// wholly removed ends every file Done. The pipeline retries nothing across
// passes itself. Every state after the capture runs inside the offer's
// callback, since the offered bytes are readable only there; the registry's
// release runs when Run returns.
//
// decision: only tests call Run until the binding's offload source runs
// passes through it; nothing else holds its signature until then.
func Run(ctx context.Context, d Deps, p Pass) []workqueue.Result {
	removed := false
	var a *assembly
	var byID map[journal.FileID]journal.Offer
	c, err := capture(ctx, p)
	if err == nil {
		defer c.end()
		err = d.Offers.OffloadMany(ctx, c.throughs, p.Limit, p.Widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
			c.offered(p, offers)
			// Asked once, before the first block's intent: a pass whose
			// offered content was wholly removed puts nothing (RFC 8 §8.3).
			if removed = p.Removed(); removed {
				return nil
			}
			byID = offersByID(offers)
			var err error
			if a, err = assemble(d, p, report, func(pl carver.BlockPlan) error {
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
			if err := carve(ctx, d, p, offers, emit, a.hold); err != nil {
				return err
			}
			return a.finish(d.Clock.Now())
		})
	}
	if removed {
		return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Done}}, len(p.Files))
	}
	rs := slices.Repeat([]workqueue.Result{{Outcome: workqueue.Retry, Err: err}}, len(p.Files))
	if a == nil {
		return rs
	}
	// A pass that failed after some commits landed still ends Done each file
	// whose offered content was all reported or held by then; the others are
	// Retry with their own failure, or the pass's.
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
			}
		case offered && covered(o.Dirty, slices.Concat(a.reported[f.ID], a.held[f.ID])):
			rs[i] = workqueue.Result{Outcome: workqueue.Done}
		}
	}
	return rs
}

// covered reports whether every byte of dirty lies in some extent of by.
func covered(dirty []journal.OfferedExtent, by []entity.Extent) bool {
	by = entity.MergeExtents(by)
	for _, d := range dirty {
		x := entity.Extent{Offset: d.Extent.Off, Length: d.Extent.Len}
		// The first merged extent ending past x's start is the only one
		// that can hold it.
		i, _ := slices.BinarySearchFunc(by, x.Offset, func(e entity.Extent, off int64) int { return cmp.Compare(e.End(), off+1) })
		if i == len(by) || !by[i].Contains(x) {
			return false
		}
	}
	return true
}
