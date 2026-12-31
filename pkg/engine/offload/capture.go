package offload

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// captured is a pass's Capture state (RFC 8 §6.3, §6.4) once its files'
// existence committed under their guards: each file's Through, and the guards
// and the registry entry the pass holds.
type captured struct {
	throughs []journal.Capture
	unlock   func() // releases the files' guards; nil once released
	release  func() // the registry's release; nil until registered
}

// capture commits the files' pending existence under their guards. On an
// error it holds nothing.
func capture(ctx context.Context, clk Clock, p Pass) (*captured, error) {
	ids := make([]entity.FileID, len(p.Files))
	for i, f := range p.Files {
		ids[i] = f.ID
	}
	bctx, release := bounded(ctx, clk, metadataDeadline, stateCapture)
	throughs, unlock, err := p.Capture(bctx, ids)
	release()
	if err != nil {
		return nil, past(bctx, err)
	}
	return &captured{throughs: throughs, unlock: unlock}, nil
}

// offered registers the offers while the guards are still held, so a removal
// waiting on a guard finds the pass registered, then releases the guards, so
// a removal waits only for the capture, never for a put.
func (c *captured) offered(p Pass, offers []journal.Offer) {
	c.release = p.Register(offers)
	c.unlock()
	c.unlock = nil
}

// end releases what the pass still holds when it returns: the guards, if no
// offer released them, and the registry entry.
func (c *captured) end() {
	if c.unlock != nil {
		c.unlock()
	}
	if c.release != nil {
		c.release()
	}
}
