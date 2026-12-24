package offload

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Offers is a share's journal handle, as the pass calls it: one call offers
// every captured file's dirty content, one Capture or many (RFC 1 §3.3).
type Offers interface {
	OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64,
		fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error
}

// Deps is what a pass runs over: the ports the binding's engine fills.
type Deps struct {
	Offers Offers
}

// Pass is one pass over one share's files, as its caller hands it to Run.
// Every field is set; Run checks none of them.
type Pass struct {
	Files        []entity.FileID // the share's own: Capture commits them under its binding
	Limit, Widen int64           // the bounds handed to OffloadMany

	// Capture takes the files' guards in file-identity order, syncs them and
	// commits their pending existence, and answers each file's Through, the
	// version that commit covered, with the function that releases the
	// guards. On an error it holds no guard.
	Capture func(ctx context.Context, files []entity.FileID) (throughs []journal.Capture, unlock func(), err error)
	// Register records the offers in the caller's pass registry. The pass
	// calls it while it still holds the files' guards, and calls the release
	// it answers once, when the pass returns.
	Register func(offers []journal.Offer) (release func())
	// Removed reports that every extent the pass was offered is covered by
	// a recorded removal of higher version: the pass, which asks it once
	// inside the offer before its first block's intent, then puts nothing
	// and ends each file Done (RFC 8 §8.3).
	Removed func() bool
}
