package metadatatest

import (
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
)

// WriteActive replaces the installation record's active versions with
// active, as raw bytes through db. No call raises a version at run time, so
// a test raises or lowers one by writing the record. Unlike the suite's
// cases, it writes a key directly.
func WriteActive(tb testing.TB, db kv.KV, active map[entity.Format]uint32) {
	tb.Helper()

	st, err := metadata.Open(context.Background(), db)
	if err != nil {
		tb.Fatal(err)
	}
	in, err := st.Installation(context.Background())
	if err != nil {
		tb.Fatal(err)
	}
	old := len(in.Active)

	w := codec.NewWriter(0).Len(len(active))
	for _, f := range slices.Sorted(maps.Keys(active)) {
		w.Uint8(uint8(f)).Uint32(active[f])
	}

	key := []byte{keys.KindIN}
	err = db.Update(context.Background(), func(tx kv.Txn) error {
		b, err := tx.Get(key)
		if err != nil {
			return err
		}
		prefix, err := installationPrefix(b, old)
		if err != nil {
			return err
		}
		return tx.Set(key, append(prefix, w.Encode()[1:]...))
	})
	if err != nil {
		tb.Fatal(err)
	}
}

// installationPrefix returns the installation record without its trailing
// active-version map of n entries, so a test write replaces that map rather
// than appending to it. The record was encoded by metadata.Init: the map is
// its last field, a uvarint count followed by five bytes per entry.
func installationPrefix(b []byte, n int) ([]byte, error) {
	var count [binary.MaxVarintLen64]byte
	cl := binary.PutUvarint(count[:], uint64(n))
	entries := 5 * n
	if len(b) < cl+entries {
		return nil, errors.New("installation record is shorter than its active-version map")
	}
	p := len(b) - cl - entries
	if got, k := binary.Uvarint(b[p : p+cl]); k != cl || int(got) != n {
		return nil, errors.New("installation record does not end in its active-version map")
	}
	return slices.Clip(b[:p]), nil
}

// WriteActiveRaw replaces the installation record's active versions with
// raw, which need not decode. The record must hold none yet, as Init writes
// it when called without InitialActive: the active versions are its last
// field, and their empty count its last byte.
func WriteActiveRaw(tb testing.TB, db kv.KV, raw []byte) {
	tb.Helper()

	key := []byte{keys.KindIN}

	err := db.Update(context.Background(), func(tx kv.Txn) error {
		b, err := tx.Get(key)
		if err != nil {
			return err
		}

		if len(b) == 0 || b[len(b)-1] != 0 {
			return errors.New("the installation record holds active versions already")
		}

		return tx.Set(key, append(slices.Clip(b[:len(b)-1]), raw...))
	})
	if err != nil {
		tb.Fatal(err)
	}
}
