// Package nodetest builds a node in process for a test: an installation
// initialised under t.TempDir(), over Badger on disk or in memory, on a test
// clock.
package nodetest

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/install"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/prometheus/client_golang/prometheus"
)

// start is when every harness's clock starts.
var start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

var nodeID = entity.NodeID{'n', 'o', 'd', 'e'}

// segmentCap is the size of every segment of the harness's journal.
const segmentCap = 1 << 20

// storeMemTable trades the store's disk floor (twice the memtable plus a
// margin) against its transaction limit: 16 MiB fits both a TMPDIR the
// parallel suite has filled and the largest transaction a node test makes.
const storeMemTable = 16 << 20

// stopPoll is how often Stop advances the test clock; stopBackstop is the
// real-time limit after which a stuck stop fails with every goroutine's stack.
const (
	stopPoll     = 10 * time.Millisecond
	stopBackstop = time.Minute
)

// JournalSpares is the content spares the pool of the harness's journal
// keeps ready, one per stream: until it holds them, a write that needs a
// spare is refused retry-later.
const JournalSpares = 2

// journalOptions is what the harness opens its journals with, at the
// install's journal init and at every open: a suitable mount, two append
// streams, and segments of segmentCap rather than the format's 256 MiB. An
// open walks each stream's newest segment whole, and a journal makes a content
// and a headroom spare per stream, so both scale with the cap and the streams:
// at the default sixteen streams and 256 MiB, 8.25 GiB per open, which tests
// running in parallel would multiply past a CI disk. The idle sealer's
// threshold scales with the cap, a sixteenth of it, as the journal's and the
// engine's fixtures scale theirs. A test's own WithSettings, appended after,
// replaces it. maxBytes is the journal's maximum, zero for the default. A
// fresh slice each call, so a test appending to one aliases no other.
func journalOptions(maxBytes int64) []journal.Option {
	s := journal.Settings{Streams: 2, SpareTarget: JournalSpares, IdleSealBytes: segmentCap / 16, MaxBytes: maxBytes}
	journaltest.SetSegmentCap(&s, segmentCap)
	return []journal.Option{journaltest.SuitableMount(), journal.WithSettings(s)}
}

// passphrase opens the harness's storage and protocol key files.
const passphrase = "nodetest passphrase"

// SmallJournal is the journal options the harness opens its journals with
// unless Device gives others: a suitable mount, two append streams, segments
// of 1 MiB, JournalSpares spares and the default maximum.
func SmallJournal() []journal.Option { return journalOptions(0) }

// Harness is one node built over its own installation.
type Harness struct {
	node    *node.Node
	newNode func(node.Config) (*node.Node, error)
	cfg     node.Config
	dir     string // Badger's directory, empty when it is in memory
	clock   *sim.TestClock
	now     engine.Clock // the node's clock: clock, or the host's under Device
	synced  bool         // under Device: Badger and the journal sync to the device
	journal func() []journal.Option
	store   *metadata.Store
	db      kv.KV           // the KV the node's is over
	seam    *kit.Seam       // the journal device's seam under Faults, else nil
	kv      *kvtest.FaultKV // the node's KV under Faults, else nil
	fence   *crashFence     // over kv, what the node is handed under Faults
	updates *kv.Counting    // over db, what the node is handed under Device
}

// Option changes how New builds the harness.
type Option func(*options)

type options struct {
	watch    bool
	inMemory bool
	faults   bool
	newNode  func(node.Config) (*node.Node, error)
	maxBytes int64
	password string
	socket   string
	start    time.Time
	device   string           // Device's directory, empty for t.TempDir()
	journal  []journal.Option // Device's journal options
}

// AdminPassword has New give the administrator password as its first
// password, through the environment as dfs init's --admin-password-env
// does, so it need not be changed before a call.
func AdminPassword(password string) Option { return func(o *options) { o.password = password } }

// Watch has New watch the test with prof.Watch, registered before anything
// the harness opens so that its check runs after the harness closed it all.
// Watch a top-level test only, never a subtest on its own.
//
// decision: a watched test stays serial. prof.Watch checks the whole
// process's goroutines and descriptors, so a test running beside it would
// fail it with its own. Serial tests all end before a parallel one starts, so
// the watched tests keep their check and the unwatched ones run in parallel.
// Withdraw it, and run the node's tests in parallel, if the leak check moves
// to the end of the test binary.
func Watch() Option { return func(o *options) { o.watch = true } }

