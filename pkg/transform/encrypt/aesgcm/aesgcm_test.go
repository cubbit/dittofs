package aesgcm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// testMax is the chunk maximum the suite runs under. The format has no
// threshold of any length, so a smaller maximum than the store's tests the
// same code at a sixteenth of the cost; the fixture's random-64k case sits at
// it.
const testMax = 64 << 10

// decodeScratch is Decode's working memory beyond dst: the HKDF and HMAC
// states, the AES key schedule and GCM, the key ID, the AAD and the key the
// provider copies out, measured with runtime.ReadMemStats at 7.4 KiB for a
// 255-byte key ID. The fuzz helper's allocation bound holds Decode to it.
const decodeScratch = 8 << 10

func subject() transformtest.Subject {
	return transformtest.Subject{
		Factory:  newTransform,
		Settings: map[string]any{},
		Max:      testMax,
		// Every input reaches the bound, which is exact; seeded random
		// bytes are as good as any.
		WorstCase: func(n int) []byte {
			b := make([]byte, n)
			_, _ = rand.NewChaCha8([32]byte{5}).Read(b)
			return b
		},
		Scratch: decodeScratch,
	}
}

// TestConformance holds the transform to RFC 5's transform suite, its
// authenticating rows included, and to its v1 fixture, written by
// testdata/fixtures-v1.py.
func TestConformance(t *testing.T) {
	prof.Watch(t, prof.Options{})
	transformtest.Run(t, subject())
}

var testNS = entity.NamespaceID{0: 0x5e}

// build is the transform over m.
func build(t *testing.T, m keys.Provider) transform.Transform {
	t.Helper()
	tr, err := newTransform(t.Context(), map[string]any{}, m)
	if err != nil {
		t.Fatalf("newTransform: %v", err)
	}
	return tr
}

// TestChunkVectorBody encodes RFC 5's chunk vector's input under its data key
// and hash: the body must be the vector's, computed by an independent
// implementation, and decode to the input.
func TestChunkVectorBody(t *testing.T) {
	prof.Watch(t, prof.Options{})

	v := transformtest.LoadVectors(t).Chunk
	if v.TransformID != id || v.Version != version {
		t.Fatalf("the chunk vector is of transform %#04x version %d, want %#04x version %d", v.TransformID, v.Version, id, version)
	}
	mem := keystest.NewMemory()
	pin := mem.Give(testNS, keys.KindDataKey, v.DataKeyID, v.DataKey)
	tr := build(t, mem)

	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, v.PlaintextHash, slices.Clone(v.Input))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Equal(enc.Body, v.Body) {
		t.Errorf("Encode's body = %x, want the vector's %x", enc.Body, v.Body)
	}
	out, err := tr.Decode(t.Context(), testNS, nil, v.PlaintextHash, v.Body, len(v.Input), mem)
	if err != nil || !bytes.Equal(out, v.Input) {
		t.Errorf("Decode of the vector's body = %x, %v; want its input %x", out, err, v.Input)
	}
}

// TestEncodeUsesThePinnedKey pins key A, then makes key B current: the body
// still names A, decodes under A, and Encoded names A.
func TestEncodeUsesThePinnedKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	mem := keystest.NewMemory()
	a := mem.Give(testNS, keys.KindDataKey, "a", bytes.Repeat([]byte{1}, 32))
	tr := build(t, mem)
	mem.Give(testNS, keys.KindDataKey, "b", bytes.Repeat([]byte{2}, 32))

	hash, plain := [32]byte{7}, []byte("sealed under the pinned key")
	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{a}, nil, hash, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if got := string(enc.Body[2 : 2+enc.Body[1]]); got != "a" {
		t.Errorf("the body names data key %q, want the pinned %q", got, "a")
	}
	if !slices.Equal(enc.Material, []keys.MaterialID{a}) {
		t.Errorf("Encoded.Material = %+v, want the pinned %+v", enc.Material, a)
	}

	only := keystest.NewMemory()
	only.Give(testNS, keys.KindDataKey, "a", bytes.Repeat([]byte{1}, 32))
	out, err := tr.Decode(t.Context(), testNS, nil, hash, enc.Body, len(plain), only)
	if err != nil || !bytes.Equal(out, plain) {
		t.Errorf("Decode under key A alone = %q, %v; want %q", out, err, plain)
	}
	if cap(out) != len(plain) {
		t.Errorf("Decode into a nil dst returned a buffer of capacity %d, want exactly the plaintext's %d", cap(out), len(plain))
	}
}

