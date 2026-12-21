package syncertest

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// The "§1.3 lifecycle" rows (RFC 3 §7.2): a call on a closed flow or syncer
// fails, Flow.Close refuses the queued and lets the running finish, Close
// returns only once transfers have ended, an upload alone among them, and src is never called after
// Upload returns. Each needs at most Hold.
func init() {
	rows = append(rows,
		row{name: "§1.3 lifecycle: a call on a closed flow or syncer fails", body: closedCallsFail},
		row{name: "§1.3 lifecycle: Flow.Close refuses the queued and lets the running finish", needs: []string{"Hold"}, body: flowCloseRefusesQueued},
		row{name: "§1.3 lifecycle: Close returns only once transfers have ended", needs: []string{"Hold"}, body: closeWaitsForTransfers},
		row{name: "§1.3 lifecycle: Close waits for a running upload alone", needs: []string{"Hold"}, body: closeWaitsForUpload},
		row{name: "§1.3 lifecycle: src is never called after Upload returns", needs: []string{"Hold"}, body: noSrcCallAfterUpload},
	)
}

// chunkLen is each chunk's length in the lifecycle rows' blocks: past any
// block header for a few chunks, so a hold at that body byte lands inside
// the first chunk's bytes.
const chunkLen = 16 << 10

// bothProbes is the probes every row registers a store with.
var bothProbes = syncer.Probes{PutProbe: true, GetProbe: true}

// openFlow registers e.Store with both probes on and opens a flow on it.
func openFlow(t *testing.T, e Env) (syncer.StoreID, syncer.Flow) {
	t.Helper()

	id, err := e.Syncer.Register("lifecycle", e.Store, syncer.ProbeKey{}, bothProbes)
	if err != nil {
		t.Fatalf("Register = %v, want nil", err)
	}

	f, err := e.Syncer.OpenFlow(id, false)
	if err != nil {
		t.Fatalf("OpenFlow(%d) = %v, want nil", id, err)
	}

	return id, f
}

// chunks is n chunks of chunkLen bytes, each distinct, made by e.Chunk.
func chunks(e Env, tag string, n int) []remote.Chunk {
	cs := make([]remote.Chunk, n)
	for i := range cs {
		b := make([]byte, chunkLen)
		copy(b, fmt.Sprintf("syncertest lifecycle %s, chunk %d", tag, i))
		cs[i] = e.Chunk(b)
	}

	return cs
}

// seqOf yields cs on every range.
func seqOf(cs []remote.Chunk) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}
	}
}

// charge is the size an upload of cs is charged at: its chunks' bytes, which
// the scheduler reads only as a weight.
func charge(cs []remote.Chunk) int64 {
	var n int64
	for _, c := range cs {
		n += int64(len(c.Bytes))
	}

	return n
}

// until checks cond once, after e has settled, and fails t unless it holds:
// for what has no channel to wait on, such as a call entering a queue, and
// needs no time to happen.
func until(t *testing.T, e Env, what string, cond func() bool) {
	t.Helper()

	if !settled(e, cond) {
		t.Fatalf("%s had not happened once every goroutine had settled", what)
	}
}

// settled reports whether cond holds once e has settled: once every
// goroutine has done all it can without time passing. A row reads no clock
// (RFC 3 §1.4), so it bounds a wait that needs no time to pass by the
// settling.
func settled(e Env, cond func() bool) bool {
	e.Settle()

	return cond()
}

// firstErr ranges over seq and returns the first error it yields, failing t
// if it yields a chunk.
func firstErr(t *testing.T, call string, seq iter.Seq2[remote.Chunk, error]) error {
	t.Helper()

	for _, err := range seq {
		if err == nil {
			t.Errorf("%s yielded a chunk, want it refused", call)
			continue
		}

		return err
	}

	return nil
}

