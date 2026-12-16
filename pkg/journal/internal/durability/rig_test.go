package durability

import (
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/kit"
)

const rigCap = int64(64 << 10)

var rigIdentity = core.JournalID{0xd, 0xc, 0xa, 0xb}

// testDomains is the file append domain table a test hands the layer: one
// mutex per file, with a count of how many Locks were taken.
type testDomains struct {
	mu    sync.Mutex
	locks map[core.FileID]*sync.Mutex
	taken int
	// held is how many file domains are held now, and mostHeld the most that
	// were held at once.
	held, mostHeld int
	// order is every file whose domain was taken, in the order taken.
	order []core.FileID
}

func (d *testDomains) Lock(id core.FileID) func() {
	d.mu.Lock()
	m, ok := d.locks[id]
	if !ok {
		if d.locks == nil {
			d.locks = map[core.FileID]*sync.Mutex{}
		}
		m = new(sync.Mutex)
		d.locks[id] = m
	}
	d.taken++
	d.mu.Unlock()
	m.Lock()
	d.mu.Lock()
	d.held++
	d.mostHeld = max(d.mostHeld, d.held)
	d.order = append(d.order, id)
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		d.held--
		d.mu.Unlock()
		m.Unlock()
	}
}

// heldBy reports whether id's file domain is held now, by anyone: a probe
// that takes the domain only when it is free, and gives it back at once.
func (d *testDomains) heldBy(id core.FileID) bool {
	d.mu.Lock()
	m, ok := d.locks[id]
	d.mu.Unlock()
	if !ok {
		return false
	}
	if !m.TryLock() {
		return true
	}
	m.Unlock()
	return false
}

// heldNow returns how many file domains are held now.
func (d *testDomains) heldNow() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held
}

// rig is a Durability over n real streams on a seam.
type rig struct {
	d       *Durability
	streams *segment.Streams
	seam    *kit.Seam
	clock   kit.DrivenClock
	domains *testDomains
	pool    *segment.Pool
	set     *segment.Set
	spares  int64
	// sinks are the sinks the streams were built over, so a test can call
	// Track and Synced on one directly.
	sinks map[uint32]segment.Sink
	// onStream hands each fileOn caller a candidate no earlier caller
	// looked at, for a file's first interest is its placement, and one
	// looked-at file takes the stream the room gave it for good.
	onStream byte
	// ix is the index the layer lifts and fails records through, and acct
	// every delta the layer handed to Config.Account.
	ix   *index.Index
	acct *accountLog
	// lastSeq is the sequence number the last publish drew.
	lastSeq atomic.Uint64
	// keptPages holds the segments of a failed window whose pages still read
	// back; the re-read of any other failed window's segment fails with an I/O
	// error, as a segment whose pages a failed sync left unreliable.
	keptPages sync.Map
}

// accountLog records every delta the layer accounts.
type accountLog struct {
	mu     sync.Mutex
	deltas []index.HeldDelta
}

func (a *accountLog) record(hd index.HeldDelta) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deltas = append(a.deltas, hd)
}

// all returns a copy of the deltas received so far.
func (a *accountLog) all() []index.HeldDelta {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]index.HeldDelta(nil), a.deltas...)
}

// newRig builds n streams whose sinks are the layer's, and starts the layer.
// The cleanups run in reverse: the layer stops first, then the streams close,
// then the cache shuts down and the pool stops. One rig per test: the
// profiler's watches must not overlap.
func newRig(t *testing.T, n int) *rig { return newRigStarted(t, n, nil) }

func newRigStarted(t *testing.T, n int, tracer core.Tracer) *rig {
	t.Helper()
	r := newRigTracing(t, n, tracer)
	r.d.Start(r.streams)
	return r
}

func newRigUnstarted(t *testing.T, n int) *rig { return newRigTracing(t, n, nil) }

// newRigTracing is newRigUnstarted with a tracer on the layer.
func newRigTracing(t *testing.T, n int, tracer core.Tracer) *rig {
	t.Helper()
	return newRigConfigured(t, n, func(c *Config) { c.Tracer = tracer })
}

