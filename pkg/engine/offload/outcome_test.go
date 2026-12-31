package offload_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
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
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// unsampled is a tracer that samples no pass: it opens no span and records
// nothing, as the node's tracer does for an unsampled pass.
func unsampled(ctx context.Context, _ string, _ ...slog.Attr) (context.Context, func(error)) {
	return ctx, endNothing
}

func endNothing(error) {}

// failCapture puts a fault in c's capture's place, failing every call with
// err: the pass offers nothing and ends every file Retry with err.
func failCapture(c *carving, err error) {
	c.p.Capture = func(context.Context, []entity.FileID) ([]journal.Capture, func(), error) {
		return nil, nil, err
	}
}

// RFC 8 §6.3 O6: each failed pass of a file counts one more on the binding's
// Failures, and its first pass Done resets the count; FailingFiles is the
// files whose count is not zero. A count that missed a pass, or a Done that
// left it standing, fails a check.
func TestFailuresCountEachFailedPassUntilADone(t *testing.T) {
	f, c, id, _ := agedPass(t, enginetest.PutsOptions{}, 110, shortFile)
	c.puts.Flow.Fail(errPass, errPass, errPass)
	for i := 1; i <= 3; i++ {
		rs := offload.Run(t.Context(), c.d, c.p)
		if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errPass) {
			t.Fatalf("pass %d: results %v, want the file Retry with the failed put", i, rs)
		}
		if got := c.p.Failures.Count(id); got != i {
			t.Errorf("after failed pass %d: Count %d, want %d", i, got, i)
		}
	}
	if got := c.p.Stats.Pipeline().FailingFiles; got != 1 {
		t.Errorf("after three failed passes: FailingFiles %d, want 1", got)
	}
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("once the fault cleared: results %v, want the file Done", rs)
	}
	if got := c.p.Failures.Count(id); got != 0 {
		t.Errorf("after the Done: Count %d, want 0", got)
	}
	if got := c.p.Stats.Pipeline().FailingFiles; got != 0 {
		t.Errorf("after the Done: FailingFiles %d, want 0", got)
	}
	if got := f.Offloaded(id); len(got) == 0 {
		t.Errorf("after the Done: Offloaded %v, want the file offloaded", got)
	}
}

// RFC 8 §6.3 O6: a pass whose only failure was a throttled put is no failed
// pass, nor is a Retry that carries no error, a file the offer's limit may
// have cut; neither moves the file's count. Counting either backs off a file
// for its store's trouble or for its own size.
func TestFailuresCountNoThrottledOrLimitCutPass(t *testing.T) {
	t.Run("throttled", func(t *testing.T) {
		_, c, id, _ := agedPass(t, enginetest.PutsOptions{}, 111, shortFile)
		c.p.Failures.Failed(id) // a failed pass before: a Throttled leaves it as it is
		c.puts.Flow.Fail(fmt.Errorf("a full queue: %w", remote.ErrThrottled))
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Throttled {
			t.Fatalf("results %v, want the file Throttled", rs)
		}
		if got := c.p.Failures.Count(id); got != 1 {
			t.Errorf("after a throttled pass: Count %d, want 1, as before it", got)
		}
		if got := c.p.Stats.Pipeline().OffloadPasses; !maps.Equal(got, map[string]int64{"throttled": 1}) {
			t.Errorf("OffloadPasses %v, want one throttled pass", got)
		}
	})
	t.Run("limit cut", func(t *testing.T) {
		f := enginetest.New(t)
		_, id := f.File("a")
		write(t, f, id, 0, random(112, 2*carver.MinBlockTarget))
		c := newCarving(t, f, carver.MinBlockTarget, id)
		f.Clock.Advance(maxAge)
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Retry || rs[0].Err != nil {
			t.Fatalf("results %v, want the file Retry with no error, its offer cut at the limit", rs)
		}
		if got := c.p.Failures.Count(id); got != 0 {
			t.Errorf("after a pass the limit cut: Count %d, want 0", got)
		}
	})
}

// RFC 8 §6.3 O6, §6.1.1: a file whose only unreported extents are in its
// held last plan and its young tail is Done, so its pass resets its count
// rather than adding one; offloadDue then offers it again by its bytes or
// its age (TestOffloadDueTriggers holds that half). A held plan read as a
// failure would count it and back it off alone.
func TestHeldLastPlanIsNotCountedAsFailing(t *testing.T) {
	f := enginetest.New(t)
	_, id := f.File("a")
	write(t, f, id, 0, random(113, maxChunk+maxChunk/4))
	c := newCarving(t, f, 0, id)
	c.p.Failures.Failed(id)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("results %v, want the file Done with its last plan and tail held", rs)
	}
	if got := c.p.Failures.Count(id); got != 0 {
		t.Errorf("after a pass that held the file's last plan: Count %d, want 0", got)
	}
}

