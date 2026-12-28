package pool_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/syncer/syncertest"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm" // registers aes-gcm
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The figures the in-memory construction gives pool.New: the carver's
// floored chunk Max, the default block target and the block format's count
// cap at that target.
const (
	envMax       = 1 << 20
	envTarget    = 4 << 20
	envMaxChunks = 1024
	envVersion   = 1 // the block format version the codec writes

	// smallMax is the codec's chunk maximum in the envs that put or get
	// small blocks.
	smallMax = 64 << 10
)

// suitePut writes a counter into the last bytes of each put's nonce, so no
// two puts share one.
const (
	nonceLen       = 16 // the codec's block nonce
	counterLen     = 8  // a uint64
	nonceCounterAt = nonceLen - counterLen
)

// waitBound is how far the env's clock may run past its start before
// Env.Wait fails the row it waits in.
const waitBound = time.Hour

// env is a syncer over codec.Store over the in-memory store under the fault
// wrapper, as production composes them. register adds the codec as a store
// and opens one flow on it; the in-memory opener leaves both to its rows.
type env struct {
	s     syncer.Syncer
	cfg   pool.Config
	codec *codec.Store
	mem   *memory.Store
	w     *memory.Wrapper
	pin   transform.Attempt
	clock *envClock
	id    syncer.StoreID
	// maxChunk is the largest chunk the codec cuts.
	maxChunk int
	f        syncer.Flow
	nonces   atomic.Uint64
}

// newCodec builds the store half of an env: the codec, cutting chunks of at
// most maxChunk bytes, over a fresh in-memory store under the fault wrapper,
// with the chain of the transforms named in cfg pinned, the empty chain when
// none is, and the figures pool.New reads from them; the store takes the
// checksum sum. It builds no syncer.
func newCodec(tb testing.TB, maxChunk int, sum remote.Checksum, cfg ...transform.Config) *env {
	tb.Helper()
	return newCodecChain(tb, maxChunk, sum, cfg, keystest.NewMemory())
}

// codecNS is the namespace every test codec serves.
var codecNS = entity.NamespaceID{15: 1}

// newCodecChain is newCodec over the chain cfg, its keys from k; the
// namespace encrypts when cfg names a transform that encrypts.
func newCodecChain(tb testing.TB, maxChunk int, sum remote.Checksum, cfg []transform.Config, k keys.Provider) *env {
	tb.Helper()
	ctx := context.Background()
	encrypts := slices.ContainsFunc(cfg, func(c transform.Config) bool { return c.Name == "aes-gcm" })
	c, err := chain.NewChain(ctx, cfg, k, chain.Deps{
		Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, Encrypts: func(entity.NamespaceID) bool { return encrypts },
	})
	if err != nil {
		tb.Fatalf("NewChain: %v", err)
	}
	pin, err := c.Pin(ctx, codecNS)
	if err != nil {
		tb.Fatalf("Pin: %v", err)
	}
	tb.Cleanup(pin.Release)

	hdr, ok := codec.WriteHeaderLen(envVersion)
	if !ok {
		tb.Fatalf("WriteHeaderLen(%d): unknown version", envVersion)
	}
	chunkMax := max(maxChunk, envMax)
	e := &env{pin: pin, maxChunk: maxChunk}
	e.cfg = pool.Config{
		Max:          int64(chunkMax),
		MaxDecodeLen: int64(c.MaxDecodeLen(chunkMax)),
		HeaderCap:    int64(hdr),
		BlockTarget:  envTarget,
		MaxChunks:    envMaxChunks,
	}
	e.mem = memory.New(time.Now, sum)
	e.w = memory.Wrap(e.mem)
	e.codec, err = codec.New(e.w, codec.Config{
		Namespace: codecNS,
		Chain:     c,
		ChunkID:   func(plain []byte) [32]byte { return sha256.Sum256(plain) },
		Name:      codecName,
		MaxChunk:  maxChunk,
		Version:   envVersion,
	}, codec.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, CPU: freeCPU{}})
	if err != nil {
		tb.Fatalf("codec.New: %v", err)
	}
	return e
}

// newEnv builds an env with the two pool sizes over newCodec's store half, on
// the clock the standard library's time gives: inside a testing/synctest
// bubble the bubble's, outside one the wall clock. Inside a bubble, build it
// there. Its cleanup closes the syncer.
func newEnv(tb testing.TB, up, fetch, maxChunk int) *env {
	tb.Helper()
	return newEnvOver(tb, up, fetch, maxChunk, remote.ChecksumNone)
}

