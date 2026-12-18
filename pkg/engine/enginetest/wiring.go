package enginetest

import (
	"context"
	"crypto/rand"
	"sync/atomic"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// Target is the carver's chunking target the fixture composes it at, RFC 13
// Appendix B's 256 KiB.
const Target = 256 << 10

// chunkIDKeyLen is a chunk-ID key's length (RFC 2 §4.1).
const chunkIDKeyLen = 32

// swapKeys is the provider the fixture hands the wiring's one store
// configuration: each call reads the provider in force now, the fixture's
// in-memory one under WrapKeys's wrapper when one is set, so a wrap reaches
// the running wiring with no restart. It answers nothing itself.
type swapKeys struct{ p atomic.Pointer[keys.Provider] }

func (s *swapKeys) Current(ctx context.Context, ns entity.NamespaceID, kind string) (keys.MaterialID, error) {
	return (*s.p.Load()).Current(ctx, ns, kind)
}

func (s *swapKeys) Get(ctx context.Context, id keys.MaterialID) ([]byte, error) {
	return (*s.p.Load()).Get(ctx, id)
}

// wiring is the fixture's offload wiring state: the in-memory provider of
// its one store configuration, the provider handed to the wiring, and the
// wrapper WrapKeys set.
type wiring struct {
	mem   *keystest.Memory
	keys  swapKeys
	wrap  func(keys.Provider) keys.Provider
	scope [16]byte // the store configuration every fixture namespace names
}

// use makes mem the provider in force, under the wrapper if one is set.
func (w *wiring) use(mem *keystest.Memory) {
	w.mem = mem
	var p keys.Provider = mem
	if w.wrap != nil {
		p = w.wrap(mem)
	}
	w.keys.p.Store(&p)
}

// composeOffload builds the offload wiring for the process starting: each
// namespace's encrypts backfilled as the node's start does, a chunk-ID key
// given to each namespace the provider holds none for, and the wiring over
// one store configuration, the empty chain over the fixture's provider.
//
// decision: the fixture's one store configuration has the empty chain, so
// its namespaces, created without encrypts and backfilled false, encrypt
// nothing and the provider holds chunk-ID keys alone. A row that needs an
// encrypting namespace needs a second configuration, which no row asks yet.
//
// ponytail: keys and encrypts are given at each start, so a namespace a row
// creates after the start has neither until the next one. Give them at the
// namespace's create once a row creates one and offloads it before a restart.
func (f *Fixture) composeOffload(ctx context.Context) {
	f.t.Helper()
	cp := f.FS.Store.ControlPlane()
	if f.wiring.mem == nil {
		n, ok, err := cp.Namespace(ctx, f.Share.Namespace)
		if err != nil || !ok {
			f.t.Fatalf("fixture: read namespace %s: %v, found %v", f.Share.Namespace, err, ok)
		}
		f.wiring.scope = n.Store
		f.wiring.use(keystest.NewMemory())
	}
	if err := content.BackfillEncrypts(ctx, cp, f.logger); err != nil {
		f.t.Fatalf("fixture: backfill encrypts: %v", err)
	}
	for n, err := range cp.Namespaces(ctx, entity.NamespaceID{}) {
		if err != nil {
			f.t.Fatalf("fixture: list the namespaces: %v", err)
		}
		if _, err := f.wiring.mem.Current(ctx, n.ID, keys.KindChunkIDKey); err == nil {
			continue
		}
		key := make([]byte, chunkIDKeyLen)
		_, _ = rand.Read(key) // crypto/rand.Read never fails
		f.wiring.mem.Give(n.ID, keys.KindChunkIDKey, rand.Text(), key)
	}
	o, err := content.NewOffload(ctx, content.Params{
		Store:   f.FS.Store,
		Logger:  f.logger,
		Configs: []content.StoreConfig{{Scope: f.wiring.scope, Keys: &f.wiring.keys}},
	}, Target)
	if err != nil {
		f.t.Fatalf("fixture: offload wiring: %v", err)
	}
	f.Offload = o
}

// RestartWithFreshKeys stops the process cleanly and starts a new one over
// the same metadata store, journal directory and remote store, its store
// configuration's provider a new in-memory one, holding fresh keys alone.
func (f *Fixture) RestartWithFreshKeys() {
	f.t.Helper()
	f.stop(true)
	f.wiring.use(keystest.NewMemory())
	f.start()
}

// WrapKeys wraps the chain's provider in wrap, a test's fault wrapper, from
// the next call on, in the running process and every later one; a nil wrap
// removes it.
func (f *Fixture) WrapKeys(wrap func(keys.Provider) keys.Provider) {
	f.wiring.wrap = wrap
	f.wiring.use(f.wiring.mem)
}
