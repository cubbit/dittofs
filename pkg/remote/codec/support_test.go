package codec

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/blake3"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	_ "github.com/cubbit/dittofs/pkg/transform/encrypt/aesgcm" // registers aes-gcm
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// The test's namespace, chunk-ID key and key scope. The derivations over them
// are RFC 2 §4.1 and §4.2's, held to the golden vectors by TestTheTestDerivations.
var (
	testNS    = entity.NamespaceID{15: 7}
	testKey   = [32]byte{0x80, 0x81, 0x82, 0x83}
	testScope = [16]byte{0x10, 0x11, 0x12, 0x13}
	testNonce = [16]byte{0xa0, 0xa1, 0xa2, 0xa3}
)

// nameContext is RFC 2 §4.2's derive-key context for a block's name.
const nameContext = "dittofs content-defined block name v2"

// chunkIDUnder is RFC 2 §4.1's chunk ID: BLAKE3 keyed by the chunk-ID key.
// The hasher lives on the stack, so a test measuring the codec's allocations
// counts none of the derivation's.
func chunkIDUnder(key [32]byte, plain []byte) [32]byte {
	var h blake3.Hasher
	h.InitKeyed(&key)
	h.Write(plain)
	return h.Sum256()
}

// nameUnder is RFC 2 §4.2's block name: BLAKE3's derive-key mode over
// len(scope) ‖ scope ‖ nonce ‖ len(chain) ‖ chain ‖ the chunk IDs, written to
// a hasher on the stack.
func nameUnder(scope [16]byte, nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
	var h blake3.Hasher
	h.InitDeriveKey(nameContext)
	h.Write([]byte{byte(len(scope))})
	h.Write(scope[:])
	h.Write(nonce[:])
	h.Write([]byte{byte(len(chainID))})
	h.Write(chainID[:])
	for _, id := range ids {
		h.Write(id[:])
	}
	return h.Sum256()
}

func testChunkID(plain []byte) [32]byte { return chunkIDUnder(testKey, plain) }

func testName(nonce [16]byte, chainID [32]byte, ids [][32]byte) remote.Name {
	return nameUnder(testScope, nonce, chainID, ids)
}

// The test's derivations give RFC 2's golden chunk ID and name, read from the
// one golden-vector file.
func TestTheTestDerivations(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "carver", "internal", "carvetest", "testdata", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		ChunkID struct{ Key, Input, ID string } `json:"chunk_id"`
		Name    struct {
			Scope, Nonce string
			Chain        struct{ ID string }
			IDs          []string
			Name         string
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	if got := chunkIDUnder([32]byte(unhex(v.ChunkID.Key)), unhex(v.ChunkID.Input)); hex.EncodeToString(got[:]) != v.ChunkID.ID {
		t.Errorf("chunk ID %x, want the golden %s", got, v.ChunkID.ID)
	}
	ids := make([][32]byte, len(v.Name.IDs))
	for i, id := range v.Name.IDs {
		ids[i] = [32]byte(unhex(id))
	}
	got := nameUnder([16]byte(unhex(v.Name.Scope)), [16]byte(unhex(v.Name.Nonce)), [32]byte(unhex(v.Name.Chain.ID)), ids)
	if hex.EncodeToString(got[:]) != v.Name.Name {
		t.Errorf("block name %x, want the golden %s", got, v.Name.Name)
	}
}

// discard is a chain.Recorder that keeps nothing: the codec's tests assert on
// blocks and the codec's own series, not the chain's.
type discard struct{}

func (discard) For(string) chain.TransformRecorder    { return discard{} }
func (discard) Encoded(bool, int, int, time.Duration) {}
func (discard) Decoded(int, int, time.Duration)       {}
func (discard) DecodeFailed(chain.FailureReason)      {}

// newChain builds a real chain of the named registered transforms over m, in
// a namespace that encrypts when aes-gcm is among them. A transform listed
// before aes-gcm accepts compressing beside it.
func newChain(t testing.TB, m keys.Provider, names ...string) transform.Chain {
	t.Helper()
	var cfg []transform.Config
	for i, n := range names {
		c := transform.Config{Name: n}
		if i+1 < len(names) && names[i+1] == aesGCM {
			c.Settings = map[string]any{"with_encryption": "accept"}
		}
		cfg = append(cfg, c)
	}
	encrypts := slices.Contains(names, aesGCM)
	c, err := chain.NewChain(t.Context(), cfg, m, chain.Deps{
		Logger:   slog.New(slog.DiscardHandler),
		Recorder: discard{},
		Encrypts: func(entity.NamespaceID) bool { return encrypts },
	})
	if err != nil {
		t.Fatalf("NewChain %q: %v", names, err)
	}
	return c
}

var (
	zstdWarm    sync.Once
	zstdWarmErr error
)

// The warm-up's shape. The zstd library keeps its encoders in a bounded LIFO
// pool, so encodes in sequence reuse one encoder and leave the rest cold; only
// more callers than encoders at once reach every one.
const (
	warmCallers = 4 // callers per GOMAXPROCS slot, so every slot is taken at once
	warmRounds  = 2 // encodes per caller, so each encoder runs more than once
)

// warmZstd fills, once a process, what the process's zstd encoder keeps for
// good, so a heap watch started after it sees none of it, whatever the host's
// thread count and the order the tests run in. The encoder holds GOMAXPROCS
// encoders, and each one's first encode adds its history and block buffers,
// so encodes of a chunk of the chunk maximum run from more callers than
// encoders at once.
func warmZstd(t *testing.T) {
	t.Helper()
	zstdWarm.Do(func() {
		pin := newRig(t, []string{zstd}, nil, maxChunk).pin(t)
		b := compressible(0, 1<<20).Bytes
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			errs []error
		)
		for range warmCallers * runtime.GOMAXPROCS(0) {
			wg.Go(func() {
				for range warmRounds {
					if _, _, err := pin.Encode(t.Context(), nil, [32]byte{}, b); err != nil {
						mu.Lock()
						errs = append(errs, err)
						mu.Unlock()
						return
					}
				}
			})
		}
		wg.Wait()
		zstdWarmErr = errors.Join(errs...)
	})
	if zstdWarmErr != nil {
		t.Fatalf("warming zstd: %v", zstdWarmErr)
	}
}

