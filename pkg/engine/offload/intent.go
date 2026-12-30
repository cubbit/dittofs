package offload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// nonceLen is a put attempt's nonce, RFC 2 §4.2's 16 bytes.
const nonceLen = 16

// intendTries is how many times a block's put intent is tried before its
// attempt is abandoned. A try whose reply was lost recorded the intent, and
// the store accepts the same intent again, so the next try succeeds.
//
// ponytail: a fixed count of tries back to back, with no pause, all within
// the metadata deadline. Pause between tries if a store is seen to refuse
// intents for longer than three tries take.
const intendTries = 3

// errQueued is a put the pass's end cut while it waited in the syncer's queue,
// before any worker ran it.
var errQueued = errors.New("offload: the put waited in the syncer's queue until the pass ended")

// errNamespaceMoved refuses a plan whose captured namespace is no longer the
// share's write namespace.
var errNamespaceMoved = errors.New("offload: the share's write namespace moved since the capture")

// attempt is one plan's Intent, Put and Commit (RFC 8 §6.3, §6.6): every
// refusal comes before the intent, then one Upload, whose retries are the
// syncer's alone, then the block's commit, the chain pinned throughout. An
// attempt that fails once its intent was tried is abandoned, its intent with
// it, and its content left Dirty, and the next pass mints a new name.
func attempt(ctx context.Context, d Deps, p Pass, offers map[journal.FileID]journal.Offer, a *assembly, pl carver.BlockPlan) error {
	// Each refusal before the intent is a failed try of the Intent state,
	// which RFC 8 §6.3 makes the namespace and material checks, the name's
	// minting and the record; only the record is timed. One deadline bounds
	// the whole state: the pin and the material check read the metadata
	// store on a key cache miss. The put and the commit keep the pass's
	// context.
	ictx, release := bounded(ctx, d.Clock, metadataDeadline, stateIntent)
	defer release()
	refused := func(err error) error {
		a.tally.retry(stateIntent)
		return past(ictx, err)
	}
	// decision: the captured namespace alone is compared, never its chunk-ID
	// key, since a namespace's chunk-ID key is fixed for its life (RFC 5
	// Appendix B.2): the namespace decides the key every chunk ID of the
	// pass was computed under. Compare the key too if a chunk-ID key is ever
	// rotated.
	if ns := p.WriteNamespace(); ns != p.Namespace {
		return refused(fmt.Errorf("%w: captured %s, now %s", errNamespaceMoved, p.Namespace, ns))
	}
	pin, err := d.Chain.Pin(ictx, p.Namespace)
	if err != nil {
		return refused(fmt.Errorf("offload: pin namespace %s's chain: %w", p.Namespace, err))
	}
	defer pin.Release()
	// The pin reads only the kinds its transforms declare; the share's
	// current material includes its chunk-ID key (RFC 8 §10.4).
	if _, err := d.Material.Current(ictx, p.Namespace, keys.KindChunkIDKey); err != nil {
		return refused(fmt.Errorf("offload: namespace %s's chunk-ID key: %w", p.Namespace, err))
	}
	var nonce [nonceLen]byte
	if _, err := io.ReadFull(d.Rand, nonce[:]); err != nil {
		return refused(fmt.Errorf("offload: draw a block's nonce: %w", err))
	}
	ids := make([]entity.ChunkHash, len(pl.Carried))
	size := p.HeaderCap // the block's largest encoded length, which the flow charges
	for i, c := range pl.Carried {
		ids[i] = c.Hash
		size += int64(pin.MaxEncodedLen(int(c.Length)))
	}
	name := d.Carver.BlockName(p.Namespace, nonce, pin.ID(), ids)
	put, err := d.Puts.NewPut(p.Namespace, p.Store, remote.Name(name), nonce, pin, source(d, p, offers, pl.Carried))
	if err != nil {
		return refused(fmt.Errorf("offload: the put of block %x: %w", name, err))
	}
	err = intend(ictx, d, p, a.tally, name)
	release()
	if err == nil {
		began := d.Clock.Now()
		// decision: the put takes the pass's context, with no deadline of the
		// pipeline's own. The syncer bounds each try once a worker runs it
		// (the throughput floor, the stall, trickle and first-byte rules, the
		// retry bound; RFC 3 §2.4), and the wait for a worker is bounded by
		// the run's deadline, the work queue's RunTimeout on the pass's
		// context, so a second bound here would only cut a healthy put on a
		// throttling or shared store. A put that reached a worker once and was
		// cut while it queued for a retry is no errQueued: it reached the
		// store.
		var started atomic.Bool // set on a syncer worker's goroutine
		// A closure, not the method value put.Attempt: the declared-interfaces
		// check counts only a call as a use of a port's method.
		err = p.Flow.Upload(ctx, remote.Name(name), size, func(ctx context.Context, m remote.Meter) error {
			started.Store(true)
			return put.Attempt(ctx, m)
		})
		if err != nil {
			a.tally.retry(statePut)
			if !started.Load() && ctx.Err() != nil {
				err = fmt.Errorf("%w: %w", errQueued, err)
			}
			err = fmt.Errorf("offload: put block %x: %w", name, err)
		}
		a.tally.observe(statePut, d.Clock.Now().Sub(began))
	}
	if err == nil {
		err = commit(ctx, d, p, offers, a, pl, name, put)
	}
	if err != nil {
		return abandon(ctx, d, p, a.tally, name, err)
	}
	return nil
}

// intend durably records block name's put intent under the pass's epochs,
// tried in place up to intendTries times, within ctx, the Intent state's
// bound.
func intend(ctx context.Context, d Deps, p Pass, t *PipelineStats, name entity.BlockName) error {
	began := d.Clock.Now()
	defer func() { t.observe(stateIntent, d.Clock.Now().Sub(began)) }()
	var err error
	for range intendTries {
		if err = d.Store.Intend(ctx, p.Namespace, name, p.Intent); err == nil {
			return nil
		}
		t.retry(stateIntent)
		if ctx.Err() != nil {
			break
		}
	}
	return fmt.Errorf("offload: record block %x's put intent: %w", name, past(ctx, err))
}