// newEnvOver is newEnv over a store taking the checksum sum, its codec over
// the chain of the transforms cfg names.
func newEnvOver(tb testing.TB, up, fetch, maxChunk int, sum remote.Checksum, cfg ...transform.Config) *env {
	tb.Helper()
	e := newCodec(tb, maxChunk, sum, cfg...)
	startEnv(tb, e, up, fetch, slog.New(slog.DiscardHandler))
	return e
}

// startEnv starts e's syncer, of up upload and fetch fetch workers, on a
// fresh clock, writing its lines to log, and closes it when the test ends.
func startEnv(tb testing.TB, e *env, up, fetch int, log *slog.Logger) {
	tb.Helper()
	e.clock = newEnvClock()
	e.cfg.UploadWorkers, e.cfg.FetchWorkers = up, fetch
	e.cfg.Clock, e.cfg.Logger = e.clock, log
	var err error
	if e.s, err = pool.New(e.cfg); err != nil {
		tb.Fatalf("New(%+v) = %v, want nil", e.cfg, err)
	}
	tb.Cleanup(func() {
		// A test that closed the syncer itself is refused here as closed.
		if err := e.s.Close(); err != nil && !errors.Is(err, remote.ErrInvalid) {
			tb.Errorf("Close = %v, want nil or remote.ErrInvalid", err)
		}
	})
}

// register registers e's codec as store "a", both probes on, and opens the
// flow e.f on it.
func (e *env) register(tb testing.TB) {
	tb.Helper()
	e.id = registerStore(tb, e.s, "a", e.codec)
	e.f = openFlow(tb, e.s, e.id)
}

// chunksOf yields cs, read-only, on every range.
func chunksOf(cs []remote.Chunk) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}
	}
}

// censusOf is encs, a put's stored census, as a fetch is handed it: one
// entry per material each encoding used, or one with no material.
func censusOf(encs []transform.Encoded) remote.Census {
	var c remote.Census
	for _, e := range encs {
		if len(e.Material) == 0 {
			c = append(c, remote.CensusEntry{Transform: uint16(e.ID), Version: e.Version})
		}
		for _, m := range e.Material {
			c = append(c, remote.CensusEntry{Transform: uint16(e.ID), Version: e.Version, Kind: m.Kind, ID: m.ID, Fingerprint: m.Fingerprint})
		}
	}
	return c
}

// suite is e as the Group A suite's Env: every fault the wrapper gives, Drop
// left nil since the wrapper cannot close a connection it does not have.
func (e *env) suite(tb testing.TB) syncertest.Env {
	return syncertest.Env{
		Syncer: e.s,
		Store:  e.codec,
		Remote: e.mem,
		NewPut: e.suitePut,
		Chunk: func(plain []byte) remote.Chunk {
			return remote.Chunk{Hash: sha256.Sum256(plain), Bytes: plain}
		},
		Wait:        func(done <-chan struct{}) { e.wait(tb, done) },
		Settle:      synctest.Wait,
		Faults:      e.faults(tb),
		MaxChunk:    e.maxChunk, // the codec's, which the rows' chunks must fit
		BlockTarget: e.cfg.BlockTarget,
	}
}

// suitePut is Env.NewPut: the put of src's block under a name minted from a
// fresh nonce, the chain and src's chunk IDs, which ranging src once gives.
// Its Census is what the codec's Put.Stored reports, as a fetch is handed it.
func (e *env) suitePut(src iter.Seq2[remote.Chunk, error]) syncertest.Put {
	var ids [][32]byte
	for c, err := range src {
		if err != nil {
			break
		}
		ids = append(ids, c.Hash)
	}
	var nonce [nonceLen]byte
	binary.BigEndian.PutUint64(nonce[nonceCounterAt:], e.nonces.Add(1))
	name := codecName(nonce, e.pin.ID(), ids)
	p := e.codec.NewPut(name, nonce, e.pin, src)
	return syncertest.Put{
		Name:    name,
		Attempt: p.Attempt,
		Stored: func() []remote.ChunkRange {
			r, _ := p.Stored()
			return r
		},
		Census: func() remote.Census {
			_, enc := p.Stored()
			return censusOf(enc)
		},
	}
}

