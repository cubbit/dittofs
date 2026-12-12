// Package pool is the syncer's implementation: the two halves' worker pools
// behind the contract package syncer declares.
package pool

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// minMax is the floor of Config.Max: the per-worker Max is never less than
// the default chunk Max, 1 MiB (RFC 3 §2.2, RFC 2 §3.2).
const minMax = 1 << 20

// minBlockTarget and maxBlockTarget bound Config.BlockTarget: a block target is
// 1 MiB to 64 MiB (RFC 2 §5.2). They repeat carver.MinBlockTarget and
// MaxBlockTarget, which pool may not import; its tests set the bounds from
// carver's, so the two cannot drift apart unseen.
const (
	minBlockTarget = 1 << 20
	maxBlockTarget = 64 << 20
)

// errNotBuilt is what every call answers until its behaviour is written.
var errNotBuilt = errors.New("syncer: not built yet")

// Clock is the time the syncer reads, the subset of the node's one clock it
// uses: every window, bound and backoff it keeps is a difference of monotonic
// time (RFC 8 §2.1, RFC 3 §1.4).
type Clock interface {
	// Elapsed is the monotonic time since the clock's start.
	Elapsed() time.Duration

	// After is closed once d has elapsed.
	After(d time.Duration) <-chan struct{}
}

// Config is what New builds the syncer from. The two worker counts are its
// only settings (RFC 3 §2.10); every other field but Clock and Logger is a
// figure the caller derives at start (RFC 3 §2.2). New refuses an invalid
// value, and never replaces it with a default.
type Config struct {
	// UploadWorkers and FetchWorkers are upload_workers and fetch_workers,
	// each half's pool size, set apart (RFC 3 §1.2).
	UploadWorkers, FetchWorkers int

	// Max is the largest chunk Max of the namespaces served at start, floored
	// at 1 MiB by the caller.
	Max int64

	// MaxDecodeLen is MaxDecodeLen(Max) over every registered transform, so
	// never less than Max.
	MaxDecodeLen int64

	// HeaderCap is the block format's header cap: the largest header the
	// codec writes, its fixed fields, MaxChunks index entries and one census
	// entry per transform stage at its longest (RFC 3 §2.2). Set it from
	// codec.WriteHeaderLen(v), not MaxHeaderLen, the read cap.
	HeaderCap int64

	// BlockTarget is the largest block target any served namespace has
	// used, not only its current one: a target lowered with no migration
	// leaves its older, larger blocks in place.
	BlockTarget int64

	// MaxChunks is the block format's cap on the chunks one block carries,
	// its count cap N (RFC 2 §5, P4): at least the largest any served
	// namespace uses, never one namespace's smaller setting.
	MaxChunks int

	Clock  Clock
	Logger *slog.Logger
}

// check returns the largest encoded block c gives, or the first field of c
// that is invalid, naming it: the worker counts, then the fields the block
// reads, then Clock and Logger.
func (c Config) check() (int64, error) {
	switch {
	case c.UploadWorkers < 1:
		return 0, fmt.Errorf("Config.UploadWorkers is %d, want at least 1", c.UploadWorkers)
	case c.FetchWorkers < 1:
		return 0, fmt.Errorf("Config.FetchWorkers is %d, want at least 1", c.FetchWorkers)
	}
	maxBlock, err := c.largestBlock()
	switch {
	case err != nil:
		return 0, err
	case c.Clock == nil:
		return 0, errors.New("Config.Clock is nil")
	case c.Logger == nil:
		return 0, errors.New("Config.Logger is nil")
	}
	return maxBlock, nil
}

// checkBlock returns the first field the largest encoded block reads that is
// invalid, naming it. It reads no Clock or Logger, so LargestBlock runs it on
// a Config built for the store's limit alone.
func (c Config) checkBlock() error {
	switch {
	case c.Max < minMax:
		return fmt.Errorf("Config.Max is %d, want at least %d", c.Max, minMax)
	case c.MaxDecodeLen < c.Max:
		return fmt.Errorf("Config.MaxDecodeLen is %d, want at least Max, %d", c.MaxDecodeLen, c.Max)
	case c.HeaderCap <= 0:
		return fmt.Errorf("Config.HeaderCap is %d, want more than 0", c.HeaderCap)
	case c.BlockTarget < minBlockTarget || c.BlockTarget > maxBlockTarget:
		return fmt.Errorf("Config.BlockTarget is %d, want %d to %d", c.BlockTarget, minBlockTarget, maxBlockTarget)
	case c.MaxChunks < 1:
		return fmt.Errorf("Config.MaxChunks is %d, want at least 1", c.MaxChunks)
	}
	return nil
}

