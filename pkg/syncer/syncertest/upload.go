package syncertest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// The upload rows of RFC 3 §7.1 and §8.2's upload cases of "Shape of a
// transfer": what an Upload reports stored, and what the store then holds.
func init() {
	rows = append(rows,
		row{name: "§2.5 unknown is failure", needs: []string{"Lose"}, body: unknownIsFailure},
		row{name: "§2.6 no inference", needs: []string{"Drop"}, body: noInference},
		row{name: "§3.4 partial put", needs: []string{"Cut"}, body: partialPut},
		row{name: "§3.3, §3.5 stability: src recomputing the changed chunk's hash", body: func(t *testing.T, e Env) { stability(t, e, true) }},
		row{name: "§3.3, §3.5 stability: src yielding the changed bytes under the old hash", body: func(t *testing.T, e Env) { stability(t, e, false) }},
		row{name: "§3.4 measuring pass: seven throttled replies, then success", mode: md5Mode, needs: []string{"Fail"}, body: func(t *testing.T, e Env) { throttledThrough(t, e, maxThrottledRetries) }},
		row{name: "§3.4 measuring pass: the eighth throttled reply reported", mode: md5Mode, needs: []string{"Fail"}, body: func(t *testing.T, e Env) { throttledThrough(t, e, maxThrottledRetries+1) }},
		row{name: "§3.4 measuring pass: a slow-tail-cancelled attempt held beside its retry", mode: md5Mode, needs: []string{"Link"}, body: slowTailBesideRetry},
		row{name: "§8.2 shape: one chunk, every length declared", mode: declaredMode, body: func(t *testing.T, e Env) { shapes(t, e, false) }},
		row{name: "§8.2 shape: the largest block, every length declared", mode: declaredMode, body: func(t *testing.T, e Env) { shapes(t, e, true) }},
		row{name: "§8.2 shape: one chunk, through a measuring pass", mode: md5Mode, body: func(t *testing.T, e Env) { shapes(t, e, false) }},
		row{name: "§8.2 shape: the largest block, through a measuring pass", mode: md5Mode, body: func(t *testing.T, e Env) { shapes(t, e, true) }},
		row{name: "§8.2 shape: src failing before its first chunk", body: func(t *testing.T, e Env) { srcFailure(t, e, true) }},
		row{name: "§8.2 shape: src failing after its last chunk", body: func(t *testing.T, e Env) { srcFailure(t, e, false) }},
	)
}

// md5Mode puts with MD5, a checksum that does not combine from parts, so each
// put measures before its first byte (RFC 3 §2.4's table); declaredMode puts
// with none, so the empty chain's declared lengths plan it unmeasured.
var (
	md5Mode      = Mode{Checksum: remote.ChecksumMD5, PickChecksum: true}
	declaredMode = Mode{Checksum: remote.ChecksumNone, PickChecksum: true}
)

// maxThrottledRetries is the throttled attempts an Upload retries; the next
// one is reported (RFC 3 §2.4: eight attempts ended by throttling, the eighth
// reported).
const maxThrottledRetries = 7

// maxSrcReads is the most an Upload reads src through the codec (RFC 3 §2.4:
// twelve attempts of at most three passes each would be more; the codec keeps
// a measured plan across them, so the bound is twenty).
const maxSrcReads = 20

// storeStats is h's counters of the store registered as id.
func storeStats(t *testing.T, h syncer.Half, id syncer.StoreID) syncer.StoreStats {
	t.Helper()

	for _, ss := range h.Stores {
		if ss.Store == id {
			return ss
		}
	}

	t.Fatalf("store %d is not in the half's Stats", id)

	return syncer.StoreStats{}
}

// object is the bytes e.Remote holds under name.
func object(ctx context.Context, e Env, name remote.Name) ([]byte, error) {
	body, _, err := e.Remote.Get(ctx, name, remote.Range{})
	if err != nil {
		return nil, err
	}

	raw, err := io.ReadAll(body)
	if cerr := body.Close(); err == nil {
		err = cerr
	}

	return raw, err
}

// listedNames is every name e.Remote lists.
func listedNames(t *testing.T, e Env) []remote.Name {
	t.Helper()

	const page = 100

	var (
		after remote.Cursor
		names []remote.Name
	)

	for {
		infos, next, done, err := e.Remote.List(t.Context(), after, page)
		if err != nil {
			t.Fatalf("List = %v, want nil", err)
		}

		for _, in := range infos {
			names = append(names, in.Name)
		}

		if done {
			return names
		}

		after = next
	}
}

