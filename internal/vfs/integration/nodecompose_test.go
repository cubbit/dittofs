//go:build vfs_load || engine_bench

package integration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity/identitymem"
	"github.com/cubbit/dittofs/internal/node/content"
	filesystem "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/prometheus/client_golang/prometheus"
)

// nodeInstall is the installation the node composition's journal is created
// under, and nodeID the node its engine runs as.
var (
	nodeInstall = journal.InstallationID{'v', 'f', 's', 'l', 'o', 'a', 'd'}
	nodeID      = entity.NodeID{'v', 'f', 's', 'l', 'o', 'a', 'd'}
)

// nodeClient is the address every call of a node composition's clients
// comes from.
var nodeClient = netip.MustParseAddr("10.0.0.6")

// nodeDirMode is the journal directory's permission: the owner's alone.
const nodeDirMode = 0o700

// sharedRootMode is the share root's permission when clients are made:
// every user lists, enters and changes it.
const sharedRootMode = 0o777

// nodeStopBound bounds the composition's stop, each step of it.
const nodeStopBound = time.Minute

// nodeSparesBackstop bounds the wait for the journal's first spares: about
// 25 spares of the format's segment size a minute on an idle box, and 76 of
// 80 in 10 minutes on a loaded one.
const nodeSparesBackstop = 30 * time.Minute

// nodeSparesPoll is the pause between two looks at the journal's spares.
const nodeSparesPoll = time.Millisecond

// nodeParams sizes a node composition and changes what its runs need
// changed; the zero value is the node's own composition, at the journal's
// defaults.
type nodeParams struct {
	// journal is the journal's settings, at its init and at every open.
	// SpareTarget, when set, is also the spares the composition waits for
	// before it answers, since a write that needs a spare before the pool
	// has made it is refused.
	journal journal.Settings
	// suitable takes journaltest.SuitableMount, so a temporary directory on
	// tmpfs is not refused as unsuitable.
	suitable bool
	// engine changes the node's engine defaults before they are applied.
	engine func(*engine.Settings)
	// limit is the share's journal limit; zero, the node's, is none.
	limit int64
	// wrap wraps the store's KV; nil leaves Badger's.
	wrap func(kv.KV) kv.KV
	// clients is how many users are made, each granted read and write on
	// the share and handed back as a call.
	clients int
	// clock is the node's clock, read by the journal, the store, open state,
	// the engine and the filesystem; nil is the wall clock, as dfs start
	// builds it.
	clock engine.Clock
}

// nodeComposition is the filesystem service composed as node.New and the
// node's start compose it: the metadata store on Badger on disk, open state
// and the engine's dependencies from content.Compose, the engine with the
// node's defaults applied, the filesystem with a metrics registry and the
// clock, then content.Start and the filesystem's Start; stopped in reverse.
type nodeComposition struct {
	fs      *filesystem.Filesystem
	e       *engine.Engine
	store   *metadatatest.FS
	share   engine.Share
	opens   *openstate.Table
	journal string // the journal's directory
	clients []vfs.Call
}