// TestEncodeRefuses: material Encode must never use is refused with an error
// and no body.
func TestEncodeRefuses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	other := entity.NamespaceID{0: 0x0e}
	mem := keystest.NewMemory()
	key := bytes.Repeat([]byte{3}, 32)
	data := mem.Give(testNS, keys.KindDataKey, "d", key)
	chunkID := mem.Give(testNS, keys.KindChunkIDKey, "c", key)
	otherNS := mem.Give(other, keys.KindDataKey, "d", key)
	long := mem.Give(testNS, keys.KindDataKey, strings.Repeat("x", 256), key)
	short := mem.Give(testNS, keys.KindDataKey, "short", key[:16])
	tr := build(t, mem)

	for _, tc := range []struct {
		name string
		m    []keys.MaterialID
	}{
		{"no material", nil},
		{"a chunk-ID key", []keys.MaterialID{chunkID}},
		{"another namespace's data key", []keys.MaterialID{otherNS}},
		{"two materials", []keys.MaterialID{data, data}},
		{"a 256-byte key ID", []keys.MaterialID{long}},
		{"a 16-byte data key", []keys.MaterialID{short}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer noPanic(t, "Encode under "+tc.name)
			enc, err := tr.Encode(t.Context(), testNS, tc.m, nil, [32]byte{}, []byte("plain"))
			if err == nil || enc.Body != nil {
				t.Errorf("Encode under %s = body %x, error %v; want an error and no body", tc.name, enc.Body, err)
			}
			if l, ok := tr.LengthOf(5, tc.m); ok && tc.name != "another namespace's data key" && tc.name != "a 16-byte data key" {
				t.Errorf("LengthOf under %s = %d, known; want unknown, since Encode refuses it", tc.name, l)
			}
		})
	}
}

// noPanic fails t, naming the call, if the call deferring it panicked: a
// data key of the wrong length taken as one panics on its conversion.
func noPanic(t *testing.T, call string) {
	t.Helper()
	if r := recover(); r != nil {
		t.Errorf("%s panicked: %v; want an error", call, r)
	}
}

// TestDecodeRefusesAShortKey: a body naming a data key the provider holds as
// 16 bytes is ErrMaterialUnavailable, never opened under it.
func TestDecodeRefusesAShortKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	mem := keystest.NewMemory()
	pin := mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{4}, 32))
	enc, err := build(t, mem).Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, [32]byte{}, []byte("plain"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	short := keystest.NewMemory()
	short.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{4}, 16))
	defer noPanic(t, "Decode under a 16-byte data key")
	if _, err := build(t, short).Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, testMax, short); !errors.Is(err, keys.ErrMaterialUnavailable) {
		t.Errorf("Decode under a 16-byte data key = %v, want ErrMaterialUnavailable", err)
	}
}

// malformedHeaders are bodies whose header or length no format version wrote.
// The fuzz target seeds from them too.
var malformedHeaders = []struct {
	name string
	body []byte
}{
	{"version 0", append([]byte{0, 1, 'k'}, make([]byte, nonceLen+tagLen+1)...)},
	{"version 2", append([]byte{2, 1, 'k'}, make([]byte, nonceLen+tagLen+1)...)},
	{"a 255-byte key ID in a 10-byte body", append([]byte{version, 255}, make([]byte, 8)...)},
	{"a header and no nonce", []byte{version, 1, 'k'}},
	{"one byte short of its tag", append([]byte{version, 1, 'k'}, make([]byte, nonceLen+tagLen-1)...)},
	{"empty", nil},
}

