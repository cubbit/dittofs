package offload

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// nonceLen is a put attempt's nonce, RFC 2 §4.2's 16 bytes.
const nonceLen = 16

// intendTries is how many times a block's put intent is tried before its
// attempt is abandoned.
//
// ponytail: a fixed count of tries back to back, with no pause and no
// deadline; and a try whose reply was lost leaves the intent recorded, so the
// next is refused as already recorded and the attempt is abandoned unput.
// Bound the tries by the metadata deadline on the clock once the pipeline's
// states carry deadlines, and take an intent found recorded under this
// attempt's name as recorded.
const intendTries = 3

// errNamespaceMoved refuses a plan whose captured namespace is no longer the
// share's write namespace.
var errNamespaceMoved = errors.New("offload: the share's write namespace moved since the capture")

// attempt is one plan's Intent and Put (RFC 8 §6.3, §6.6): every refusal
// comes before the intent, then one Upload, whose retries are the syncer's
// alone. A failed attempt leaves its content Dirty, and the next pass mints a
// new name.
//
// ponytail: an abandoned attempt's intent, once recorded, is left for the
// shard's epoch to supersede; and a stored block's attempt ends here too, its
// pin released and its content left Dirty, since nothing commits it yet.
// Abandon the intent at once through the store, and hold the pin to the
// commit, once the pass commits its blocks.
func attempt(ctx context.Context, d Deps, p Pass, offers map[journal.FileID]journal.Offer, pl carver.BlockPlan) error {
	// decision: the captured namespace alone is compared, never its chunk-ID
	// key, since a namespace's chunk-ID key is fixed for its life (RFC 5
	// Appendix B.2): the namespace decides the key every chunk ID of the
	// pass was computed under. Compare the key too if a chunk-ID key is ever
	// rotated.
	if ns := p.WriteNamespace(); ns != p.Namespace {
		return fmt.Errorf("%w: captured %s, now %s", errNamespaceMoved, p.Namespace, ns)
	}
	pin, err := d.Chain.Pin(ctx, p.Namespace)
	if err != nil {
		return fmt.Errorf("offload: pin namespace %s's chain: %w", p.Namespace, err)
	}
	defer pin.Release()
	// The pin reads only the kinds its transforms declare; the share's
	// current material includes its chunk-ID key (RFC 8 §10.4).
	if _, err := d.Material.Current(ctx, p.Namespace, keys.KindChunkIDKey); err != nil {
		return fmt.Errorf("offload: namespace %s's chunk-ID key: %w", p.Namespace, err)
	}
	var nonce [nonceLen]byte
	if _, err := io.ReadFull(d.Rand, nonce[:]); err != nil {
		return fmt.Errorf("offload: draw a block's nonce: %w", err)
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
		return fmt.Errorf("offload: the put of block %x: %w", name, err)
	}
	if err := intend(ctx, d, p, name); err != nil {
		return err
	}
	// A closure, not the method value put.Attempt: the declared-interfaces
	// check counts only a call as a use of a port's method.
	if err := p.Flow.Upload(ctx, remote.Name(name), size, func(ctx context.Context, m remote.Meter) error {
		return put.Attempt(ctx, m)
	}); err != nil {
		return fmt.Errorf("offload: put block %x: %w", name, err)
	}
	return nil
}

// intend durably records block name's put intent under the pass's epochs,
// tried in place up to intendTries times.
func intend(ctx context.Context, d Deps, p Pass, name entity.BlockName) error {
	var err error
	for range intendTries {
		if err = d.Store.Intend(ctx, p.Namespace, name, p.Intent); err == nil {
			return nil
		}
	}
	return fmt.Errorf("offload: record block %x's put intent, %d tries: %w", name, intendTries, err)
}
