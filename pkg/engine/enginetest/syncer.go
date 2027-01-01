package enginetest

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/content"
	carverc "github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	syncerc "github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/transform"
	chainc "github.com/cubbit/dittofs/pkg/transform/chain"
)

// remoteStore is the store name the fixture's syncer registers its remote
// store under, the series' store label.
const remoteStore = "remote"

// remoteSide is the offload path's remote side a fixture asking WithSyncer
// composes: RFC 4's in-memory store under its fault wrapper, which outlives
// every process as a remote store does, and each process's own syncer over
// it through the codec, with the flows that process's engine opened.
type remoteSide struct {
	w     *memory.Wrapper
	rec   Recorder        // what every process's codec recorded
	store syncerc.StoreID // as the first process's syncer registered it, the ID every share names
	codec *codec.Store    // the running process's codec over w
	chain transform.Chain // the codec's chain

	// sy is written by the test's goroutine alone, under mu, and read by
	// OpenFlow under it; the test's goroutine reads it without.
	mu    sync.Mutex
	sy    syncerc.Syncer // the running process's; nil while none runs
	first syncerc.Flow   // the first flow the running engine opened
}

// OpenFlow opens the flow on the running syncer and keeps the first, the
// first share's, which every start attaches first, so FlowHealth reads a flow
// the engine holds. It answers what the syncer answered, and refuses once the
// process's syncer closed, as a closed syncer does.
func (r *remoteSide) OpenFlow(store syncerc.StoreID, background bool) (syncerc.Flow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sy == nil {
		return nil, fmt.Errorf("enginetest: the process's syncer is closed: %w", remote.ErrInvalid)
	}
	f, err := r.sy.OpenFlow(store, background)
	if err == nil && r.first == nil {
		r.first = f
	}
	return f, err
}

// flow is the first flow the running engine opened, nil before it opened one.
func (r *remoteSide) flow() syncerc.Flow {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.first
}

// composeSyncer hands d the offload path with offload on when a row asked
// for the syncer: a new syncer over the remote store, registered once, the
// store every fixture share names, and the offload wiring's carver, chain and
// puts. A row that did not ask runs the engine with offload off, as a
// default node does, and composes none of it.
//
// decision: offload is on only under WithSyncer, as on a default node; compose
// it for every engine once offload is on by default.
//
// ponytail: the store's codec serves the first share's namespace alone, so a
// share of another namespace names a store whose codec would refuse its
// blocks. Register a store per namespace once a row fetches or puts the
// second share's content.
func (f *Fixture) composeSyncer(ctx context.Context, d *engine.Deps) {
	f.t.Helper()
	if !slices.Contains(f.asked, syncer) {
		return
	}
	if f.remote.w == nil {
		f.remote.w = memory.Wrap(memory.New(time.Now, remote.ChecksumCRC32C))
	}
	settings, err := f.Offload.Carver.Settings(ctx, f.Share.Namespace)
	if err != nil {
		f.t.Fatalf("fixture: the share's carver settings: %v", err)
	}
	discard := slog.New(slog.DiscardHandler)
	c, err := chainc.NewChain(ctx, nil, &f.wiring.keys, chainc.Deps{Logger: discard, Recorder: noRecorder{}, Encrypts: func(entity.NamespaceID) bool { return false }})
	if err != nil {
		f.t.Fatalf("fixture: chain: %v", err)
	}
	sy := newSyncer(f.t, int64(settings.Max()), int64(c.MaxDecodeLen(settings.Max())))
	cs := codecOver(f.t, f.remote.w, f.Share.Namespace, c, settings, &f.remote.rec)
	id, err := sy.Register(remoteStore, cs, syncerc.ProbeKey{}, syncerc.Probes{PutProbe: true, GetProbe: true})
	if err != nil {
		_ = sy.Close()
		f.t.Fatalf("fixture: register the remote store: %v", err)
	}
	switch {
	case f.remote.store == 0:
		f.remote.store = id
		f.Share.Store, f.Second.Store = id, id
	case id != f.remote.store:
		f.t.Fatalf("fixture: the remote store registered as %v, the shares name %v", id, f.remote.store)
	}
	f.remote.codec, f.remote.chain = cs, c
	f.remote.mu.Lock()
	f.remote.sy, f.remote.first = sy, nil
	f.remote.mu.Unlock()
	d.Offload = true
	d.Syncer = &f.remote
	d.Carver, d.Chain, d.Puts = f.Offload.Carver, f.Offload.Chain, f.Offload.Puts
}

