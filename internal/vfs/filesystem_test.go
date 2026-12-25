package vfs

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	identitysrv "github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/identity/identitymem"
	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/internal/vfs/lockorder"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// fixture is a built filesystem over an in-memory store, the in-memory
// Content over that store behind its fault wrapper, and an open-state table
// the test started as the node does: with the filesystem as its Sink and
// Admission as its Order.
type fixture struct {
	*Filesystem
	tab     *openstate.Table
	fs      *metadatatest.FS
	clock   *sim.TestClock
	content *contenttest.Memory       // the fixture's share bound
	engine  *contenttest.FaultContent // content, as the filesystem calls it
	entries *entriesRead
}

func memKV(tb testing.TB) kv.KV {
	db, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	return db
}

func newFixture(t testing.TB, events vfs.Events) *fixture {
	t.Helper()
	return newFixtureOf(t, Deps{Events: events})
}

// newFixtureOf is newFixture over d's Events and Metrics.
func newFixtureOf(t testing.TB, d Deps) *fixture {
	t.Helper()
	return newFixtureOver(t, d, metadatatest.NewFS(t, memKV))
}

// newFixtureOver is newFixtureOf over fs.
func newFixtureOver(t testing.TB, d Deps, fs *metadatatest.FS) *fixture {
	t.Helper()
	// The administrator holds a uid, so that it signs in as itself rather
	// than as the share's anonymous principal.
	admin := entity.User{Principal: fs.Admin.Principal, Name: "admin", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "100"}, {Scheme: entity.SchemeSID, Value: "sid-100"}}}
	if _, err := fs.Store.ControlPlane().PutUser(t.Context(), admin, userGeneration(t, fs.Store, admin.Principal), entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	clock := sim.NewTestClock(time.Unix(0, 0))
	entries := &entriesRead{Entries: fs.Store.Namespace()}
	tab, err := openstate.New(openstate.Deps{Records: fs.Store, Clients: fs.Store.Clients(), Opens: fs.Store.Opens(), Entries: entries, Node: entity.NodeID{15: 1}, Clock: clock, Rand: rand.Reader})
	if err != nil {
		t.Fatal(err)
	}
	// The content reads the wall clock, as the store stamps its records by
	// it, so what a write stages is newer than the record it lands on.
	content := contentOver(wallClock{}, fs.Store, fs.Share.ID)
	engine := contenttest.Faults(content)
	d.Meta, d.Open, d.Engine = fs.Store, tab, engine
	if d.Identity == nil {
		d.Identity = identitymem.New(t, fs.Store)
	}
	s, err := New(d)
	if err != nil {
		t.Fatal(err)
	}
	if err := tab.Start(t.Context(), s, s.Admission); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tab.Stop)
	return &fixture{Filesystem: s, tab: tab, fs: fs, clock: clock, content: content, engine: engine, entries: entries}
}

// entriesRead is the store's entries, holding each answer back until after
// returns, when it is set.
type entriesRead struct {
	openstate.Entries
	after func()
}

func (e *entriesRead) HasEntries(ctx context.Context, share entity.ShareID, dir entity.FileID) (bool, error) {
	held, err := e.Entries.HasEntries(ctx, share, dir)
	if e.after != nil {
		e.after()
	}
	return held, err
}

// newFilesystem is a serving filesystem, drained and stopped when the test
// ends.
func newFilesystem(t *testing.T) *Filesystem {
	t.Helper()
	f := newFixture(t, nil)
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.Drain(context.Background())
		_ = f.Stop()
	})
	return f.Filesystem
}

// startedHere matches a goroutine running the filesystem's own code, a frame
// in one of its non-test files, whatever started it.
var startedHere = regexp.MustCompile(`goroutine \d+ \[[^\n]*\n(?:[^\n]+\n)*?[^\n]*/internal/vfs/(?:[a-z]+/)*[a-z]+\.go:`)

// filesystemGoroutines is how many goroutines the filesystem started are
// running.
func filesystemGoroutines() int {
	buf := make([]byte, 1<<22)
	buf = buf[:runtime.Stack(buf, true)]
	return len(startedHere.FindAll(buf, -1))
}