// TestMalformedHeaders: each is ErrMalformed, refused before the provider is
// asked.
func TestMalformedHeaders(t *testing.T) {
	prof.Watch(t, prof.Options{})

	mem := keystest.NewMemory()
	mem.Give(testNS, keys.KindDataKey, "k", bytes.Repeat([]byte{5}, 32))
	tr := build(t, mem)
	for _, h := range malformedHeaders {
		before := mem.Calls()
		if _, err := tr.Decode(t.Context(), testNS, nil, [32]byte{}, h.body, testMax, mem); !errors.Is(err, transform.ErrMalformed) {
			t.Errorf("Decode of %s = %v, want ErrMalformed", h.name, err)
		}
		if mem.Calls() != before {
			t.Errorf("Decode of %s asked the provider", h.name)
		}
	}
}

// TestTooLargeBeforeTheProvider: a body whose plaintext would pass max is
// ErrTooLarge, refused before the provider is asked and before a buffer of
// its plaintext's length is allocated.
func TestTooLargeBeforeTheProvider(t *testing.T) {
	prof.Watch(t, prof.Options{})

	mem := keystest.NewMemory()
	pin := mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{6}, 32))
	tr := build(t, mem)
	plain := make([]byte, 1<<20)
	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, [32]byte{}, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	before := mem.Calls()
	var ms0, ms1 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	_, err = tr.Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, len(plain)-1, mem)
	runtime.ReadMemStats(&ms1)
	if !errors.Is(err, transform.ErrTooLarge) {
		t.Errorf("Decode under a max one byte short = %v, want ErrTooLarge", err)
	}
	if mem.Calls() != before {
		t.Error("Decode asked the provider for a body past max")
	}
	// The refusal's own error costs a few hundred bytes; the plaintext's
	// buffer would cost a mebibyte.
	if got := ms1.TotalAlloc - ms0.TotalAlloc; got >= uint64(len(plain))/2 {
		t.Errorf("Decode refusing a %d-byte plaintext allocated %d bytes first", len(plain), got)
	}
}

// foreign is an error type of no package the transform knows, wrapping wraps
// when set.
type foreign struct {
	msg   string
	wraps error
}

func (f *foreign) Error() string { return f.msg }
func (f *foreign) Unwrap() error { return f.wraps }

// failing is Memory whose Get answers err instead, once err is set: a fault on
// cue.
type failing struct {
	*keystest.Memory
	err error
}

func (f *failing) Get(ctx context.Context, id keys.MaterialID) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.Memory.Get(ctx, id)
}