// closeSyncer closes the stopped process's syncer, once its engine closed.
func (f *Fixture) closeSyncer() {
	f.t.Helper()
	if f.remote.sy == nil {
		return
	}
	sy := f.remote.sy
	f.remote.mu.Lock()
	f.remote.sy = nil
	f.remote.mu.Unlock()
	// The pool's Close waits for every caller to leave, and a call a fault
	// holds past the engine's close would hang the row: bound it as the
	// engine's close is bounded.
	closed := make(chan error, 1)
	go func() { closed <- sy.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			f.t.Errorf("fixture: syncer Close: %v", err)
		}
	case <-time.After(closeDeadline):
		f.t.Errorf("fixture: the syncer's Close did not return within %v", closeDeadline)
	}
}

// OpenFlows is the flows open on the running process's syncer, read from its
// Stats. It fails the test when the fixture composes no syncer.
func (f *Fixture) OpenFlows() int {
	f.t.Helper()
	if f.remote.sy == nil {
		f.t.Fatal(refuseComponent(syncer))
	}
	return len(f.remote.sy.Stats().Fetch.Flows)
}

// syncerFloor is the least chunk Max the syncer sizes its buffers by, 1 MiB
// (pool.Config's Max).
const syncerFloor = 1 << 20

// NewSyncer is RFC 3's syncer on the host's clock with no store registered,
// closed when the test ends.
func NewSyncer(t testing.TB) syncerc.Syncer {
	t.Helper()
	sy := newSyncer(t, syncerFloor, syncerFloor)
	t.Cleanup(func() {
		if err := sy.Close(); err != nil {
			t.Errorf("enginetest: syncer Close: %v", err)
		}
	})
	return sy
}

// newSyncer is RFC 3's syncer on the host's clock for chunks of at most max
// bytes, decoded to at most maxDecodeLen, with one worker per half.
func newSyncer(t testing.TB, max, maxDecodeLen int64) syncerc.Syncer {
	t.Helper()
	sy, err := pool.New(pool.Config{
		UploadWorkers: 1, FetchWorkers: 1,
		Max: max, MaxDecodeLen: maxDecodeLen, HeaderCap: headerCap(t),
		BlockTarget: carverc.MaxBlockTarget, MaxChunks: blockChunks,
		Clock: hostClock{time.Now()}, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("enginetest: syncer: %v", err)
	}
	return sy
}

// headerCap is the largest header the codec writes at putsFormat.
func headerCap(t testing.TB) int64 {
	t.Helper()
	hdr, ok := codec.WriteHeaderLen(putsFormat)
	if !ok {
		t.Fatalf("enginetest: WriteHeaderLen(%d): unknown version", putsFormat)
	}
	return int64(hdr)
}

// codecOver is RFC 4's codec over w for namespace ns under chain c, its
// chunks named and checked under s, recording into rec.
func codecOver(t testing.TB, w *memory.Wrapper, ns entity.NamespaceID, c transform.Chain, s carverc.Settings, rec codec.Recorder) *codec.Store {
	t.Helper()
	cs, err := codec.New(w, codec.Config{
		Namespace: ns, Chain: c,
		ChunkID: func(b []byte) [32]byte { return carve.ChunkID(s, b) },
		Name: func(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
			h := make([]entity.ChunkHash, len(ids))
			for i, id := range ids {
				h[i] = id
			}
			return remote.Name(carve.BlockName(ns, nonce, chainID, h))
		},
		MaxChunk: s.Max(), Version: putsFormat,
	}, codec.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: rec, CPU: freeCPU{}})
	if err != nil {
		t.Fatalf("enginetest: codec: %v", err)
	}
	return cs
}

// OffloadOn turns offload on in d over sy, with the content wiring's carver,
// chain and puts as zero values: for a row that reaches no pass, so nothing
// calls them.
func OffloadOn(d *engine.Deps, sy syncerc.Syncer) {
	d.Offload, d.Syncer = true, sy
	d.Carver, d.Chain, d.Puts = content.Carver{}, content.Chain{}, content.Puts{}
}

// Recorder is what the codec under a WithSyncer fixture's syncer recorded,
// RFC 4's outputs, read after the fact, across every process the fixture ran.
//
// ponytail: it keeps the verification failures alone. Keep the other counts
// once a row reads them.
type Recorder struct {
	mu           sync.Mutex
	verifyFailed []string
}

func (*Recorder) Verified(int)                         {}
func (*Recorder) MeasuringPass()                       {}
func (*Recorder) Took(remote.Direction, time.Duration) {}

// VerifyFailed keeps the kind of a read that failed verification.
func (r *Recorder) VerifyFailed(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.verifyFailed = append(r.verifyFailed, kind)
}

// VerifyFailures is the kind of each read that failed verification, in the
// order the codec recorded them: hash, name, version or malformed.
func (r *Recorder) VerifyFailures() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.verifyFailed)
}

// Recorder is what the codec under the fixture's syncer recorded. It refuses
// by name in a fixture that did not ask for the syncer.
func (f *Fixture) Recorder() *Recorder {
	f.t.Helper()
	if f.remote.w == nil {
		f.t.Fatal(refuse("the codec's recorder"))
	}
	return &f.remote.rec
}
