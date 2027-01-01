package lz4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pierrec/lz4/v4"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/compress/internal/body"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// testMax is the chunk maximum the suite runs under, as zstd's: LZ4's format
// has no threshold near the store's maximum, and this keeps the suite's
// 10,000 inputs quick.
const testMax = 512 << 10

// random is n bytes drawn from a seed of their own.
func random(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(7, uint64(n)))

	for i := 0; i < n; i += 8 {
		var w [8]byte
		binary.LittleEndian.PutUint64(w[:], r.Uint64())
		copy(b[i:], w[:])
	}

	return b
}

// subject is the transform under the conformance suite and the fuzzer.
// Decode writes into its output buffer alone, so it needs no scratch.
//
// decision: LZ4's block format encodes one output in more than one way. A
// match inside a run of equal bytes copies the same bytes from any offset in
// the run, so a flip that turns its offset of 2 into 253 decodes to the very
// input, and the suite's flips row is told to accept that: nothing wrong
// reaches a reader. Refusing it would take a second compression on every
// read, to check the body is the one Encode writes; do that only if a format
// version needs the body itself, not its output, to be canonical.
func subject() transformtest.Subject {
	return transformtest.Subject{
		Factory:            checkedFactory,
		Settings:           map[string]any{},
		Max:                testMax,
		WorstCase:          random,
		RedundantEncodings: true,
	}
}

// The transform passes RFC 5's transform conformance suite and its v1
// fixtures, over a provider holding no material. Catches a lossy, unbounded,
// racy or nondeterministic encoder, a foreign error, a transform asking the
// provider for anything, and an encoder or library change under format
// version 1.
func TestConformance(t *testing.T) {
	prof.Watch(t, prof.Options{})
	transformtest.Run(t, subject())
}

// LengthKey is empty, with and without with_encryption: accept, under which
// every body is the same too; a level fails the build. Catches a setting
// leaking into the chain ID or the output, and a level accepted that LZ4
// does not have.
func TestSettings(t *testing.T) {
	prof.Watch(t, prof.Options{})

	plain, consent := mustBuild(t, map[string]any{}), mustBuild(t, map[string]any{"with_encryption": "accept"})
	for name, tr := range map[string]transform.Transform{"no settings": plain, "with_encryption: accept": consent} {
		if got := tr.LengthKey(); len(got) != 0 {
			t.Errorf("LengthKey under %s = %x, want empty", name, got)
		}
	}

	for _, in := range [][]byte{make([]byte, 5000), fixtureInput(t, "text.json"), random(5000)} {
		a, b := encode(t, plain, in), encode(t, consent, in)
		if a.Applied != b.Applied || !bytes.Equal(a.Body, b.Body) {
			t.Errorf("with_encryption: accept changes the body of a %d-byte input", len(in))
		}
	}

	for _, s := range []map[string]any{{"level": 3}, {"level": 0}, {"with_encryption": true}} {
		if _, err := build(t.Context(), s, keystest.NewMemory()); err == nil {
			t.Errorf("build(%v) passed, want it refused", s)
		}
	}
}

func mustBuild(t *testing.T, settings map[string]any) transform.Transform {
	t.Helper()

	tr, err := build(t.Context(), settings, keystest.NewMemory())
	if err != nil {
		t.Fatalf("build(%v): %v", settings, err)
	}

	return tr
}

func encode(t *testing.T, tr transform.Transform, plain []byte) transform.Encoded {
	t.Helper()

	enc, err := tr.Encode(t.Context(), entity.NamespaceID{}, nil, nil, [32]byte{}, plain)
	if err != nil {
		t.Fatalf("Encode of %d bytes: %v", len(plain), err)
	}

	return enc
}

// fixtureInput is the input of the v1 fixture case in file name.
func fixtureInput(t *testing.T, name string) []byte {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata/fixtures/v1", name))
	if err != nil {
		t.Fatal(err)
	}

	var f transformtest.Fixture
	if err := f.UnmarshalJSON(raw); err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	return f.Input
}

// Random bytes, and a chunk LZ4 shrinks by about 1/32, short of the 1/16 a
// body must save, are declined, not an error, so they pass on unchanged.
// Catches the library's short-destination error failing a put, and a body
// applied that saves too little.
func TestDeclines(t *testing.T) {
	prof.Watch(t, prof.Options{})

	const n = 64 << 10

	// Random bytes whose last 1/32 repeats their first, which LZ4, given all
	// the room it asks for, shrinks by more than 1/64 and less than 1/16.
	in := random(n)
	copy(in[n-n/32:], in)

	full := make([]byte, lz4.CompressBlockBound(n))
	if k, err := new(lz4.Compressor).CompressBlock(in, full); err != nil || k <= n-n/16 || k >= n-n/64 {
		t.Fatalf("the 1/32 chunk compresses to %d bytes of %d (%v), want between %d and %d", k, n, err, n-n/16, n-n/64)
	}

	tr := mustBuild(t, map[string]any{})
	for _, in := range [][]byte{random(1), random(100), random(testMax), in} {
		if enc := encode(t, tr, in); enc.Applied || enc.Body != nil {
			t.Errorf("Encode of a %d-byte chunk saving under 1/16: Applied = %v and a %d-byte body, want declined", len(in), enc.Applied, len(enc.Body))
		}
	}
}