// Every call on a closed flow fails wrapping remote.ErrInvalid, a second
// Flow.Close included, and so does every call after the syncer's Close, a
// second Close included, without running an attempt. The opener's own
// cleanup then finds the syncer closed.
//
// A closed call is refused in more than one place (at entry, at admission
// and by the scheduler), so the row holds the refusal path as a whole: it
// fails when a closed call gets through, not when one of those checks alone
// is removed.
func closedCallsFail(t *testing.T, e Env) {
	ctx := t.Context()
	id, f := openFlow(t, e)

	other, err := e.Syncer.OpenFlow(id, false)
	if err != nil {
		t.Fatalf("OpenFlow of a second flow = %v, want nil", err)
	}

	// A store with no flow, so Unregister after Close is refused only as
	// closed.
	lone, err := e.Syncer.Register("no flow", e.Store, syncer.ProbeKey{}, bothProbes)
	if err != nil {
		t.Fatalf("Register of a store with no flow = %v, want nil", err)
	}

	p := e.NewPut(seqOf(chunks(e, "closed", 1)))

	var ran atomic.Bool
	attempt := func(ctx context.Context, m remote.Meter) error {
		ran.Store(true)
		return p.Attempt(ctx, m)
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Flow.Close = %v, want nil", err)
	}

	refused := func(calls []struct {
		call string
		err  func() error
	}) {
		for _, c := range calls {
			if err := c.err(); !errors.Is(err, remote.ErrInvalid) {
				t.Errorf("%s = %v, want an error wrapping remote.ErrInvalid", c.call, err)
			}
		}
	}

	refused([]struct {
		call string
		err  func() error
	}{
		{"Upload on a closed flow", func() error { return f.Upload(ctx, p.Name, 1, attempt) }},
		{"Fetch on a closed flow", func() error { return firstErr(t, "Fetch on a closed flow", f.Fetch(ctx, p.Name, nil)) }},
		{"Prefetch on a closed flow", func() error { return firstErr(t, "Prefetch on a closed flow", f.Prefetch(ctx, p.Name, nil)) }},
		{"a second Flow.Close", f.Close},
	})

	if err := e.Syncer.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}

	refused([]struct {
		call string
		err  func() error
	}{
		{"Register after Close", func() error {
			_, err := e.Syncer.Register("after close", e.Store, syncer.ProbeKey{}, bothProbes)
			return err
		}},
		{"OpenFlow after Close", func() error { _, err := e.Syncer.OpenFlow(id, false); return err }},
		{"Unregister after Close of a store with no flow", func() error { return e.Syncer.Unregister(lone) }},
		{"Upload after Close", func() error { return other.Upload(ctx, p.Name, 1, attempt) }},
		{"Fetch after Close", func() error { return firstErr(t, "Fetch after Close", other.Fetch(ctx, p.Name, nil)) }},
		{"Prefetch after Close", func() error { return firstErr(t, "Prefetch after Close", other.Prefetch(ctx, p.Name, nil)) }},
		{"Flow.Close after Close", other.Close},
		{"a second Close", e.Syncer.Close},
	})

	if ran.Load() {
		t.Error("an Upload refused as closed ran its attempt, want it never run")
	}
}

// upload is one upload a row started: whether its attempt ran, and its
// error once done closes.
type upload struct {
	ran  atomic.Bool
	done chan struct{}
	err  error
}

// startUpload starts an upload of a fresh one-chunk block on f.
func startUpload(ctx context.Context, e Env, f syncer.Flow, tag string) *upload {
	cs := chunks(e, tag, 1)
	p := e.NewPut(seqOf(cs))
	u := &upload{done: make(chan struct{})}

	go func() {
		defer close(u.done)

		u.err = f.Upload(ctx, p.Name, charge(cs), func(ctx context.Context, m remote.Meter) error {
			u.ran.Store(true)
			return p.Attempt(ctx, m)
		})
	}()

	return u
}

// queued is how many calls f has queued in the upload half.
func queued(s syncer.Syncer, f syncer.Flow) int {
	for _, fs := range s.Stats().Upload.Flows {
		if fs.Flow == f.ID() {
			return fs.QueueDepth.Demand + fs.QueueDepth.Background + fs.QueueDepth.Speculation
		}
	}

	return 0
}

