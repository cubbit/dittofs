// Package vfs is the filesystem: the one component that orders every
// call across the metadata store, open state and the engine. *Filesystem
// implements vfs.Service. Only the node holds the *Filesystem: it builds it,
// starts it and stops it, and hands adapters the Service alone.
package vfs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/cubbit/dittofs/internal/vfs/authz"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/internal/vfs/pseudofs"
	"github.com/cubbit/dittofs/internal/vfs/quota"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// Deps is what the filesystem is built over. The node starts and stops each of
// them; the filesystem closes none.
//
// ponytail: Metrics is a prometheus.Registerer, which takes any label set.
// Replace it with RFC 25's Registry once it exists: that refuses a per-share
// label on a counter, the cardinality a node serving many shares cannot carry.
type Deps struct {
	Meta    *metadata.Store
	Open    *openstate.Table // the node starts it with the filesystem as its Sink and Admission as its Order
	Engine  Content
	Events  vfs.Events                     // never blocks, and counts what it drops; nil: the null sink
	Audit   func(vfs.ShareID) authz.Policy // each share's audit policy; nil: every share's is off
	Metrics prometheus.Registerer          // nil: the filesystem's metrics are kept but not registered
	Logger  *slog.Logger                   // nil: slog.Default()
	Clock   Clock                          // times the resends of grants and recalls, and ages cached callers; nil: the host's clock

	// Identity resolves each admitted call's Identity to its Caller, Auth
	// verifies SignIn's rounds and answers ServerNames, and Names answers
	// Spell and Find. New refuses a Deps without Identity.
	//
	// decision: a nil Auth or Names is accepted, and leaves the calls it
	// serves refused ErrUnavailable, failing closed, as a filesystem with no
	// sign-in or naming still serves callers resolved through Identity.
	// Refuse a Deps without them too once every builder passes them.
	Identity identity.Resolver
	Auth     identity.Authenticator
	Names    identity.Identities
	// Running reports whether the node has bound a share, which admission
	// serves only then; nil: every share is served.
	Running func(entity.ShareID) bool
	// MovesAccess reports whether a read of share moves a file's access time
	// under the relative policy (accessStale), asked on each read that would;
	// nil: in every share.
	MovesAccess func(entity.ShareID) bool
}

