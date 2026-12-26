package offload

import (
	"context"
	"io"
	"iter"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Offers is a share's journal handle, as the pass calls it: one call offers
// every captured file's dirty content, one Capture or many (RFC 1 §3.3).
type Offers interface {
	OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64,
		fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error
}

// Store is the metadata store's content view, as the pass calls it: what a
// run's bytes cover now, and the key budget a commit is planned within.
type Store interface {
	CoveringRecords(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) iter.Seq2[entity.Span, error]
	Budget() entity.Budget
}

// Carver is the carver, as the pass calls it: one Cut per stretch, and one
// fold per pass.
type Carver interface {
	Cut(r io.Reader, base int64, s carver.Settings, buf []byte, realEnd bool,
		emit func(carver.Chunk, []byte) error) (consumed int64, err error)
	NewFold(c carver.AssemblerConfig) (Fold, error)
}

// Fold is the block assembler's fold, as the pass calls it (RFC 2 §5): each
// chunk added in file order, file after file, and the pass finished once.
type Fold interface {
	Add(c carver.ChunkInfo) ([]carver.BlockPlan, carver.Disposition)
	Finish(now time.Time) (last *carver.BlockPlan, held bool)
}

// Clock is the node's time, which a tail's age is measured on.
type Clock interface {
	Now() time.Time
}

// Deps is what a pass runs over: the ports the binding's engine fills.
type Deps struct {
	Offers Offers
	Store  Store
	Carver Carver
	Clock  Clock
}

// File is one file of a pass, with its oldest dirty write, which every chunk
// the pass carves from it takes as its age and which ages each of its tails.
// The zero time is older than any maximum age, so every tail of the file is
// cut.
//
// ponytail: one time per file, so a fresh tail of a file with older dirty
// bytes elsewhere is cut early, and a short block holding a fresh chunk may go
// out before it must. Take a time per extent once the journal offers one.
type File struct {
	ID     entity.FileID
	Oldest time.Time
}

// Pass is one pass over one share's files, as its caller hands it to Run.
// Every exported field is set; Run checks none of them.
type Pass struct {
	Share        entity.ShareID
	Files        []File // the share's own: Capture commits them under its binding
	Limit, Widen int64  // the bounds handed to OffloadMany
	// Namespace is the share's write namespace and Settings its chunking
	// settings, both as the binding checked them: every chunk of the pass is
	// cut and named under them, whatever the share's records say meanwhile.
	Namespace entity.NamespaceID
	Settings  carver.Settings
	MaxAge    time.Duration // the share's offload.max_age: a tail this old is cut, a short last block this old put
	// BlockTarget is the carried bytes a block closes at: the remote
	// settings' block_target, which the binding fills. The fold refuses
	// one under carver.MinBlockTarget.
	BlockTarget int64
	Stats       *Stats // the binding's, which the pass adds its series to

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

	// carved, when a test sets it, is handed each chunk the pass carves.
	carved func(carver.ChunkInfo) error
	// planned, when a test sets it, is handed each plan the pass would take
	// to Intent.
	planned func(carver.BlockPlan) error
}
