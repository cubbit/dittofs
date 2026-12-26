package metadata

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

// The shard record's widths, read here independently of its codec.
const (
	shardVersionLen = 1
	shardUint64Len  = 8
	shardJournalLen = 16
	shardV1Len      = shardVersionLen + 2*shardUint64Len
	shardV2Len      = shardV1Len + shardJournalLen
)

// FuzzShardRecord decodes any value as a shard record. Nothing panics; a
// refusal is a named error; and a record it accepts is checked against the
// bytes on their own terms: a version 1 value of its two counters naming the
// zero journal, a version 2 value of the counters and the journal identity,
// each read big-endian at its offset, and the encoder writing it back with
// the same fields: at version 1 when it names the zero journal, else at
// version 2.
func FuzzShardRecord(f *testing.F) {
	// A record written before the journal identity existed, and one after.
	f.Add(codec.NewWriter(v1).Uint64(3).Uint64(2).Encode())
	f.Add(encodeShard(entity.Shard{Incarnation: 7, GraceInstance: 7, Journal: [16]byte{1, 2, 3}}))
	f.Add([]byte{shardV2})
	f.Add([]byte{})
	f.Add([]byte{shardV2 + 1})

	f.Fuzz(func(t *testing.T, value []byte) {
		sh, err := decodeShard(5, value)
		if err != nil {
			for _, named := range []error{codec.ErrVersion, codec.ErrTruncated, codec.ErrTrailing} {
				if errors.Is(err, named) {
					return
				}
			}
			t.Fatalf("value %x: unnamed error %v", value, err)
		}

		var want entity.Shard
		switch {
		case value[0] == v1 && len(value) == shardV1Len:
		case value[0] == shardV2 && len(value) == shardV2Len:
			copy(want.Journal[:], value[shardV1Len:])
		default:
			t.Fatalf("value %x of version %d and %d bytes accepted", value, value[0], len(value))
		}
		want.ID = 5
		want.Incarnation = binary.BigEndian.Uint64(value[shardVersionLen:])
		want.GraceInstance = binary.BigEndian.Uint64(value[shardVersionLen+shardUint64Len:])
		if sh != want {
			t.Fatalf("value %x decoded as %+v, want %+v", value, sh, want)
		}

		back := encodeShard(sh)
		wantVer, wantLen := byte(shardV2), shardV2Len
		if want.Journal == ([16]byte{}) {
			wantVer, wantLen = v1, shardV1Len
		}
		if back[0] != wantVer || len(back) != wantLen ||
			!bytes.Equal(back[shardVersionLen:shardV1Len], value[shardVersionLen:shardV1Len]) ||
			(wantVer == shardV2 && !bytes.Equal(back[shardV1Len:], want.Journal[:])) {
			t.Fatalf("value %x re-encoded as %x", value, back)
		}
	})
}
