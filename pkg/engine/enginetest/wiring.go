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

// composeOffload builds the offload wiring for the process starting, over
// one store configuration: the empty chain over the fixture's provider. The
// first start also backfills each namespace's encrypts, as the node's start
// does, and gives each a chunk-ID key; later starts read and write nothing,
// so a row's store faults and counts see no write of the wiring's.
//
// decision: the fixture's one store configuration has the empty chain, so
// its namespaces, created without encrypts and backfilled false, encrypt
// nothing and the provider holds chunk-ID keys alone. A row that needs an
// encrypting namespace needs a second configuration, which no row asks yet.
//
// ponytail: keys and encrypts are given at the first start and at
// RestartWithFreshKeys only, so a namespace a row creates later has neither
// and the wiring refuses it. Give them at the namespace's create once a row
// offloads such a namespace.
func (f *Fixture) composeOffload(ctx context.Context) {
	f.t.Helper()
	if f.wiring.mem == nil {
		cp := f.FS.Store.ControlPlane()
		n, ok, err := cp.Namespace(ctx, f.Share.Namespace)
		if err != nil || !ok {
			f.t.Fatalf("fixture: read namespace %s: %v, found %v", f.Share.Namespace, err, ok)
		}
		f.wiring.scope = n.Store
		if err := content.BackfillEncrypts(ctx, cp, f.logger); err != nil {
			f.t.Fatalf("fixture: backfill encrypts: %v", err)
		}
		f.giveKeys(ctx, keystest.NewMemory())
	}
	o, err := content.NewOffload(ctx, content.Params{Store: f.FS.Store, Logger: f.logger},
		[]content.StoreConfig{{Scope: f.wiring.scope, Keys: &f.wiring.keys}}, Target)
	if err != nil {
		f.t.Fatalf("fixture: offload wiring: %v", err)
	}
	f.Offload = o
}

// giveKeys gives mem a fresh chunk-ID key for every namespace of the store,
// with its key record current in the fixture's store as a provider writes
// it, and makes mem the provider in force.
func (f *Fixture) giveKeys(ctx context.Context, mem *keystest.Memory) {
	f.t.Helper()
	for n, err := range f.FS.Store.ControlPlane().Namespaces(ctx, entity.NamespaceID{}) {
		if err != nil {
			f.t.Fatalf("fixture: list the namespaces: %v", err)
		}
		key := make([]byte, chunkIDKeyLen)
		_, _ = rand.Read(key) // crypto/rand.Read never fails
		recordKey(f.t, f.FS.Store.KeyRecords(), mem.Give(n.ID, keys.KindChunkIDKey, rand.Text(), key), "current")
	}
	f.wiring.use(mem)
}

// RestartWithFreshKeys stops the process cleanly and starts a new one over
// the same metadata store, journal directory and remote store, its store
// configuration's provider a new in-memory one, holding fresh keys alone.
func (f *Fixture) RestartWithFreshKeys() {
	f.t.Helper()
	f.stop(true)
	f.giveKeys(f.t.Context(), keystest.NewMemory())
	f.start()
}

// WrapKeys wraps the chain's provider in wrap, a test's fault wrapper, from
// the next call on, in the running process and every later one; a nil wrap
// removes it.
func (f *Fixture) WrapKeys(wrap func(keys.Provider) keys.Provider) {
	f.wiring.wrap = wrap
	f.wiring.use(f.wiring.mem)
}