// aesGCM is the registered encryption transform's name.
const aesGCM = "aes-gcm"

// trace is one ordered record of what the token and the store saw.
type trace struct {
	mu sync.Mutex
	ev []string
}

func (t *trace) add(e string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ev = append(t.ev, e)
}

func (t *trace) events() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.ev)
}

// tokens is a pass-through recorder over a null CPU token that grants at once
// (a load, not a double): it records each acquire and release in the trace.
type tokens struct{ tr *trace }

func (c tokens) Acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.tr.add("acquire")
	return func() { c.tr.add("release") }, nil
}

// tap wraps the in-memory store, passing every call through. It records each
// read of a put's body in the trace, keeps the last body reader for a read
// after the put returned, and, as a fault, calls cancel once the store has
// made cancelAfter reads of a body.
type tap struct {
	*memory.Store
	tr          *trace
	cancelAfter int
	cancel      context.CancelFunc
	last        io.Reader      // the last put's body, read on the test's goroutine
	gets        []remote.Range // each get's range, in order
}

func (w *tap) Get(ctx context.Context, name remote.Name, r remote.Range) (io.ReadCloser, remote.StoredSum, error) {
	w.gets = append(w.gets, r)
	return w.Store.Get(ctx, name, r)
}

func (w *tap) Put(ctx context.Context, name remote.Name, body io.Reader, size int64, sum []byte) error {
	w.last = body
	return w.Store.Put(ctx, name, &tapReader{w: w, r: body}, size, sum)
}

type tapReader struct {
	w     *tap
	r     io.Reader
	reads int
}

func (r *tapReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.reads++
	r.w.tr.add("read")
	if r.w.cancel != nil && r.reads == r.w.cancelAfter {
		r.w.cancel()
	}
	return n, err
}

// series is a sink of the codec's Recorder calls.
type series struct {
	mu        sync.Mutex
	verified  int
	measuring int
	failed    []string
	took      []remote.Direction
}

func (s *series) Verified(n int) { s.mu.Lock(); s.verified += n; s.mu.Unlock() }
func (s *series) MeasuringPass() { s.mu.Lock(); s.measuring++; s.mu.Unlock() }
func (s *series) VerifyFailed(kind string) {
	s.mu.Lock()
	s.failed = append(s.failed, kind)
	s.mu.Unlock()
}
func (s *series) Took(d remote.Direction, _ time.Duration) {
	s.mu.Lock()
	s.took = append(s.took, d)
	s.mu.Unlock()
}

