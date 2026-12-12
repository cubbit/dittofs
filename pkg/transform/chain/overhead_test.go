package chain_test

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/lz4"
	_ "github.com/cubbit/dittofs/pkg/transform/compress/zstd"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The chain's overhead over every shipped transform, MaxDecodeLen(n) - n,
// never shrinks as n grows from 1 to the ceiling chunk maximum, so the
// overhead at Max bounds every shorter chunk's, as the syncer's largest
// encoded block counts it (RFC 5 §3.1): every n up to denseOverhead, then
// every step of sampledOverhead to the ceiling.
func TestShippedChainOverheadNeverShrinks(t *testing.T) {
	prof.Watch(t, prof.Options{})
	const (
		ceiling         = 16 << 20 // the ceiling Max, RFC 2 §3.2
		denseOverhead   = 4096
		sampledOverhead = 4093 // odd, so the samples meet no power of two in step
	)
	var ns []int
	for n := 1; n <= denseOverhead; n++ {
		ns = append(ns, n)
	}
	for n := denseOverhead + sampledOverhead; n < ceiling; n += sampledOverhead {
		ns = append(ns, n)
	}
	ns = append(ns, ceiling)
	got, err := chain.Process().MaxDecodeLens(context.Background(), keystest.NewMemory(), ns...)
	if err != nil {
		t.Fatalf("MaxDecodeLens over the shipped transforms: %v", err)
	}
	for i := 1; i < len(ns); i++ {
		if a, b := got[i-1]-ns[i-1], got[i]-ns[i]; b < a {
			t.Fatalf("MaxDecodeLen(%d) - %d = %d, below MaxDecodeLen(%d) - %d = %d", ns[i], ns[i], b, ns[i-1], ns[i-1], a)
		}
	}
	// aesgcm's 30 bytes and longest key ID, 255, beside the envelope's 8.
	const encryptOverhead = 293
	if got[0]-ns[0] < encryptOverhead {
		t.Errorf("MaxDecodeLen(1) - 1 = %d, below the encrypt stage's %d: a shipped transform is not registered, so the row checks less than it says", got[0]-ns[0], encryptOverhead)
	}
}
