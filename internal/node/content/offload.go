package content

import (
	"context"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"sync"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/assembler"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// StoreConfig is one store configuration as the offload wiring takes it:
// the stores it holds, the provider of its material and its chain (RFC 5
// §3.2). A namespace reaches it through its record's Store, which names the
// configuration's Scope.
type StoreConfig struct {
	// Scope is the configuration's scope ID, as a namespace record's Store
	// names it.
	Scope [16]byte
	// Store answers the codec a put of ns into store is built on, nil when
	// store is not one of the configuration's stores: a codec serves one
	// namespace, under its keys and its names' scope. A nil Store holds no
	// store.
	Store func(ns entity.NamespaceID, store syncer.StoreID) *codec.Store
	// Keys is the configuration's material provider, one per configuration.
	Keys keys.Provider
	// Transforms and Require are the configuration's chain.
	Transforms []transform.Config
	Require    []string
}

// keyLen is the length of a chunk-ID and a chunking key (RFC 2 §4.1).
const keyLen = 32

// Offload is the offload path's content wiring: the carver, the chain, the
// material and the puts, each answering a namespace from its own store
// configuration, never from another's (RFC 5 §3.2, §2.5).
type Offload struct {
	Carver   Carver
	Chain    Chain
	Material Material
	Puts     Puts
}

// NewOffload builds the offload wiring over p.Store's namespace records and
// configs, one chain per configuration over its provider, the carver
// cutting at target. It reads nothing: a namespace is resolved at its first
// call. Compose does not call it, so a node builds none of it.
func NewOffload(ctx context.Context, p Params, configs []StoreConfig, target int) (*Offload, error) {
	if err := carve.CheckTarget(target); err != nil {
		return nil, err
	}
	log := p.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &resolver{cp: p.Store.ControlPlane(), configs: map[[16]byte]*config{}, cache: map[entity.NamespaceID]binding{}}
	for _, sc := range configs {
		if _, dup := r.configs[sc.Scope]; dup {
			return nil, fmt.Errorf("content: store configuration %x given twice", sc.Scope)
		}
		// ponytail: the chain records into noRecorder, so RFC 5 §6's
		// transform series of the offload path go nowhere. Pass the node's
		// Recorder in once the node composes the offload wiring.
		c, err := chain.NewChain(ctx, sc.Transforms, sc.Keys, chain.Deps{
			Logger: log, Recorder: noRecorder{}, Require: sc.Require, Encrypts: r.encrypts,
		})
		if err != nil {
			return nil, fmt.Errorf("content: the chain of store configuration %x: %w", sc.Scope, err)
		}
		r.configs[sc.Scope] = &config{StoreConfig: sc, chain: c}
	}
	return &Offload{Carver{r, target}, Chain{r}, Material{r}, Puts{r}}, nil
}

// config is a store configuration with its chain built.
type config struct {
	StoreConfig
	chain transform.Chain
}

// binding is a namespace's configuration and whether it encrypts, both
// bound at its creation (RFC 5 §3.2).
type binding struct {
	cfg      *config
	encrypts bool
}

// resolver looks a namespace's configuration up through its record's Store
// and caches it by namespace. Only a resolved namespace is cached: a read
// that fails, or a namespace refused, is looked up again by its next call.
//
// ponytail: the cache keeps a namespace for the process's life, a dropped
// one's too. Drop its entry when the namespace is dropped, once the node
// composes the wiring and namespaces are dropped under it.
type resolver struct {
	cp      metadata.ControlPlane
	configs map[[16]byte]*config

	mu    sync.Mutex
	cache map[entity.NamespaceID]binding
}

func (r *resolver) cached(ns entity.NamespaceID) (binding, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.cache[ns]
	return v, ok
}

// resolve is ns's configuration: read from its record, its store's
// configuration among those the wiring was given. A namespace with no record,
// no encrypts, or whose store names no configuration given is refused naming
// it, never answered from another configuration.
func (r *resolver) resolve(ctx context.Context, ns entity.NamespaceID) (binding, error) {
	if v, ok := r.cached(ns); ok {
		return v, nil
	}
	n, ok, err := r.cp.Namespace(ctx, ns)
	switch {
	case err != nil:
		return binding{}, fmt.Errorf("content: read namespace %s: %w", ns, err)
	case !ok:
		return binding{}, fmt.Errorf("content: namespace %s has no record", ns)
	}
	cfg, ok := r.configs[n.Store]
	if !ok {
		return binding{}, fmt.Errorf("content: namespace %s names store configuration %x, which the wiring was not given", ns, n.Store)
	}
	enc, gone, err := readEncrypts(ctx, r.cp, ns)
	switch {
	case err != nil:
		return binding{}, fmt.Errorf("content: namespace %s: %w", ns, err)
	case gone:
		return binding{}, fmt.Errorf("content: namespace %s has no record", ns)
	}
	v := binding{cfg: cfg, encrypts: enc}
	r.mu.Lock()
	r.cache[ns] = v
	r.mu.Unlock()
	return v, nil
}

// encrypts is the chains' Deps.Encrypts: whether ns encrypts, as its
// resolution read it. A namespace not resolved is answered as encrypting,
// failing closed; every call through the wiring resolves it first.
func (r *resolver) encrypts(ns entity.NamespaceID) bool {
	v, ok := r.cached(ns)
	return !ok || v.encrypts
}

// Carver is the carver's settings per namespace, under its configuration's
// keys.
type Carver struct {
	r      *resolver
	target int
}

// Settings is ns's carver settings: the wiring's target, whether ns
// encrypts, and the chunking and chunk-ID keys its configuration's provider
// holds as current for it; the chunking key only when ns encrypts.
func (c Carver) Settings(ctx context.Context, ns entity.NamespaceID) (carver.Settings, error) {
	v, err := c.r.resolve(ctx, ns)
	if err != nil {
		return carver.Settings{}, err
	}
	idKey, err := key(ctx, v.cfg.Keys, ns, keys.KindChunkIDKey)
	if err != nil {
		return carver.Settings{}, err
	}
	var chunking [keyLen]byte
	if v.encrypts {
		if chunking, err = key(ctx, v.cfg.Keys, ns, keys.KindChunkingKey); err != nil {
			return carver.Settings{}, err
		}
	}
	return carve.NewSettings(c.target, v.encrypts, chunking, idKey)
}

// Cut is carve.Cut, the carver's cut of one stretch (RFC 2 §3).
func (Carver) Cut(r io.Reader, base int64, s carver.Settings, buf []byte, realEnd bool,
	emit func(carver.Chunk, []byte) error) (int64, error) {
	return carve.Cut(r, base, s, buf, realEnd, emit)
}

// ChunkID is carve.ChunkID, a chunk's ID under s.
func (Carver) ChunkID(s carver.Settings, p []byte) entity.ChunkHash { return carve.ChunkID(s, p) }

// BlockName is carve.BlockName, a block's name minted from its put attempt.
func (Carver) BlockName(scope entity.NamespaceID, nonce [16]byte, chain [32]byte, ids []entity.ChunkHash) entity.BlockName {
	return carve.BlockName(scope, nonce, chain, ids)
}

// NewFold is the block assembler's fold for one pass (RFC 2 §5).
func (Carver) NewFold(c carver.AssemblerConfig) (offload.Fold, error) {
	f, err := assembler.New(c)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// key is the content of the current material of kind for ns at p.
func key(ctx context.Context, p keys.Provider, ns entity.NamespaceID, kind string) ([keyLen]byte, error) {
	id, err := p.Current(ctx, ns, kind)
	if err != nil {
		return [keyLen]byte{}, fmt.Errorf("content: namespace %s's %s: %w", ns, kind, err)
	}
	b, err := p.Get(ctx, id)
	if err != nil {
		return [keyLen]byte{}, fmt.Errorf("content: namespace %s's %s: %w", ns, kind, err)
	}
	if len(b) != keyLen {
		return [keyLen]byte{}, fmt.Errorf("content: namespace %s's %s holds %d bytes, want %d", ns, kind, len(b), keyLen)
	}
	return [keyLen]byte(b), nil
}

// Chain pins the chain of a namespace's configuration.
type Chain struct{ r *resolver }

// Pin pins ns's configuration's chain for one block.
func (c Chain) Pin(ctx context.Context, ns entity.NamespaceID) (transform.Attempt, error) {
	v, err := c.r.resolve(ctx, ns)
	if err != nil {
		return nil, err
	}
	return v.cfg.chain.Pin(ctx, ns)
}

// Material reads a namespace's current material from its configuration's
// provider.
type Material struct{ r *resolver }

// Current is ns's current material of kind, from its configuration's
// provider, its error unchanged.
func (m Material) Current(ctx context.Context, ns entity.NamespaceID, kind string) (keys.MaterialID, error) {
	v, err := m.r.resolve(ctx, ns)
	if err != nil {
		return keys.MaterialID{}, err
	}
	return v.cfg.Keys.Current(ctx, ns, kind)
}

// Puts builds a block's put into one of its namespace's configuration's
// stores.
type Puts struct{ r *resolver }

// The wiring's values are the ports an offload pass runs over.
var (
	_ offload.Carver   = Carver{}
	_ offload.Chain    = Chain{}
	_ offload.Material = Material{}
	_ offload.Puts     = Puts{}
)

// NewPut builds the put of block name into store for ns, under pin. It does
// no I/O: ns must have been resolved, as the Pin that made pin resolves it,
// and a store the configuration does not answer for ns is refused naming
// both, so no namespace's blocks reach another
// configuration's store or another namespace's codec.
func (p Puts) NewPut(ns entity.NamespaceID, store syncer.StoreID, name remote.Name, nonce [16]byte,
	pin transform.Attempt, src iter.Seq2[remote.Chunk, error]) (offload.Put, error) {
	v, ok := p.r.cached(ns)
	if !ok {
		return nil, fmt.Errorf("content: namespace %s is not resolved: pin its chain before a put", ns)
	}
	var s *codec.Store
	if v.cfg.Store != nil {
		s = v.cfg.Store(ns, store)
	}
	if s == nil {
		return nil, fmt.Errorf("content: store configuration %x has no store %d for namespace %s", v.cfg.Scope, store, ns)
	}
	return s.NewPut(name, nonce, pin, src), nil
}
