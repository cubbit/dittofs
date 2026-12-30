package offload

import (
	"errors"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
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
// takes every chunk the pass carves, and what became of the plans it took
// on: each file's extents reported offloaded, those left Dirty by rule, a
// held last plan's or a tail held at the file's young end, those of every
// plan taken, whatever its end, and its first failure.
type assembly struct {
	fold     Fold
	budget   entity.Budget
	planned  func(carver.BlockPlan) error
	land     func(carver.BlockPlan) error // a plan's attempt, or its zero-ref commit; answers nil once committed
	report   func(journal.FileID, []journal.Extent) error
	reported map[entity.FileID][]entity.Extent
	held     map[entity.FileID][]entity.Extent
	taken    map[entity.FileID][]entity.Extent
	failed   failures
	clock    Clock
	tally    *PipelineStats // the pass's series
	folding  time.Duration  // spent in the fold: the pass's assemble time
}

// assemble starts the pass's fold over the store's key budget, the share's
// block target and maximum age, and the block format's count cap. Each plan
// the fold puts out within K is handed to p's planned hook, then to land,
// which commits it and marks through report what committed.
func assemble(d Deps, p Pass, t *PipelineStats, report func(journal.FileID, []journal.Extent) error, land func(carver.BlockPlan) error) (*assembly, error) {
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
		t.retry(stateAssemble)
		return nil, fmt.Errorf("offload: the pass's fold: %w", err)
	}
	return &assembly{fold: fold, budget: b, planned: p.planned, land: land, report: report,
		reported: map[entity.FileID][]entity.Extent{}, held: map[entity.FileID][]entity.Extent{},
		taken: map[entity.FileID][]entity.Extent{}, failed: failures{}, clock: d.Clock, tally: t}, nil
}

// add folds in the next chunk, in file order, and takes on each plan it
// closed.
func (a *assembly) add(c carver.ChunkInfo) error {
	began := a.clock.Now()
	closed, _ := a.fold.Add(c) // a disposition counts only once its plan commits
	a.folding += a.clock.Now().Sub(began)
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
	a.folding += a.clock.Now().Sub(now)
	if last == nil {
		return nil
	}
	if held {
		for _, r := range last.Refs {
			a.hold(r.File, entity.Extent{Offset: r.Offset, Length: int64(r.Length)})
		}
		return nil
	}
	return a.take(*last)
}

// take hands plan pl on, unless its keys, recomputed from its refs, pass K:
// then each of its files is refused with the count, its extents left Dirty,
// and the pass goes on with the plans after it, its files' included: a failed
// block holds back no other block (RFC 8 §6.3 O5, §6.8). A plan that carries
// a chunk is put and committed, and a failed attempt fails its files alike;
// one that carries none is the zero-ref commit, which records no intent and
// puts nothing.
//
// decision: Carve ends a stretch before any chunk whose commit could pass K,
// so a plan over K is reachable only through a bug in Carve or the fold, which
// would plan the chunk alone and the commit could never apply. The check
// guards against that bug, refusing the plan before its intent rather than on
// every commit. Withdraw it when the fold's Add gains the error that reports
// such a chunk.
func (a *assembly) take(pl carver.BlockPlan) error {
	if n := planKeys(pl, a.budget); n > a.budget.K {
		a.taking(pl)
		a.tally.retry(stateAssemble)
		a.failed.add(pl, fmt.Errorf("%w: %d refs commit %d keys, over K %d", errOverK, len(pl.Refs), n, a.budget.K))
		return nil
	}
	if a.planned != nil {
		if err := a.planned(pl); err != nil {
			return err
		}
	}
	a.taking(pl)
	err := a.land(pl)
	a.failed.add(pl, err)
	// A put the pass's end cut in the syncer's queue ends the pass with it:
	// every later state would fail on the ended context, and that failure is
	// the same wait's, which no file's count takes.
	if errors.Is(err, errQueued) {
		return err
	}
	return nil
}

// taking records pl's refs as taken, whatever its end.
func (a *assembly) taking(pl carver.BlockPlan) {
	for _, r := range pl.Refs {
		a.taken[r.File] = append(a.taken[r.File], entity.Extent{Offset: r.Offset, Length: int64(r.Length)})
	}
}

// hold records extent e of file f as left Dirty by rule, for a later pass.
func (a *assembly) hold(f entity.FileID, e entity.Extent) {
	a.held[f] = append(a.held[f], e)
}

// failures is each file's first failure in a pass, a throttled put's
// replaced by any other.
type failures map[entity.FileID]error

// add records err, when set, against each file of pl.
//
// decision: a file whose plans failed both ways is Retry, not Throttled: a
// throttled put is no failed pass (RFC 8 §6.3 O6), but a refusal or a failed
// put in the same pass is one, and counts toward the file's five. Keep the
// throttled answer only if a full queue is seen to count against files that
// failed for it alone.
func (f failures) add(pl carver.BlockPlan, err error) {
	for _, r := range pl.Refs {
		f.set(r.File, err)
	}
}

// set records err, when set, against file id.
func (f failures) set(id entity.FileID, err error) {
	if err == nil {
		return
	}
	if prev, ok := f[id]; !ok || errors.Is(prev, remote.ErrThrottled) && !errors.Is(err, remote.ErrThrottled) {
		f[id] = err
	}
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