// TestProviderErrors: Get's material errors and the census view's refusal
// come back from Decode still matching under errors.Is, wrapped as both the
// chain's and transformtest's views wrap them; a provider's own error type
// never crosses Decode or Encode, whether or not it wraps a sentinel, and one
// wrapping none is ErrMaterialUnavailable from Decode; a read failure that
// wraps ErrMalformed too stays a material error.
func TestProviderErrors(t *testing.T) {
	prof.Watch(t, prof.Options{})

	f := &failing{Memory: keystest.NewMemory()}
	pin := f.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{8}, 32))
	tr := build(t, f)
	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, [32]byte{}, []byte("plain"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	var as *foreign
	for _, want := range []error{transform.ErrMalformed, keys.ErrUnknownMaterial, keys.ErrMaterialUnavailable, keys.ErrMaterialDestroyed} {
		f.err = fmt.Errorf("the view: %w", want)
		if _, err := tr.Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, testMax, f); !errors.Is(err, want) {
			t.Errorf("Decode with Get answering a wrapped %v = %v, want it to match", want, err)
		}

		f.err = &foreign{"the key service: " + want.Error(), want}
		if _, err := tr.Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, testMax, f); !errors.Is(err, want) || errors.As(err, &as) {
			t.Errorf("Decode with Get answering a foreign error wrapping %v = %v, want it to match and carry no foreign type", want, err)
		}
	}

	f.err = errors.Join(keys.ErrMaterialDestroyed, transform.ErrMalformed)
	if _, err := tr.Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, testMax, f); !errors.Is(err, keys.ErrMaterialDestroyed) || errors.Is(err, transform.ErrMalformed) {
		t.Errorf("Decode with Get answering destroyed and malformed at once = %v, want ErrMaterialDestroyed alone", err)
	}

	f.err = &foreign{msg: "the key service hung up"}
	_, err = tr.Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, testMax, f)
	if !errors.Is(err, keys.ErrMaterialUnavailable) || errors.As(err, &as) {
		t.Errorf("Decode with Get answering a foreign error = %v, want ErrMaterialUnavailable carrying no foreign type", err)
	}
	_, err = tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, [32]byte{}, []byte("plain"))
	if err == nil || errors.As(err, &as) {
		t.Errorf("Encode with Get answering a foreign error = %v, want an error carrying no foreign type", err)
	}
}

// TestFactoryRefuses: any setting, and a nil provider, fail the Factory.
func TestFactoryRefuses(t *testing.T) {
	prof.Watch(t, prof.Options{})

	if tr, err := newTransform(t.Context(), map[string]any{"level": 3.0}, keystest.NewMemory()); err == nil {
		t.Errorf("newTransform with a setting = %v, nil; want an error", tr)
	}
	if tr, err := newTransform(t.Context(), map[string]any{}, nil); err == nil {
		t.Errorf("newTransform with no provider = %v, nil; want an error", tr)
	}
}

// discard is a chain.Recorder that keeps nothing: the chain tests here assert
// on bodies and errors, not series.
type discard struct{}

func (discard) For(string) chain.TransformRecorder    { return discard{} }
func (discard) Encoded(bool, int, int, time.Duration) {}
func (discard) Decoded(int, int, time.Duration)       {}
func (discard) DecodeFailed(chain.FailureReason)      {}
func newChain(t *testing.T, m keys.Provider) transform.Chain {
	t.Helper()
	c, err := chain.NewChain(t.Context(), []transform.Config{{Name: name}}, m, chain.Deps{
		Logger:   slog.New(slog.DiscardHandler),
		Recorder: discard{},
		Encrypts: func(entity.NamespaceID) bool { return true },
	})
	if err != nil {
		t.Fatalf("NewChain with %s: %v", name, err)
	}
	return c
}

// TestChainBuildsWithoutAKey: the chain, its decode set included, builds over
// a provider holding no data key, and asks it nothing.
func TestChainBuildsWithoutAKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	mem := keystest.NewMemory()
	newChain(t, mem)
	if n := mem.Calls(); n != 0 {
		t.Errorf("building the chain called the provider %d times, want 0", n)
	}
}