// absent fails t unless name is neither retrievable from e.Remote nor listed
// by it, naming the case.
func absent(t *testing.T, e Env, name remote.Name, what string) {
	t.Helper()

	if _, err := object(t.Context(), e, name); !errors.Is(err, remote.ErrNotFound) {
		t.Errorf("%s: Get of the block = %v, want remote.ErrNotFound", what, err)
	}

	if slices.Contains(listedNames(t, e), name) {
		t.Errorf("%s: the block is listed, want it absent", what)
	}
}

// calls wraps an attempt to count each call and to record any made once
// Upload has returned, passing every call through.
type calls struct {
	n        atomic.Int32
	returned atomic.Bool // set by the row once Upload returned
	late     atomic.Int32
}

func (c *calls) wrap(attempt func(context.Context, remote.Meter) error) func(context.Context, remote.Meter) error {
	return func(ctx context.Context, m remote.Meter) error {
		c.n.Add(1)

		if c.returned.Load() {
			c.late.Add(1)
		}

		return attempt(ctx, m)
	}
}

// noLateCall fails t if a call of attempt starts after Upload returned.
func (c *calls) noLateCall(t *testing.T, e Env) {
	t.Helper()

	// The Upload returned, so no pool calls attempt again, and a late call
	// needs no time to start.
	if settled(e, func() bool { return c.late.Load() > 0 }) {
		t.Errorf("attempt called %d times after Upload returned, want none", c.late.Load())
	}
}

// srcReads counts each range over a src, passing it through.
func srcReads(n *atomic.Int32, src iter.Seq2[remote.Chunk, error]) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		n.Add(1)
		src(yield)
	}
}