// isDone reports whether ch has closed.
func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// With every put held at its end, one more upload than the pool has workers
// is started on one flow, so at least one queues. Flow.Close then returns at
// once: each queued upload is refused wrapping remote.ErrInvalid without
// running its attempt, and each running one returns nil once its put is
// released (RFC 3 §8.2, "Flow.Close with transfers queued and running").
//
// Stats reads each counter atomically but not the counters together, so a
// call being dispatched can show in neither the queue depth nor the busy
// count. The row so reads no snapshot as the queue: after Flow.Close, each
// upload not yet running either starts its attempt, dispatched before the
// close, or returns, and the second must be refused.
func flowCloseRefusesQueued(t *testing.T, e Env) {
	ctx := t.Context()
	_, f := openFlow(t, e)

	release, ok := e.Faults.Hold(remote.DirPut, End, 0)
	given(t, ok, "a hold of every put at its end")

	ups := make([]*upload, e.Syncer.Stats().Upload.Workers+1)
	for i := range ups {
		ups[i] = startUpload(ctx, e, f, fmt.Sprintf("upload %d", i))
	}

	// Every upload has entered once each is running or counted in the queue.
	until(t, e, "every upload running, queued or returned", func() bool {
		n := queued(e.Syncer, f)
		for _, u := range ups {
			if u.ran.Load() || isDone(u.done) {
				n++
			}
		}

		return n >= len(ups)
	})

	closing := make(chan struct{})

	var closeErr error

	go func() {
		defer close(closing)

		closeErr = f.Close()
	}()

	until(t, e, "Flow.Close returning while every put is held", func() bool { return isDone(closing) })

	if closeErr != nil {
		t.Fatalf("Flow.Close with uploads queued and running = %v, want nil", closeErr)
	}

	var running []*upload

	refused := 0

	for i, u := range ups {
		// A queued upload Flow.Close leaves unrefused neither runs nor
		// returns, and a refusal reaches no store, so it needs no time to
		// pass.
		if !settled(e, func() bool { return u.ran.Load() || isDone(u.done) }) {
			t.Errorf("upload %d not running at Flow.Close had neither run nor returned once every goroutine had settled, want it refused at once with remote.ErrInvalid", i)
			continue
		}

		if u.ran.Load() {
			running = append(running, u)
			continue
		}

		refused++

		if !errors.Is(u.err, remote.ErrInvalid) {
			t.Errorf("upload %d queued at Flow.Close returned %v, want remote.ErrInvalid", i, u.err)
		}
	}

	if workers := e.Syncer.Stats().Upload.Workers; len(running) > workers || refused == 0 {
		t.Errorf("of %d uploads on a pool of %d at Flow.Close, %d ran and %d were refused; want at most %d run and at least one refused", len(ups), workers, len(running), refused, workers)
	}

	release()

	for i, u := range running {
		e.Wait(u.done)

		if u.err != nil {
			t.Errorf("running upload %d at Flow.Close returned %v, want nil once released", i, u.err)
		}
	}
}

// notReturned fails t, naming when, if done has closed once e has settled.
func notReturned(t *testing.T, e Env, call string, done <-chan struct{}, when string) {
	t.Helper()

	// The call is blocked on what the row holds, so it never returns, and a
	// wrong return needs no time to pass.
	if settled(e, func() bool { return isDone(done) }) {
		t.Errorf("%s returned %s, want it to wait", call, when)
	}
}