// InMemory keeps Badger in memory rather than on disk. Such a harness
// cannot Restart: nothing outlives the KV it closes.
func InMemory() Option { return func(o *options) { o.inMemory = true } }

// Faults builds the node over its storage reached through fault wrappers:
// the journal device through a kit.Seam, which Crash crashes, and the
// metadata KV through a kvtest.FaultKV. Seam and KV hand them to a test, to
// fail, hold or tear the journal's file calls or the store's. With nothing
// scheduled on either, the node behaves as without Faults. The KV is on
// disk, so Faults cannot be given with InMemory.
//
// decision: a fault reaches the node only through its storage, below it, as
// a failing disk or store would. No fault is set on the node itself. Withdraw
// this when a row needs a fault above the storage, inside the node.
func Faults() Option { return func(o *options) { o.faults = true } }

// APISocket has the node serve its API on the local socket at path too, as
// the bootstrap's api.socket does, for a test outside the node, which may
// not build its configuration itself.
func APISocket(path string) Option { return func(o *options) { o.socket = path } }

// JournalMax opens the harness's journal with a maximum of maxBytes, rather
// than the default.
func JournalMax(maxBytes int64) Option { return func(o *options) { o.maxBytes = maxBytes } }

// StartAt starts the node's clock at at rather than at the shared start, for
// a test whose client reads the wall clock, as a child process does.
func StartAt(at time.Time) Option { return func(o *options) { o.start = at } }

// Device builds the installation in dir, which the caller makes and removes,
// rather than under t.TempDir(), on the host's clock, with Badger and the
// journal syncing to dir's device as dfs start opens them: what a benchmark
// of the whole node measures. opts replace SmallJournal at the install's
// journal init and at every open, so none opens the journal at its defaults
// behind its mount probe, as dfs start does. Clock answers nil under it,
// JournalMax and StartAt do nothing, and it cannot be given with InMemory or
// Faults. The clock is the host's because a node on one only the test moves
// never comes due on its own timers (the journal's sync bound, the engine's
// group commit, reconcile, the fold) and times nothing it does.
func Device(dir string, opts ...journal.Option) Option {
	return func(o *options) { o.device, o.journal = dir, opts }
}

// WithNew is the constructor New and Restart build the node through;
// without it they call node.New.
func WithNew(f func(node.Config) (*node.Node, error)) Option {
	return func(o *options) { o.newNode = f }
}

// New initialises an installation under t.TempDir(), or Device's directory,
// through install.Run, as dfs init does: the metadata store, one journal
// device, the storage key and administrator, its password generated and
// discarded unless AdminPassword gives one. It writes the protocol key file too, which the
// bootstrap names. It then builds the node
// over them, its API, metrics listener and adapters on loopback. Every KV the
// harness opens is closed when the test ends. A test may run it in parallel
// unless it gives AdminPassword, whose password travels through the
// environment.
func New(t testing.TB, opts ...Option) *Harness {
	t.Helper()
	o := options{newNode: node.New, start: start}
	for _, opt := range opts {
		opt(&o)
	}
	if o.faults && o.inMemory {
		t.Fatal("nodetest: Faults with InMemory: a crash needs the KV and the journal on disk")
	}
	if o.device != "" && (o.inMemory || o.faults) {
		t.Fatal("nodetest: Device with InMemory or Faults: Device's store and journal sync to its directory's device")
	}
	if o.watch {
		prof.Watch(t, prof.Options{})
	}
	ctx := t.Context()
	h := &Harness{newNode: o.newNode, journal: func() []journal.Option { return journalOptions(o.maxBytes) }}
	root := o.device
	if root == "" {
		root = t.TempDir()
		h.clock = sim.NewTestClock(o.start)
		h.now = h.clock
	} else {
		h.now, h.synced = newHostClock(), true
		h.journal = func() []journal.Option { return slices.Clone(o.journal) }
	}
	if !o.inMemory {
		h.dir = filepath.Join(root, "store")
	}
	dev := filepath.Join(root, "device")
	if err := os.Mkdir(dev, 0o700); err != nil {
		t.Fatalf("nodetest: device directory: %v", err)
	}
	b := bootstrap.Bootstrap{Journals: []bootstrap.Journal{{Path: dev}}}
	b.Node.ID = nodeID
	b.API.Listen = []string{"127.0.0.1:0"}
	b.API.Socket = o.socket
	b.Metrics.Listen = "127.0.0.1:0"
	b.Adapters.Listen = []string{"127.0.0.1"}
	b.Keys.Storage.Kind = keyprovider.KindLocal
	b.Keys.Storage.Local.File = keyFile(t, root, "storage.key")
	b.Keys.Protocol.Kind = keyprovider.KindLocal
	b.Keys.Protocol.Local.File = keyFile(t, root, "protocol.key")
	h.cfg = node.Config{
		Bootstrap: b,
		Clock:     h.now,
		Logger:    slog.New(failOnBudget{slog.NewTextHandler(t.Output(), nil), t}),
		Journal:   h.journal(),
	}
	h.openKV(t, o.faults)
	var env string
	if o.password != "" {
		env = "NODETEST_ADMIN_PASSWORD"
		t.Setenv(env, o.password)
	}
	key := storageKey(t, b.Keys.Storage.Local.File)
	err := install.Run(ctx, install.Deps{
		PasswordEnv: env,
		Bootstrap:   &h.cfg.Bootstrap,
		KV:          h.cfg.KV,
		StorageKey:  func(context.Context, bool) (keyprovider.KeyProvider, error) { return key, nil },
		Clock:       h.now,
		Journal:     h.journal(),
		Out:         io.Discard,
		Logger:      h.cfg.Logger,
	})
	if err != nil {
		t.Fatalf("nodetest: install: %v", err)
	}
	if o.faults {
		// The device as the installation left it is durable: the seam
		// follows what the node does to it from here.
		if h.seam, err = kit.NewSeam(dev); err != nil {
			t.Fatalf("nodetest: the device's seam: %v", err)
		}
	}
	h.openStore(t)
	h.build(t)
	return h
}

