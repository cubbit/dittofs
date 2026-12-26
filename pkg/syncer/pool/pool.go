// Package pool is the syncer's implementation: the two halves' worker pools
// behind the contract package syncer declares.
package pool

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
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

// maxWorkers bounds each half's pool size, so every figure sized from it, the
// slow-tail rings' bounds and the retry budget's tenths among them, stays far
// inside an int.
//
// decision: 4096 workers, thirty-two times RFC 3 §2.10's default, is past any
// node's useful concurrency on one link, and keeps a store's slow-tail rings
// near 40 MB per direction at their high water. Raise it if a node is seen to
// need more workers in one half.
const maxWorkers = 4096

// CheckWorkers refuses a half's worker count outside 1 to maxWorkers, the
// rule New refuses Config.UploadWorkers and Config.FetchWorkers by, so a
// setting can be checked before New is called. It names the count, not the
// field.
func CheckWorkers(n int) error {
	if n < 1 || n > maxWorkers {
		return fmt.Errorf("is %d, want 1 to %d", n, maxWorkers)
	}
	return nil
}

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
	// codec.WriteHeaderLen(v). The read cap, codec.MaxHeaderLen, equals it:
	// the codec refuses a longer header, so no fetched header is larger. A
	// fetch's charge will be capped at the largest encoded block like any
	// other, and fetch memory is to be bounded per worker from this cap.
	HeaderCap int64

	// BlockTarget is the largest current block target of the namespaces
	// served, which LargestBlock's figure for memory and charges reads. A
	// target lowered with no migration leaves older, larger blocks in place;
	// PutLimit, not this field, bounds those, at the format's largest target.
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
	if err := CheckWorkers(c.UploadWorkers); err != nil {
		return 0, fmt.Errorf("Config.UploadWorkers %w", err)
	}
	if err := CheckWorkers(c.FetchWorkers); err != nil {
		return 0, fmt.Errorf("Config.FetchWorkers %w", err)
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

// New builds the syncer from cfg, or refuses cfg naming its first invalid
// field, wrapping remote.ErrInvalid.
func New(cfg Config) (syncer.Syncer, error) {
	maxBlock, err := cfg.check()
	if err != nil {
		return nil, fmt.Errorf("syncer: %w: %w", remote.ErrInvalid, err)
	}
	p := &pool{
		cfg:      cfg,
		maxBlock: maxBlock,
		halves:   [halves]*half{newHalf(upHalf, cfg.UploadWorkers, maxBlock, cfg.Clock), newHalf(fetchHalf, cfg.FetchWorkers, maxBlock, cfg.Clock)},
		stores:   make(map[syncer.StoreID]*store),
		groups:   make(map[groupKey]*group),
		ending:   make(map[groupKey]<-chan struct{}),
		drained:  make(chan struct{}),
	}
	for _, h := range p.halves {
		h.onOutcome = p.record
	}
	return p, nil
}

// pool is the syncer: the registry of stores and flows, under mu, and the
// count of callers inside it, which Close waits on.
//
// Only Register, Unregister, OpenFlow, Flow.Close, Close and Stats take mu;
// all but Stats then take each half's lock inside it, never the other way
// round. A transfer call reads closed and inside, both atomics, and takes no
// lock of the registry's.
type pool struct {
	cfg      Config
	maxBlock int64 // LargestBlock(cfg), a whole-block fetch's charge
	halves   [halves]*half

	mu     sync.Mutex
	lastID uint64 // the last StoreID or FlowID minted, both from this one count
	stores map[syncer.StoreID]*store
	groups map[groupKey]*group          // the shared probes of non-zero keys
	ending map[groupKey]<-chan struct{} // an emptied group's ended, until it closes
	unregs sync.WaitGroup               // the Unregisters still waiting, which Close waits for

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
	log    *slog.Logger // the syncer's, for the lines a turn writes
	store  syncer.Store
	probe  syncer.ProbeKey
	probes syncer.Probes
	flows  map[syncer.FlowID]*flow
	halves [halves]storeHalf
	groups [halves]*group // its probe group in each direction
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

// enterHeld counts one more caller in for a caller already inside, who
// hands it on; it is never refused, since the one handing it on keeps the
// count above zero until it is taken.
func (p *pool) enterHeld() { p.inside.Add(1) }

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

// register adds a store to the registry and mints its id, and joins it to
// its probe groups, whose loops call st's Health from an interval later.
func (p *pool) register(name string, st syncer.Store, probe syncer.ProbeKey, probes syncer.Probes) (syncer.StoreID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return 0, errClosed()
	}
	id := syncer.StoreID(p.mint())
	s := &store{id: id, name: name, log: p.cfg.Logger, store: st, probe: probe, probes: probes, flows: make(map[syncer.FlowID]*flow)}
	for i, h := range p.halves {
		h.addStore(s)
		p.join(s, i)
	}
	p.stores[id] = s
	return id, nil
}

// join adds s to its probe group in direction i, making the group when s's
// key has none or is the zero key. The caller holds p.mu.
func (p *pool) join(s *store, i int) {
	k := groupKey{key: s.probe, i: i}
	g, ok := p.groups[k]
	switch {
	case ok:
		g.join(s)
	case s.probe == (syncer.ProbeKey{}):
		g = newGroup(p.cfg.Clock, i, s, nil)
	default:
		g = newGroup(p.cfg.Clock, i, s, p.ending[k])
		delete(p.ending, k)
		p.groups[k] = g
	}
	s.groups[i] = g
}

// Unregister also takes the store out of its probe groups, ending a group's
// loop with its last member, and returns once the store's probe in flight,
// cancelled, and an ended loop have returned; the probe's result is dropped.
func (p *pool) Unregister(id syncer.StoreID) error {
	waits, err := p.unregister(id)
	if err != nil {
		return err
	}
	defer p.unregs.Done()
	for _, w := range waits {
		<-w
	}
	// An ended is set in ending only by the Unregister that emptied its
	// group, so one found among waits is this call's, not replaced since.
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.ending {
		if slices.Contains(waits, e) {
			delete(p.ending, k)
		}
	}
	return nil
}

// unregister drops store id under p.mu and returns what Unregister waits on
// once it released the lock; on success it counts the call in unregs, which
// Unregister releases once it waited.
func (p *pool) unregister(id syncer.StoreID) ([]<-chan struct{}, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() {
		return nil, errClosed()
	}
	s, ok := p.stores[id]
	switch {
	case !ok:
		return nil, fmt.Errorf("syncer: %w: store %d is not registered", remote.ErrInvalid, id)
	case len(s.flows) > 0:
		return nil, fmt.Errorf("syncer: %w: store %q has %d flows open", remote.ErrInvalid, s.name, len(s.flows))
	}
	p.unregs.Add(1)
	delete(p.stores, id)
	// An emptied group leaves the map at once, its ended kept in ending
	// until it closes: a store registering under its key meanwhile starts a
	// new group whose first probe waits for the old loop's cancelled call, so
	// the key never has two probes in flight in one direction.
	var waits []<-chan struct{}
	for i, h := range p.halves {
		h.removeStore(s)
		g := s.groups[i]
		empty, inFlight := g.leave(s)
		if inFlight != nil {
			waits = append(waits, inFlight)
		}
		if empty {
			k := groupKey{key: s.probe, i: i}
			delete(p.groups, k)
			close(g.stop)
			waits = append(waits, g.ended)
			if s.probe != (syncer.ProbeKey{}) {
				p.ending[k] = g.ended
			}
		}
	}
	return waits, nil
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
	f := &flow{p: p, id: syncer.FlowID(p.mint()), store: s, background: background, shut: make(chan struct{})}
	for _, h := range p.halves {
		h.addFlow(f)
	}
	s.flows[f.id] = f
	return f, nil
}

// Close stops accepting work, refuses every queued transfer as closed, stops
// every probe loop, and returns once no caller is inside the syncer, no
// registry call is under way and no probe runs; the transfers already running
// finish. A syncer never closed keeps its probe loops running. A second Close
// is a call after Close and is refused. Close called from inside a transfer
// call or a Fetch loop body deadlocks, and a loop body that never ends holds
// it.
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
	// The probe loops stop too, each waiting for its probe in flight, and
	// Close waits for every Unregister still ending its store's probes, so no
	// probe runs once Close returns and the health snapshots stay as they
	// are. An Unregister counts itself under p.mu before closed is seen set,
	// so none is added once Close holds p.mu.
	p.mu.Lock()
	loops := map[*group]struct{}{}
	for _, s := range p.stores {
		for _, f := range s.flows {
			f.close()
			for _, h := range p.halves {
				h.closeFlow(f)
			}
		}
		for _, g := range s.groups {
			if _, ok := loops[g]; !ok {
				close(g.stop)
				loops[g] = struct{}{}
			}
		}
	}
	p.mu.Unlock()
	for g := range loops {
		<-g.ended
	}
	p.unregs.Wait()
	if p.inside.Load() == 0 {
		p.release()
	}
	<-p.drained
	return nil
}