// A put whose reply is lost once, the block committed, is reported failed:
// the syncer retries it as a transient failure, the retry calls the same
// attempt, putting the same name with byte-identical content, and the store
// holds the one object. No call of attempt follows Upload's return (RFC 3
// §2.5, §7.1).
func unknownIsFailure(t *testing.T, e Env) {
	id, f := openFlow(t, e)

	undo, ok := e.Faults.Lose(1)
	given(t, ok, "one lost put reply")
	defer undo()

	cs := chunks(e, "lost reply", 2)
	p := e.NewPut(seqOf(cs))

	var (
		c        calls
		mu       sync.Mutex
		contents [][]byte // the store's bytes under the name after each call
	)

	attempt := c.wrap(func(ctx context.Context, m remote.Meter) error {
		err := p.Attempt(ctx, m)

		raw, gerr := object(ctx, e, p.Name)
		if gerr != nil {
			raw = nil // a block not found, or read short, is not the block
		}

		mu.Lock()
		contents = append(contents, raw)
		mu.Unlock()

		return err
	})

	err := f.Upload(t.Context(), p.Name, charge(cs), attempt)
	c.returned.Store(true)

	if err != nil {
		t.Fatalf("Upload after one lost reply = %v, want nil once its retry stored the block", err)
	}

	c.noLateCall(t, e)

	if got := c.n.Load(); got != 2 {
		t.Errorf("calls of attempt = %d, want 2: the lost reply's and its retry", got)
	}

	if st := storeStats(t, e.Syncer.Stats().Upload, id); st.Retries.Transient != 1 {
		t.Errorf("transient retries = %d, want 1: the lost reply reported a failure", st.Retries.Transient)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(contents) == 2 && (contents[0] == nil || !bytes.Equal(contents[0], contents[1])) {
		t.Errorf("the store's block after the lost put (%d bytes) and after its retry (%d bytes) differ, want them byte-identical", len(contents[0]), len(contents[1]))
	}

	if names := listedNames(t, e); len(names) != 1 || names[0] != p.Name {
		t.Errorf("the store lists %d names, want the one block's alone: a retry put another name", len(names))
	}
}

// A put whose whole body reaches the service, which closes the connection
// before any reply, is not reported stored: Upload returns an error (RFC 3
// §2.6, §7.1).
func noInference(t *testing.T, e Env) {
	_, f := openFlow(t, e)

	undo, ok := e.Faults.Drop(0)
	given(t, ok, "every put's connection closed after its body")
	defer undo()

	cs := chunks(e, "dropped", 2)
	p := e.NewPut(seqOf(cs))

	if err := f.Upload(t.Context(), p.Name, charge(cs), p.Attempt); err == nil {
		t.Errorf("Upload whose every put was dropped before its reply = nil, want an error")
	}
}

// A put cut part-way through its body on every try is never reported
// stored, and its name is neither retrievable nor listed (RFC 3 §3.4, §7.1);
// the transfer is counted unknown.
func partialPut(t *testing.T, e Env) {
	id, f := openFlow(t, e)

	undo, ok := e.Faults.Cut(remote.DirPut, chunkLen, 0)
	given(t, ok, fmt.Sprintf("every put cut after %d bytes", chunkLen))
	defer undo()

	cs := chunks(e, "cut", 2)
	p := e.NewPut(seqOf(cs))

	if err := f.Upload(t.Context(), p.Name, charge(cs), p.Attempt); err == nil {
		t.Errorf("Upload of a put cut on every try = nil, want an error")
	}

	absent(t, e, p.Name, "a put cut on every try")

	// Its last try moved bytes before the cut, so the transfer is unknown,
	// never failed or stored (RFC 3 §2.5).
	if st := storeStats(t, e.Syncer.Stats().Upload, id); st.Transfers.Unknown != 1 || st.Transfers.Failed != 0 || st.Transfers.OK != 0 {
		t.Errorf("transfers of a put cut on every try = %+v, want 1 unknown, none failed or ok", st.Transfers)
	}
}

// errChanged is the error the row's src yields for a chunk whose bytes
// changed since the block was named, as the engine's does once it recomputes
// the chunk's hash.
var errChanged = errors.New("syncertest: a chunk's recomputed hash differs from its name's")

// A src whose second chunk's bytes change after the block was named fails
// the Upload unretried, after one call of attempt, and nothing is stored
// under the name (RFC 3 §3.3, §3.5, §7.1). A src that recomputes each chunk's
// hash, as the engine's does, fails with its own error, returned as it is;
// one that yields the changed bytes under the old hash is refused by the
// codec. Each case is a row of its own, so neither spends the other's budget.
func stability(t *testing.T, e Env, recompute bool) {
	_, f := openFlow(t, e)

	cs := chunks(e, "stable", 2)

	var (
		ranges  atomic.Int32
		changed = slices.Clone(cs[1].Bytes)
	)

	changed[0] = ^changed[0]

	src := func(yield func(remote.Chunk, error) bool) {
		// NewPut ranges src once to name the block; every later range is the
		// codec's, after the second chunk's bytes changed.
		later := ranges.Add(1) > 1

		for i, c := range cs {
			if later && i == 1 {
				if recompute && e.Chunk(changed).Hash != c.Hash {
					yield(remote.Chunk{}, errChanged)
					return
				}

				c = remote.Chunk{Hash: c.Hash, Bytes: changed}
			}

			if !yield(c, nil) {
				return
			}
		}
	}
	p := e.NewPut(src)

	var c calls

	err := f.Upload(t.Context(), p.Name, charge(cs), c.wrap(p.Attempt))

	switch {
	case recompute && err != errChanged: //nolint:errorlint // src's error is returned as it is, unwrapped
		t.Errorf("Upload over a src that found its chunk changed = %v, want src's error as it is", err)
	case !recompute && !errors.Is(err, remote.ErrInvalid):
		t.Errorf("Upload over a src that yielded changed bytes under the old hash = %v, want the codec's refusal, remote.ErrInvalid", err)
	}

	if got := c.n.Load(); got != 1 {
		t.Errorf("calls of attempt = %d, want 1: a changed chunk is not retried", got)
	}

	absent(t, e, p.Name, "a put whose src changed mid-stream")
}

// An Upload in MD5's mode, whose store throttles its first n attempts, reads
// src at most twenty times through the codec: once the codec measured, each
// retry sends only. Seven throttled replies are retried and the block
// stored; an eighth is reported throttled (RFC 3 §2.4, §7.1).
func throttledThrough(t *testing.T, e Env, n int) {
	_, f := openFlow(t, e)

	undo, ok := e.Faults.Fail(remote.DirPut, remote.ErrThrottled, n)
	given(t, ok, fmt.Sprintf("%d throttled put replies", n))
	defer undo()

	cs := chunks(e, "throttled", 2)

	var reads atomic.Int32

	p := e.NewPut(srcReads(&reads, seqOf(cs)))
	named := reads.Load() // NewPut's own reads, to name the block, are not the Upload's

	var c calls

	err := f.Upload(t.Context(), p.Name, charge(cs), c.wrap(p.Attempt))
	c.returned.Store(true)

	switch {
	case n <= maxThrottledRetries && err != nil:
		t.Errorf("Upload after %d throttled replies = %v, want nil", n, err)
	case n > maxThrottledRetries && !errors.Is(err, remote.ErrThrottled):
		t.Errorf("Upload after %d throttled replies = %v, want remote.ErrThrottled", n, err)
	}

	if got := reads.Load() - named; got > maxSrcReads {
		t.Errorf("src read %d times through the codec after %d throttled replies, want at most %d", got, n, maxSrcReads)
	}

	if got, want := int(c.n.Load()), min(n+1, maxThrottledRetries+1); got != want {
		t.Errorf("calls of attempt after %d throttled replies = %d, want %d", n, got, want)
	}

	c.noLateCall(t, e)
}

// seedLink is the per-call link time the seeding upload is slowed by, after
// its last byte, so its first-byte time is in the store's percentile by the
// time the held upload starts, a second on.
const seedLink = time.Second

// An attempt the slow-tail rule cancels, held inside the row's closure past
// its retry's start and its return, runs beside the retry: Upload returns
// only once both calls of attempt have, and returns nil, the retry having
// stored the block; src is read at most twenty times (RFC 3 §2.4, §7.1).
// Under -race, the overlap is the codec's too: the held call runs its put
// once the retry is in its own.
func slowTailBesideRetry(t *testing.T, e Env) {
	id, f := openFlow(t, e)

	// A first upload seeds the store's first-byte times, and its link holds
	// it a second, so the percentile covers it when the next starts.
	undo, ok := e.Faults.Link(seedLink, 0)
	given(t, ok, fmt.Sprintf("a link of %v per call", seedLink))

	seed := chunks(e, "seed", 1)
	sp := e.NewPut(seqOf(seed))
	err := f.Upload(t.Context(), sp.Name, charge(seed), sp.Attempt)

	undo()

	if err != nil {
		t.Fatalf("the seeding Upload = %v, want nil", err)
	}

	cs := chunks(e, "slow tail", 2)

	var reads atomic.Int32

	p := e.NewPut(srcReads(&reads, seqOf(cs)))
	named := reads.Load()

	retryIn, retryOut, gate, done := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})

	var (
		c               calls
		entered         atomic.Int32
		heldOut         atomic.Bool
		uploadErr       error
		inOnce, outOnce sync.Once
		gateOnce        sync.Once
	)

	open := func() { gateOnce.Do(func() { close(gate) }) }

	// A row that fails before its retry starts frees the held call, so the
	// Upload and the syncer's Close it waits on return rather than hang.
	defer func() { inOnce.Do(func() { close(retryIn) }); open() }()

	attempt := c.wrap(func(ctx context.Context, m remote.Meter) error {
		if entered.Add(1) == 1 {
			// The first call moves no byte until its retry has started, so
			// its first byte is late and the rule cancels it. It then runs
			// its put beside the retry's, past the cancel, as a call that
			// ignores its ctx would.
			<-retryIn
			err := p.Attempt(context.WithoutCancel(ctx), m)
			<-gate
			heldOut.Store(true)

			return err
		}

		inOnce.Do(func() { close(retryIn) })
		err := p.Attempt(ctx, m)
		outOnce.Do(func() { close(retryOut) })

		return err
	})

	go func() {
		defer close(done)

		uploadErr = f.Upload(t.Context(), p.Name, charge(cs), attempt)
		c.returned.Store(true)
	}()

	e.Wait(retryOut)
	notReturned(t, e, "Upload", done, "with its slow-tail-cancelled attempt still held")
	open()
	e.Wait(done)

	if !heldOut.Load() {
		t.Errorf("Upload returned before its slow-tail-cancelled attempt did, want it to wait for both")
	}

	if uploadErr != nil {
		t.Errorf("Upload whose retry stored the block = %v, want nil", uploadErr)
	}

	if got := c.n.Load(); got != 2 {
		t.Errorf("calls of attempt = %d, want 2: the cancelled one and its retry", got)
	}

	if st := storeStats(t, e.Syncer.Stats().Upload, id); st.Retries.SlowTail != 1 {
		t.Errorf("slow-tail retries = %d, want 1: the held attempt was cut by the slow-tail rule", st.Retries.SlowTail)
	}

	if got := reads.Load() - named; got > maxSrcReads {
		t.Errorf("src read %d times through the codec, want at most %d", got, maxSrcReads)
	}

	c.noLateCall(t, e)
}