// With an upload's put held at its end and a fetch's get held after its
// first chunk, Close has not returned; once the put is released and the
// upload has returned, it has not either, nor while the get is released and
// the caller sits in its loop body on the fetch's last chunk; it returns once
// the loop ends (RFC 3 §1.3).
func closeWaitsForTransfers(t *testing.T, e Env) {
	ctx := t.Context()
	id, f := openFlow(t, e)

	// The block the fetch reads, put before any hold.
	fcs := chunks(e, "fetched", 2)

	fp := e.NewPut(seqOf(fcs))
	if err := fp.Attempt(ctx, remote.Meter{}); err != nil {
		t.Fatalf("the put of the block to fetch = %v, want nil", err)
	}

	ranges := fp.Stored()
	if len(ranges) != len(fcs) {
		t.Fatalf("the put of the block to fetch stored %d ranges, want %d", len(ranges), len(fcs))
	}

	relPut, ok := e.Faults.Hold(remote.DirPut, End, 1)
	given(t, ok, "a hold of a put at its end")

	relGet, ok := e.Faults.Hold(remote.DirGet, ranges[1].Range.Off, 1)
	given(t, ok, fmt.Sprintf("a hold of a get at body byte %d", ranges[1].Range.Off))

	ucs := chunks(e, "uploaded", 1)
	up := e.NewPut(seqOf(ucs))
	upStarted, upDone := make(chan struct{}), make(chan struct{})

	var (
		upErr  error
		upOnce sync.Once // a pool calling attempt again does not close upStarted twice
	)

	go func() {
		defer close(upDone)

		upErr = f.Upload(ctx, up.Name, charge(ucs), func(ctx context.Context, m remote.Meter) error {
			upOnce.Do(func() { close(upStarted) })

			return up.Attempt(ctx, m)
		})
	}()

	e.Wait(upStarted)

	// The loop body sits on the last chunk until body closes.
	first, last, body, fetchDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})

	// A row that fails before it ends the loop body ends it as it ends, so
	// the fetch returns rather than hold the syncer's Close.
	endBody := sync.OnceFunc(func() { close(body) })
	defer endBody()

	var (
		got  []remote.Chunk
		errs []error
	)

	go func() {
		defer close(fetchDone)

		for c, err := range f.Fetch(ctx, fp.Name, nil) {
			if err != nil {
				errs = append(errs, err)
				continue
			}

			got = append(got, remote.Chunk{Hash: c.Hash, Bytes: slices.Clone(c.Bytes)})
			if len(got) == 1 {
				close(first)
			}

			if len(got) == len(fcs) {
				close(last)
				<-body
			}
		}
	}()

	e.Wait(first)

	closed, closeErr := startClose(t, e, id)
	notReturned(t, e, "Close", closed, "with an upload and a fetch held mid-stream")

	relPut()
	e.Wait(upDone)
	notReturned(t, e, "Close", closed, "with the upload returned and the fetch held mid-stream")

	relGet()
	e.Wait(last)
	notReturned(t, e, "Close", closed, "while the caller sat in its loop body on the fetch's last chunk")

	endBody()
	e.Wait(fetchDone)
	e.Wait(closed)

	if upErr != nil {
		t.Errorf("the held Upload returned %v, want nil once released", upErr)
	}

	if len(errs) != 0 || len(got) != len(fcs) {
		t.Errorf("the held Fetch yielded %d chunks and errors %v, want %d chunks and none", len(got), errs, len(fcs))
	}

	for i := range got {
		if got[i].Hash != fcs[i].Hash {
			t.Errorf("the held Fetch's chunk %d has hash %x, want %x", i, got[i].Hash, fcs[i].Hash)
		}
	}

	if *closeErr != nil {
		t.Errorf("Close = %v, want nil", *closeErr)
	}
}

// startClose starts the syncer's Close and returns once it has begun: a
// channel closed when it returns, and its error once that channel closes.
func startClose(t *testing.T, e Env, id syncer.StoreID) (<-chan struct{}, *error) {
	t.Helper()

	closed := make(chan struct{})

	var closeErr error

	go func() {
		defer close(closed)

		closeErr = e.Syncer.Close()
	}()

	// Close has begun once it refuses a new flow; a flow it opened instead is
	// closed again.
	until(t, e, "Close refusing a new flow", func() bool {
		g, err := e.Syncer.OpenFlow(id, false)
		if err == nil {
			_ = g.Close()
		}

		return err != nil
	})

	return closed, &closeErr
}

// With only an upload's put held at its end, Close has not returned; it
// returns once the put is released and the upload has returned (RFC 3 §1.3).
// No fetch is held, so the wait is the upload's alone.
func closeWaitsForUpload(t *testing.T, e Env) {
	id, f := openFlow(t, e)

	release, ok := e.Faults.Hold(remote.DirPut, End, 1)
	given(t, ok, "a hold of a put at its end")

	u := startUpload(t.Context(), e, f, "uploaded alone")
	until(t, e, "the upload's attempt running", u.ran.Load)

	closed, closeErr := startClose(t, e, id)
	notReturned(t, e, "Close", closed, "with only an upload held at its put's end")

	release()
	e.Wait(u.done)
	e.Wait(closed)

	if u.err != nil {
		t.Errorf("the held Upload returned %v, want nil once released", u.err)
	}

	if *closeErr != nil {
		t.Errorf("Close = %v, want nil", *closeErr)
	}
}

