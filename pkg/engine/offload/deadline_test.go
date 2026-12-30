package offload_test

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// backstop is the most real time a row waits for something it caused: a
// pass reaching a hung call, or ending once the clock passed its deadline.
const backstop = 30 * time.Second

// errReleased is what a hung call answers when the row releases it rather
// than its deadline ending it.
var errReleased = errors.New("a hung call released by the row")

// hang is a fault that holds the first call it wraps until the call's
// context ends or the row releases it, then passes every later call through.
type hang struct {
	entered chan struct{}
	release chan struct{}
	open    func()
	mu      sync.Mutex
	fired   bool
	ctx     context.Context // the held call's
	name    remote.Name     // the block a hung Upload or Commit was to name
}

func newHang(t *testing.T) *hang {
	h := &hang{entered: make(chan struct{}), release: make(chan struct{})}
	h.open = sync.OnceFunc(func() { close(h.release) })
	t.Cleanup(h.open)
	return h
}

// first reports whether this call is the one to hold, once.
func (h *hang) first() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fired {
		return false
	}
	h.fired = true
	return true
}

// hold holds the call until ctx ends or the row releases it.
func (h *hang) hold(ctx context.Context) error {
	h.mu.Lock()
	h.ctx = ctx
	h.mu.Unlock()
	close(h.entered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.release:
		return errReleased
	}
}

// held is the held call's context.
func (h *hang) held() context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ctx
}

// named records the block the held call was to name.
func (h *hang) named(n remote.Name) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.name = n
}

// block is the block the held call was to name.
func (h *hang) block() remote.Name {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.name
}

// hungStore is the metadata store's content view whose first call of op
// hangs.
type hungStore struct {
	offload.Store
	op string
	h  *hang
}

func (s hungStore) CoveringRecords(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	if s.op == "covering" && s.h.first() {
		return func(yield func(entity.Span, error) bool) { yield(entity.Span{}, s.h.hold(ctx)) }
	}
	return s.Store.CoveringRecords(ctx, share, file, off, n)
}

func (s hungStore) Intend(ctx context.Context, ns entity.NamespaceID, name entity.BlockName, i entity.Intent) error {
	if s.op == "intent" && s.h.first() {
		return s.h.hold(ctx)
	}
	return s.Store.Intend(ctx, ns, name, i)
}

func (s hungStore) Commit(ctx context.Context, bc entity.BlockCommit) (entity.CommitResult, error) {
	if s.op == "commit" && s.h.first() {
		s.h.named(remote.Name(bc.Name))
		return entity.CommitResult{}, s.h.hold(ctx)
	}
	return s.Store.Commit(ctx, bc)
}

// hungChain is a chain whose first Pin hangs, as one whose key cache missed
// and whose metadata store read hung.
type hungChain struct {
	offload.Chain
	h *hang
}

func (c hungChain) Pin(ctx context.Context, ns entity.NamespaceID) (transform.Attempt, error) {
	if c.h.first() {
		return nil, c.h.hold(ctx)
	}
	return c.Chain.Pin(ctx, ns)
}

// hungFlow is a flow whose first Upload hangs, recording its block: before
// any worker runs its attempt, standing for a put waiting in the syncer's
// queue, whose wait answers the bare context error, or, started, once a
// worker ran it. A fault in the syncer's place: no real queue is exercised.
type hungFlow struct {
	offload.Flow
	h       *hang
	started bool
}

func (f hungFlow) Upload(ctx context.Context, name remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	if !f.h.first() {
		return f.Flow.Upload(ctx, name, size, attempt)
	}
	f.h.named(name)
	if !f.started {
		return f.h.hold(ctx)
	}
	return f.Flow.Upload(ctx, name, size, func(ctx context.Context, m remote.Meter) error {
		if err := attempt(ctx, m); err != nil {
			return err
		}
		return f.h.hold(ctx)
	})
}

// hungMaterial is a key provider whose first Current hangs, as one whose key
// cache missed and whose metadata store read hung.
type hungMaterial struct {
	offload.Material
	h *hang
}

func (m hungMaterial) Current(ctx context.Context, ns entity.NamespaceID, kind string) (keys.MaterialID, error) {
	if m.h.first() {
		return keys.MaterialID{}, m.h.hold(ctx)
	}
	return m.Material.Current(ctx, ns, kind)
}

