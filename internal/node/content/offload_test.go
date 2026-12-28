package content

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

const (
	offloadTarget              = 256 << 10 // RFC 13 Appendix B's chunking target
	aesGCMID      transform.ID = 0x0010    // aes-gcm's transform ID (RFC 5 §2.4)
	chunksPerPut               = 3
	chunkLen                   = 1000
	blockFormat                = 1 // the block format version the codec writes (RFC 4 §3.5)
)

// offloadConf is one store configuration of the rig: its namespace, its
// provider, its store's ID and the in-memory store under its codec.
type offloadConf struct {
	scope [16]byte
	ns    entity.NamespaceID
	keys  *keystest.Memory
	store syncer.StoreID
	mem   *memory.Store
}

// offloadRig is two store configurations, A with the empty chain and B
// encrypting, each over its own provider and store, and a namespace on a
// third configuration the wiring is not given.
type offloadRig struct {
	st       *metadata.Store
	a, b     offloadConf
	stranger entity.NamespaceID
	w        *Offload
}

func randomKey(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, keyLen)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func newOffloadRig(t *testing.T) *offloadRig {
	t.Helper()
	fs := metadatatest.NewFS(t, func(tb testing.TB) kv.KV {
		db, err := badgerkv.Open(badgerkv.Options{})
		if err != nil {
			tb.Fatal(err)
		}
		tb.Cleanup(func() { _ = db.Close() })
		return db
	})
	r := &offloadRig{st: fs.Store, stranger: entity.NewNamespaceID()}
	r.a = offloadConf{scope: [16]byte{15: 0xA}, ns: entity.NewNamespaceID(), keys: keystest.NewMemory(), store: 1}
	r.b = offloadConf{scope: [16]byte{15: 0xB}, ns: entity.NewNamespaceID(), keys: keystest.NewMemory(), store: 2}
	cp := fs.Store.ControlPlane()
	putNamespace(t, cp, r.a.ns, r.a.scope, "false")
	putNamespace(t, cp, r.b.ns, r.b.scope, "true")
	putNamespace(t, cp, r.stranger, [16]byte{15: 0xC}, "false")

	r.a.keys.Give(r.a.ns, keys.KindChunkIDKey, "a-chunk-id", randomKey(t))
	for _, kind := range []string{keys.KindChunkIDKey, keys.KindChunkingKey, keys.KindDataKey} {
		r.b.keys.Give(r.b.ns, kind, "b-"+kind, randomKey(t))
	}
	// Each provider also holds the other's namespace under keys of its
	// own, so an answer from the wrong provider is a wrong key, not a
	// refusal.
	r.a.keys.Give(r.b.ns, keys.KindChunkIDKey, "a-for-b", randomKey(t))
	r.b.keys.Give(r.a.ns, keys.KindChunkIDKey, "b-for-a", randomKey(t))

	cfgs := []StoreConfig{
		{Scope: r.a.scope, Keys: r.a.keys},
		{Scope: r.b.scope, Keys: r.b.keys, Transforms: []transform.Config{{Name: "aes-gcm"}}},
	}
	// Each configuration holds one store, whose codec serves its one
	// namespace.
	type key struct {
		ns    entity.NamespaceID
		store syncer.StoreID
	}
	codecs := []map[key]*codec.Store{{}, {}}
	for i := range cfgs {
		cfgs[i].Store = func(ns entity.NamespaceID, store syncer.StoreID) *codec.Store {
			return codecs[i][key{ns, store}]
		}
	}
	var err error
	// The codecs read the wiring's Settings, so the wiring is built first
	// and the codecs added to the maps each configuration's Store reads.
	if r.w, err = NewOffload(t.Context(), Params{Store: fs.Store}, cfgs, offloadTarget); err != nil {
		t.Fatalf("NewOffload: %v", err)
	}
	for i, c := range []*offloadConf{&r.a, &r.b} {
		c.mem = memory.New(time.Now, remote.ChecksumCRC32C)
		codecs[i][key{c.ns, c.store}] = r.codecOf(t, c, cfgs[i])
	}
	return r
}

