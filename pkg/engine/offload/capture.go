package offload

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal"
)

// captured is what Capture leaves the rest of the pass: the files the offer
// held dirty content of, and whether the share was being removed when the
// offer was registered.
type captured struct {
	dirty   map[journal.FileID]bool
	removed bool
}

// capture is the pass's Capture state (RFC 8 §6.3, §6.4): the files'
// existence commits under their guards, then one offer of them, each file
// offered only up to the version its commit covered. The offers are
// registered while the guards are still held, so a removal waiting on a guard
// finds the pass registered; the guards are released before anything else is
// done, and the registry's release runs when the pass returns. A failed
// capture or offer leaves the pass nothing.
func capture(ctx context.Context, d Deps, p Pass) (captured, error) {
	throughs, unlock, err := p.Capture(ctx, p.Files)
	if err != nil {
		return captured{}, err
	}
	locked := true
	release := func() {}
	defer func() {
		if locked {
			unlock()
		}
		release()
	}()

	var c captured
	err = d.Offers.OffloadMany(ctx, throughs, p.Limit, p.Widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		release = p.Register(offers)
		// The guards go before the pass reads anything more, so a removal
		// waits only for the capture, never for a put.
		unlock()
		locked = false
		c.dirty = make(map[journal.FileID]bool, len(offers))
		for _, o := range offers {
			c.dirty[o.ID] = len(o.Dirty) > 0
		}
		// Asked once, before the first block's intent: a share being removed
		// puts nothing more.
		c.removed = p.Removed()
		return nil
	})
	if err != nil {
		return captured{}, err
	}
	return c, nil
}
