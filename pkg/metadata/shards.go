package metadata

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

// Shard reads a shard's record: its incarnation and grace instance, which
// the start passes on to the shard's recovery. A shard never raised reads
// as zero in both.
func (s *Store) Shard(ctx context.Context, id entity.ShardID) (sh entity.Shard, err error) {
	err = s.kv.View(ctx, func(r kv.Reader) (err error) {
		sh, err = shardIn(r, id)
		return err
	})
	return sh, err
}

func shardIn(r kv.Reader, id entity.ShardID) (entity.Shard, error) {
	b, ok, err := get(r, shardKey(uint64(id)))
	if err != nil || !ok {
		return entity.Shard{ID: id}, err
	}
	return decodeShard(id, b)
}

// shardV2 is the shard record's layout with its primary's journal identity
// after the grace instance; a version 1 record reads as naming the zero
// identity.
//
// decision: version 2 is written, and version 1 only read, under store
// format 1, which is not raised, as markedV2 is: no release has written
// format 1, so no older reader of it can meet version 2.
const shardV2 = 2

func encodeShard(sh entity.Shard) []byte {
	return codec.NewWriter(shardV2).Uint64(sh.Incarnation).Uint64(sh.GraceInstance).Fixed(sh.Journal[:]).Encode()
}

// decodeShard reads a shard record's value, at either version; its ID is its
// key's.
func decodeShard(id entity.ShardID, b []byte) (entity.Shard, error) {
	r, ver, err := codec.NewReader(b, v1, shardV2)
	if err != nil {
		return entity.Shard{}, err
	}
	sh := entity.Shard{ID: id, Incarnation: r.Uint64(), GraceInstance: r.Uint64()}
	if ver >= shardV2 {
		copy(sh.Journal[:], r.Fixed(len(sh.Journal)))
	}
	return sh, r.Done()
}