// composeNode builds the node composition under base, which it must be
// able to create two directories in, and registers its stop as a cleanup.
//
// decision: the composition differs from node.New where the node's other
// parts are not under test. The installation and the share are recorded by
// metadatatest.NewFS, journal.Init and RecordJournal rather than by dfs init
// and the API; the identity server is identitymem's, the real one with no
// secrets; no reconcile, adapter, API or sidecar runs, so the engine's
// defaults are applied once, before the start, as the node's first reconcile
// pass applies them; the filesystem starts only once the journal holds its
// spares, which the node does not wait for, so a run's first writes are not
// refused for want of one; and with clients the share's root is opened to
// every user, as an administrator exporting it to them would. Withdraw this
// once node.New gains a data-plane step the composition lacks.
func composeNode(tb testing.TB, base string, p nodeParams) *nodeComposition {
	tb.Helper()
	ctx := tb.Context()
	var clock engine.Clock = newWallClock()
	if p.clock != nil {
		clock = p.clock
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	jopts := []journal.Option{journal.WithSettings(p.journal)}
	if p.suitable {
		jopts = append(jopts, journaltest.SuitableMount())
	}
	jdir := filepath.Join(base, "journal")
	if err := os.Mkdir(jdir, nodeDirMode); err != nil {
		tb.Fatalf("compose: journal directory: %v", err)
	}
	id, err := journal.Init(ctx, jdir, nodeInstall, append([]journal.Option{journal.WithClock(clock)}, jopts...)...)
	if err != nil {
		tb.Fatalf("compose: journal init: %v", err)
	}

	store := metadatatest.NewFS(tb, func(tb testing.TB) kv.KV {
		db, err := badgerkv.Open(badgerkv.Options{Dir: filepath.Join(base, "store"), NodeID: nodeID, Clock: clock.Now})
		if err != nil {
			tb.Fatalf("compose: store: %v", err)
		}
		// Registered first, so it runs after the composition's own stop.
		tb.Cleanup(func() { _ = db.Close() })
		if p.wrap != nil {
			return p.wrap(db)
		}
		return db
	})
	meta := store.Store
	if err := meta.RecordJournal(ctx, id, nodeID, entity.JournalDir(jdir)); err != nil {
		tb.Fatalf("compose: record the journal: %v", err)
	}
	sh, _, err := meta.ShareIndex().Share(ctx, store.Share.ID)
	if err != nil {
		tb.Fatalf("compose: read the share: %v", err)
	}
	c := &nodeComposition{store: store, share: content.Binding(sh, p.limit), journal: jdir}

	open, deps, err := content.Compose(content.Params{
		Node:    nodeID,
		Devices: []string{jdir},
		Store:   meta,
		Clock:   clock,
		Logger:  logger,
		Journal: jopts,
	})
	if err != nil {
		tb.Fatalf("compose: %v", err)
	}
	c.opens = open
	if c.e, err = engine.New(deps); err != nil {
		tb.Fatalf("compose: engine: %v", err)
	}
	settings := content.EngineDefaults
	if p.engine != nil {
		p.engine(&settings)
	}
	if err := c.e.Apply(settings); err != nil {
		tb.Fatalf("compose: engine settings: %v", err)
	}
	ids := identitymem.New(tb, meta)
	if c.fs, err = filesystem.New(filesystem.Deps{Meta: meta, Open: open, Engine: c.e, Metrics: prometheus.NewRegistry(),
		Logger: logger, Clock: clock, Identity: ids, Auth: ids, Names: ids}); err != nil {
		tb.Fatalf("compose: filesystem: %v", err)
	}

	if err := content.Start(ctx, open, c.e, c.fs, c.fs.Admission, []engine.Share{c.share}); err != nil {
		tb.Fatalf("compose: %v", err)
	}
	tb.Cleanup(func() { c.stopContent(tb, open) })
	if err := c.awaitSpares(ctx, p.journal.SpareTarget); err != nil {
		tb.Fatalf("compose: %v", err)
	}
	if err := c.fs.Start(ctx); err != nil {
		tb.Fatalf("compose: filesystem start: %v", err)
	}
	tb.Cleanup(func() { c.stopFilesystem(tb) })

	if p.clients > 0 {
		// The clients share the root, as an export the administrator opened
		// to every user would be.
		if _, err := meta.Files().SetAttrs(ctx, store.Admin, store.Root, entity.Attrs{}.WithMode(sharedRootMode), nil, nil); err != nil {
			tb.Fatalf("compose: the root's mode: %v", err)
		}
	}
	for i := range p.clients {
		c.clients = append(c.clients, c.client(tb, i))
	}
	return c
}

// stopFilesystem drains the filesystem and stops it, the node's first stop
// step.
func (c *nodeComposition) stopFilesystem(tb testing.TB) {
	ctx, cancel := context.WithTimeout(context.Background(), nodeStopBound)
	defer cancel()
	if err := errors.Join(c.fs.Drain(ctx), c.fs.Stop()); err != nil {
		tb.Errorf("compose: filesystem stop: %v", err)
	}
}

// stopContent closes the engine and stops open state, after the filesystem.
func (c *nodeComposition) stopContent(tb testing.TB, open *openstate.Table) {
	ctx, cancel := context.WithTimeout(context.Background(), nodeStopBound)
	defer cancel()
	if err := content.Stop(ctx, open, c.e); err != nil {
		tb.Errorf("compose: %v", err)
	}
}

// awaitSpares returns once the journal's pool holds want spares: the engine's
// start opens the journal while the pool is still making them. It polls the
// real condition, since the pool works in real time.
func (c *nodeComposition) awaitSpares(ctx context.Context, want int) error {
	ctx, cancel := context.WithTimeout(ctx, nodeSparesBackstop)
	defer cancel()
	for {
		have := 0
		if s := c.e.Stats().Journals[c.journal].Stats; s != nil {
			have = s.Spares
		}
		if have >= want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the journal's pool made %d of %d spares: %w", have, want, ctx.Err())
		case <-time.After(nodeSparesPoll):
		}
	}
}

// clientUID is the first client's uid; each further client takes the next.
const clientUID = 60001

// client records client i as a user granted read and write on the share and
// answers its call, as an NFSv3 adapter would make it.
func (c *nodeComposition) client(tb testing.TB, i int) vfs.Call {
	tb.Helper()
	ctx := tb.Context()
	cp := c.store.Store.ControlPlane()
	uid := fmt.Sprint(clientUID + i)
	u := entity.User{Principal: entity.NewUser(), Name: fmt.Sprintf("client%d", i),
		IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: uid}, {Scheme: entity.SchemeSID, Value: "sid-" + uid}}}
	if _, err := cp.PutUser(ctx, u, 0, entity.Alloc{}); err != nil {
		tb.Fatalf("compose: client %d: %v", i, err)
	}
	g, _, err := cp.ShareGrant(ctx, c.share.ID, u.Principal)
	if err != nil {
		tb.Fatalf("compose: client %d's grant: %v", i, err)
	}
	if _, err := cp.SetGrant(ctx, entity.ShareGrant{Share: c.share.ID, Principal: u.Principal, Access: entity.AccessReadWrite}, g.Version); err != nil {
		tb.Fatalf("compose: client %d's grant: %v", i, err)
	}
	return vfs.Call{Caps: vfs.NFSv3Caps, Identity: vfs.Identity{
		Proof: vfs.ProofTicket, Protection: vfs.ProtectionPrivacy,
		Evidence: vfs.Evidence{Principal: u.Principal}, Client: nodeClient,
	}}
}

// wallClock is the node's clock read from the operating system, as dfs start
// builds it: Now is the wall time, Elapsed the monotonic time since the
// clock was made, and After a real timer.
type wallClock struct {
	origin time.Time
}

func newWallClock() *wallClock {
	return &wallClock{origin: time.Now()}
}

func (c *wallClock) Now() time.Time {
	return time.Now()
}

func (c *wallClock) Elapsed() time.Duration {
	return time.Since(c.origin)
}

func (c *wallClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})

	time.AfterFunc(d, func() {
		close(ch)
	})

	return ch
}