// generated holds the storage and protocol key files every harness writes,
// by name, generated once for the test binary: each costs a key derivation,
// slow under the race detector, and no test needs two harnesses' keys to
// differ. They are weak, so each open the node makes costs little too.
//
// decision: this cache and opened below are global to the test binary. Every
// harness in the binary seals under the same weak key, so no node test can
// tell one installation's key from another's, and the first open's error
// holds for the whole binary. Withdraw it when a node test needs two
// installations with different keys, or a test that asserts a key mismatch
// is refused.
var generated = sync.OnceValues(func() (map[string][]byte, error) {
	keys := map[string][]byte{}
	for _, name := range []string{"storage.key", "protocol.key"} {
		b, err := keyprovider.GenerateWeakKeyFile(passphrase)
		if err != nil {
			return nil, err
		}
		keys[name] = b
	}
	return keys, nil
})

// opened is the storage key every harness's installation is sealed under,
// opened once from the first harness's storage key file. It holds no
// goroutine or descriptor, so it is never closed.
var opened struct {
	once sync.Once
	kp   keyprovider.KeyProvider
	err  error
}

// storageKey opens the storage key file at path, or returns the one opened
// already, for install.Run to seal the installation under: every harness's
// storage key file holds the same key.
func storageKey(t testing.TB, path string) keyprovider.KeyProvider {
	t.Helper()
	opened.once.Do(func() {
		opened.kp, opened.err = keyprovider.NewProvider(context.Background(), keyprovider.Config{Kind: keyprovider.KindLocal, File: path})
	})
	if opened.err != nil {
		t.Fatalf("nodetest: open the storage key: %v", opened.err)
	}
	return opened.kp
}

// keyFile writes the generated key file name under dir, sealed with the
// passphrase it sets in the environment, and returns its path.
//
// decision: the passphrase is set with os.Setenv and never restored, rather
// than with t.Setenv, which panics in a parallel test. Every harness sets the
// same value, so tests running at once agree on it. It is set on every call,
// not once, because a serial test's t.Setenv of the same variable restores
// what it found, which may be no value. Withdraw this if the key provider
// takes the passphrase other than from the environment.
func keyFile(t testing.TB, dir, name string) string {
	t.Helper()
	if err := os.Setenv("DITTOFS_ENCRYPTION_PASSPHRASE", passphrase); err != nil {
		t.Fatalf("nodetest: set the key files' passphrase: %v", err)
	}
	keys, err := generated()
	if err != nil {
		t.Fatalf("nodetest: generate the key files: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, keys[name], 0o600); err != nil {
		t.Fatalf("nodetest: write %s: %v", name, err)
	}
	return path
}

// Stop stops the node, letting the test clock run at real time until it has.
func (h *Harness) Stop(t testing.TB) {
	t.Helper()
	stop(t, h.clock, h.node.Stop)
}

// stop runs stop with clock advancing at real time until it returns: a stop
// waits on the test clock for its bounds and a group commit's retry, which
// only the test advances. A nil clock is the host's.
func stop(t testing.TB, clock *sim.TestClock, stop func(context.Context) error) {
	t.Helper()
	if clock == nil {
		if err := stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
		return
	}
	done := make(chan error, 1)
	go func() { done <- stop(context.Background()) }()
	tick := time.NewTicker(stopPoll)
	defer tick.Stop()
	backstop := time.NewTimer(stopBackstop)
	defer backstop.Stop()
	last := time.Now()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Stop: %v", err)
			}
			return
		case <-tick.C:
			now := time.Now()
			clock.Advance(now.Sub(last))
			last = now
		case <-backstop.C:
			t.Fatalf("Stop did not finish within %v; goroutines:\n%s", stopBackstop, allStacks())
		}
	}
}

