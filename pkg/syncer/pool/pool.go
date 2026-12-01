// Package pool is the syncer's implementation: the two halves' worker pools
// behind the contract package syncer declares.
package pool

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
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

	// HeaderCap is the block format's header cap.
	HeaderCap int64

	// BlockTarget is the largest block target of the namespaces served at
	// start.
	BlockTarget int64

	Clock  Clock
	Logger *slog.Logger
}

// check returns the first field of c that is invalid, naming it.
func (c Config) check() error {
	switch {
	case c.UploadWorkers < 1:
		return fmt.Errorf("Config.UploadWorkers is %d, want at least 1", c.UploadWorkers)
	case c.FetchWorkers < 1:
		return fmt.Errorf("Config.FetchWorkers is %d, want at least 1", c.FetchWorkers)
	case c.Max < minMax:
		return fmt.Errorf("Config.Max is %d, want at least %d", c.Max, minMax)
	case c.MaxDecodeLen < c.Max:
		return fmt.Errorf("Config.MaxDecodeLen is %d, want at least Max, %d", c.MaxDecodeLen, c.Max)
	case c.HeaderCap <= 0:
		return fmt.Errorf("Config.HeaderCap is %d, want more than 0", c.HeaderCap)
	case c.BlockTarget < minBlockTarget || c.BlockTarget > maxBlockTarget:
		return fmt.Errorf("Config.BlockTarget is %d, want %d to %d", c.BlockTarget, minBlockTarget, maxBlockTarget)
	case c.Clock == nil:
		return errors.New("Config.Clock is nil")
	case c.Logger == nil:
		return errors.New("Config.Logger is nil")
	}
	return nil
}

// New builds the syncer from cfg, or refuses cfg naming its first invalid
// field, wrapping remote.ErrInvalid.
func New(cfg Config) (syncer.Syncer, error) {
	if err := cfg.check(); err != nil {
		return nil, fmt.Errorf("syncer: %w: %w", remote.ErrInvalid, err)
	}
	return &pool{cfg: cfg}, nil
}

type pool struct {
	cfg Config
}

func (p *pool) Register(name string, store syncer.Store, probe syncer.ProbeKey, probes syncer.Probes) (syncer.StoreID, error) {
	// decision: a registration with a probe off is refused. Its first caller
	// is an immutable backup location, whose put probe would write where it
	// must not (RFC 4 §4.14). GetProbe false is refused with it; both
	// refusals go when that caller lands.
	if !probes.PutProbe || !probes.GetProbe {
		return 0, fmt.Errorf("syncer: %w: store %q registered with a probe off (%+v)", remote.ErrInvalid, name, probes)
	}
	return 0, errNotBuilt
}

func (p *pool) Unregister(syncer.StoreID) error { return errNotBuilt }

func (p *pool) OpenFlow(syncer.StoreID, bool) (syncer.Flow, error) { return nil, errNotBuilt }

func (p *pool) Close() error { return errNotBuilt }

func (p *pool) Stats() syncer.Stats {
	return syncer.Stats{
		Upload: syncer.Half{Workers: p.cfg.UploadWorkers},
		Fetch:  syncer.Half{Workers: p.cfg.FetchWorkers},
	}
}

// flow is the Flow behind OpenFlow, every method a stub.
type flow struct{}

var _ syncer.Flow = flow{}

func (flow) ID() syncer.FlowID { return 0 }

func (flow) Upload(context.Context, remote.Name, int64, func(context.Context, remote.Meter) error) error {
	return errNotBuilt
}

func (flow) Fetch(context.Context, remote.Name, []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return notBuilt
}

func (flow) Prefetch(context.Context, remote.Name, []remote.ChunkRange) iter.Seq2[remote.Chunk, error] {
	return notBuilt
}

func (flow) Healthy(remote.Direction) bool { return false }

func (flow) Health(remote.Direction) error { return errNotBuilt }

func (flow) Close() error { return errNotBuilt }

// notBuilt is a stream that yields errNotBuilt once.
func notBuilt(yield func(remote.Chunk, error) bool) { yield(remote.Chunk{}, errNotBuilt) }
