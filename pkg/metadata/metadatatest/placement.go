package metadatatest

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// The shard record's layout PlaceShard writes: the store's shard codec at
// its version naming the primary's journal, and the empty value of a share's
// shard row.
const (
	shardRecordV2 = 2
	emptyV1       = 1
)

// PlaceShard writes, behind s, shard as one of share's shards and its record
// as naming the journal identity journal, keeping the incarnation and grace
// instance s holds for it, in one transaction on db, the kv.KV under s. A
// shard s already lists for share is only renamed.
//
// decision: no store call writes a shard's journal identity, since a share is
// created naming none until the control plane places it, so a test placing a
// share on a device, or giving one share a second shard, writes the records'
// bytes in the store's layout: encodeShard's record under shardKey, and the
// share's shard row. A change to either layout changes this file too. A store
// that reads them back through Shard and Tags checks that layout. Replace it
// with the placement's own call once one exists.
func PlaceShard(
	ctx context.Context,
	db kv.KV,
	s *metadata.Store,
	share entity.ShareID,
	shard entity.ShardID,
	journal [16]byte,
) error {
	sh, err := s.Shard(ctx, shard)
	if err != nil {
		return err
	}

	record := codec.NewWriter(shardRecordV2).
		Uint64(sh.Incarnation).
		Uint64(sh.GraceInstance).
		Fixed(journal[:]).
		Encode()
	row := keys.Uint64(append(keys.ID([]byte{keys.KindS}, share[:]), keys.SShs), uint64(shard))

	return db.Update(ctx, func(tx kv.Txn) error {
		if err := tx.Set(row, codec.NewWriter(emptyV1).Encode()); err != nil {
			return err
		}

		return tx.Set(keys.Uint64([]byte{keys.KindSH}, uint64(shard)), record)
	})
}