func allStacks() []byte {
	for size := 1 << 16; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return buf[:n]
		}
	}
}

// Restart stops the node and builds a new one over a new KV on the same
// directories, with a new metrics registry.
func (h *Harness) Restart(t testing.TB) {
	t.Helper()
	if h.dir == "" {
		t.Fatal("nodetest: Restart of an in-memory harness: its KV keeps nothing once closed, so there is no installation to reopen")
	}
	if err := h.node.Stop(t.Context()); err != nil {
		t.Fatalf("nodetest: stop before the restart: %v", err)
	}
	h.openKV(t, h.kv != nil)
	h.openStore(t)
	h.build(t)
	h.stopsBeforeItsStore(t)
}

// crashFence is the node's KV under Faults: the FaultKV over Badger, until
// Crash fences it. From then on every Update runs over a snapshot and writes
// nothing, answered as committed, so the crashed node's stop commits nothing
// only recovery may, and ends rather than retrying its store work until a
// stop bound on the frozen clock.
type crashFence struct {
	kv.KV
	now     func() time.Time
	crashed atomic.Bool
}

func (f *crashFence) Update(ctx context.Context, fn func(kv.Txn) error) error {
	// decision: a crashed node's store change answers done, not refused, so
	// its stop ends; nothing reaches the store. Withdraw it if a row reads an
	// answer the crashed node gave.
	if !f.crashed.Load() {
		return f.KV.Update(ctx, fn)
	}
	return f.View(ctx, func(r kv.Reader) error { return fn(droppedTxn{r, f.now()}) })
}

// droppedTxn is a crashed node's transaction: it reads the store and drops
// every change.
type droppedTxn struct {
	kv.Reader
	now time.Time
}

func (droppedTxn) Set([]byte, []byte) error { return nil }
func (droppedTxn) Delete([]byte) error      { return nil }
func (droppedTxn) Guard([]byte) error       { return nil }
func (droppedTxn) GuardRange([]byte) error  { return nil }
func (d droppedTxn) Now() time.Time         { return d.now }
func (droppedTxn) Freeing()                 {}

// afterCrash is the seam's fault from a crash on: once crashed is set, every
// write and sync the crashed node makes is reported done and never becomes
// durable, so its stop changes nothing a crash keeps. It reads the store
// fence's flag, so the store and the device crash at one instant.
type afterCrash struct{ crashed *atomic.Bool }

func (f afterCrash) At(op string, _ []byte) (time.Duration, int, error) {
	if !f.crashed.Load() {
		return 0, 0, nil
	}
	switch op {
	case kit.OpWrite, kit.OpSync, kit.OpSyncDir:
		return 0, sim.Lose, nil
	}
	return 0, 0, nil
}

// Crash simulates a power loss under a node built with Faults and builds a
// new one, not started, over what it left, as Restart does. The journal
// device loses what no sync covered, or keeps what opts choose of it, as
// kit.Seam's Crash does; the store keeps what it committed. Crash clears the
// faults set on the Seam and the KV, and the new node's KV starts with none.
// A call held at the Seam must be released for Crash to return: the crashed
// node's stop waits for it, and a write or sync it then makes is lost.
//
// decision: the crashed node is stopped, not abandoned running, which would
// leave its goroutines, and its listeners on ports the next node binds, to
// the end of the test binary. From the crash on, its store changes are
// answered done and dropped, and its writes and syncs to the device lost, so
// its stop changes nothing the crash keeps: it frees the dead process's
// resources only. The device is crashed once that stop returns, since a
// journal whose files the crash closed fails its close, and a node whose
// engine fails to close leaves its open state running. Badger keeps every
// commit it acknowledged, though it does not sync each one; withdraw this
// when a row needs the store's own loss in a crash.
func (h *Harness) Crash(t testing.TB, opts ...kit.CrashOption) {
	t.Helper()
	if h.seam == nil {
		t.Fatal("nodetest: Crash of a harness built without Faults: no seam simulates the loss")
	}
	// The fence rises before the KV's fault clears, so no write the fault
	// refused can commit between them, as a retry would.
	h.fence.crashed.Store(true)
	h.seam.SetFault(afterCrash{&h.fence.crashed})
	h.kv.SetFault(nil)
	if err := h.node.Stop(t.Context()); err != nil {
		t.Fatalf("nodetest: stop the crashed node: %v", err)
	}
	if err := h.seam.Crash(opts...); err != nil {
		t.Fatalf("nodetest: crash the device: %v", err)
	}
	h.seam.SetFault(nil)
	h.openKV(t, true)
	h.openStore(t)
	h.build(t)
	h.stopsBeforeItsStore(t)
}