func (s *series) tooks() []remote.Direction {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.took)
}

// rig is one codec over a tapped in-memory store, with its sinks.
type rig struct {
	mem   *memory.Store
	st    *tap
	tr    *trace
	rec   *series
	logs  *bytes.Buffer
	keys  *keystest.Memory
	chain transform.Chain
	s     *Store
}

// newRig builds a codec in checksum mode None over chain's transforms, with
// MaxChunk 64 KiB and write version 1, as edit changes them, over the format
// versions known (nil: New's).
func newRig(t testing.TB, names []string, known []uint8, edit func(*Config)) *rig {
	t.Helper()
	r := &rig{mem: memory.New(time.Now, remote.ChecksumNone), tr: &trace{}, rec: &series{}, logs: &bytes.Buffer{}, keys: keystest.NewMemory()}
	r.keys.Give(testNS, keys.KindDataKey, "data-key-1", bytes.Repeat([]byte{9}, 32))
	r.st = &tap{Store: r.mem, tr: r.tr}
	r.chain = newChain(t, r.keys, names...)
	cfg := Config{
		Namespace: testNS,
		Chain:     r.chain,
		ChunkID:   testChunkID,
		Name:      testName,
		MaxChunk:  64 << 10,
		Version:   1,
	}
	if edit != nil {
		edit(&cfg)
	}
	d := Deps{Logger: slog.New(slog.NewTextHandler(r.logs, nil)), Recorder: r.rec, CPU: tokens{r.tr}}
	var err error
	if known == nil {
		r.s, err = New(r.st, cfg, d)
	} else {
		r.s, err = newStore(r.st, cfg, d, known)
	}
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

// pin pins the rig's chain for the test's namespace, released at cleanup.
func (r *rig) pin(t testing.TB) transform.Attempt {
	t.Helper()
	a, err := r.chain.Pin(t.Context(), testNS)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	t.Cleanup(a.Release)
	return a
}

// chunks makes n chunks of distinct bytes, of size bytes each, with their IDs.
func chunks(n, size int) []remote.Chunk {
	out := make([]remote.Chunk, n)
	for i := range out {
		b := bytes.Repeat([]byte{byte(i), byte(i >> 8), 0x5a}, size/3+1)[:size]
		out[i] = remote.Chunk{Hash: testChunkID(b), Bytes: b}
	}
	return out
}

// seq ranges cs, from the first each time.
func seq(cs []remote.Chunk) iter.Seq2[remote.Chunk, error] {
	return func(yield func(remote.Chunk, error) bool) {
		for _, c := range cs {
			if !yield(c, nil) {
				return
			}
		}
	}
}

// nameOf is the name the test's derivation gives cs under pin.
func nameOf(pin transform.Attempt, cs []remote.Chunk) remote.Name {
	ids := make([][32]byte, len(cs))
	for i, c := range cs {
		ids[i] = c.Hash
	}
	return testName(testNonce, pin.ID(), ids)
}

// object is the stored bytes of block name, read whole from the in-memory
// store, or nil when it holds none.
func (r *rig) object(t testing.TB, name remote.Name) []byte {
	t.Helper()
	rc, _, err := r.mem.Get(context.Background(), name, remote.Range{})
	if err != nil {
		return nil
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// logLines is the codec's log, one line per record.
func (r *rig) logLines() []string {
	return slices.DeleteFunc(strings.Split(r.logs.String(), "\n"), func(s string) bool { return s == "" })
}

// censusFor is encs, a put's stored census, as a get is handed it: the
// header's own census entries of encs, built by censusOf rather than by the
// conversion Get makes back. It panics on a census no header holds, which no
// put stores.
func (s *Store) censusFor(encs []transform.Encoded) remote.Census {
	es, err := s.censusOf(encs)
	if err != nil {
		panic(err)
	}
	var out remote.Census
	for _, e := range es {
		out = append(out, remote.CensusEntry{Transform: e.transform, Version: e.version, Kind: string(e.kind), ID: string(e.id), Fingerprint: e.fingerprint})
	}
	return out
}