// newRigLogging is newRigTracing with a logger on the layer.
func newRigLogging(t *testing.T, n int, tracer core.Tracer, log *slog.Logger) *rig {
	t.Helper()
	return newRigConfigured(t, n, func(c *Config) { c.Tracer, c.Log = tracer, log })
}

// newRigConfigured is newRigUnstarted with the layer's Config adjusted by cfg
// before the layer is built.
func newRigConfigured(t *testing.T, n int, cfg func(*Config)) *rig {
	t.Helper()

	seam, err := kit.NewSeam(t.TempDir())
	if err != nil {
		t.Fatalf("the seam could not be made: %v", err)
	}
	set := segment.NewSet(rigCap, nil)
	maker := segment.NewMaker(seam.FS(), set, 1<<62, 0, nil)
	pool := segment.NewPool(maker, segment.Targets{Content: 2 * n}, nil, nil)
	t.Cleanup(func() { pool.Stop() })
	pool.Start()
	for deadline := time.Now().Add(5 * time.Second); pool.Counters().Spares < int64(2*n); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the pool never readied its spares: %+v", pool.Counters())
		}
	}
	cache := segment.NewDescriptors(seam.FS(), format.SegmentName, core.NewDescriptorBudget(64))
	t.Cleanup(func() {
		if err := cache.Shutdown(); err != nil {
			t.Errorf("the cache's Shutdown: %v", err)
		}
	})
	clock := kit.NewStopwatchClock()
	domains := &testDomains{}
	c := testConfig(t, clock, domains)
	acct := &accountLog{}
	c.Account = acct.record
	cfg(&c)
	d, err := New(c)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The core's own wiring (pool.OnSpare(d.SpareLanded)): the rig runs the
	// pool the production one does, so its passes answer a spare landing.
	pool.OnSpare(d.SpareLanded)
	sinks := map[uint32]segment.Sink{}
	streams := segment.NewStreams(n, rigIdentity, set, pool, cache, func(no uint32) segment.Sink {
		s := d.Sink(no)
		sinks[no] = s
		return s
	})
	t.Cleanup(func() { _ = streams.Close() })
	t.Cleanup(d.Stop)
	// The streams add the pool's opening spare to its goal: wait for its
	// make, so no make is in flight when a test holds the next one.
	if err := pool.WaitSpares(t.Context()); err != nil {
		t.Fatalf("WaitSpares once the streams were built: %v", err)
	}
	r := newRigOver(d, streams, seam, clock, domains, pool, set, n, sinks, c, acct)
	// The re-append of a held record is pinned to one that always fails, so a
	// hold a test made stays held and its segment claimed while the test reads
	// the state; a test of the re-append itself installs d.reappendHeld before
	// the layer starts. With any non-nil seam the worker repoints the index
	// to the copy of a held record and, while the seam fails, logs an Error on
	// every tick.
	d.reappend = func(*stream, ownedCopy) (segment.Location, error) { return segment.Location{}, errPinnedHold }
	// This seam is the read of both readCopy and the re-read of a failed
	// window, so production's st.s.ReadAt branch runs only in a test that sets
	// d.readCopyAt to nil before Start, as
	// TestReappendReadsTheFailedSegmentThroughTheStream does. It always reads
	// through stream 0, and a read of a pending window's segment gets EIO
	// unless keptPages lists the segment: readCopy treats that as deciding
	// nothing, and the re-read fails the record.
	d.readCopyAt = func(seg core.SegmentID, p []byte, off int64) (int, error) {
		if _, kept := r.keptPages.Load(seg); !kept && r.inPendingWindow(seg) {
			return 0, syscall.EIO
		}
		return streams.Stream(0).ReadAt(seg, p, off)
	}
	return r
}

