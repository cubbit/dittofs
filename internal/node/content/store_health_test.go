package content

import (
	"errors"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/health"
	"github.com/cubbit/dittofs/pkg/health/monitor"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// RFC 3 §2.10's probe interval, restated: a direction turns on its second
// failed probe and is re-admitted, at n = 1, one interval after it turned and
// on two passing probes.
const probeInterval = 5 * time.Second

// The figures pool.New reads, for a codec writing format version 1 over the
// empty chain: the floored chunk Max, the default block target and its count
// cap.
const (
	syncerMax       = 1 << 20
	syncerTarget    = 4 << 20
	syncerMaxChunks = 1024
	syncerVersion   = 1
)

// bubbleClock is the syncer's clock as the standard library gives it: inside a
// testing/synctest bubble, the bubble's fake time.
type bubbleClock struct{ start time.Time }

func (c bubbleClock) Elapsed() time.Duration { return time.Since(c.start) }

func (c bubbleClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// healthRig is one store on a real syncer: a codec over the in-memory store
// under the fault wrapper, registered under the zero probe key with both
// directions probed, and one flow on it.
type healthRig struct {
	w *memory.Wrapper
	f syncer.Flow
}

// newHealthRig builds the rig inside the bubble; its cleanup closes the
// syncer, which stops the probe loops before the bubble ends.
func newHealthRig(t *testing.T) healthRig {
	t.Helper()
	w := memory.Wrap(memory.New(time.Now, remote.ChecksumNone))
	cs, _, _ := codecOver(t, w, codecHolder(t, metrics.New("test", "test"), "a"))
	hdr, ok := codec.WriteHeaderLen(syncerVersion)
	if !ok {
		t.Fatalf("WriteHeaderLen(%d): unknown version", syncerVersion)
	}
	s, err := pool.New(pool.Config{
		UploadWorkers: 1, FetchWorkers: 1,
		Max: syncerMax, MaxDecodeLen: syncerMax, HeaderCap: int64(hdr),
		BlockTarget: syncerTarget, MaxChunks: syncerMaxChunks,
		Clock: bubbleClock{time.Now()}, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("pool.New = %v, want nil", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("syncer Close = %v, want nil", err)
		}
	})
	id, err := s.Register("a", cs, syncer.ProbeKey{}, syncer.Probes{PutProbe: true, GetProbe: true})
	if err != nil {
		t.Fatalf("Register = %v, want nil", err)
	}
	f, err := s.OpenFlow(id, false)
	if err != nil {
		t.Fatalf("OpenFlow = %v, want nil", err)
	}
	return healthRig{w: w, f: f}
}

// failProbes fails every probe in direction d with err until undo.
func (r healthRig) failProbes(d remote.Direction, err error) (undo func()) {
	return r.w.Inject(memory.Rule{Op: "health", Dir: d}, memory.Fail(err))
}

// untilClock moves the bubble's clock a tenth of an interval at a time until ok
// holds, failing t when it still does not after limit.
func untilClock(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	synctest.Wait()
	for start := time.Now(); !ok(); {
		if time.Since(start) > limit {
			t.Fatalf("%s: not after %v", what, limit)
		}
		time.Sleep(probeInterval / 10)
		synctest.Wait()
	}
}

// names is the conditions' names, in order.
func names(cs []health.Condition) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Name
	}
	return out
}

// A store turned put-unhealthy by a quota refusal on its put probe raises
// store_put_unhealthy alone, on its subject, with the flow's Health error,
// and the quota cause, as the condition's cause; turned get-unhealthy by a
// transient get probe, once the put is re-admitted, it raises
// store_get_unhealthy alone; re-admitted in both, it raises nothing. The
// source is read through the node's evaluator, which adds and removes it
// (RFC 25 §3.9, RFC 3 §2.8).
func TestStoreHealthRaisesEachDirectionWhileUnhealthy(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		r := newHealthRig(t)
		sub := health.Subject{Scope: health.ScopeStore, ID: "store-a", Name: "a"}
		src := StoreHealth(func(yield func(health.Subject, syncer.Flow) bool) { yield(sub, r.f) })
		var ev monitor.Evaluator
		ev.Add(src)
		read := func() []health.Condition { return ev.Conditions(nil) }
		turn := 3 * probeInterval // the first probe, an interval in, and its pair's second

		if got := read(); len(got) != 0 {
			t.Fatalf("healthy store: conditions %q, want none", names(got))
		}

		undoPut := r.failProbes(remote.DirPut, &remote.DeniedError{Cause: remote.CauseQuota, Code: "QuotaExceeded"})
		untilClock(t, "put turns unhealthy", turn, func() bool { return !r.f.Healthy(remote.DirPut) })
		got := read()
		if !slices.Equal(names(got), []string{condStorePutUnhealthy}) {
			t.Fatalf("put-unhealthy store: conditions %q, want [%s]", names(got), condStorePutUnhealthy)
		}
		c := got[0]
		if c.Subject != sub {
			t.Errorf("%s subject = %+v, want %+v", c.Name, c.Subject, sub)
		}
		if want := r.f.Health(remote.DirPut); c.Cause == nil || c.Cause.Error() != want.Error() {
			t.Errorf("%s cause = %v, want the flow's Health(DirPut) %v", c.Name, c.Cause, want)
		}
		var denied *remote.DeniedError
		if !errors.As(c.Cause, &denied) || denied.Cause != remote.CauseQuota {
			t.Errorf("%s cause %v: errors.As found %+v, want a *remote.DeniedError of cause quota", c.Name, c.Cause, denied)
		}
		if c.Detail == "" {
			t.Errorf("%s detail is empty, want its constant message", c.Name)
		}

		undoPut()
		undoGet := r.failProbes(remote.DirGet, remote.ErrTransient)
		untilClock(t, "put re-admitted and get turned", 4*probeInterval, func() bool {
			return r.f.Healthy(remote.DirPut) && !r.f.Healthy(remote.DirGet)
		})
		got = read()
		if !slices.Equal(names(got), []string{condStoreGetUnhealthy}) {
			t.Fatalf("get-unhealthy store: conditions %q, want [%s]", names(got), condStoreGetUnhealthy)
		}
		if c := got[0]; c.Subject != sub || !errors.Is(c.Cause, remote.ErrTransient) {
			t.Errorf("%s = subject %+v cause %v, want subject %+v and a cause wrapping remote.ErrTransient", c.Name, c.Subject, c.Cause, sub)
		}

		// Removed while it raises a condition: the evaluator reads nothing of
		// it, and removing a value source of an uncomparable type would panic.
		ev.Remove(src)
		if got := read(); len(got) != 0 {
			t.Fatalf("after Remove: conditions %q, want none", names(got))
		}
		if got := src.Conditions(nil); len(got) != 1 {
			t.Fatalf("the source itself after Remove: conditions %q, want the get condition", names(got))
		}
		ev.Add(src)

		undoGet()
		untilClock(t, "get re-admitted", 4*probeInterval, func() bool { return r.f.Healthy(remote.DirGet) })
		if got := read(); len(got) != 0 {
			t.Fatalf("re-admitted store: conditions %q, want none", names(got))
		}
	})
}