// RFC 8 §6.3 O1: a hang in each state whose call takes a context ends the
// pass once the metadata deadline passes on the clock, never sleeping, and
// not a second before it: the file is Retry with the state's deadline,
// nothing is reported, and once the fault clears the next pass offloads
// every byte. A block the hung commit named keeps no intent: the pass
// abandoned it. A state left unbounded holds the pass past its deadline,
// which the row's backstop turns into a failed check; one bounded shorter
// ends its call before the clock reaches the deadline.
func TestAHungStateEndsAtItsDeadline(t *testing.T) {
	for _, r := range []struct {
		name string
		set  func(c *carving, h *hang)
	}{
		{"capture", func(c *carving, h *hang) {
			capture := c.p.Capture
			c.p.Capture = func(ctx context.Context, ids []entity.FileID) ([]journal.Capture, func(), error) {
				if h.first() {
					return nil, nil, h.hold(ctx)
				}
				return capture(ctx, ids)
			}
		}},
		{"carve", func(c *carving, h *hang) { c.d.Store = hungStore{c.d.Store, "covering", h} }},
		// The pin and the material check are the Intent state's.
		{"intent-pin", func(c *carving, h *hang) { c.d.Chain = hungChain{c.d.Chain, h} }},
		{"intent-material", func(c *carving, h *hang) { c.d.Material = hungMaterial{c.d.Material, h} }},
		{"intent", func(c *carving, h *hang) { c.d.Store = hungStore{c.d.Store, "intent", h} }},
		{"commit", func(c *carving, h *hang) { c.d.Store = hungStore{c.d.Store, "commit", h} }},
		// The commit's guards take its deadline too: a hang there is the
		// commit state's.
		{"commit-guard", func(c *carving, h *hang) {
			guard := c.p.Guard
			c.p.Guard = func(ctx context.Context, ids []entity.FileID) (func(), error) {
				if h.first() {
					return nil, h.hold(ctx)
				}
				return guard(ctx, ids)
			}
		}},
	} {
		state, _, _ := strings.Cut(r.name, "-")
		t.Run(r.name, func(t *testing.T) {
			f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 120, shortFile)
			h := newHang(t)
			r.set(c, h)
			done := make(chan []workqueue.Result, 1)
			go func() { done <- offload.Run(t.Context(), c.d, c.p) }()
			select {
			case <-h.entered:
			case <-time.After(backstop):
				h.open()
				t.Fatalf("the pass never reached the %s call; it answered %v", state, <-done)
			}
			// A commit still running when the clock moves would fence the node.
			if err := f.E.Idle(t.Context(), f.Share.ID); err != nil {
				t.Fatal(err)
			}
			f.Clock.Advance(offload.MetadataDeadline - time.Second)
			if ended(h.held()) {
				h.open()
				t.Fatalf("the hung %s call ended before its deadline, %v: %v", state, offload.MetadataDeadline, h.held().Err())
			}
			f.Clock.Advance(time.Second)
			var rs []workqueue.Result
			select {
			case rs = <-done:
			case <-time.After(backstop):
				h.open()
				t.Fatalf("the pass outlived its %s deadline; released, it answered %v", state, <-done)
			}
			if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, offload.ErrDeadline) || !strings.Contains(rs[0].Err.Error(), state) {
				t.Fatalf("results %v, want the file Retry with the %s deadline", rs, state)
			}
			// The store's call saw the deadline as one, so it counts the cut.
			if err := h.held().Err(); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("the hung %s call's context: Err() = %v, want context.DeadlineExceeded", state, err)
			}
			stillDirty(t, f, id, content)
			if state == "commit" {
				// A guard or commit that passed its deadline still times its stay.
				if st := c.p.Stats.Pipeline().PipelineStateSeconds["commit"]; st.Count != 1 || st.Total != offload.MetadataDeadline {
					t.Errorf("PipelineStateSeconds[commit] %+v, want one stay of %v", st, offload.MetadataDeadline)
				}
			}
			noOrphan(t, f, h)
			if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
				t.Fatalf("once the fault cleared: results %v, want the file Done", rs)
			}
			if got := f.Offloaded(id); !slices.Equal(got, whole(int64(len(content)))) {
				t.Errorf("once the fault cleared: Offloaded %v, want the whole file", got)
			}
		})
	}
}

// settle is how long a row waits to see a context it expects live end: a
// deadline's cancel runs on its own goroutine once the clock fires it, which
// no clock step reaches.
const settle = 100 * time.Millisecond

// ended reports whether ctx ends within settle of the clock's last step.
func ended(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(settle): // bounded wait is the assertion
		return false
	}
}

// noOrphan checks that a block the hung attempt named, put or about to be,
// is named by no intent: the pass abandoned it.
func noOrphan(t *testing.T, f *enginetest.Fixture, h *hang) {
	t.Helper()
	name := h.block()
	if name == (remote.Name{}) {
		return
	}
	if intent, _ := f.BlockRecords(entity.BlockName(name)); intent {
		t.Errorf("block %x of the hung attempt: its intent left standing, want it abandoned", name)
	}
}