// RFC 8 §6.3 O6, the count's lock: eight Runs at once over disjoint files,
// sharing one Failures, each pass failing, while a reader calls Count in a
// loop: every file's count after the joins is exactly its passes. A map
// written without the lock fails under the race detector, or aborts the
// process on the concurrent write.
func TestFailuresSharedByConcurrentPasses(t *testing.T) {
	const (
		runs   = 8
		passes = 50
		files  = 4 // per run
	)
	f := enginetest.New(t)
	st, fs := offload.NewStats(), offload.NewFailures()
	errCapture := errors.New("capture failed")
	var all []entity.FileID
	var wg sync.WaitGroup
	for r := range runs {
		ids := make([]entity.FileID, files)
		for i := range ids {
			_, ids[i] = f.File(fmt.Sprintf("r%d-f%d", r, i))
		}
		all = append(all, ids...)
		c := newCarving(t, f, 0, ids...)
		c.p.Stats, c.p.Failures = st, fs
		failCapture(c, errCapture)
		wg.Go(func() {
			for range passes {
				offload.Run(t.Context(), c.d, c.p)
			}
		})
	}
	stop := make(chan struct{})
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				for _, id := range all {
					fs.Count(id)
				}
			}
		}
	})
	wg.Wait()
	close(stop)
	reader.Wait()
	for _, id := range all {
		if got := fs.Count(id); got != passes {
			t.Errorf("file %s: Count %d, want %d, one per failed pass", id, got, passes)
		}
	}
	if got, want := st.Pipeline().FailingFiles, int64(len(all)); got != want {
		t.Errorf("FailingFiles %d, want %d", got, want)
	}
	if got, want := st.Pipeline().OffloadPasses["retry"], int64(runs*passes); got != want {
		t.Errorf("OffloadPasses[retry] %d, want %d", got, want)
	}
}

// delays is a pass's ports each advancing the clock by its own stay as it is
// called, so each state's time in the series is its own and no other's.
type delays struct {
	offload.Store
	clk   *sim.TestClock
	carve time.Duration // each covering lookup's stay
}

func (s delays) CoveringRecords(ctx context.Context, share entity.ShareID, file entity.FileID, off, n int64) iter.Seq2[entity.Span, error] {
	s.clk.Advance(s.carve)
	return s.Store.CoveringRecords(ctx, share, file, off, n)
}

const (
	carveStay   = 6 * time.Second // a short file's carve makes one covering lookup
	captureStay = 1 * time.Second
	intentStay  = 2 * time.Second
	putStay     = 3 * time.Second
	commitStay  = 4 * time.Second
	markStay    = 5 * time.Second
)

func (s delays) Intend(ctx context.Context, ns entity.NamespaceID, name entity.BlockName, i entity.Intent) error {
	s.clk.Advance(intentStay)
	return s.Store.Intend(ctx, ns, name, i)
}

func (s delays) Commit(ctx context.Context, bc entity.BlockCommit) (entity.CommitResult, error) {
	s.clk.Advance(commitStay)
	return s.Store.Commit(ctx, bc)
}

type slowFlow struct {
	offload.Flow
	clk *sim.TestClock
}

func (f slowFlow) Upload(ctx context.Context, name remote.Name, size int64, attempt func(context.Context, remote.Meter) error) error {
	f.clk.Advance(putStay)
	return f.Flow.Upload(ctx, name, size, attempt)
}

type slowReports struct {
	offload.Offers
	clk *sim.TestClock
}

func (o slowReports) OffloadMany(ctx context.Context, files []journal.Capture, limit, widen int64, fn func(ctx context.Context, offers []journal.Offer, report func(id journal.FileID, offloaded []journal.Extent) error) error) error {
	return o.Offers.OffloadMany(ctx, files, limit, widen, func(ctx context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		return fn(ctx, offers, func(id journal.FileID, xs []journal.Extent) error {
			o.clk.Advance(markStay)
			return report(id, xs)
		})
	})
}