// largest is the largest block's chunks under e: a first chunk sized so the
// whole chunks after it leave the block one byte short of e.BlockTarget, then
// one more whole chunk, so its bytes sum to e.BlockTarget + e.MaxChunk − 1,
// the most a carver that closes a block at the first chunk taking it to its
// target can cut while its chunk cap does not bind (RFC 2 §5).
func largest(e Env) []remote.Chunk {
	var (
		cs  []remote.Chunk
		sum int64
	)

	first := int((e.BlockTarget - 1) % int64(e.MaxChunk))
	if first == 0 {
		first = e.MaxChunk
	}

	for size := first; sum < e.BlockTarget; size = e.MaxChunk {
		b := make([]byte, size)
		copy(b, fmt.Sprintf("syncertest largest block, chunk %d", len(cs)))
		cs = append(cs, e.Chunk(b))
		sum += int64(size)
	}

	return cs
}

// A block of one chunk, or the largest block when big, uploaded and fetched
// back whole, chunk for chunk; in the row's mode the put is planned from
// declared lengths or through a measuring pass (RFC 3 §8.2, "Shape of a
// transfer"). How many passes ran is the codec's check (RFC 4 §7.3).
func shapes(t *testing.T, e Env, big bool) {
	_, f := openFlow(t, e)

	cs := chunks(e, "one chunk", 1)

	if big {
		if e.MaxChunk <= 0 || e.BlockTarget <= 0 {
			t.Skip(skipped(t.Name(), "Env.MaxChunk and Env.BlockTarget, which the opener leaves unset"))
		}

		cs = largest(e)
	}

	p := e.NewPut(seqOf(cs))

	if err := f.Upload(t.Context(), p.Name, charge(cs), p.Attempt); err != nil {
		t.Fatalf("Upload of a block of %d chunks = %v, want nil", len(cs), err)
	}

	var got []remote.Chunk

	for ch, err := range f.Fetch(t.Context(), p.Name, p.Stored(), p.Census()) {
		if err != nil {
			t.Fatalf("Fetch failed after %d chunks: %v", len(got), err)
		}

		got = append(got, remote.Chunk{Hash: ch.Hash, Bytes: slices.Clone(ch.Bytes)})
	}

	if len(got) != len(cs) {
		t.Fatalf("Fetch yielded %d chunks, want %d", len(got), len(cs))
	}

	for i := range got {
		if got[i].Hash != cs[i].Hash || !bytes.Equal(got[i].Bytes, cs[i].Bytes) {
			t.Errorf("chunk %d fetched back with hash %x, want %x and the bytes put", i, got[i].Hash, cs[i].Hash)
		}
	}
}