// flow is the Flow behind OpenFlow, bound to one store.
type flow struct {
	p          *pool
	id         syncer.FlowID
	store      *store
	background bool
	halves     [halves]flowHalf

	// closed is set by Flow.Close and by the syncer's Close, under p.mu and
	// before either takes a half's lock. Admission reads it under the half's
	// lock, and shut is closed with it, so an upload waiting out a retry's
	// backoff stops.
	closed atomic.Bool
	shut   chan struct{}
}

// close marks the flow closed, once. The caller holds p.mu.
func (f *flow) close() {
	if !f.closed.Swap(true) {
		close(f.shut)
	}
}

var _ syncer.Flow = (*flow)(nil)

func (f *flow) ID() syncer.FlowID { return f.id }

func (f *flow) errClosed() error {
	return fmt.Errorf("syncer: %w: flow %d %w", remote.ErrInvalid, f.id, errFlowClosed)
}

// errFlowClosed ends a flow's closed refusal, so a fetch's callers can tell
// it from any other error (see foreign).
var errFlowClosed = errors.New("is closed")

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
	f.close()
	delete(f.store.flows, f.id)
	if p.closeHook != nil {
		p.closeHook()
	}
	for _, h := range p.halves {
		h.closeFlow(f)
	}
	return nil
}
