package offload

import (
	"errors"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// maxBlockChunks is the block format's count cap N, the most chunks one block
// carries (RFC 2 P4).
//
// decision: the cap is restated here because the assembler and the remote
// tier's codec, which hold it, are implementations the pipeline may not
// import, and the carver's contract does not export it. It changes only with
// a block format version that raises it. A test holds it equal to the
// assembler's, not the codec's: a value above it fails every pass, one below
// it fills blocks short without a word.
const maxBlockChunks = 1024

// errOverK refuses a plan whose commit could write more keys than K.
var errOverK = errors.New("offload: a plan's commit passes K")

// assembly is a pass's Assemble state (RFC 8 §6.3; RFC 2 §5): one fold, which
// takes every chunk the pass carves, and the plans it refused.
type assembly struct {
	fold    Fold
	budget  entity.Budget
	planned func(carver.BlockPlan) error
	refused map[entity.FileID]error // each file of a refused plan, with the refusal
}

// assemble starts the pass's fold over the store's key budget, the share's
// block target and maximum age, and the block format's count cap. Each plan
// the fold puts out within K is handed to p's planned hook.
func assemble(d Deps, p Pass) (*assembly, error) {
	b := d.Store.Budget()
	fold, err := d.Carver.NewFold(carver.AssemblerConfig{
		BlockTarget: p.BlockTarget,
		MaxChunks:   maxBlockChunks,
		KeyBudget:   b.K,
		BlockKeys:   b.Block,
		FileKeys:    b.File,
		MaxAge:      p.MaxAge,
	})
	if err != nil {
		return nil, fmt.Errorf("offload: the pass's fold: %w", err)
	}
	return &assembly{fold: fold, budget: b, planned: p.planned, refused: map[entity.FileID]error{}}, nil
}

// add folds in the next chunk, in file order, and takes on each plan it
// closed.
func (a *assembly) add(c carver.ChunkInfo) error {
	closed, _ := a.fold.Add(c) // a disposition counts only once its plan commits
	for _, pl := range closed {
		if err := a.take(pl); err != nil {
			return err
		}
	}
	return nil
}

// finish closes the fold at now and takes on its last plan, unless the fold
// holds it back as short and young: that plan is dropped, so none of its
// extents is put or reported and they stay Dirty for a later pass (RFC 2
// §5.4).
func (a *assembly) finish(now time.Time) error {
	last, held := a.fold.Finish(now)
	if last == nil || held {
		return nil
	}
	return a.take(*last)
}

// take hands plan pl on, unless its keys, recomputed from its refs, pass K:
// then each of its files is refused with the count, its extents left Dirty,
// and the pass goes on with the plans after it, its files' included: a failed
// block holds back no other block (RFC 8 §6.3 O5, §6.8).
//
// decision: Carve ends a stretch before any chunk whose commit could pass K,
// so a plan over K is reachable only through a bug in Carve or the fold, which
// would plan the chunk alone and the commit could never apply. The check
// guards against that bug, refusing the plan before its intent rather than on
// every commit. Withdraw it when the fold's Add gains the error that reports
// such a chunk.
func (a *assembly) take(pl carver.BlockPlan) error {
	if n := planKeys(pl, a.budget); n > a.budget.K {
		err := fmt.Errorf("%w: %d refs commit %d keys, over K %d", errOverK, len(pl.Refs), n, a.budget.K)
		for _, r := range pl.Refs {
			a.refused[r.File] = err
		}
		return nil
	}
	if a.planned == nil {
		return nil
	}
	return a.planned(pl)
}

// planKeys is the most keys pl's commit writes as of its cut: each ref's keys,
// the refs it replaces counted, each file's once, and the block's own when the
// plan carries a chunk; a plan with none is the zero-ref commit, which writes
// no block (RFC 6 §4.1). Parts that commits landing after the cut add are the
// commit's to refuse (entity.Budget).
func planKeys(pl carver.BlockPlan, b entity.Budget) int {
	n := 0
	files := map[entity.FileID]struct{}{}
	for _, r := range pl.Refs {
		n += r.Keys
		files[r.File] = struct{}{}
	}
	n += len(files) * b.File
	if len(pl.Carried) > 0 {
		n += b.Block
	}
	return n
}