// RFC 8 §14: after a pass of one block, every pipeline series reads in
// offload.Stats: one done pass, each state's time on the binding's clock in
// its own label, no retry and nothing abandoned. A state timed into another's
// label, or a series left unset, fails a check.
func TestPipelineSeriesOfAPass(t *testing.T) {
	f, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 114, shortFile)
	c.d.Store = delays{Store: c.d.Store, clk: f.Clock, carve: carveStay}
	c.d.Offers = slowReports{Offers: c.d.Offers, clk: f.Clock}
	c.p.Flow = slowFlow{Flow: c.p.Flow, clk: f.Clock}
	capture := c.p.Capture
	c.p.Capture = func(ctx context.Context, ids []entity.FileID) ([]journal.Capture, func(), error) {
		f.Clock.Advance(captureStay)
		return capture(ctx, ids)
	}
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("results %v, want the file Done", rs)
	}
	got := c.p.Stats.Pipeline()
	if want := map[string]int64{"done": 1}; !maps.Equal(got.OffloadPasses, want) {
		t.Errorf("OffloadPasses %v, want %v", got.OffloadPasses, want)
	}
	for state, want := range map[string]time.Duration{
		"capture": captureStay, "intent": intentStay, "put": putStay, "commit": commitStay, "mark": markStay,
	} {
		if st := got.PipelineStateSeconds[state]; st.Count != 1 || st.Total != want {
			t.Errorf("PipelineStateSeconds[%s] %+v, want one stay of %v", state, st, want)
		}
	}
	if st := got.PipelineStateSeconds["carve"]; st.Count != 1 || st.Total != carveStay {
		t.Errorf("PipelineStateSeconds[carve] %+v, want one stay of %v: its one covering lookup", st, carveStay)
	}
	if st := got.PipelineStateSeconds["assemble"]; st.Count != 1 || st.Total != 0 {
		t.Errorf("PipelineStateSeconds[assemble] %+v, want one stay of no time: no port of it advanced the clock", st)
	}
	if want := map[string]time.Duration{"carve": carveStay, "assemble": 0, "put": putStay, "commit": commitStay}; !maps.Equal(got.StageBusy(), want) {
		t.Errorf("StageBusy %v, want %v: each stage's busy time, no other state's", got.StageBusy(), want)
	}
	if len(got.PipelineRetries) != 0 || got.AttemptsAbandoned != 0 || got.IntentsAbandoned != 0 || got.IntentMissing != 0 || got.FailingFiles != 0 {
		t.Errorf("series %+v, want no retry, nothing abandoned, no intent missing, no file failing", got)
	}
}

// RFC 8 §14: a block the carve cuts is emitted while the carve runs, and its
// intent, put, commit and mark stays are their own states' time, never the
// carve's: a file of several blocks, whose lookups take no time, carves in
// none. A carve that kept its emits' time fails the check.
func TestCarveTimeLeavesOutItsEmits(t *testing.T) {
	f, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 117, 3*carver.MinBlockTarget)
	c.d.Store = delays{Store: c.d.Store, clk: f.Clock}
	c.d.Offers = slowReports{Offers: c.d.Offers, clk: f.Clock}
	c.p.Flow = slowFlow{Flow: c.p.Flow, clk: f.Clock}
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done {
		t.Fatalf("results %v, want the file Done", rs)
	}
	got := c.p.Stats.Pipeline()
	if st := got.PipelineStateSeconds["put"]; st.Count < 2 {
		t.Fatalf("PipelineStateSeconds[put] %+v, want a put per block, at least 2: the file is not cut while it carves", st)
	}
	if st := got.PipelineStateSeconds["carve"]; st.Count != 1 || st.Total != 0 {
		t.Errorf("PipelineStateSeconds[carve] %+v, want one stay of no time: its emits' stays are their own states'", st)
	}
}