// wait is Env.Wait: it returns once done closes, and fails tb once a wait
// timed on e's clock ends past waitBound with done still open. It sets no
// timer of its own, so with none pending a done that never closes is the
// bubble's deadlock. Call it on the row's goroutine.
func (e *env) wait(tb testing.TB, done <-chan struct{}) {
	tb.Helper()
	select {
	case <-done:
		return
	default:
	}
	select {
	case <-done:
	case <-e.clock.late:
		tb.Fatalf("Env.Wait: the clock passed %v with done still open", waitBound)
	}
}

// faults are the wrapper's effects as the suite's Faults. A direction other
// than put or get, a negative count or offset, a nil error and a hold of a
// get at End are refused as cases the wrapper cannot give.
func (e *env) faults(tb testing.TB) syncertest.Faults {
	op := func(d remote.Direction) string {
		switch d {
		case remote.DirPut:
			return "put"
		case remote.DirGet:
			return "get"
		}
		return ""
	}
	return syncertest.Faults{
		Fail: func(d remote.Direction, err error, times int) (func(), bool) {
			if op(d) == "" || err == nil || times < 0 {
				return nil, false
			}
			return e.w.Inject(memory.Rule{Op: op(d), Count: times}, memory.Fail(err)), true
		},
		Lose: func(times int) (func(), bool) {
			if times < 0 {
				return nil, false
			}
			return e.w.Inject(memory.Rule{Op: "put", Count: times}, memory.Lose()), true
		},
		Cut: func(d remote.Direction, after int64, times int) (func(), bool) {
			if op(d) == "" || after < 0 || times < 0 {
				return nil, false
			}
			return e.w.Inject(memory.Rule{Op: op(d), Count: times}, memory.Cut(after)), true
		},
		Flip: func(off int64, times int) (func(), bool) {
			if off < 0 || times < 0 {
				return nil, false
			}
			return e.w.Inject(memory.Rule{Op: "get", Count: times}, memory.Flip(off)), true
		},
		Hold: func(d remote.Direction, at int64, times int) (func(), bool) {
			if op(d) == "" || at < memory.End || (at == memory.End && d != remote.DirPut) || times < 0 {
				return nil, false
			}
			ch := make(chan struct{})
			remove := e.w.Inject(memory.Rule{Op: op(d), Count: times}, memory.Hold(at, ch))
			var once sync.Once
			release := func() { once.Do(func() { remove(); close(ch) }) }
			// Registered after the syncer's Close, so it runs first and a
			// row that fails while holding lets Close drain.
			tb.Cleanup(release)
			return release, true
		},
		Link: func(perCall, perByte time.Duration) (func(), bool) {
			if perCall < 0 || perByte < 0 {
				return nil, false
			}
			return e.w.Inject(memory.Rule{}, memory.Link(e.clock, perCall, perByte)), true
		},
	}
}

// envClock is the pool's and every Link's clock: the standard library's time,
// as pool.BubbleClock reads it, whose late closes once a wait timed on it
// ends past waitBound.
type envClock struct {
	pool.BubbleClock
	late     chan struct{}
	lateOnce sync.Once
}

// newEnvClock starts a clock at the time now; inside a bubble, call it there.
func newEnvClock() *envClock {
	return &envClock{BubbleClock: pool.NewBubbleClock(), late: make(chan struct{})}
}

func (c *envClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() {
		if c.Elapsed() >= waitBound {
			c.lateOnce.Do(func() { close(c.late) })
		}
		close(ch)
	})
	return ch
}

// registerStore registers st under name with both probes on.
func registerStore(tb testing.TB, s syncer.Syncer, name string, st syncer.Store) syncer.StoreID {
	tb.Helper()
	id, err := s.Register(name, st, syncer.ProbeKey{}, bothProbes)
	if err != nil {
		tb.Fatalf("Register(%q) = %v, want nil", name, err)
	}
	return id
}

// codecName is the test's block name: a hash over its nonce, chain and chunk
// IDs.
func codecName(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
	h := sha256.New()
	h.Write(nonce[:])
	h.Write(chainID[:])
	for _, id := range ids {
		h.Write(id[:])
	}
	return remote.Name(h.Sum(nil))
}

// noRecorder resolves series that keep nothing: a sink, asserted on by no
// test.
type noRecorder struct{}

