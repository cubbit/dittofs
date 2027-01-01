package enginetest

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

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
	store syncerc.StoreID // as the first process's syncer registered it, the ID every share names
	sy    syncerc.Syncer  // the running process's; nil while none runs

	mu    sync.Mutex
	flows map[syncerc.StoreID]syncerc.Flow // the last flow the running engine opened on each store
}

// OpenFlow opens the flow on the running syncer and keeps it by store, so
// FlowHealth reads the flow the engine holds. It answers what the syncer
// answered.
func (r *remoteSide) OpenFlow(store syncerc.StoreID, background bool) (syncerc.Flow, error) {
	f, err := r.sy.OpenFlow(store, background)
	if err == nil {
		r.mu.Lock()
		r.flows[store] = f
		r.mu.Unlock()
	}
	return f, err
}

// composeSyncer hands d the offload path with offload on when a row asked
// for the syncer: a new syncer over the remote store, registered once, the
// store every fixture share names, and the offload wiring's carver, chain and
// puts. A row that did not ask runs the engine with offload off, as a
// default node does, and composes none of it.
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
	sy := newSyncer(f.t, settings, c.MaxDecodeLen(settings.Max()))
	id, err := sy.Register(remoteStore, codecOver(f.t, f.remote.w, f.Share.Namespace, c, settings),
		syncerc.ProbeKey{}, syncerc.Probes{PutProbe: true, GetProbe: true})
	if err != nil {
		f.t.Fatalf("fixture: register the remote store: %v", err)
	}
	switch {
	case f.remote.store == 0:
		f.remote.store = id
		f.Share.Store, f.Second.Store = id, id
	case id != f.remote.store:
		f.t.Fatalf("fixture: the remote store registered as %v, the shares name %v", id, f.remote.store)
	}
	f.remote.sy = sy
	f.remote.flows = map[syncerc.StoreID]syncerc.Flow{}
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
	if err := f.remote.sy.Close(); err != nil {
		f.t.Errorf("fixture: syncer Close: %v", err)
	}
	f.remote.sy = nil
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

// newSyncer is RFC 3's syncer on the host's clock for chunks cut under s,
// decoded to at most maxDecodeLen, with one worker per half.
func newSyncer(t testing.TB, s carverc.Settings, maxDecodeLen int) syncerc.Syncer {
	t.Helper()
	sy, err := pool.New(pool.Config{
		UploadWorkers: 1, FetchWorkers: 1,
		Max: int64(s.Max()), MaxDecodeLen: int64(maxDecodeLen), HeaderCap: headerCap(t),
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
// chunks named and checked under s.
func codecOver(t testing.TB, w *memory.Wrapper, ns entity.NamespaceID, c transform.Chain, s carverc.Settings) *codec.Store {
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
	}, codec.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, CPU: freeCPU{}})
	if err != nil {
		t.Fatalf("enginetest: codec: %v", err)
	}
	return cs
}
