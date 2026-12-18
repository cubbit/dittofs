package offload

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// Run takes one pass's files through the pipeline and answers one result per
// file of p.Files, in its order. A file is Done when nothing of it is left
// unreported or its share is removed, and Retry otherwise, its content left
// Dirty for a later pass:
// the pipeline retries nothing across passes itself. Every state after the
// capture runs inside the offer's callback, since the offered bytes are
// readable only there; the registry's release runs when Run returns.
//
// decision: only tests call Run until the binding's offload source runs
// passes through it; nothing else holds its signature until then.
func Run(ctx context.Context, d Deps, p Pass) []workqueue.Result {
	c, err := capture(ctx, p)
	if err != nil {
		if p.Removed() {
			return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Done}}, len(p.Files))
		}
		return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Retry, Err: err}}, len(p.Files))
	}
	defer c.end()

	removed, asked := false, false
	err = d.Offers.OffloadMany(ctx, c.throughs, p.Limit, p.Widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		c.offered(p, offers)
		// Asked once, before the first block's intent: a share being removed
		// puts nothing more (RFC 8 §8.3).
		removed, asked = p.Removed(), true
		return nil
	})
	if !asked {
		// An offer refused before its callback, as for a share being
		// removed, still ends a removed share's files Done.
		removed = p.Removed()
	}
	if removed {
		return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Done}}, len(p.Files))
	}
	// Nothing is carved yet, so whatever a file had dirty is left unreported;
	// a file the offer left out, at the limit or behind an unread record, is
	// still dirty too.
	return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Retry, Err: err}}, len(p.Files))
}