// RFC 8 §14: a commit that found its intent gone counts as intent missing,
// a failed try of the commit, an attempt abandoned with its intent, a retry
// pass and a failing file; a failed put and failed intent tries count in
// their own states. A series counted in another's place fails a check.
func TestPipelineSeriesOfFailures(t *testing.T) {
	t.Run("intent missing", func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 115, shortFile)
		c.d.Store = &commitFaults{Store: c.d.Store, at: 1, fault: abandonFirst}
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, entity.ErrNoIntent) {
			t.Fatalf("results %v, want the file Retry with ErrNoIntent", rs)
		}
		got := c.p.Stats.Pipeline()
		want := offload.PipelineStats{
			OffloadPasses:     map[string]int64{"retry": 1},
			PipelineRetries:   map[string]int64{"commit": 1},
			AttemptsAbandoned: 1, IntentsAbandoned: 1, FailingFiles: 1, IntentMissing: 1,
		}
		if !sameCounts(got, want) {
			t.Errorf("series %+v, want %+v", got, want)
		}
	})
	t.Run("put and intent", func(t *testing.T) {
		_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 116, shortFile)
		c.d.Store = &faultyIntents{Store: c.d.Store, fails: 2}
		c.puts.Flow.Fail(errPass)
		if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, errPass) {
			t.Fatalf("results %v, want the file Retry with the failed put", rs)
		}
		got := c.p.Stats.Pipeline()
		want := offload.PipelineStats{
			OffloadPasses:     map[string]int64{"retry": 1},
			PipelineRetries:   map[string]int64{"intent": 2, "put": 1},
			AttemptsAbandoned: 1, IntentsAbandoned: 1, FailingFiles: 1,
		}
		if !sameCounts(got, want) {
			t.Errorf("series %+v, want %+v", got, want)
		}
	})
}

// sameCounts compares every counter of two pipeline series, the states'
// times aside.
func sameCounts(a, b offload.PipelineStats) bool {
	return maps.Equal(a.OffloadPasses, b.OffloadPasses) && maps.Equal(a.PipelineRetries, b.PipelineRetries) &&
		a.AttemptsAbandoned == b.AttemptsAbandoned && a.IntentsAbandoned == b.IntentsAbandoned &&
		a.FailingFiles == b.FailingFiles && a.IntentMissing == b.IntentMissing
}

// passSpans records each span a tracer opened, with the error it ended with: an
// output of the code under test, not a double.
type passSpans struct {
	mu    sync.Mutex
	names []string
	errs  []error
}

func (s *passSpans) open(ctx context.Context, op string, _ ...slog.Attr) (context.Context, func(error)) {
	s.mu.Lock()
	s.names = append(s.names, op)
	s.mu.Unlock()
	return ctx, func(err error) {
		s.mu.Lock()
		s.errs = append(s.errs, err)
		s.mu.Unlock()
	}
}

// RFC 8 §14: a pass opens one span, engine.offload_pass, and ends it once with
// the pass's failure. A pass that opened none, or ended it without its
// error, fails a check.
func TestAPassOpensOneSpan(t *testing.T) {
	errCapture := errors.New("capture failed")
	var rec passSpans
	f := enginetest.New(t)
	_, id := f.File("a")
	c := newCarving(t, f, 0, id)
	failCapture(c, errCapture)
	c.d.Tracer = rec.open
	offload.Run(t.Context(), c.d, c.p)
	if len(rec.names) != 1 || rec.names[0] != "engine.offload_pass" || len(rec.errs) != 1 || !errors.Is(rec.errs[0], errCapture) {
		t.Errorf("spans %v ended with %v, want one engine.offload_pass ended with %v", rec.names, rec.errs, errCapture)
	}
}

// RFC 8 §14: a pass no state of whose own failed ends its span with its first
// file's failure, so a pass whose every commit failed is not traced clean.
func TestAPassSpanEndsWithAFilesFailure(t *testing.T) {
	var rec passSpans
	_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 118, shortFile)
	c.d.Store = &commitFaults{Store: c.d.Store, at: 1, fault: abandonFirst}
	c.d.Tracer = rec.open
	offload.Run(t.Context(), c.d, c.p)
	if len(rec.errs) != 1 || !errors.Is(rec.errs[0], entity.ErrNoIntent) {
		t.Errorf("spans %v ended with %v, want one ended with the file's %v", rec.names, rec.errs, entity.ErrNoIntent)
	}
}

// RFC 8 §14, §6.3 O6: a pass whose only failure was a throttled put ends its
// span clean: a store's backpressure is no failed pass.
func TestAThrottledPassSpanEndsClean(t *testing.T) {
	var rec passSpans
	_, c, _, _ := agedPass(t, enginetest.PutsOptions{}, 119, shortFile)
	c.puts.Flow.Fail(fmt.Errorf("a full queue: %w", remote.ErrThrottled))
	c.d.Tracer = rec.open
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Throttled {
		t.Fatalf("results %v, want the file Throttled", rs)
	}
	if len(rec.errs) != 1 || rec.errs[0] != nil {
		t.Errorf("spans %v ended with %v, want one ended clean", rec.names, rec.errs)
	}
}