// codecOf is c's store's codec, for c's namespace, over its own chain.
func (r *offloadRig) codecOf(t *testing.T, c *offloadConf, sc StoreConfig) *codec.Store {
	t.Helper()
	ch, err := chain.NewChain(t.Context(), sc.Transforms, c.keys, chain.Deps{
		Logger: slog.New(slog.DiscardHandler), Recorder: noRecorder{}, Encrypts: r.w.Carver.r.encrypts,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.w.Carver.Settings(t.Context(), c.ns)
	if err != nil {
		t.Fatalf("Settings(%s): %v", c.ns, err)
	}
	cs, err := codec.New(c.mem, codec.Config{
		Namespace: c.ns,
		Chain:     ch,
		ChunkID:   func(p []byte) [32]byte { return carve.ChunkID(s, p) },
		Name: func(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
			h := make([]entity.ChunkHash, len(ids))
			for i, id := range ids {
				h[i] = id
			}
			return remote.Name(carve.BlockName(c.ns, nonce, chainID, h))
		},
		MaxChunk: s.Max(),
		Version:  blockFormat,
	}, codec.Deps{Logger: slog.New(slog.DiscardHandler), Recorder: codecHolder(t, metrics.New("test", "test"), fmt.Sprint(c.store)), CPU: freeCPU{}})
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// chunkIDUnder is a chunk ID recomputed apart from the wiring: from p's
// current chunk-ID key for ns, read from p itself.
func chunkIDUnder(t *testing.T, p *keystest.Memory, ns entity.NamespaceID, encrypts bool, plain []byte) entity.ChunkHash {
	t.Helper()
	id, err := p.Current(t.Context(), ns, keys.KindChunkIDKey)
	if err != nil {
		t.Fatal(err)
	}
	k, err := p.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var chunking [keyLen]byte
	if encrypts {
		cid, err := p.Current(t.Context(), ns, keys.KindChunkingKey)
		if err != nil {
			t.Fatal(err)
		}
		ck, err := p.Get(t.Context(), cid)
		if err != nil {
			t.Fatal(err)
		}
		chunking = [keyLen]byte(ck)
	}
	s, err := carve.NewSettings(offloadTarget, encrypts, chunking, [keyLen]byte(k))
	if err != nil {
		t.Fatal(err)
	}
	return carve.ChunkID(s, plain)
}

// put puts one block of c's namespace through the wiring, under its Pin, and
// returns the chunks' plaintexts with what the put stored.
func (r *offloadRig) put(t *testing.T, c *offloadConf) (plains [][]byte, ranges []remote.ChunkRange, census []transform.Encoded) {
	t.Helper()
	ctx := t.Context()
	pin, err := r.w.Chain.Pin(ctx, c.ns)
	if err != nil {
		t.Fatalf("Pin(%s): %v", c.ns, err)
	}
	defer pin.Release()
	s, err := r.w.Carver.Settings(ctx, c.ns)
	if err != nil {
		t.Fatalf("Settings(%s): %v", c.ns, err)
	}
	chunks := make([]remote.Chunk, chunksPerPut)
	ids := make([]entity.ChunkHash, chunksPerPut)
	for i := range chunks {
		p := bytes.Repeat([]byte{byte(i + 1)}, chunkLen)
		plains = append(plains, p)
		ids[i] = carve.ChunkID(s, p)
		chunks[i] = remote.Chunk{Hash: ids[i], Bytes: p}
	}
	var nonce [16]byte
	name := remote.Name(carve.BlockName(c.ns, nonce, pin.ID(), ids))
	p, err := r.w.Puts.NewPut(c.ns, c.store, name, nonce, pin, func(yield func(remote.Chunk, error) bool) {
		for _, ch := range chunks {
			if !yield(remote.Chunk{Hash: ch.Hash, Bytes: bytes.Clone(ch.Bytes)}, nil) {
				return
			}
		}
	})
	if err != nil {
		t.Fatalf("NewPut(%s, store %d): %v", c.ns, c.store, err)
	}
	if err := p.Attempt(ctx, remote.Meter{}); err != nil {
		t.Fatalf("Attempt of %s's block: %v", c.ns, err)
	}
	ranges, census = p.(*codec.Put).Stored()
	return plains, ranges, census
}

func objects(t *testing.T, m *memory.Store) int {
	t.Helper()
	got, _, _, err := m.List(t.Context(), "", 1<<10)
	if err != nil {
		t.Fatal(err)
	}
	return len(got)
}

// Each namespace's block is put under its own configuration's chain and
// material into its own configuration's store, in both orders: B's census
// names the encrypt stage and B's data key, A's names no transform, and each
// chunk ID is the one its own provider's chunk-ID key gives, never the
// other's.
func TestOffloadPutsUnderTheNamespacesConfiguration(t *testing.T) {
	for _, order := range []string{"AB", "BA"} {
		t.Run(order, func(t *testing.T) {
			r := newOffloadRig(t)
			confs := map[byte]*offloadConf{'A': &r.a, 'B': &r.b}
			for _, k := range []byte(order) {
				c := confs[k]
				encrypts := c == &r.b
				other := r.a.keys
				if c == &r.a {
					other = r.b.keys
				}
				plains, ranges, census := r.put(t, c)
				if len(ranges) != len(plains) {
					t.Fatalf("%c: Stored ranges = %d, want %d", k, len(ranges), len(plains))
				}
				for i, p := range plains {
					want := chunkIDUnder(t, c.keys, c.ns, encrypts, p)
					if ranges[i].Hash != want {
						t.Errorf("%c: chunk %d ID = %x, want %x under its own provider's key", k, i, ranges[i].Hash[:], want[:])
					}
					// A chunk ID depends on the chunk-ID key alone, so the
					// other provider's key is read as a non-encrypting one.
					if wrong := chunkIDUnder(t, other, c.ns, false, p); ranges[i].Hash == wrong {
						t.Errorf("%c: chunk %d ID equals the other provider's key's %x", k, i, wrong[:])
					}
				}
				if !encrypts {
					if len(census) != 0 {
						t.Errorf("A: census = %+v, want no transform", census)
					}
					continue
				}
				dk, err := r.b.keys.Current(t.Context(), r.b.ns, keys.KindDataKey)
				if err != nil {
					t.Fatal(err)
				}
				if len(census) == 0 {
					t.Fatalf("B: census is empty, want the encrypt stage under B's data key")
				}
				for _, e := range census {
					if e.ID != aesGCMID || len(e.Material) != 1 || e.Material[0].ID != dk.ID || e.Material[0].Fingerprint != dk.Fingerprint {
						t.Errorf("B: census entry %+v, want transform %d under data key %s", e, aesGCMID, dk.ID)
					}
				}
			}
			if objects(t, r.a.mem) != 1 || objects(t, r.b.mem) != 1 {
				t.Errorf("objects at A, B = %d, %d; want one each", objects(t, r.a.mem), objects(t, r.b.mem))
			}
		})
	}
}

// Current answers each namespace from its own configuration's provider, for
// every kind that provider holds for it, never the other's.
func TestOffloadCurrentIsTheNamespacesProviders(t *testing.T) {
	r := newOffloadRig(t)
	ctx := t.Context()
	for _, c := range []struct {
		conf  *offloadConf
		other *keystest.Memory
		kinds []string
	}{
		{&r.a, r.b.keys, []string{keys.KindChunkIDKey}},
		{&r.b, r.a.keys, []string{keys.KindChunkIDKey, keys.KindChunkingKey, keys.KindDataKey}},
	} {
		for _, kind := range c.kinds {
			got, err := r.w.Material.Current(ctx, c.conf.ns, kind)
			if err != nil {
				t.Fatalf("Current(%s, %s): %v", c.conf.ns, kind, err)
			}
			want, err := c.conf.keys.Current(ctx, c.conf.ns, kind)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("Current(%s, %s) = %s, want its own provider's %s", c.conf.ns, kind, got.ID, want.ID)
			}
			if o, err := c.other.Current(ctx, c.conf.ns, kind); err == nil && o == got {
				t.Errorf("Current(%s, %s) = %s, the other provider's", c.conf.ns, kind, got.ID)
			}
		}
	}
}

// A put naming another configuration's store is refused naming both the
// namespace and the store.
func TestOffloadNewPutRefusesAnotherConfigurationsStore(t *testing.T) {
	r := newOffloadRig(t)
	for _, c := range []struct{ ns, into *offloadConf }{{&r.a, &r.b}, {&r.b, &r.a}} {
		pin, err := r.w.Chain.Pin(t.Context(), c.ns.ns)
		if err != nil {
			t.Fatalf("Pin(%s): %v", c.ns.ns, err)
		}
		_, err = r.w.Puts.NewPut(c.ns.ns, c.into.store, remote.Name{}, [16]byte{}, pin, func(func(remote.Chunk, error) bool) {})
		pin.Release()
		if err == nil || !strings.Contains(err.Error(), c.ns.ns.String()) || !strings.Contains(err.Error(), fmt.Sprintf("store %d", c.into.store)) {
			t.Errorf("NewPut(%s, store %d) = %v, want a refusal naming both", c.ns.ns, c.into.store, err)
		}
	}
}

// A configuration given no Store refuses every put, naming the store and
// the namespace.
func TestOffloadNewPutRefusesAConfigurationWithNoStore(t *testing.T) {
	r := newOffloadRig(t)
	w, err := NewOffload(t.Context(), Params{Store: r.st}, []StoreConfig{{Scope: r.a.scope, Keys: r.a.keys}}, offloadTarget)
	if err != nil {
		t.Fatalf("NewOffload: %v", err)
	}
	pin, err := w.Chain.Pin(t.Context(), r.a.ns)
	if err != nil {
		t.Fatalf("Pin(%s): %v", r.a.ns, err)
	}
	defer pin.Release()
	_, err = w.Puts.NewPut(r.a.ns, r.a.store, remote.Name{}, [16]byte{}, pin, func(func(remote.Chunk, error) bool) {})
	if err == nil || !strings.Contains(err.Error(), r.a.ns.String()) || !strings.Contains(err.Error(), fmt.Sprintf("store %d", r.a.store)) {
		t.Errorf("NewPut(%s, store %d) with no Store = %v, want a refusal naming both", r.a.ns, r.a.store, err)
	}
}

// A second namespace of A's configuration is refused a put into A's store,
// whose codec serves A's namespace only, naming both.
func TestOffloadNewPutRefusesAnotherNamespacesCodec(t *testing.T) {
	r := newOffloadRig(t)
	ns := entity.NewNamespaceID()
	putNamespace(t, r.st.ControlPlane(), ns, r.a.scope, "false")
	pin, err := r.w.Chain.Pin(t.Context(), ns)
	if err != nil {
		t.Fatalf("Pin(%s): %v", ns, err)
	}
	defer pin.Release()
	_, err = r.w.Puts.NewPut(ns, r.a.store, remote.Name{}, [16]byte{}, pin, func(func(remote.Chunk, error) bool) {})
	if err == nil || !strings.Contains(err.Error(), ns.String()) || !strings.Contains(err.Error(), fmt.Sprintf("store %d", r.a.store)) {
		t.Errorf("NewPut(%s, store %d) = %v, want a refusal naming both", ns, r.a.store, err)
	}
}

// A namespace whose store names no configuration the wiring was given is
// refused naming it by Pin, Current and Settings, never answered from
// another configuration.
func TestOffloadRefusesANamespaceOfNoConfiguration(t *testing.T) {
	r := newOffloadRig(t)
	ctx := t.Context()
	ns := r.stranger
	// Both providers hold it, so only the lookup can refuse it.
	r.a.keys.Give(ns, keys.KindChunkIDKey, "a-stranger", randomKey(t))
	r.b.keys.Give(ns, keys.KindChunkIDKey, "b-stranger", randomKey(t))
	errs := map[string]error{}
	_, errs["Pin"] = r.w.Chain.Pin(ctx, ns)
	_, errs["Current"] = r.w.Material.Current(ctx, ns, keys.KindChunkIDKey)
	_, errs["Settings"] = r.w.Carver.Settings(ctx, ns)
	for call, err := range errs {
		if err == nil || !strings.Contains(err.Error(), ns.String()) || !strings.Contains(err.Error(), "not given") {
			t.Errorf("%s(%s) = %v, want a refusal naming the namespace", call, ns, err)
		}
	}
	if _, ok := r.w.Carver.r.cached(ns); ok {
		t.Errorf("the refused namespace %s was cached", ns)
	}
}