// src, wrapped to record each call and pass it through, is never called
// once Upload has returned, and Upload returns only once its attempt has:
// with the attempt held on the row's gate after its put returns, Upload has
// not returned, for an upload that completes and for one whose ctx ends while
// its put is held inside its first chunk (RFC 3 §1.3).
func noSrcCallAfterUpload(t *testing.T, e Env) {
	_, f := openFlow(t, e)

	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{"an upload that completes", false},
		{"an upload cancelled with its put held", true},
	} {
		cs := chunks(e, tc.name, 2)

		var (
			returned atomic.Bool
			lateMu   sync.Mutex
			lates    []string // what was called after Upload returned
		)

		// late records rather than fails: a call after Upload returned can
		// outlive the row, and a T must not fail once its row has ended.
		late := func(what string) {
			if returned.Load() {
				lateMu.Lock()
				lates = append(lates, what)
				lateMu.Unlock()
			}
		}
		src := func(yield func(remote.Chunk, error) bool) {
			late("src called")

			for _, c := range cs {
				late("src pulled for a chunk")

				if !yield(c, nil) {
					return
				}
			}
		}
		p := e.NewPut(src)

		release := func() {}

		if tc.cancel {
			var ok bool

			release, ok = e.Faults.Hold(remote.DirPut, chunkLen, 1)
			given(t, ok, fmt.Sprintf("a hold of a put at body byte %d", chunkLen))
		}

		ctx, cancel := context.WithCancel(t.Context())
		putDone, gate, done, held := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})

		// A row that fails before it opens the gate opens it as it ends, so
		// the attempt returns rather than hold the syncer's Close; a row that
		// passes opens it below.
		open := sync.OnceFunc(func() { close(gate) })
		defer open()

		// held closes once the store has read up to the hold,
		// or once the put or the Upload has returned short of it.
		hold := sync.OnceFunc(func() { close(held) })

		var (
			moved   atomic.Int64
			calls   atomic.Int64
			putOnce sync.Once // a second call reaches the assertions, not a double close
			err     error
		)

		go func() {
			defer close(done)

			err = f.Upload(ctx, p.Name, charge(cs), func(ctx context.Context, m remote.Meter) error {
				calls.Add(1)
				late("attempt called")

				counted := remote.Meter{Moved: func(n int64) {
					if moved.Add(n) >= chunkLen {
						hold()
					}

					if m.Moved != nil {
						m.Moved(n)
					}
				}}
				err := p.Attempt(ctx, counted)

				hold()
				putOnce.Do(func() { close(putDone) })
				<-gate

				return err
			})

			returned.Store(true)
			hold()
		}()

		if tc.cancel {
			e.Wait(held)

			if n := moved.Load(); n < chunkLen {
				t.Fatalf("%s: the put returned after %d calls having moved %d bytes, want it to read up to its hold at body byte %d", tc.name, calls.Load(), n, chunkLen)
			}

			cancel()
		}

		e.Wait(putDone)
		notReturned(t, e, tc.name+": Upload", done, "while its attempt was still running")
		open()
		e.Wait(done)

		// The put succeeds or its ctx ends, so no pool retries it, and a call
		// after Upload returned needs no time to start.
		if settled(e, func() bool { return calls.Load() > 1 }) {
			t.Errorf("%s: attempt called %d times, want once: a call after Upload returned", tc.name, calls.Load())
		}

		lateMu.Lock()
		for _, what := range lates {
			t.Errorf("%s: %s after Upload returned, want none", tc.name, what)
		}
		lateMu.Unlock()
		release()
		cancel()

		switch {
		case !tc.cancel && err != nil:
			t.Errorf("%s: Upload = %v, want nil", tc.name, err)
		case tc.cancel && !errors.Is(err, context.Canceled):
			t.Errorf("%s: Upload = %v, want context.Canceled", tc.name, err)
		}
	}
}