// Updates is the write transactions the node built last has run in its
// store under Device since the last call, each of which waits for a Badger
// sync, alone or shared with the transactions committing beside it; 0
// without Device.
func (h *Harness) Updates() int64 {
	if h.updates == nil {
		return 0
	}
	return int64(h.updates.TakeUpdates().Updates)
}

// Seam is the journal device's seam under Faults, nil without: a test
// schedules failed, held or torn file calls on it.
func (h *Harness) Seam() *kit.Seam { return h.seam }

// KV is the node's KV under Faults, nil without: a test sets a fault on it to
// fail or stall the store's calls. Restart and Crash replace it, without the
// fault.
func (h *Harness) KV() *kvtest.FaultKV { return h.kv }

// Node is the node built last: after Restart, the new one.
func (h *Harness) Node() *node.Node { return h.node }

// Clock is the node's clock, which only the test advances; nil under Device,
// whose node runs on the host's.
func (h *Harness) Clock() *sim.TestClock { return h.clock }

// Metrics is the registry the node built last registers its series in.
func (h *Harness) Metrics() *metrics.Registry { return h.cfg.Metrics }

// NodeID is the node's identity, which its records are kept under.
func (h *Harness) NodeID() entity.NodeID { return nodeID }

// StoreDir is Badger's directory, empty for an in-memory harness: what a
// bootstrap names for a command run over the harness's installation, as dfs
// reset-admin is.
func (h *Harness) StoreDir() string { return h.dir }

// StorageKeyFile is the storage key file the harness's bootstrap names,
// opened with the passphrase New sets.
func (h *Harness) StorageKeyFile() string { return h.cfg.Bootstrap.Keys.Storage.Local.File }

// ProtocolKeyFile is the protocol key file the harness's bootstrap names,
// opened with the passphrase New sets.
func (h *Harness) ProtocolKeyFile() string { return h.cfg.Bootstrap.Keys.Protocol.Local.File }

// MasterKeyFile writes a fresh weak key file under t's temporary directory,
// opened with the passphrase New sets, as a store's master key, and returns
// its path and bytes.
func (h *Harness) MasterKeyFile(t testing.TB) (string, []byte) {
	t.Helper()
	b, err := keyprovider.GenerateWeakKeyFile(passphrase)
	if err != nil {
		t.Fatalf("nodetest: generate a master key file: %v", err)
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("nodetest: write the master key file: %v", err)
	}
	return path, b
}

// Store is a metadata store over the node's KV, for a test to write records
// and read them back, as another node's would.
func (h *Harness) Store() *metadata.Store { return h.store }

// openKV opens Badger as the next node's KV, through a FaultKV when faulted,
// and closes it when the test ends, so a New or Restart failing after the
// open leaves nothing open. Close is idempotent, so a KV its node already
// closed closes again harmlessly. It first waits for the previous KV's lock
// on the directory to be released, which the kernel may do after that KV's
// close returns.
//
// decision: the KV syncs no commit to the device, but under Device. A crash
// here is the fence's record, not the device's, as the journal seam's is, so
// a sync would only make each API call wait on the host's disk, past the
// API's write timeout on a busy one. Overturned if a test must show a commit
// surviving a power loss, which needs a harness that drops the page cache.
func (h *Harness) openKV(t testing.TB, faulted bool) {
	t.Helper()
	if h.dir != "" {
		h.awaitStoreUnlocked(t)
	}
	db, err := badgerkv.Open(badgerkv.Options{Dir: h.dir, NodeID: nodeID, Clock: h.now.Now, Unsynced: !h.synced, MemTableSize: storeMemTable})
	if err != nil {
		t.Fatalf("nodetest: open the KV: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("nodetest: close the KV: %v", err)
		}
	})
	// Each wrapper goes over the one before it, so a count is of what
	// reached Badger, past any fault.
	h.db, h.cfg.KV = db, db
	if h.synced {
		h.updates = &kv.Counting{KV: db}
		h.cfg.KV = h.updates
	}
	if faulted {
		h.kv = kvtest.NewFaultKV(h.cfg.KV)
		h.fence = &crashFence{KV: h.kv, now: h.now.Now}
		h.cfg.KV = h.fence
	}
	if h.cfg.KV != db {
		h.cfg.KV = collectedKV{KV: h.cfg.KV, Collector: db}
	}
}