func (noRecorder) For(string) chain.TransformRecorder    { return noRecorder{} }
func (noRecorder) Encoded(bool, int, int, time.Duration) {}
func (noRecorder) Decoded(int, int, time.Duration)       {}
func (noRecorder) DecodeFailed(chain.FailureReason)      {}
func (noRecorder) Verified(int)                          {}
func (noRecorder) MeasuringPass()                        {}
func (noRecorder) VerifyFailed(string)                   {}
func (noRecorder) Took(remote.Direction, time.Duration)  {}

// freeCPU is the codec's CPU as a load: it grants at once and keeps nothing.
type freeCPU struct{}

func (freeCPU) Acquire(context.Context) (func(), error) { return func() {}, nil }

// openerWorkers is each half's pool size under the in-memory opener: two, so
// a row sees a pool's caps and its queue, not only a pool of one.
const openerWorkers = 2

// inMemory is the Group A suite's opener over the in-memory store: a fresh
// env, nothing registered, run inside the bubble synctest.Test gives the row.
//
// A mode's checksum is the store's, None unless the row picks one; an
// encrypting mode's chain is aes-gcm, its data key from the in-memory
// provider.
func inMemory(t *testing.T, m syncertest.Mode) (syncertest.Env, bool) {
	var cfg []transform.Config
	k := keystest.NewMemory()
	if m.Encrypt {
		cfg = []transform.Config{{Name: "aes-gcm"}}
		k.Give(codecNS, keys.KindDataKey, "data-key-1", bytes.Repeat([]byte{9}, dataKeyLen))
	}
	e := newCodecChain(t, envMax, m.Sum(remote.ChecksumNone), cfg, k)
	startEnv(t, e, openerWorkers, openerWorkers, slog.New(slog.DiscardHandler))
	return e.suite(t), true
}

func TestGroupASuiteOverTheInMemoryStore(t *testing.T) {
	syncertest.Run(t, inMemory, synctest.Test)
}

// An upload under a Link on every call ends exactly its link time after it
// starts on the env's clock: the per-call time plus the per-byte time of
// every byte of the block, never sooner. Neither link costs real time,
// since the bubble's clock jumps once every goroutine waits.
func TestOpenerUploadUnderLinkTakesExactlyItsLinkTime(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, tc := range []struct {
		name             string
		perCall, perByte time.Duration
	}{
		{"1 s per call", time.Second, time.Microsecond},
		{"10 s per call", 10 * time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wall := time.Now()
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, 1, 1, envMax)
				se := e.suite(t)
				e.register(t)
				undo, ok := se.Faults.Link(tc.perCall, tc.perByte)
				if !ok {
					t.Fatalf("Faults.Link(%v, %v) refused, want it given", tc.perCall, tc.perByte)
				}
				p := se.NewPut(chunksOf([]remote.Chunk{se.Chunk([]byte("one linked chunk"))}))
				start := e.clock.Elapsed()
				done := make(chan struct{})
				var err error
				go func() {
					defer close(done)
					err = e.f.Upload(t.Context(), p.Name, 1, p.Attempt)
				}()
				se.Wait(done)
				took := e.clock.Elapsed() - start
				undo()
				if err != nil {
					t.Fatalf("Upload under the link = %v, want nil", err)
				}
				body, _, err := e.mem.Get(t.Context(), p.Name, remote.Range{})
				if err != nil {
					t.Fatalf("Get of the uploaded block = %v, want nil", err)
				}
				raw, err := io.ReadAll(body)
				_ = body.Close()
				if err != nil {
					t.Fatalf("reading the uploaded block = %v, want nil", err)
				}
				if want := tc.perCall + time.Duration(len(raw))*tc.perByte; took != want {
					t.Errorf("upload of a %d-byte block under a link of %v per call and %v per byte took %v on the clock, want %v", len(raw), tc.perCall, tc.perByte, took, want)
				}
			})
			// decision: a bound on wall time is the assertion here, since
			// what it checks is that the bubble's clock costs no real time,
			// which no injected clock can show.
			if real := time.Since(wall); real >= tc.perCall {
				t.Errorf("the upload under a %v link took %v of real time, want less than the link's own", tc.perCall, real)
			}
		})
	}
}

// probeEvery is the period of the ticking goroutine the Wait child runs, as
// the syncer's probe loop will tick.
const probeEvery = 5 * time.Second

