package offload

import "github.com/cubbit/dittofs/pkg/carver"

// OnCarved hands fn each chunk a run of p carves, in the order Carve hands
// them on; an error from fn ends the pass as an error handing a chunk on
// would.
func OnCarved(p *Pass, fn func(carver.ChunkInfo) error) { p.carved = fn }

// MaxBlockChunks is the block format's count cap the pass folds under.
const MaxBlockChunks = maxBlockChunks

// OnPlanned hands fn each plan p's pass would take to Intent, in the order
// the fold closes them; an error from fn ends the pass.
func OnPlanned(p *Pass, fn func(carver.BlockPlan) error) { p.planned = fn }
