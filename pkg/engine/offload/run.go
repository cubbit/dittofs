package offload

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// Run takes one pass's files through the pipeline and answers one result per
// file of p.Files, in its order. Until the pipeline puts the plans it
// assembles, every file is Retry, its content left Dirty for a later pass,
// unless the content the pass was offered was wholly removed, which ends it
// Done. A capture, an offer, a carve, a refused fold or a plan that fails to
// be handed on reported nothing, so each file is Retry with its error; a file
// of a plan refused over K is Retry with the refusal (RFC 8 §6.3). The
// pipeline retries nothing across passes
// itself. Every state after the capture runs inside the offer's callback,
// since the offered bytes are readable only there; the registry's release
// runs when Run returns.
//
// decision: only tests call Run until the binding's offload source runs
// passes through it; nothing else holds its signature until then.
func Run(ctx context.Context, d Deps, p Pass) []workqueue.Result {
	removed := false
	var a *assembly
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
			var err error
			if a, err = assemble(d, p); err != nil {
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
			if err := carve(ctx, d, p, offers, emit); err != nil {
				return err
			}
			return a.finish(d.Clock.Now())
		})
	}
	if removed {
		return slices.Repeat([]workqueue.Result{{Outcome: workqueue.Done}}, len(p.Files))
	}
	// Nothing is put yet, so whatever a file had dirty is left unreported; a
	// file the offer left out, at the limit or behind an unread record, is
	// still dirty too.
	rs := slices.Repeat([]workqueue.Result{{Outcome: workqueue.Retry, Err: err}}, len(p.Files))
	if err == nil && a != nil {
		for i, f := range p.Files {
			rs[i].Err = a.refused[f.ID]
		}
	}
	return rs
}
