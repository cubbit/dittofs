//go:build foundationdb

package metadata

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv/fdbkvtest"
)

// The floor and the per-item counts on FoundationDB, skipped by
// fdbkvtest.Open where no cluster runs.
func TestKeyFloorFDB(t *testing.T) {
	runKeyFloor(t, func(tb testing.TB) kv.KV { return fdbkvtest.Open(tb, fdbkv.Options{}) })
}
