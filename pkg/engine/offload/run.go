package offload

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// Run takes one pass's files through the pipeline and answers one result per
// file of p.Files, in its order. Until the pipeline assembles what it carves,
// every file is Retry, its content left Dirty for a later pass, unless the
// content the pass was offered was wholly removed, which ends it Done; a
// capture, an offer or a carve that fails reported nothing, so it is Retry
// with its error (RFC 8 §6.3): the pipeline retries nothing across passes
// itself. Every state after the capture runs inside the offer's callback,
// since the offered bytes are readable only there; the registry's release
// runs when Run returns.
//
// decision: only tests call Run until the binding's offload source runs
// passes through it; nothing else holds its signature until then.
func Run(ctx context.Context, d Deps, p Pass) []workqueue.Result {
	removed := false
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
			emit := p.carved
			if emit == nil {
				emit = func(carver.ChunkInfo) error { return nil }
			}
			return carve(ctx, d, p, offers, emit)
		})
	}
	if removed {
		return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Done}}, len(p.Files))
	}
	// Nothing is assembled yet, so whatever a file had dirty is left
	// unreported; a file the offer left out, at the limit or behind an
	// unread record, is still dirty too.
	return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Retry, Err: err}}, len(p.Files))
}