// settles reports whether filesystemGoroutines reaches want within a second.
func settles(want int) bool {
	for range 100 {
		if filesystemGoroutines() == want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// callAll calls every Service method of s with zero arguments, but one
// reference in each list, and answers each one's errors by method name,
// nil included.
func callAll(s vfs.Service) map[string][]error {
	got := map[string][]error{}
	v := reflect.ValueOf(s)
	ctx := reflect.ValueOf(context.Background())
	it := reflect.TypeFor[vfs.Service]()
	for i := range it.NumMethod() {
		name := it.Method(i).Name
		m := v.MethodByName(name)
		args := []reflect.Value{ctx}
		for j := 1; j < m.Type().NumIn(); j++ {
			in := m.Type().In(j)
			a := reflect.Zero(in)
			if in.Kind() == reflect.Slice && in.Elem().Kind() == reflect.Struct {
				a = reflect.MakeSlice(in, 1, 1)
			}
			args = append(args, a)
		}
		for _, r := range m.Call(args) {
			switch r.Type() {
			case reflect.TypeFor[error]():
				err, _ := r.Interface().(error)
				got[name] = append(got[name], err)
			case reflect.TypeFor[[]error]():
				got[name] = append(got[name], r.Interface().([]error)...)
			}
		}
	}
	return got
}

// Neither New nor Start starts a goroutine; Start starts the filesystem once.
func TestNewStartsNothingAndStartRunsOnce(t *testing.T) {
	f := newFixture(t, nil)
	if n := filesystemGoroutines(); n != 0 {
		t.Fatalf("New started %d goroutines", n)
	}
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Start(t.Context()); err == nil {
		t.Fatal("a serving filesystem started again")
	}
	if n := filesystemGoroutines(); n != 0 {
		t.Errorf("the filesystem runs %d goroutines after Start, want none", n)
	}
	_ = f.Drain(t.Context())
	_ = f.Stop()
}

// After Stop none of the filesystem's goroutines run, and the store and open
// state it was handed still serve a direct call.
func TestStopLeavesNoGoroutineAndClosesNothing(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(); err != nil {
		t.Fatal(err)
	}
	if !settles(0) {
		t.Errorf("%d of the filesystem's goroutines run after Stop", filesystemGoroutines())
	}
	if _, err := f.tab.Clients().AddSession(t.Context(), 1, entity.NodeID{}, nil, nil); errors.Is(err, openstate.ErrStopped) {
		t.Errorf("open state is stopped after the filesystem's Stop: %v", err)
	}
	if _, err := f.fs.Store.Files().Get(t.Context(), f.fs.Admin, f.fs.Root); err != nil {
		t.Errorf("the store no longer serves after the filesystem's Stop: %v", err)
	}
}

// The filesystem moves through built, serving, draining and stopped once each,
// in that order; Stop also ends a filesystem never started.
func TestTheLifecycleRunsOnceInOrder(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.Drain(t.Context()); err == nil {
		t.Error("a built filesystem drained")
	}
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(); err == nil {
		t.Error("a serving filesystem stopped without draining")
	}
	if err := f.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.Drain(t.Context()); err == nil {
		t.Error("a draining filesystem drained again")
	}
	if err := f.Start(t.Context()); err == nil {
		t.Error("a draining filesystem started")
	}
	if err := f.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(); err == nil {
		t.Error("a stopped filesystem stopped again")
	}

	g := newFixture(t, nil)
	if err := g.Stop(); err != nil {
		t.Errorf("a filesystem never started did not stop: %v", err)
	}
	if err := g.Start(t.Context()); err == nil {
		t.Error("a stopped filesystem started")
	}
}

// Drain returns only once every admitted call has answered.
func TestDrainJoinsEveryAdmittedCall(t *testing.T) {
	s := newFilesystem(t)
	var dones []func()
	for range 64 {
		_, done, err := s.enter(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		dones = append(dones, done)
	}
	if n := testutil.ToFloat64(s.inflight); n != 64 {
		t.Errorf("vfs_inflight_calls is %v with 64 calls admitted", n)
	}
	drained := make(chan error)
	go func() { drained <- s.Drain(context.Background()) }()
	for _, done := range dones[:63] {
		done()
	}
	select {
	case err := <-drained:
		t.Fatalf("Drain returned with a call still to answer: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	dones[63]()
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if n := testutil.ToFloat64(s.inflight); n != 0 {
		t.Errorf("vfs_inflight_calls is %v with every call answered", n)
	}
}

// Before Start, from the moment Drain begins and after Stop, every call is
// refused ErrUnavailable before its body runs; while serving, none is. The
// filesystem holds an identity server with a State applied, since without
// either the Principals area's bodies answer ErrUnavailable too.
func TestACallOutsideServingIsUnavailable(t *testing.T) {
	store := metadatatest.NewFS(t, memKV)
	srv, err := identitysrv.New(identitysrv.Deps{Store: store.Store, Clock: sim.NewTestClock(time.Unix(0, 0))})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Apply(identitysrv.State{Settings: identitysrv.Settings{NetBIOSName: "NAS", IDSource: identity.DefaultIDSource()}}); err != nil {
		t.Fatal(err)
	}
	f := newFixtureOver(t, Deps{Auth: srv, Names: srv}, store)
	refused := func(when string) {
		for m, errs := range callAll(f) {
			for _, err := range errs {
				if !errors.Is(err, vfs.ErrUnavailable) {
					t.Errorf("%s: %s answered %v, want ErrUnavailable before its body", when, m, err)
				}
			}
		}
	}
	refused("built")
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for m, errs := range callAll(f) {
		for _, err := range errs {
			if errors.Is(err, vfs.ErrUnavailable) {
				t.Errorf("serving: %s answered %v, want its body's answer", m, err)
			}
		}
	}

	_, done, err := f.enter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan error)
	go func() { drained <- f.Drain(context.Background()) }()
	for f.inState() != draining {
		runtime.Gosched()
	}
	refused("draining")
	done()
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(); err != nil {
		t.Fatal(err)
	}
	refused("stopped")
}

func (fs *Filesystem) inState() state {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.state
}

// At its context's deadline Drain ends the admitted calls' contexts, and
// still returns only once they have answered.
func TestDrainEndsAdmittedCallsAtItsDeadline(t *testing.T) {
	s := newFilesystem(t)
	ctx, done, err := s.enter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	dctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	drained := make(chan error)
	go func() { drained <- s.Drain(dctx) }()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("an admitted call's context outlived Drain's deadline")
	}
	select {
	case err := <-drained:
		t.Fatalf("Drain returned before the call it cancelled answered: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	done()
	if err := <-drained; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Drain past its deadline answered %v", err)
	}
}

// Drain with nothing admitted answers nil, even on a context already ended,
// whether no call was ever admitted or every admitted call has answered.
func TestDrainWithNothingAdmittedAnswersNil(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for i := range 20 {
		f := newFixture(t, nil)
		if err := f.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			_, done, err := f.enter(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			done()
		}
		err := f.Drain(ended)
		_ = f.Stop()
		if err != nil {
			t.Fatalf("drain %d of an idle filesystem on an ended context: %v", i, err)
		}
	}
}

// Stop refuses while Drain still waits for an admitted call, and leaves that
// call's context alive; once Drain returns, Stop succeeds.
func TestStopRefusesWhileDrainWaits(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, done, err := f.enter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	drained := make(chan error)
	go func() { drained <- f.Drain(context.Background()) }()
	for f.inState() != draining {
		runtime.Gosched()
	}
	if err := f.Stop(); err == nil {
		t.Error("Stop succeeded while Drain waited for an admitted call")
	}
	if err := ctx.Err(); err != nil {
		t.Errorf("a refused Stop ended an admitted call's context: %v", err)
	}
	done()
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if err := f.Stop(); err != nil {
		t.Errorf("Stop after Drain returned: %v", err)
	}
}

// The filesystem registers its in-flight gauge, its callback error counter
// and its caller cache's entries against their bound with the registerer it
// is handed.
func TestNewRegistersItsMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	f := newFixtureOf(t, Deps{Metrics: reg})
	for _, name := range []string{"dittofs_vfs_inflight_calls", "dittofs_vfs_caller_cache_entries", "dittofs_vfs_caller_cache_entries_limit"} {
		if n, err := testutil.GatherAndCount(reg, name); n != 1 {
			t.Errorf("%s registered %d times (%v), want once", name, n, err)
		}
	}
	want := fmt.Sprintf("# HELP dittofs_vfs_caller_cache_entries_limit The most callers the cache holds before it evicts the least recently used.\n# TYPE dittofs_vfs_caller_cache_entries_limit gauge\ndittofs_vfs_caller_cache_entries_limit %d\n", maxCallers)
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "dittofs_vfs_caller_cache_entries_limit"); err != nil {
		t.Errorf("the caller cache's bound, as registered: %v", err)
	}
	f.callbackErrors.WithLabelValues("RecallAny").Inc()
	if n, err := testutil.GatherAndCount(reg, "dittofs_vfs_callback_errors_total"); n != 1 {
		t.Errorf("dittofs_vfs_callback_errors_total registered %d times (%v), want once", n, err)
	}
}

// Admission holds f's admission lock in the filesystem's own lock tables until
// its unlock.
func TestAdmissionHoldsTheFilesAdmissionLock(t *testing.T) {
	s := newFilesystem(t)
	unlock := s.Admission(entity.FileID{1})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if release, err := s.locks.Take(ctx, lockorder.Set{Admit: []lockorder.Key{{1}}}); err == nil {
		release()
		t.Error("a call took an admission lock open state holds")
	}
	unlock()
	release, err := s.locks.Take(t.Context(), lockorder.Set{Admit: []lockorder.Key{{1}}})
	if err != nil {
		t.Fatalf("a call could not take an admission lock once open state unlocked it: %v", err)
	}
	release()
}

// setEngine makes m the content the filesystem calls, behind a fault
// wrapper, so the fixture's helpers and a restart over it reach m too.
func (f *fixture) setEngine(m *contenttest.Memory) {
	f.content = m
	f.engine = contenttest.Faults(m)
	f.Filesystem.engine = f.engine
}

// on runs fn with the file each call of op names as the call reaches the
// engine, then passes it through; nil clears what was set on op.
func (f *fixture) on(op contenttest.Op, fn func(entity.FileID)) {
	if fn == nil {
		f.engine.On(op, nil)
		return
	}
	f.engine.On(op, func(_ context.Context, c contenttest.Call) error {
		fn(c.File)
		return nil
	})
}

// fail makes every call of op answer err without reaching the engine; nil
// clears what was set on op.
func (f *fixture) fail(op contenttest.Op, err error) {
	if err == nil {
		f.engine.On(op, nil)
		return
	}
	f.engine.On(op, func(context.Context, contenttest.Call) error { return err })
}

// synced records the extent of each Commit reaching the engine from now on,
// passing it through, until another fault is set on Commit. Every Commit it
// records runs on the test's goroutine.
func (f *fixture) synced() *[]entity.Extent {
	var xs []entity.Extent
	f.engine.On(contenttest.OpCommit, func(_ context.Context, c contenttest.Call) error {
		xs = append(xs, c.Extent)
		return nil
	})
	return &xs
}

// deletes counts the Deletes reaching the engine from now on, passing each
// through, until another fault is set on Delete.
func (f *fixture) deletes() *atomic.Int64 {
	var n atomic.Int64
	f.engine.On(contenttest.OpDelete, func(context.Context, contenttest.Call) error {
		n.Add(1)
		return nil
	})
	return &n
}

// contentOver is the in-memory Content over st, reading clock, with shares
// bound.
func contentOver(clock contenttest.Clock, st *metadata.Store, shares ...entity.ShareID) *contenttest.Memory {
	c := contenttest.NewOver(clock, st)
	for _, s := range shares {
		c.Bind(s)
	}
	return c
}

// wallClock is the time now.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }
