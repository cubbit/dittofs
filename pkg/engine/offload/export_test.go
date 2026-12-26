package offload

import "github.com/cubbit/dittofs/pkg/carver"

// OnCarved hands fn each chunk a run of p carves, in the order Carve hands
// them on; an error from fn ends the pass as an error handing a chunk on
// would.
func OnCarved(p *Pass, fn func(carver.ChunkInfo) error) { p.carved = fn }