// A fixture body with its version byte 0 or 2, or its declared length one
// byte longer or shorter, is ErrMalformed. Catches a decoder that ignores
// the declared length, which the flips row, accepting a flip past byte 0
// that decodes to the input, would not.
func TestHeaderRefused(t *testing.T) {
	prof.Watch(t, prof.Options{})

	tr := mustBuild(t, map[string]any{})
	good := encode(t, tr, fixtureInput(t, "text.json")).Body

	n, off, err := body.ParseHeader(good, testMax, version)
	if err != nil {
		t.Fatalf("ParseHeader of the fixture's body: %v", err)
	}

	withVersion := func(v byte) []byte { b := bytes.Clone(good); b[0] = v; return b }
	withLength := func(l int) []byte { return append(body.AppendHeader(nil, version, l), good[off:]...) }

	for _, c := range []struct {
		name string
		b    []byte
	}{
		{"version 0", withVersion(0)},
		{"version 2", withVersion(2)},
		{"a length one longer", withLength(n + 1)},
		{"a length one shorter", withLength(n - 1)},
	} {
		if _, err := tr.Decode(t.Context(), ns, nil, [32]byte{}, c.b, testMax, nil); !errors.Is(err, transform.ErrMalformed) {
			t.Errorf("%s: Decode = %v, want %v", c.name, err, transform.ErrMalformed)
		}
	}
}

// discard is a chain recorder that keeps nothing.
type discard struct{}

func (discard) For(string) chain.TransformRecorder    { return discard{} }
func (discard) Encoded(bool, int, int, time.Duration) {}
func (discard) Decoded(int, int, time.Duration)       {}
func (discard) DecodeFailed(chain.FailureReason)      {}

var ns = entity.NamespaceID{15: 0x2a}

// newChain is the process registry's chain of cfg, the way the content
// wiring builds it.
func newChain(t *testing.T, cfg ...transform.Config) (transform.Chain, error) {
	return chain.NewChain(t.Context(), cfg, keystest.NewMemory(), chain.Deps{
		Logger:   slog.New(slog.DiscardHandler),
		Recorder: discard{},
		Encrypts: func(entity.NamespaceID) bool { return false },
	})
}

func mustChain(t *testing.T, cfg ...transform.Config) transform.Chain {
	t.Helper()

	c, err := newChain(t, cfg...)
	if err != nil {
		t.Fatalf("NewChain(%v): %v", cfg, err)
	}

	return c
}

// chainEncode encodes plain through a pin of c.
func chainEncode(t *testing.T, c transform.Chain, plain []byte) ([]byte, []transform.Encoded) {
	t.Helper()

	a, err := c.Pin(t.Context(), ns)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	defer a.Release()

	b, census, err := a.Encode(t.Context(), nil, [32]byte{}, plain)
	if err != nil {
		t.Fatalf("Attempt.Encode of %d bytes: %v", len(plain), err)
	}

	if n := a.MaxEncodedLen(len(plain)); len(b) > n {
		t.Errorf("a %d-byte body of %d bytes, past Attempt.MaxEncodedLen = %d", len(b), len(plain), n)
	}

	return b, census
}

// Through NewChain, a compressible chunk's envelope names 0x0002 and its
// census holds the transform's entry; an incompressible one names nothing;
// both decode back through a chain configured without lz4, whose decode set
// builds it with default settings. with_encryption: accept builds and
// writes the same body. A level fails NewChain. Catches a wrong ID, a missing
// registration, a setting leaking into the output, and a level accepted.
func TestThroughTheChain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	enc := mustChain(t, transform.Config{Name: "lz4"})
	consent := mustChain(t, transform.Config{Name: "lz4", Settings: map[string]any{"with_encryption": "accept"}})
	dec := mustChain(t)

	for _, c := range []struct {
		name  string
		plain []byte
		ids   []byte // the envelope's IDs
	}{
		{"zeros", make([]byte, 300<<10), []byte{0x00, 0x02}},
		{"random bytes", random(64 << 10), nil},
	} {
		b, census := chainEncode(t, enc, c.plain)

		want := append([]byte{1, byte(len(c.ids) / 2)}, c.ids...)
		if !bytes.HasPrefix(b, want) {
			t.Errorf("%s: the body opens %x, want the envelope %x", c.name, b[:min(len(b), 4)], want)
		}

		if len(census) != len(c.ids)/2 || (len(census) == 1 && (census[0].ID != id || census[0].Version != version)) {
			t.Errorf("%s: census %+v, want %d entries of ID %#04x, version %d", c.name, census, len(c.ids)/2, id, version)
		}

		if again, _ := chainEncode(t, consent, c.plain); !bytes.Equal(again, b) {
			t.Errorf("%s: with_encryption: accept writes another body", c.name)
		}

		out, err := dec.Decode(t.Context(), ns, nil, [32]byte{}, b, testMax, census)
		if err != nil || !bytes.Equal(out, c.plain) {
			t.Errorf("%s: Chain.Decode = %d bytes, %v, want the %d-byte chunk back", c.name, len(out), err, len(c.plain))
		}
	}

	if _, err := newChain(t, transform.Config{Name: "lz4", Settings: map[string]any{"level": 1}}); err == nil {
		t.Error("NewChain with an lz4 level passed, want it refused")
	}
}
