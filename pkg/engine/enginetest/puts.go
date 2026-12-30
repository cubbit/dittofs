package enginetest

import (
	"context"
	"crypto/rand"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/content"
	carverc "github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	syncerc "github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
	"github.com/cubbit/dittofs/pkg/transform"
	chainc "github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// putsFormat is the block format version the puts' codecs write (RFC 4 §3.5).
const putsFormat = 1

// blockChunks is the block format's count cap N, the most chunks one block
// carries (RFC 2 P4), which the syncer sizes its charges by.
const blockChunks = 1024

// dataKeyLen is an aes-gcm data key's length (RFC 5 §2.4).
const dataKeyLen = 32

// PutsOptions shapes the store configurations NewPuts composes.
type PutsOptions struct {
	// Encrypt gives the namespace's configuration the aes-gcm chain and its
	// provider a data key for the namespace, so a pin reads the data key.
	Encrypt bool
	// WithoutOwn leaves the namespace's own configuration out of the wiring,
	// which then holds only the other one, so every call naming the
	// namespace is refused.
	WithoutOwn bool
}

// Puts is an offload pass's put ports over real components: the node's
// content wiring over two store configurations, the namespace's own and
// another, each over an in-memory key provider and RFC 4's in-memory store
// under its fault wrapper behind the codec, both stores registered with RFC
// 3's syncer, and the flow on the namespace's store recording each Upload it
// passes through. The namespace's chunk-ID key, which its provider holds, is
// the one Settings cut under.
type Puts struct {
	Chain    offload.Chain
	material offload.Material
	puts     offload.Puts
	settings carverc.Settings // cut at Target under the namespace's chunk-ID key
	header   int64            // the block format's largest header

	Keys      *keystest.Memory // the namespace's configuration's provider
	ChunkID   keys.MaterialID  // the namespace's chunk-ID key in Keys
	DataKey   keys.MaterialID  // its data key in Keys, with Encrypt
	Remote    *memory.Wrapper  // the namespace's store
	store     syncerc.StoreID  // its ID
	Flow      *Uploads         // the flow on it
	Other     syncerc.StoreID  // the other configuration's store
	OtherSide *memory.Wrapper  // what it holds

	records metadata.KeyRecords // the store's key records, which Keys's material has
}

// Uploads is a syncer flow that records the name and the size of each Upload
// it passes through, in call order, and fails the Uploads Fail scripts.
type Uploads struct {
	syncerc.Flow
	mu    sync.Mutex
	names []remote.Name
	sizes []int64
	fails []error
}

// Fail scripts the answers of the next Uploads, one each in call order: a
// nil error passes its Upload through, and any other fails it before it
// reaches the flow.
func (u *Uploads) Fail(errs ...error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.fails = append(u.fails, errs...)
}

// Upload records name and runs the flow's own Upload, unless Fail scripted
// its failure.
func (u *Uploads) Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error {
	u.mu.Lock()
	u.names = append(u.names, name)
	u.sizes = append(u.sizes, size)
	var fail error
	if len(u.fails) > 0 {
		fail, u.fails = u.fails[0], u.fails[1:]
	}
	u.mu.Unlock()
	if fail != nil {
		return fail
	}
	return u.Flow.Upload(ctx, name, size, attempt)
}

// Sizes is every size Upload was called with, in call order.
func (u *Uploads) Sizes() []int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]int64(nil), u.sizes...)
}

// Names is every name Upload was called with, in call order.
func (u *Uploads) Names() []remote.Name {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]remote.Name(nil), u.names...)
}

