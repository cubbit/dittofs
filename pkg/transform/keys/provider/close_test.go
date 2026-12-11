package provider

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// Close zeroes every key the cache held, keeps no namespace's records, and
// every later call that serves, wraps, writes or checks a key refuses with
// ErrClosed; a load or a commit under way when Close ran caches nothing. A
// Close that drops the keys without clearing them, a call that still serves
// or wraps, or a load or commit that installs a set after Close, fails here.
// No failure prints a key's bytes.
func TestCloseClearsTheCacheAndRefusesLaterCalls(t *testing.T) {
	prof.Watch(t, prof.Options{})
	ctx := context.Background()

	f := newWriterFixture(t, keystest.NewRecords(), Deps{Store: testStore})
	ns := entity.NewNamespaceID()
	if err := f.p.CreateKeys(ctx, ns, true); err != nil {
		t.Fatalf("CreateKeys: %v", err)
	}
	if err := f.p.Open(ctx, ns); err != nil {
		t.Fatalf("Open: %v", err)
	}
	dataKey, err := f.p.Current(ctx, ns, keys.KindDataKey)
	if err != nil {
		t.Fatalf("Current of the data key: %v", err)
	}
	cached := make(map[slot][]byte)
	f.p.cache.mu.RLock()
	for s, e := range f.p.cache.sets[ns] {
		if e.key != nil {
			cached[s] = e.key // the cache's own slice, which Close must zero
		}
	}
	f.p.cache.mu.RUnlock()
	if len(cached) == 0 {
		t.Fatal("Open cached no key, so Close would have nothing to clear")
	}

	f.p.Close()

	for s, k := range cached {
		if !bytes.Equal(k, make([]byte, len(k))) {
			t.Errorf("cached %s %x is not zeroed after Close", s.kind, s.id)
		}
	}
	if n := len(f.p.cache.sets); n != 0 {
		t.Errorf("cache holds %d namespaces after Close, want 0", n)
	}

	_, curErr := f.p.Current(ctx, ns, keys.KindDataKey)
	got, getErr := f.p.Get(ctx, dataKey)
	_, rotErr := f.p.RotateDataKey(ctx, ns)
	salKey, salWrap, salErr := f.p.WrapSalvageKey(ctx, []byte("journal-1/tag-1"))
	_, escErr := f.p.VerifyEscrow(ctx, nil)
	if got != nil {
		t.Errorf("Get after Close returned a key of %d bytes, want none", len(got))
	}
	if salKey != nil || salWrap != nil {
		t.Errorf("WrapSalvageKey after Close returned a key of %d bytes and a wrap of %d, want neither", len(salKey), len(salWrap))
	}
	for _, c := range []struct {
		name string
		err  error
	}{
		{"Open", f.p.Open(ctx, ns)},
		{"Current", curErr},
		{"Get", getErr},
		{"CreateKeys", f.p.CreateKeys(ctx, entity.NewNamespaceID(), true)},
		{"RotateDataKey", rotErr},
		{"RotateMasterKey", f.p.RotateMasterKey(ctx)},
		{"WrapSalvageKey", salErr},
		{"ClearAheadKeysObject", f.p.ClearAheadKeysObject(ctx, ns)},
		{"VerifyEscrow", escErr},
		{"Reconfigure", f.p.Reconfigure(ctx, f.cfg)},
		{"Run", f.p.Run(ctx)},
	} {
		if !errors.Is(c.err, ErrClosed) {
			t.Errorf("%s after Close = %v, want ErrClosed", c.name, c.err)
		}
	}

	// A load and a commit that began before Close reach the cache after it:
	// called past the refusal at entry, neither installs a set.
	if _, err := f.p.load(ctx, ns); !errors.Is(err, ErrClosed) {
		t.Errorf("a load finishing after Close = %v, want ErrClosed", err)
	}
	if n := len(f.p.cache.sets); n != 0 {
		t.Errorf("cache holds %d namespaces after a load finished past Close, want 0", n)
	}
	if err := f.p.commit(ctx, ns, func(seq uint64, _ []Row) (uint64, []Row, error) { return seq, nil, nil }); err != nil {
		t.Errorf("a commit finishing after Close = %v, want its Update's nil", err)
	}
	if n := len(f.p.cache.sets); n != 0 {
		t.Errorf("cache holds %d namespaces after a commit finished past Close, want 0", n)
	}
}