// A done that never closes fails its row rather than hang it: with no timer
// pending, as the bubble's deadlock, and with a goroutine ticking on the
// env's clock, at Wait's bound on that clock. The deadlock's panic ends the
// test binary, so each case runs in a child process of it.
func TestOpenerWaitFailsADoneThatNeverCloses(t *testing.T) {
	const child = "DITTOFS_SYNCER_OPENER_WAIT_CHILD"
	if mode := os.Getenv(child); mode != "" {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, 1, 1, envMax)
			if mode == "ticking" {
				stop := make(chan struct{})
				t.Cleanup(func() { close(stop) })
				go func() {
					for {
						select {
						case <-e.clock.After(probeEvery):
						case <-stop:
							return
						}
					}
				}()
			}
			e.suite(t).Wait(make(chan struct{}))
		})
		return
	}

	for _, tc := range []struct {
		mode string
		want string
	}{
		{"idle", "deadlock: all goroutines in bubble are blocked"},
		{"ticking", "Env.Wait: the clock passed 1h0m0s with done still open"},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenerWaitFailsADoneThatNeverCloses$", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), child+"="+tc.mode)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("%s child: a Wait on a done that never closes passed, want it failed:\n%s", tc.mode, out)
		}
		if !strings.Contains(string(out), tc.want) {
			t.Errorf("%s child: output does not hold %q:\n%s", tc.mode, tc.want, out)
		}
	}
}

// Unregister of a store with a flow open is refused and leaves it in Stats;
// once the flow is closed, Unregister drops it, and its counters and the
// flow's gauges leave both halves of Stats.
func TestOpenerUnregisterIsRefusedWhileAFlowIsOpenThenDropsTheCounters(t *testing.T) {
	prof.Watch(t, prof.Options{})
	synctest.Test(t, func(t *testing.T) {
		se, _ := inMemory(t, syncertest.Mode{})
		id := registerStore(t, se.Syncer, "b", se.Store)
		f := openFlow(t, se.Syncer, id)
		p := se.NewPut(chunksOf([]remote.Chunk{se.Chunk([]byte("a counted upload"))}))
		if err := f.Upload(t.Context(), p.Name, 1, p.Attempt); err != nil {
			t.Fatalf("Upload = %v, want nil", err)
		}
		if err := se.Syncer.Unregister(id); !errors.Is(err, remote.ErrInvalid) {
			t.Errorf("Unregister with a flow open = %v, want remote.ErrInvalid", err)
		}
		// ponytail: reads the upload's queue-wait count, since the pool does not
		// count Transfers yet. Assert on Transfers once that counter is built.
		var waited uint64
		for _, n := range storeStats(t, se.Syncer, id, pool.UploadHalf).QueueWait.Background.Counts {
			waited += n
		}
		if waited != 1 {
			t.Errorf("upload half's background queue waits of store %d after a refused Unregister = %d, want its one upload counted", id, waited)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("Flow.Close = %v, want nil", err)
		}
		if err := se.Syncer.Unregister(id); err != nil {
			t.Fatalf("Unregister once its flow is closed = %v, want nil", err)
		}
		st := se.Syncer.Stats()
		for _, h := range []struct {
			name string
			half syncer.Half
		}{{"upload", st.Upload}, {"fetch", st.Fetch}} {
			for _, ss := range h.half.Stores {
				if ss.Store == id {
					t.Errorf("%s half of Stats lists store %d after its Unregister, want it gone", h.name, id)
				}
			}
			for _, fs := range h.half.Flows {
				if fs.Store == id {
					t.Errorf("%s half of Stats lists flow %d of store %d after its Unregister, want it gone", h.name, fs.Flow, id)
				}
			}
		}
	})
}

// The Group A suite holds when the store reads each body's bytes only as the
// env's clock moves, one nanosecond a byte. Settling moves no time, so a row
// sees a put's progress only by waiting on it through Env.Wait, as it must
// for a put the host leaves unscheduled.
func TestGroupASuiteOverAStoreThatReadsPutsOnlyAsTimePasses(t *testing.T) {
	syncertest.Run(t, func(t *testing.T, m syncertest.Mode) (syncertest.Env, bool) {
		e, ok := inMemory(t, m)
		if ok {
			if _, linked := e.Faults.Link(0, time.Nanosecond); !linked {
				t.Fatalf("Faults.Link(0, %v) refused, want it given", time.Nanosecond)
			}
		}
		return e, ok
	}, synctest.Test)
}