// New builds the syncer from cfg, or refuses cfg naming its first invalid
// field, wrapping remote.ErrInvalid.
func New(cfg Config) (syncer.Syncer, error) {
	maxBlock, err := cfg.check()
	if err != nil {
		return nil, fmt.Errorf("syncer: %w: %w", remote.ErrInvalid, err)
	}
	return &pool{
		cfg:     cfg,
		halves:  [halves]*half{newHalf(upHalf, cfg.UploadWorkers, maxBlock, cfg.Clock), newHalf(fetchHalf, cfg.FetchWorkers, maxBlock, cfg.Clock)},
		stores:  make(map[syncer.StoreID]*store),
		drained: make(chan struct{}),
	}, nil
}

// pool is the syncer: the registry of stores and flows, under mu, and the
// count of callers inside it, which Close waits on.
//
// Only Register, Unregister, OpenFlow, Flow.Close, Close and Stats take mu;
// all but Stats then take each half's lock inside it, never the other way
// round. A transfer call reads closed and inside, both atomics, and takes no
// lock of the registry's.
type pool struct {
	cfg    Config
	halves [halves]*half

	mu     sync.Mutex
	lastID uint64 // the last StoreID or FlowID minted, both from this one count
	stores map[syncer.StoreID]*store

	// closed is set by Close. inside counts the callers inside the syncer: a
	// caller adds one, then reads closed and, if set, takes its one back and
	// is refused. Whoever brings inside to zero with closed set closes
	// drained, once, so Close never polls and holds no lock while it waits.
	closed    atomic.Bool
	inside    atomic.Int64
	drained   chan struct{}
	drainOnce sync.Once

	// closeHook, when set, runs in Flow.Close between setting the flow's
	// closed flag and taking it out of the halves; only tests set it.
	closeHook func()
}

// store is one registered store and the flows open on it.
type store struct {
	id     syncer.StoreID
	name   string
	store  syncer.Store
	probe  syncer.ProbeKey
	probes syncer.Probes
	flows  map[syncer.FlowID]*flow
	halves [halves]storeHalf
}

// errClosed is the refusal of a call after Close.
func errClosed() error { return fmt.Errorf("syncer: %w: the syncer is closed", remote.ErrInvalid) }

// mint returns a fresh id, never zero and never reused in the process. The
// caller holds p.mu.
func (p *pool) mint() uint64 {
	p.lastID++
	return p.lastID
}

// enter counts a caller in, or refuses it once Close has begun. A caller that
// entered calls leave once, when it returns.
func (p *pool) enter() error {
	p.inside.Add(1)
	if p.closed.Load() {
		p.leave()
		return errClosed()
	}
	return nil
}

// leave counts a caller out, releasing Close when it was the last one.
func (p *pool) leave() {
	if p.inside.Add(-1) == 0 && p.closed.Load() {
		p.release()
	}
}

// release lets Close return, once.
func (p *pool) release() { p.drainOnce.Do(func() { close(p.drained) }) }

func (p *pool) Register(name string, st syncer.Store, probe syncer.ProbeKey, probes syncer.Probes) (syncer.StoreID, error) {
	// decision: a registration with a probe off is refused. Its first caller
	// is an immutable backup location, whose put probe would write where it
	// must not (RFC 4 §4.14). GetProbe false is refused with it; both
	// refusals go when that caller lands.
	if !probes.PutProbe || !probes.GetProbe {
		return 0, fmt.Errorf("syncer: %w: store %q registered with a probe off (%+v)", remote.ErrInvalid, name, probes)
	}
	if st == nil {
		return 0, fmt.Errorf("syncer: %w: store %q registered with no Store", remote.ErrInvalid, name)
	}
	return p.register(name, st, probe, probes)
}

// register adds a store to the registry and mints its id. It makes no call
// on st.
func (p *pool) register(name string, st syncer.Store, probe syncer.ProbeKey, probes syncer.Probes) (syncer.StoreID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return 0, errClosed()
	}
	id := syncer.StoreID(p.mint())
	s := &store{id: id, name: name, store: st, probe: probe, probes: probes, flows: make(map[syncer.FlowID]*flow)}
	for _, h := range p.halves {
		h.addStore(s)
	}
	p.stores[id] = s
	return id, nil
}