// NewPuts composes the put ports for namespace ns of st, whose record names
// its configuration's scope.
//
// The syncer runs on the host's clock, so a row whose put the syncer retries runs inside
// a testing/synctest bubble, where the syncer's backoff between tries passes
// on the bubble's clock and nothing sleeps; the fixture and this rig start
// and stop inside a bubble. A row cannot drive a test clock
// here instead: the syncer arms a first-byte bound and a slow-tail timer on
// every try beside its backoff, and a row advancing past the backoff would
// fire those too.
//
// ponytail: it builds a content wiring of its own beside the fixture's
// Offload, under a chunk-ID key of its own, so a row that cut under one and
// put under the other would name chunks the codec refuses. Build it over the
// fixture's wiring once a row runs both.
func NewPuts(t testing.TB, st *metadata.Store, ns entity.NamespaceID, o PutsOptions) *Puts {
	t.Helper()
	ctx := t.Context()
	n, ok, err := st.ControlPlane().Namespace(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("puts: read namespace %s: %v, found %v", ns, err, ok)
	}
	p := &Puts{Keys: keystest.NewMemory(), records: st.KeyRecords()}
	var idKey [chunkIDKeyLen]byte
	idKey[0] = 1
	p.ChunkID = p.give(t, ns, keys.KindChunkIDKey, "chunk-id", idKey[:])
	if p.settings, err = carve.NewSettings(Target, false, [chunkIDKeyLen]byte{}, idKey); err != nil {
		t.Fatalf("puts: carver settings: %v", err)
	}
	var own []transform.Config
	if o.Encrypt {
		key := make([]byte, dataKeyLen)
		key[0] = 1
		p.DataKey = p.give(t, ns, keys.KindDataKey, "data-key", key)
		own = []transform.Config{{Name: "aes-gcm"}}
	}
	discard := slog.New(slog.DiscardHandler)
	// The wiring reads each namespace's encrypts, which a store opened
	// before the key lacks until the start's backfill gives it.
	if err := content.BackfillEncrypts(ctx, st.ControlPlane(), discard); err != nil {
		t.Fatalf("puts: backfill encrypts: %v", err)
	}
	otherKeys := keystest.NewMemory()
	otherKeys.Give(ns, keys.KindChunkIDKey, "other-chunk-id", idKey[:])
	newChain := func(cfg []transform.Config, kp keys.Provider) transform.Chain {
		c, err := chainc.NewChain(ctx, cfg, kp, chainc.Deps{Logger: discard, Recorder: noRecorder{}, Encrypts: func(entity.NamespaceID) bool { return false }})
		if err != nil {
			t.Fatalf("puts: chain: %v", err)
		}
		return c
	}
	ownChain, otherChain := newChain(own, p.Keys), newChain(nil, otherKeys)
	newCodec := func(w *memory.Wrapper, c transform.Chain) *codec.Store {
		cs, err := codec.New(w, codec.Config{
			Namespace: ns, Chain: c,
			ChunkID: func(b []byte) [32]byte { return carve.ChunkID(p.settings, b) },
			Name: func(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
				h := make([]entity.ChunkHash, len(ids))
				for i, id := range ids {
					h[i] = id
				}
				return remote.Name(carve.BlockName(ns, nonce, chainID, h))
			},
			MaxChunk: p.settings.Max(), Version: putsFormat,
		}, codec.Deps{Logger: discard, Recorder: noRecorder{}, CPU: freeCPU{}})
		if err != nil {
			t.Fatalf("puts: codec: %v", err)
		}
		return cs
	}
	hdr, ok := codec.WriteHeaderLen(putsFormat)
	if !ok {
		t.Fatalf("puts: WriteHeaderLen(%d): unknown version", putsFormat)
	}
	sy, err := pool.New(pool.Config{
		UploadWorkers: 1, FetchWorkers: 1,
		Max: int64(p.settings.Max()), MaxDecodeLen: int64(max(ownChain.MaxDecodeLen(p.settings.Max()), otherChain.MaxDecodeLen(p.settings.Max()))), HeaderCap: int64(hdr),
		BlockTarget: carverc.MaxBlockTarget, MaxChunks: blockChunks,
		Clock: hostClock{time.Now()}, Logger: discard,
	})
	if err != nil {
		t.Fatalf("puts: syncer: %v", err)
	}
	t.Cleanup(func() {
		if err := sy.Close(); err != nil {
			t.Errorf("puts: syncer Close: %v", err)
		}
	})

	p.Remote = memory.Wrap(memory.New(time.Now, remote.ChecksumCRC32C))
	p.OtherSide = memory.Wrap(memory.New(time.Now, remote.ChecksumCRC32C))
	ownCodec, otherCodec := newCodec(p.Remote, ownChain), newCodec(p.OtherSide, otherChain)
	probes := syncerc.Probes{PutProbe: true, GetProbe: true}
	if p.store, err = sy.Register("own", ownCodec, syncerc.ProbeKey{}, probes); err != nil {
		t.Fatalf("puts: register the namespace's store: %v", err)
	}
	if p.Other, err = sy.Register("other", otherCodec, syncerc.ProbeKey{}, probes); err != nil {
		t.Fatalf("puts: register the other store: %v", err)
	}
	f, err := sy.OpenFlow(p.store, true)
	if err != nil {
		t.Fatalf("puts: open the flow: %v", err)
	}
	p.Flow = &Uploads{Flow: f}

	// Each configuration answers its own store alone, for ns.
	only := func(id syncerc.StoreID, cs *codec.Store) func(entity.NamespaceID, syncerc.StoreID) *codec.Store {
		return func(n entity.NamespaceID, s syncerc.StoreID) *codec.Store {
			if n == ns && s == id {
				return cs
			}
			return nil
		}
	}
	other := content.StoreConfig{Scope: [16]byte{15: 0xB}, Store: only(p.Other, otherCodec), Keys: otherKeys}
	if other.Scope == n.Store {
		other.Scope[14] = 0xB // never the namespace's own scope
	}
	cfgs := []content.StoreConfig{other}
	if !o.WithoutOwn {
		cfgs = append(cfgs, content.StoreConfig{Scope: n.Store, Store: only(p.store, ownCodec), Keys: p.Keys, Transforms: own})
	}
	w, err := content.NewOffload(ctx, content.Params{Store: st, Logger: discard}, cfgs, Target)
	if err != nil {
		t.Fatalf("puts: offload wiring: %v", err)
	}
	p.Chain, p.material, p.puts, p.header = w.Chain, w.Material, w.Puts, int64(hdr)
	return p
}

