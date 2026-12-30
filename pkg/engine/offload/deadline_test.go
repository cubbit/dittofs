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

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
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
	size    int64       // the size a hung Upload was charged
	name    remote.Name // the block a hung Upload was to put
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
	close(h.entered)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-h.release:
		return errReleased
	}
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
		s.h.mu.Lock()
		s.h.name = remote.Name(bc.Name)
		s.h.mu.Unlock()
		return entity.CommitResult{}, s.h.hold(ctx)
	}
	return s.Store.Commit(ctx, bc)
}

// hungFlow is a flow whose first Upload hangs, recording its charge.
type hungFlow struct {
	offload.Flow
	h *hang
}

func (f hungFlow) Upload(ctx context.Context, name remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	if f.h.first() {
		f.h.mu.Lock()
		f.h.size, f.h.name = size, name
		f.h.mu.Unlock()
		return f.h.hold(ctx)
	}
	return f.Flow.Upload(ctx, name, size, attempt)
}

// RFC 8 §6.3 O1: a hang in each state whose call takes a context ends the
// pass once its deadline passes on the clock, never sleeping: the file is
// Retry with the state's deadline, nothing is reported, and once the fault
// clears the next pass offloads every byte. A block the hung put or commit
// named keeps no intent: the pass abandoned it. A state left unbounded holds the
// pass past its deadline, which the row's backstop turns into a failed check.
func TestAHungStateEndsAtItsDeadline(t *testing.T) {
	for _, r := range []struct {
		state string
		set   func(c *carving, h *hang)
		after func(c *carving, h *hang) time.Duration
	}{
		{"capture", func(c *carving, h *hang) {
			capture := c.p.Capture
			c.p.Capture = func(ctx context.Context, ids []entity.FileID) ([]journal.Capture, func(), error) {
				if h.first() {
					return nil, nil, h.hold(ctx)
				}
				return capture(ctx, ids)
			}
		}, metaBound},
		{"carve", func(c *carving, h *hang) { c.d.Store = hungStore{c.d.Store, "covering", h} }, metaBound},
		{"intent", func(c *carving, h *hang) { c.d.Store = hungStore{c.d.Store, "intent", h} }, metaBound},
		{"put", func(c *carving, h *hang) { c.p.Flow = hungFlow{c.p.Flow, h} }, func(c *carving, h *hang) time.Duration {
			h.mu.Lock()
			defer h.mu.Unlock()
			return offload.PutDeadline(c.p.MaxAge, h.size)
		}},
		{"commit", func(c *carving, h *hang) { c.d.Store = hungStore{c.d.Store, "commit", h} }, metaBound},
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
		}, metaBound},
	} {
		state, _, _ := strings.Cut(r.state, "-")
		t.Run(r.state, func(t *testing.T) {
			f, c, id, content := agedPass(t, enginetest.PutsOptions{}, 120, shortFile)
			h := newHang(t)
			r.set(c, h)
			done := make(chan []workqueue.Result, 1)
			go func() { done <- offload.Run(t.Context(), c.d, c.p) }()
			select {
			case <-h.entered:
			case <-time.After(backstop):
				h.open()
				t.Fatalf("the pass never reached the %s call; it answered %v", r.state, <-done)
			}
			f.Clock.Advance(r.after(c, h))
			var rs []workqueue.Result
			select {
			case rs = <-done:
			case <-time.After(backstop):
				h.open()
				t.Fatalf("the pass outlived its %s deadline; released, it answered %v", r.state, <-done)
			}
			if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, offload.ErrDeadline) || !strings.Contains(rs[0].Err.Error(), state) {
				t.Fatalf("results %v, want the file Retry with the %s deadline", rs, state)
			}
			stillDirty(t, f, id, content)
			if state == "commit" {
				// A guard or commit that passed its deadline still times its stay.
				if st := c.p.Stats.Pipeline().PipelineStateSeconds["commit"]; st.Count != 1 || st.Total != offload.MetadataDeadline {
					t.Errorf("PipelineStateSeconds[commit] %+v, want one stay of %v", st, offload.MetadataDeadline)
				}
			}
			// A block the hung attempt named, put or about to be, is named by
			// an intent the pass then abandoned, so no orphan outlives it.
			h.mu.Lock()
			name := h.name
			h.mu.Unlock()
			if name != (remote.Name{}) {
				if intent, _ := f.BlockRecords(entity.BlockName(name)); intent {
					t.Errorf("block %x of the hung attempt: its intent left standing, want it abandoned", name)
				}
			}

			if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
				t.Fatalf("once the fault cleared: results %v, want the file Done", rs)
			}
			if got := f.Offloaded(id); !slices.Equal(got, whole(int64(len(content)))) {
				t.Errorf("once the fault cleared: Offloaded %v, want the whole file", got)
			}
		})
	}
}

// metaBound is the deadline of a state that reaches the metadata store.
func metaBound(*carving, *hang) time.Duration { return offload.MetadataDeadline }