// Content is the engine's content methods, declared where the filesystem calls
// them. The engine satisfies it, and a fake does in unit tests. Every call
// names the file's share, which the filesystem has from the handle; a share
// with no binding answers a Delay with DelayFrozen, its binding still to come.
// A share being removed never reaches it unbound, as admission answers
// ErrStale from the removal mark.
type Content interface {
	// Draw is a version for a change stored outside the journal, drawn under
	// the file's accept lock.
	Draw(ctx context.Context, s entity.ShareID, f entity.FileID) (entity.JournalVersion, error)
	Write(ctx context.Context, s entity.ShareID, f entity.FileID, off int64, p []byte, o WriteOpts) (vfs.Verifier, error)
	// Commit makes the range stable, n 0 the whole file, and answers the
	// file's loss sequence.
	Commit(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) (v vfs.Verifier, lossSeq uint64, err error)
	// CommitExistence commits the file's pending existence now, its size,
	// times and charge included, calling each committed write's Done.
	CommitExistence(ctx context.Context, s entity.ShareID, f entity.FileID) error
	// LossSeq is the file's loss sequence now, with no sync; 0 for a share
	// with no binding.
	LossSeq(s entity.ShareID, f entity.FileID) uint64
	// Read answers the verified bytes read, then the error. It writes every
	// byte of dst[:n], n the bytes it answers, a hole's as zeros; past n it
	// promises nothing.
	Read(ctx context.Context, s entity.ShareID, f entity.FileID, off int64, dst []byte) (int, error)
	Truncate(ctx context.Context, s entity.ShareID, f entity.FileID, size int64) error
	Deallocate(ctx context.Context, s entity.ShareID, f entity.FileID, off, n int64) error
	// Delete is the file's release; never the journal's eviction. A release
	// that cannot finish within the call answers a retry channel and no
	// error (RFC 8 §8.1): it yields the outcome once, nil when the release
	// committed, vfserr.ErrFileOpen when a holder aborted it, a Delay with
	// DelayClone once the clone it waited behind is done, for the release to
	// be run again, or ErrUnavailable when the engine's Close or Drop ends it
	// or a journal turned read-only undoes its Delete.
	// An error within the call is vfserr.ErrFileOpen for an abort. The
	// engine's send on the channel never blocks: it has capacity 1, as its
	// receiver may stop listening, abandoned at the filesystem's Stop, which
	// precedes the engine's Close (RFC 17 §2.5).
	Delete(ctx context.Context, s entity.ShareID, f entity.FileID) (retry <-chan error, err error)
	// Clone is atomic; Copy copies xs in order and may be short. Each file
	// is named with its own share, as on one node a clone between two
	// shares of one namespace reaches the engine. Each runs its context's
	// admitted hook (engine.WithAdmitted) once its admission passed and
	// before the destination changes, or once it joins a running clone; a
	// copy runs it per chunk, and a retry of a done clone not at all. Copy
	// answers the destination's write verifier as sampled before its first
	// chunk is staged, or at its start when xs is empty (RFC 8 §4.1).
	Clone(ctx context.Context, srcShare entity.ShareID, src entity.FileID, dstShare entity.ShareID, dst entity.FileID, x vfs.Extent) error
	Copy(ctx context.Context, srcShare entity.ShareID, src entity.FileID, dstShare entity.ShareID, dst entity.FileID, xs []vfs.Extent) (int64, vfs.Verifier, error)
	// Overlay is the file's size, times and version as the journal's
	// uncommitted operations leave them, replayed in version order; pending
	// false, none is, and the File record answers alone.
	Overlay(ctx context.Context, s entity.ShareID, f entity.FileID) (o Overlay, pending bool, err error)
	// Allocation is the longest run from off that is all hole or all data;
	// a limit above 0 stops it at off+limit.
	Allocation(ctx context.Context, s entity.ShareID, f entity.FileID, off, limit int64) (entity.Span, error)
	// AwaitClones answers nil once every clone or copy chunk registered on f
	// when it is called has ended, at once when none is, or ctx's error if
	// ctx ends first. It holds nothing while it waits.
	AwaitClones(ctx context.Context, f entity.FileID) error
}

// WriteOpts is what a write asks of the engine beside its bytes.
type WriteOpts = engine.WriteOpts

// Overlay is a file's size, times and version as the journal's uncommitted
// operations leave them.
type Overlay = engine.Overlay

var _ Content = (*engine.Engine)(nil)

// state is where the filesystem is in its life: built, serving, draining and
// stopped, once each and in that order.
type state uint8

const (
	built state = iota
	serving
	draining
	stopped
)

var states = [...]string{built: "built", serving: "serving", draining: "draining", stopped: "stopped"}

func (s state) String() string { return states[s] }

// Filesystem is the filesystem service. It hands each event straight to the
// sink, keeping no queue of its own, so an event is dropped, and counted, in
// one place only: the sink.
type Filesystem struct {
	meta     *metadata.Store
	open     *openstate.Table
	engine   Content
	checks   openstate.Checks
	opens    openstate.Opens
	log      *slog.Logger
	authz    authz.Authz
	events   vfs.Events
	identity identity.Resolver
	callers  *callers               // admission's resolved callers
	auth     identity.Authenticator // nil: SignIn and ServerNames answer errNoIdentity
	names    identity.Identities    // nil: Spell and Find answer errNoIdentity
	quota    *quota.Quotas
	locks    lockorder.Locks
	pseudo   atomic.Pointer[pseudofs.Tree] // the pseudo-filesystem last built
	build    chan struct{}                 // holds a token while one call rebuilds pseudo

	clients   openstate.Clients
	recovery  openstate.Recovery
	lockState openstate.Locks
	grants    openstate.Grants
	watches   openstate.Watches
	watchers  watchers       // the watches set here, as their changes are delivered
	reg       *registry      // each client's callback paths
	notifying inOrder        // each client's Notify deliveries, in the order raised
	sending   sync.WaitGroup // the callbacks being delivered and the releases being run
	rescans   sync.WaitGroup // the shards' rescans, each begun by a goroutine of sending
	marks     releaser
	atimes    *accessMoves   // the access times reads moved, not yet stored
	storer    sync.WaitGroup // storeAccess, while a move is held

	mu       sync.Mutex
	state    state
	starting bool                    // Start is running its steps
	served   map[entity.ShareID]bool // the shares whose shard has been served
	calls    sync.WaitGroup          // the admitted calls not yet answered
	active   int                     // how many of calls there are, so Drain tells none from some
	stop     context.Context         // ends at Drain's deadline, ending every admitted call's context
	cancel   context.CancelFunc
	joins    map[entity.ShareID]*join  // the calls counted against each share
	running  func(entity.ShareID) bool // nil: every share is served

	movesAccess func(entity.ShareID) bool // nil: a read moves the access time in every share

	beforeShareRead func() // run by admission before it reads the share; nil but in tests
	beforeBuild     func() // run by tree before it reads the share list to build; nil but in tests

	inflight       prometheus.Gauge
	callbackErrors *prometheus.CounterVec
	refusals       prometheus.Counter
	opSeconds      *prometheus.HistogramVec
	opObs          *opTable // opSeconds' series, each resolved on first use

	clock Clock
	retry time.Duration // grantRetry but in tests
	// betweenReads, set from tests, runs between a join's overlay read and
	// its record read.
	betweenReads func()
}