// inPendingWindow reports whether a pending window of any stream is of seg.
func (r *rig) inPendingWindow(seg core.SegmentID) bool {
	r.d.mu.Lock()
	sts := make([]*stream, 0, len(r.d.made))
	for _, st := range r.d.made {
		sts = append(sts, st)
	}
	r.d.mu.Unlock()
	for _, st := range sts {
		st.mu.Lock()
		found := slices.ContainsFunc(st.windows, func(w *window) bool { return w.seg == seg })
		st.mu.Unlock()
		if found {
			return true
		}
	}
	return false
}

func newRigOver(d *Durability, streams *segment.Streams, seam *kit.Seam, clock kit.DrivenClock, domains *testDomains, pool *segment.Pool, set *segment.Set, n int, sinks map[uint32]segment.Sink, c Config, acct *accountLog) *rig {
	return &rig{d: d, streams: streams, seam: seam, clock: clock, domains: domains, pool: pool, set: set, spares: int64(2 * n), sinks: sinks, ix: c.Index, acct: acct}
}

// testConfig is the Config every test starts from: the loss state's directory,
// counters and marker are the ones a test that never loses does not look at.
func testConfig(t testing.TB, clock core.Clock, domains Domains) Config {
	t.Helper()
	counters := &index.Counters{}
	if err := counters.SetVersionLimit(core.Version{Counter: 1 << 40}); err != nil {
		t.Fatalf("SetVersionLimit: %v", err)
	}
	return Config{
		Clock:             clock,
		Domains:           domains,
		Index:             index.New(1 << 20),
		Dir:               t.TempDir(),
		Identity:          rigIdentity,
		ObserveCallerSync: true,
		Counters:          counters,
		MarkLoss: func(core.FileID, core.Extent, core.Version) (index.HeldDelta, []core.SegmentID, error) {
			return index.HeldDelta{}, nil, nil
		},
	}
}

// errPinnedHold is what the rig's pinned re-append of a held record returns.
var errPinnedHold = errors.New("the test pinned the hold")

// file returns a file id distinguished by b.
func file(b byte) core.FileID { return core.NewFileID([16]byte{b}) }

// appendWrite appends one write record of the file and returns its location.
func (r *rig) appendWrite(t *testing.T, f core.FileID, off int64, payload string) segment.Location {
	t.Helper()
	h := format.RecordHeader{
		Kind:    format.KindWrite,
		File:    f,
		Extent:  core.Extent{Off: off, Len: int64(len(payload))},
		Version: core.Version{Counter: uint64(off + 1)},
		Tag:     1,
	}
	p, err := r.streams.For(f).Append(h, format.RecordBody{Payload: []byte(payload), MTime: 1})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	return p.Loc
}

// appendKind appends a record of kind k with no payload.
func (r *rig) appendKind(t *testing.T, f core.FileID, k format.Kind, body format.RecordBody) segment.Location {
	t.Helper()
	h := format.RecordHeader{Kind: k, File: f, Extent: core.Extent{Len: int64(len(body.Payload))}, Version: core.Version{Counter: 9}, Tag: 1}
	p, err := r.streams.For(f).Append(h, body)
	if err != nil {
		t.Fatalf("Append of %v: %v", k, err)
	}
	return p.Loc
}

// syncStream syncs the stream the file lives on directly, the way a seal or
// another caller would.
func (r *rig) syncStream(t *testing.T, f core.FileID) {
	t.Helper()
	if err := r.streams.For(f).Sync(); err != nil {
		t.Fatalf("Stream.Sync: %v", err)
	}
}

// ledgerLen returns how many entries the stream's ledger holds.
func (r *rig) ledgerLen(no int) int {
	st := r.d.made[uint32(no)]
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.ledger)
}

// settlePool waits until the pool has refilled its spares, so the directory
// syncs its background work issues are over.
func (r *rig) settlePool(t *testing.T) {
	t.Helper()
	eventually(t, "the pool to refill its spares", func() bool { return r.pool.Counters().Spares >= r.spares })
}

// eventually polls cond for up to five seconds of real time: a failure
// deadline only, the worker's own goroutine being what it waits on.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
