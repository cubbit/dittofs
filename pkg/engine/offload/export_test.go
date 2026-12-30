package offload

import (
	"iter"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/remote"
)

// OnCarved hands fn each chunk a run of p carves, in the order Carve hands
// them on; an error from fn ends the pass as an error handing a chunk on
// would.
func OnCarved(p *Pass, fn func(carver.ChunkInfo) error) { p.carved = fn }

// MaxBlockChunks is the block format's count cap the pass folds under.
const MaxBlockChunks = maxBlockChunks

// IntendTries is how many times a plan's intent is tried in place.
const IntendTries = intendTries

// OnPlanned hands fn each plan p's pass would take to Intent, in the order
// the fold closes them; an error from fn ends the pass.
func OnPlanned(p *Pass, fn func(carver.BlockPlan) error) { p.planned = fn }

// Source is the put source of a block carrying carried, read from offers
// under d's carver and p's settings.
func Source(d Deps, p Pass, offers []journal.Offer, carried []carver.ChunkInfo) iter.Seq2[remote.Chunk, error] {
	return source(d, p, offersByID(offers), carried)
}

// ErrDeadline fails a state that passed its deadline.
var ErrDeadline = errDeadline

// MetadataDeadline bounds the capture, a covering lookup, an intent and a
// commit.
const MetadataDeadline = metadataDeadline

// PutDeadline bounds a put of size bytes under a maximum age.
func PutDeadline(maxAge time.Duration, size int64) time.Duration { return putDeadline(maxAge, size) }
