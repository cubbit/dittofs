//go:build foundationdb

package metadata

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv/fdbkvtest"
)

func init() {
	locationBackends = append(locationBackends, struct {
		name string
		open contentFixOpener
	}{"foundationdb", func(t testing.TB, wrap func(kv.KV) kv.KV) *cfix {
		clk := &clock{t: time.Unix(1_800_000_000, 0)}
		return newContentFixOver(t, fdbkvtest.Open(t, fdbkv.Options{Clock: clk.now}), clk, wrap)
	}})
}