// give gives Keys material as its current id of kind in ns and records its
// key record current in the store, as a provider writes the record before it
// hands the material out, so a commit naming it finds its record.
func (p *Puts) give(t testing.TB, ns entity.NamespaceID, kind, id string, material []byte) keys.MaterialID {
	t.Helper()
	m := p.Keys.Give(ns, kind, id, material)
	p.record(t, m, "current")
	return m
}

// keyRow is a key record as the store's key-record view takes it, an alias
// of the unnamed struct it declares.
type keyRow = struct {
	Kind, ID, State string
	Record          []byte
}

// record writes m's key record in state through the store's key-record view.
func (p *Puts) record(t testing.TB, m keys.MaterialID, state string) {
	t.Helper()
	RecordKey(t, p.records, m, state)
}

// RecordKey writes m's key record in state through records, the view the
// provider writes through, its record bytes empty since no reader here
// decodes them.
func RecordKey(t testing.TB, records metadata.KeyRecords, m keys.MaterialID, state string) {
	t.Helper()
	err := records.Update(t.Context(), m.Namespace, func(seq uint64, _ []keyRow) (uint64, []keyRow, error) {
		return seq, []keyRow{{Kind: m.Kind, ID: m.ID, State: state}}, nil
	})
	if err != nil {
		t.Fatalf("enginetest: record %s %s %s: %v", m.Kind, m.ID, state, err)
	}
}

// MarkRecordDestroyed marks m's key record destroyed in the store and keeps
// the material at Keys, as an operator's declared loss does, so a pin under
// it still passes and only the commit's read of the record refuses it.
func (p *Puts) MarkRecordDestroyed(t testing.TB, m keys.MaterialID) {
	t.Helper()
	p.record(t, m, "destroyed")
}

// NewDataKey gives namespace ns a fresh data key, current from now on, with
// its key record, so a pass after a destroy pins material that is not.
func (p *Puts) NewDataKey(t testing.TB, ns entity.NamespaceID, id string) keys.MaterialID {
	t.Helper()
	key := make([]byte, dataKeyLen)
	key[0] = 2
	return p.give(t, ns, keys.KindDataKey, id, key)
}

// Fill hands d and p the put ports, the settings, the namespace's store,
// its flow and the header cap, a share write namespace fixed at p's Namespace, a shard intent at
// epoch 1 and node epoch 1, and crypto/rand as the nonce source.
func (p *Puts) Fill(d *offload.Deps, pass *offload.Pass) {
	d.Material, d.Chain, d.Puts, d.Rand = p.material, p.Chain, p.puts, rand.Reader
	ns := pass.Namespace
	pass.Settings = p.settings
	pass.WriteNamespace = func() entity.NamespaceID { return ns }
	pass.Store, pass.Flow, pass.HeaderCap = p.store, p.Flow, p.header
	pass.Intent = entity.Intent{Domain: entity.DomainShard, Epoch: 1, NodeEpoch: 1}
}

// hostClock is the host's monotonic time, as the node's clock reads it.
type hostClock struct{ origin time.Time }

func (c hostClock) Elapsed() time.Duration { return time.Since(c.origin) }

func (c hostClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// noRecorder is the chain's and the codec's recorder, keeping nothing.
type noRecorder struct{}

func (noRecorder) For(string) chainc.TransformRecorder   { return noRecorder{} }
func (noRecorder) Encoded(bool, int, int, time.Duration) {}
func (noRecorder) Decoded(int, int, time.Duration)       {}
func (noRecorder) DecodeFailed(chainc.FailureReason)     {}
func (noRecorder) Verified(int)                          {}
func (noRecorder) MeasuringPass()                        {}
func (noRecorder) VerifyFailed(string)                   {}
func (noRecorder) Took(remote.Direction, time.Duration)  {}

// freeCPU is the codec's CPU limiter, admitting every call at once.
type freeCPU struct{}

func (freeCPU) Acquire(context.Context) (func(), error) { return func() {}, nil }