// collectedKV is a wrapper over Badger that still exports Badger's series:
// the node registers its KV's series only when the KV is a collector, which
// a wrapper embedding kv.KV is not.
type collectedKV struct {
	kv.KV
	prometheus.Collector
}

// openStore opens Store over the KV itself, not the FaultKV: the records a
// test writes as another node would are not the node's calls a fault
// targets.
func (h *Harness) openStore(t testing.TB) {
	t.Helper()
	st, err := metadata.Open(t.Context(), h.db)
	if err != nil {
		t.Fatalf("nodetest: open the store: %v", err)
	}
	h.store = st
}

// stopsBeforeItsStore has the test's end stop the node before the KV openKV opened for it
// closes. The stop a test registers with New's node runs after that close, and a client's
// session, whose end the node writes to the store, would then never end.
func (h *Harness) stopsBeforeItsStore(t testing.TB) {
	t.Helper()
	t.Cleanup(func() { h.Stop(t) })
}

// build builds a node over the harness's KV, which the node then owns.
func (h *Harness) build(t testing.TB) {
	t.Helper()
	h.cfg.Metrics = metrics.New("test", "test")
	// decision: the journal syncs nothing to the device, but under Device,
	// and does the rest on the platform's storage as a node does, spare
	// conditioning included. A crash here is the seam's record, not the
	// device's, so a sync would only make the node wait on the host's disk:
	// its spare pool, past readiness's bound on a busy one. Overturned if a
	// node test must show data surviving a power loss, which needs a harness
	// that drops the page cache.
	h.cfg.Journal = h.journal()
	switch {
	case h.seam != nil:
		// A view per node: the one before a crash fails every call after it.
		h.cfg.Journal = append(h.cfg.Journal, journal.WithStorage(h.seam.FS()))
	case !h.synced:
		h.cfg.Journal = append(h.cfg.Journal, journaltest.UnsyncedStorage())
	}
	n, err := h.newNode(h.cfg)
	if err != nil {
		t.Fatalf("nodetest: build the node: %v", err)
	}
	h.node = n
}

// hostClock is the node's clock under Device, as dfs start builds it: the
// host's time, elapsed time from a monotonic origin, and the runtime's
// timers.
type hostClock struct{ origin time.Time }

func newHostClock() hostClock { return hostClock{origin: time.Now()} }

func (hostClock) Now() time.Time { return time.Now() }

func (c hostClock) Elapsed() time.Duration { return time.Since(c.origin) }

func (hostClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// budgetNotZero is the record a node logs at its stop for each budget not at
// zero (RFC 24 §2.7).
const budgetNotZero = "node: budget not at zero after the adapters and the filesystem stopped"

// failOnBudget hands every record on, and fails t on a budget not at zero.
// The node logs that record on the logger it is handed, never on one derived
// with With, so only Handle is wrapped.
type failOnBudget struct {
	slog.Handler
	t testing.TB
}

func (h failOnBudget) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == budgetNotZero {
		var attrs []string
		r.Attrs(func(a slog.Attr) bool {
			attrs = append(attrs, a.String())
			return true
		})
		h.t.Errorf("nodetest: %s: %s", r.Message, strings.Join(attrs, " "))
	}
	return h.Handler.Handle(ctx, r)
}

// Preflight runs the node's start check with a mount that suits the host, so
// a test of what the check reads does not depend on the mount of the machine
// it runs on. The tests of dfs start call it here because only start.go may
// import the node in that package.
func Preflight(ctx context.Context, storeDir, v1Root string, devices []string, clock engine.Clock) error {
	return node.Preflight(ctx, storeDir, nil, v1Root, devices, clock, journaltest.SuitableMount())
}