// RFC 8 §6.3 O1, O6: the put takes no deadline of the pass's own, since the
// syncer bounds each transfer: a put held well past any metadata deadline is
// still live. Once the pass's end cuts it, a put no worker ran yet, one
// waiting in the syncer's queue, counts no failed pass, and one a worker ran
// counts one; either way the file is Retry and its block abandoned.
func TestAPutHasNoPassDeadline(t *testing.T) {
	for _, r := range []struct {
		name    string
		started bool // a worker ran the put's attempt before it hung
		want    int
	}{
		{"queued", false, 0},
		{"started", true, 1},
	} {
		t.Run(r.name, func(t *testing.T) {
			f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 120, shortFile)
			h := newHang(t)
			c.p.Flow = hungFlow{c.p.Flow, h, r.started}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan []workqueue.Result, 1)
			go func() { done <- offload.Run(ctx, c.d, c.p) }()
			select {
			case <-h.entered:
			case <-time.After(backstop):
				h.open()
				t.Fatalf("the pass never reached the put; it answered %v", <-done)
			}
			if err := f.E.Idle(t.Context(), f.Share.ID); err != nil {
				t.Fatal(err)
			}
			f.Clock.Advance(10 * offload.MetadataDeadline)
			if ended(h.held()) {
				h.open()
				t.Fatalf("the hung put ended by a deadline of the pass's own: %v, want it left to the syncer's bounds", h.held().Err())
			}
			cancel()
			var rs []workqueue.Result
			select {
			case rs = <-done:
			case <-time.After(backstop):
				h.open()
				t.Fatalf("the pass outlived its own context; released, it answered %v", <-done)
			}
			if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, context.Canceled) {
				t.Fatalf("results %v, want the file Retry with the pass's end", rs)
			}
			if got := c.p.Failures.Count(id); got != r.want {
				t.Errorf("after a pass its end cut, the put %s: Count %d, want %d", r.name, got, r.want)
			}
			stillDirty(t, f, id, content)
			noOrphan(t, f, h)
		})
	}
}

// RFC 8 §6.3 O6: once the pass's end cuts a put waiting in the syncer's
// queue, the pass's later states fail on the ended context, and that failure
// is the same queue wait's: no file of the pass counts it, the one whose
// plan was not yet cut included. A pass error left counted adds a failed pass
// to every later file of one store's backlog.
func TestAQueuedPutCountsNoLaterFile(t *testing.T) {
	f := enginetest.New(t)
	_, first := f.File("a")
	_, later := f.File("b")
	write(t, f, first, 0, random(121, 2*carver.MinBlockTarget))
	write(t, f, later, 0, random(122, shortFile))
	c := newCarving(t, f, 0, first, later)
	f.Clock.Advance(maxAge)
	h := newHang(t)
	c.p.Flow = hungFlow{c.p.Flow, h, false}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan []workqueue.Result, 1)
	go func() { done <- offload.Run(ctx, c.d, c.p) }()
	select {
	case <-h.entered:
	case <-time.After(backstop):
		h.open()
		t.Fatalf("the pass never reached the put; it answered %v", <-done)
	}
	cancel()
	var rs []workqueue.Result
	select {
	case rs = <-done:
	case <-time.After(backstop):
		h.open()
		t.Fatalf("the pass outlived its own context; released, it answered %v", <-done)
	}
	for i, r := range rs {
		if r.Outcome != workqueue.Retry || !errors.Is(r.Err, offload.ErrQueued) {
			t.Fatalf("results %v: file %d %v, want each file Retry with the queued put's end", rs, i, r)
		}
	}
	if len(rs) != 2 {
		t.Fatalf("results %v, want one per file", rs)
	}
	for _, id := range []entity.FileID{first, later} {
		if got := c.p.Failures.Count(id); got != 0 {
			t.Errorf("file %s after a pass whose put the pass's end cut in the queue: Count %d, want 0", id, got)
		}
	}
}

// RFC 8 §6.3 O1: a bounded context past its deadline answers
// context.DeadlineExceeded, as a timeout does, so the metadata store counts
// the call it cut as a failure; released before it, it answers
// context.Canceled.
func TestABoundedContextAnswersItsDeadlineAsOne(t *testing.T) {
	clk := sim.NewTestClock(time.Unix(0, 0))
	ctx, release := offload.Bounded(context.Background(), clk, offload.MetadataDeadline, "intent")
	defer release()
	clk.Advance(offload.MetadataDeadline)
	select {
	case <-ctx.Done():
	case <-time.After(backstop):
		t.Fatal("the bounded context never ended once the clock passed its deadline")
	}
	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("past its deadline: Err() = %v, want context.DeadlineExceeded", err)
	}
	ctx, release = offload.Bounded(context.Background(), clk, offload.MetadataDeadline, "intent")
	release()
	release() // a second release is a no-op
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("released: Err() = %v, want context.Canceled", err)
	}
}