// Clock is the part of the node's clock the filesystem reads: the waits
// between resends of grants and recalls, a grant's resend bound, and the wall
// time a cached caller's Fresh is compared with.
type Clock interface {
	Now() time.Time                        // the wall time
	Elapsed() time.Duration                // monotonic, from an origin the clock chose
	After(d time.Duration) <-chan struct{} // fires after d on the monotonic clock
}

// hostClock is the host's monotonic clock, for a filesystem given none.
type hostClock struct{ origin time.Time }

func (hostClock) Now() time.Time { return time.Now() }

func (c hostClock) Elapsed() time.Duration { return time.Since(c.origin) }

func (hostClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

var (
	_ vfs.Service     = (*Filesystem)(nil)
	_ openstate.Sink  = (*Filesystem)(nil)
	_ openstate.Order = (*Filesystem)(nil).Admission
)

// New builds the filesystem. It starts no goroutine and opens nothing.
func New(d Deps) (*Filesystem, error) {
	if d.Meta == nil || d.Open == nil || d.Engine == nil || d.Identity == nil {
		return nil, errors.New("vfs: a filesystem needs a metadata store, open state, an engine and an identity resolver")
	}
	fs := &Filesystem{
		meta:      d.Meta,
		open:      d.Open,
		clients:   d.Open.Clients(),
		recovery:  d.Open.Recovery(),
		lockState: d.Open.Locks(),
		grants:    d.Open.Grants(),
		watches:   d.Open.Watches(),
		watchers:  watchers{set: map[vfs.WatchID]watcher{}},
		reg:       newRegistry(),
		build:     make(chan struct{}, 1),
		joins:     map[entity.ShareID]*join{},
		served:    map[entity.ShareID]bool{},
		events:    d.Events,
		running:   d.Running,
		identity:  d.Identity,
		auth:      d.Auth,
		names:     d.Names,
		marks:     openMark{d.Open.Opens()},
		clock:     d.Clock,
		retry:     grantRetry,

		movesAccess: d.MovesAccess,
		inflight: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "dittofs", Name: "vfs_inflight_calls",
			Help: "Calls admitted and not yet answered: what a drain waits for.",
		}),
		callbackErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "dittofs", Name: "vfs_callback_errors_total",
			Help: "Callbacks that failed, or found no path to the client, by kind.",
		}, []string{"kind"}),
		refusals: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "dittofs", Name: "vfs_deferred_unlink_refusals_total",
			Help: "Deletes on close refused after their client closed: each file kept its name.",
		}),
		opSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "dittofs", Name: "vfs_op_seconds",
			Help:    "How long each Service call takes, by operation, protocol and outcome.",
			Buckets: metrics.Request.Bounds(),
		}, []string{"op", "protocol", "outcome"}),
	}
	if fs.events == nil {
		fs.events = noEvents{}
	}
	if fs.clock == nil {
		fs.clock = hostClock{time.Now()}
	}
	fs.opObs = newOpTable(fs.opSeconds)
	fs.callers = newCallers(d.Identity, fs.clock.Now, maxCallers, maxCallerGroups)
	fs.engine, fs.checks, fs.opens, fs.log = d.Engine, d.Open.Checks(), d.Open.Opens(), d.Logger
	if fs.log == nil {
		fs.log = slog.Default()
	}
	fs.quota = quota.New(capacity{d.Meta.Capacity()}, fs.events.Quota)
	fs.authz = authz.Authz{Files: d.Meta.Files(), Policy: d.Audit, Emit: fs.events.Access}
	if d.Metrics != nil {
		for _, c := range append([]prometheus.Collector{fs.inflight, fs.callbackErrors, fs.refusals, fs.opSeconds}, fs.callers.collectors()...) {
			if err := d.Metrics.Register(c); err != nil {
				return nil, fmt.Errorf("vfs: %w", err)
			}
		}
	}
	fs.stop, fs.cancel = context.WithCancel(context.Background())
	fs.atimes = newAccessMoves(func() { fs.storer.Go(fs.storeAccess) })
	return fs, nil
}