func (p *pool) Unregister(id syncer.StoreID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return errClosed()
	}
	s, ok := p.stores[id]
	switch {
	case !ok:
		return fmt.Errorf("syncer: %w: store %d is not registered", remote.ErrInvalid, id)
	case len(s.flows) > 0:
		return fmt.Errorf("syncer: %w: store %q has %d flows open", remote.ErrInvalid, s.name, len(s.flows))
	}
	delete(p.stores, id)
	for _, h := range p.halves {
		h.removeStore(s)
	}
	return nil
}

func (p *pool) OpenFlow(id syncer.StoreID, background bool) (syncer.Flow, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return nil, errClosed()
	}
	s, ok := p.stores[id]
	if !ok {
		return nil, fmt.Errorf("syncer: %w: store %d is not registered", remote.ErrInvalid, id)
	}
	f := &flow{p: p, id: syncer.FlowID(p.mint()), store: s, background: background}
	for _, h := range p.halves {
		h.addFlow(f)
	}
	s.flows[f.id] = f
	return f, nil
}

// Close stops accepting work, refuses every queued transfer as closed, and
// returns once no caller is inside the syncer and no registry call is under
// way; the transfers already running finish. A second Close is a call after
// Close and is refused. Close called from inside a transfer call or a Fetch
// loop body deadlocks, and a loop body that never ends holds it.
func (p *pool) Close() error {
	if !p.closed.CompareAndSwap(false, true) {
		return errClosed()
	}
	// A registry call that passed its closed check before the flag was set
	// still holds mu; taking it waits that call out, and every later one
	// sees the flag. Each flow then leaves the halves' schedulers, so a
	// caller that entered before the flag but has not queued yet is refused
	// as closed when it does. The flows stay in the registry: a flow dies
	// with its syncer.
	p.mu.Lock()
	for _, s := range p.stores {
		for _, f := range s.flows {
			f.closed.Store(true)
			for _, h := range p.halves {
				h.closeFlow(f)
			}
		}
	}
	p.mu.Unlock()
	if p.inside.Load() == 0 {
		p.release()
	}
	<-p.drained
	return nil
}

// flow is the Flow behind OpenFlow, bound to one store. Its fetch calls
// answer the not-built error until the fetch half runs them.
type flow struct {
	p          *pool
	id         syncer.FlowID
	store      *store
	background bool
	halves     [halves]flowHalf

	// closed is set by Flow.Close and by the syncer's Close, under p.mu and
	// before either takes a half's lock. Admission reads it under the half's
	// lock; the fetch calls read it with no lock.
	//
	// ponytail: read without the half's lock, so a fetch racing Flow.Close
	// can pass the check and run after Flow.Close returned. Admit fetches
	// through the fetch half as Upload is admitted once that half runs them.
	closed atomic.Bool
}

var _ syncer.Flow = (*flow)(nil)

func (f *flow) ID() syncer.FlowID { return f.id }

// enter counts a transfer call into the syncer, or refuses it on a closed
// flow or after the syncer's Close.
func (f *flow) enter() error {
	if err := f.p.enter(); err != nil {
		return err
	}
	if f.closed.Load() {
		f.p.leave()
		return f.errClosed()
	}
	return nil
}

func (f *flow) errClosed() error {
	return fmt.Errorf("syncer: %w: flow %d is closed", remote.ErrInvalid, f.id)
}

func (f *flow) Fetch(context.Context, remote.Name, []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return f.stream
}

func (f *flow) Prefetch(context.Context, remote.Name, []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return f.stream
}

// stream is a fetch's iterator, counted inside the syncer from its first pull
// to the end of its caller's loop.
func (f *flow) stream(yield func(remote.Chunk, error) bool) {
	if err := f.enter(); err != nil {
		yield(remote.Chunk{}, err)
		return
	}
	defer f.p.leave()
	yield(remote.Chunk{}, errNotBuilt)
}

func (f *flow) Healthy(remote.Direction) bool { return false }

func (f *flow) Health(remote.Direction) error { return errNotBuilt }

// Close takes the flow off its store, so Unregister can drop the store once
// every flow on it is closed. A second Close, or a Close after the syncer's,
// is refused: a flow dies with its syncer.
func (f *flow) Close() error {
	p := f.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return errClosed()
	}
	if f.closed.Load() {
		return f.errClosed()
	}
	f.closed.Store(true)
	delete(f.store.flows, f.id)
	if p.closeHook != nil {
		p.closeHook()
	}
	for _, h := range p.halves {
		h.closeFlow(f)
	}
	return nil
}