// errSrc is the failure the row's src yields.
var errSrc = errors.New("syncertest: src failed")

// A src failing before its first chunk, or after its last, fails the
// Upload unretried with src's error as it is, and stores nothing (RFC 3 §3.5,
// §8.2, "Shape of a transfer"). Each case is a row of its own, so neither
// spends the other's retry budget.
func srcFailure(t *testing.T, e Env, before bool) {
	_, f := openFlow(t, e)

	what := "after its last chunk"
	if before {
		what = "before its first chunk"
	}

	cs := chunks(e, what, 2)

	var ranges atomic.Int32

	src := func(yield func(remote.Chunk, error) bool) {
		// NewPut ranges src once to name the block; every later range is the
		// codec's, and fails.
		codecs := ranges.Add(1) > 1
		if codecs && before {
			yield(remote.Chunk{}, errSrc)
			return
		}

		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}

		if codecs {
			yield(remote.Chunk{}, errSrc)
		}
	}
	p := e.NewPut(src)

	var c calls

	if err := f.Upload(t.Context(), p.Name, charge(cs), c.wrap(p.Attempt)); err != errSrc { //nolint:errorlint // src's error is returned as it is, unwrapped
		t.Errorf("src failing %s: Upload = %v, want src's error as it is", what, err)
	}

	if got := c.n.Load(); got != 1 {
		t.Errorf("src failing %s: calls of attempt = %d, want 1: a src failure is not retried", what, got)
	}

	absent(t, e, p.Name, "src failing "+what)
}