// Start starts serving: from it on, calls are admitted. It is called once,
// on a built filesystem, before any adapter serves, and after the node has
// started open state with the filesystem as its Sink. It serves the shards,
// so each installs its persistent opens and enters grace; it does not wait
// for grace to end. A step that fails leaves the filesystem built, and Start
// answers its error.
//
// decision: a shard a failed Start served stays served, where RFC 17 §2.5
// stops what the earlier steps started, as open state builds no
// ReleaseShard (RFC 14 §11.3) to unserve it: a retried Start serves only the
// shards not yet served, and a node giving up stops open state. Meanwhile a
// served shard's grace end still runs its pending releases from the built
// filesystem. Unserve them here once ReleaseShard is built.
func (fs *Filesystem) Start(ctx context.Context) error {
	fs.mu.Lock()
	if fs.state != built || fs.starting {
		defer fs.mu.Unlock()
		return fmt.Errorf("vfs: Start of a %s filesystem", fs.state)
	}
	fs.starting = true
	fs.mu.Unlock()
	err := fs.serveShards(ctx)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.starting = false
	if err != nil {
		return fmt.Errorf("vfs: start: %w", err)
	}
	fs.state = serving
	return nil
}

// serveShards is Start's step. It serves the shard of every share, live or
// being removed, that no failed Start before it served, so each installs its
// persistent opens: the node's removal driver then drops the open state of
// each share being removed, before any call is admitted. The table raises its
// events meanwhile, which the filesystem delivers as when serving.
func (fs *Filesystem) serveShards(ctx context.Context) error {
	ix := fs.meta.ShareIndex()
	_, shares, err := ix.List(ctx)
	if err != nil {
		return err
	}
	removing, err := ix.Removing(ctx)
	if err != nil {
		return err
	}
	for _, id := range removing {
		sh, _, err := ix.Share(ctx, id)
		if err != nil {
			return err
		}
		shares = append(shares, sh)
	}
	fs.mu.Lock()
	shares = slices.DeleteFunc(shares, func(sh entity.Share) bool { return fs.served[sh.ID] })
	fs.mu.Unlock()
	return fs.serve(ctx, shares)
}

// serve raises the incarnation of each share's shard, in one transaction, a
// new grace instance, and has open state serve each share's shard under it.
//
// ponytail: serve raises the incarnations itself, in its own transaction,
// standing in for the node's start transaction, which raises them with the
// node epoch; move the raise there when the node record lands.
func (fs *Filesystem) serve(ctx context.Context, shares []entity.Share) error {
	if len(shares) == 0 {
		return nil
	}
	ids := make([]entity.ShardID, len(shares))
	for i, sh := range shares {
		ids[i] = sh.Shard
	}
	if _, err := fs.meta.Lifecycle().RaiseAtStart(ctx, ids); err != nil {
		return err
	}
	for _, sh := range shares {
		rec, err := fs.meta.Shard(ctx, sh.Shard)
		if err != nil {
			return err
		}
		if err := fs.recovery.ServeShard(ctx, sh.ID, sh.Shard, rec.GraceInstance); err != nil {
			return err
		}
		fs.mu.Lock()
		fs.served[sh.ID] = true
		fs.mu.Unlock()
	}
	return nil
}