// TestChain round-trips a chunk through the registered transform as the codec
// calls it: the envelope names 0x0010, and a key ID flipped in the body is
// refused by the census view before the provider is asked.
func TestChain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	ctx := t.Context()
	mem := keystest.NewMemory()
	mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{9}, 32))
	c := newChain(t, mem)
	a, err := c.Pin(ctx, testNS)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	defer a.Release()

	hash, plain := [32]byte{1, 2, 3}, []byte("a chunk through the chain")
	body, census, err := a.Encode(ctx, nil, hash, plain)
	if err != nil {
		t.Fatalf("Attempt.Encode: %v", err)
	}
	// The envelope: version 1, one transform, its ID.
	if want := []byte{1, 1, 0x00, 0x10}; !bytes.HasPrefix(body, want) {
		t.Fatalf("the body begins %x, want the envelope %x", body[:min(len(body), 4)], want)
	}
	out, err := c.Decode(ctx, testNS, nil, hash, body, len(plain), census)
	if err != nil || !bytes.Equal(out, plain) {
		t.Fatalf("Chain.Decode = %q, %v; want %q", out, err, plain)
	}

	empty := keystest.NewMemory()
	if _, err := newChain(t, empty).Decode(ctx, testNS, nil, hash, body, len(plain), census); !errors.Is(err, keys.ErrUnknownMaterial) {
		t.Errorf("Chain.Decode over a provider never given the census's key = %v, want ErrUnknownMaterial", err)
	}

	flipped := slices.Clone(body)
	flipped[4+2] ^= 0x01 // the key ID's one byte, after the envelope and the header's two
	before := mem.Calls()
	if _, err := c.Decode(ctx, testNS, nil, hash, flipped, len(plain), census); !errors.Is(err, transform.ErrMalformed) {
		t.Errorf("Chain.Decode of a body naming another key ID = %v, want ErrMalformed", err)
	}
	if mem.Calls() != before {
		t.Error("Chain.Decode asked the provider for a key ID the census does not list")
	}
}

// TestChainID: the chain of aes-gcm alone, pinned to RFC 5's encrypting
// chain's data key, has that vector's chain ID, so neither a setting nor
// another version reaches it.
func TestChainID(t *testing.T) {
	prof.Watch(t, prof.Options{})

	v := transformtest.LoadVectors(t).EncryptChain
	if len(v.Transforms) != 1 || len(v.Transforms[0].Materials) != 1 {
		t.Fatalf("the encrypting chain vector holds %+v, want one transform of one material", v.Transforms)
	}
	vt, vm := v.Transforms[0], v.Transforms[0].Materials[0]
	tr := build(t, keystest.NewMemory())
	if k := tr.LengthKey(); len(k) != 0 {
		t.Errorf("LengthKey = %x, want empty: the stage has no length-affecting setting", k)
	}
	if vt.ID != tr.ID() || vt.Version != tr.Version() || !bytes.Equal(vt.LengthKey, tr.LengthKey()) {
		t.Fatalf("the vector's transform is %#04x v%d length key %x; the transform is %#04x v%d length key %x", vt.ID, vt.Version, vt.LengthKey, tr.ID(), tr.Version(), tr.LengthKey())
	}

	mem := keystest.NewMemory()
	mem.Give(testNS, vm.Kind, vm.ID, vm.Material)
	a, err := newChain(t, mem).Pin(t.Context(), testNS)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	defer a.Release()
	if got := a.ID(); got != v.ID {
		t.Errorf("chain ID = %x, want the vector's %x", got, v.ID)
	}
}

// kept is Memory that keeps every key its Get hands out and passes it on.
type kept struct {
	*keystest.Memory
	served [][]byte
}

func (k *kept) Get(ctx context.Context, id keys.MaterialID) ([]byte, error) {
	b, err := k.Memory.Get(ctx, id)
	k.served = append(k.served, b)
	return b, err
}

// TestKeyCopyIsCleared: Encode and Decode each clear the key Get handed them
// before returning. A transform that leaves the copy standing fails here.
func TestKeyCopyIsCleared(t *testing.T) {
	prof.Watch(t, prof.Options{})

	k := &kept{Memory: keystest.NewMemory()}
	pin := k.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{8}, 32))
	tr := build(t, k)
	enc, err := tr.Encode(t.Context(), testNS, []keys.MaterialID{pin}, nil, [32]byte{}, []byte("plain"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if _, err := tr.Decode(t.Context(), testNS, nil, [32]byte{}, enc.Body, testMax, k); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(k.served) != 2 {
		t.Fatalf("Get served %d keys, want 2: one to Encode, one to Decode", len(k.served))
	}
	for i, b := range k.served {
		if !bytes.Equal(b, make([]byte, 32)) {
			t.Errorf("key %d served to the transform = %x after it returned, want all zero", i, b)
		}
	}
}