// Drain refuses every new call with ErrUnavailable and returns once every
// admitted call has answered. At ctx's end it ends the admitted calls'
// contexts, still waits for them to answer, and answers ctx's error; with
// no call admitted it answers nil at once, whatever ctx's state. It
// revokes nothing and forces no recall: open state is left to the next
// start's grace.
//
// decision: Drain waits past ctx's end for the calls whose contexts it ended,
// since a call still running once the node stops open state, the engine and
// the store would act on what is stopped. A call that ignores its context
// therefore holds Drain; bound it here if one is found.
func (fs *Filesystem) Drain(ctx context.Context) error {
	fs.mu.Lock()
	if fs.state != serving {
		defer fs.mu.Unlock()
		return fmt.Errorf("vfs: Drain of a %s filesystem", fs.state)
	}
	fs.state = draining
	idle := fs.active == 0
	fs.mu.Unlock()
	if idle {
		return nil
	}

	joined := make(chan struct{})
	go func() {
		fs.calls.Wait()
		close(joined)
	}()
	select {
	case <-joined:
		return nil
	case <-ctx.Done():
		fs.cancel()
		<-joined
		return ctx.Err()
	}
}

// Stop ends the filesystem: it is called once, on a drained filesystem, or on
// a built one whose Start was never called or failed. It ends the callbacks
// being delivered and the releases being run and waits for them to return,
// and keeps no queue to flush: a release it ends is pending in the store,
// and the next start's recovery runs it. It stores the access times still
// held, and one the store refuses is lost.
// It closes nothing it was handed: the node stops open state, then the
// engine, the event sink and the store, after it.
//
// decision: the lifecycle's close is named Stop, since Close is the Data
// area's close of an open, and *Filesystem carries both.
func (fs *Filesystem) Stop() error {
	fs.mu.Lock()
	if fs.state != built && fs.state != draining || fs.starting {
		defer fs.mu.Unlock()
		return fmt.Errorf("vfs: Stop of a %s filesystem", fs.state)
	}
	if fs.active > 0 {
		defer fs.mu.Unlock()
		return fmt.Errorf("vfs: Stop with %d calls admitted: Drain has not returned", fs.active)
	}
	fs.state = stopped
	fs.cancel()
	fs.mu.Unlock()
	fs.sending.Wait()
	fs.rescans.Wait()
	fs.storer.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), accessStopWait)
	defer cancel()
	if err := fs.atimes.store(ctx, fs.meta.Files()); err != nil {
		fs.log.Warn("vfs: access times lost at stop", "files", fs.atimes.len(), "error", err)
	}
	return nil
}

// enter admits one call: ErrUnavailable unless the filesystem is serving. The
// context it answers ends with the caller's or at Drain's deadline, and done
// is called once the call has answered.
//
// ponytail: each call allocates its own cancellable context and a stop
// registration. Cancel admitted calls through a shared context instead, once
// the data path's allocations show in a profile.
func (fs *Filesystem) enter(ctx context.Context) (_ context.Context, done func(), err error) {
	fs.mu.Lock()
	if fs.state != serving {
		fs.mu.Unlock()
		return ctx, nil, vfs.ErrUnavailable
	}
	fs.calls.Add(1)
	fs.active++
	fs.mu.Unlock()
	fs.inflight.Inc()
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(fs.stop, cancel)
	return ctx, func() {
		unhook()
		cancel()
		fs.inflight.Dec()
		fs.mu.Lock()
		fs.active--
		fs.mu.Unlock()
		fs.calls.Done()
	}, nil
}

// Admission takes file f's admission lock and returns its unlock: open
// state's Order, which the node hands the table at its Start.
func (fs *Filesystem) Admission(f entity.FileID) (unlock func()) {
	return fs.locks.Admission(lockorder.Key(f))
}

// noEvents is the null sink, the one the filesystem hands events to when the
// node supplies none.
type noEvents struct{}

func (noEvents) Quota(context.Context, vfs.QuotaEvent)   {}
func (noEvents) Access(context.Context, vfs.AccessEvent) {}
