package zstd

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/chain"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
	"github.com/cubbit/dittofs/pkg/transform/transformtest"
)

// testMax is the chunk maximum the suite runs under: past one block, so
// bodies of many blocks are checked, and small enough to keep the suite's
// 10,000 inputs quick.
const testMax = 512 << 10

// TestMain builds every codec and warms each of its slots, which the
// library hands out in turn, at the chunk maximum, before any test's
// profile watch takes its heap baseline: the codecs are process-wide and
// never freed, so a watch whose test first built them would see them as
// growth.
func TestMain(m *testing.M) {
	if err := warm(); err != nil {
		panic(err)
	}

	os.Exit(m.Run())
}

func warm() error {
	d, err := decoder()
	if err != nil {
		return err
	}

	ins := [][]byte{make([]byte, testMax), random(testMax), slices.Repeat([]byte("warm the codecs "), testMax/16)}
	for _, enc := range encoders {
		e, err := enc()
		if err != nil {
			return err
		}

		for _, in := range ins {
			for range runtime.GOMAXPROCS(0) {
				b := e.EncodeAll(in, nil)
				if _, err := d.DecodeAll(b, make([]byte, 0, len(in)+maxBlock)); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// random is n bytes drawn from a seed of their own.
func random(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewPCG(5, uint64(n)))

	for i := 0; i < n; i += 8 {
		var w [8]byte
		binary.LittleEndian.PutUint64(w[:], r.Uint64())
		copy(b[i:], w[:])
	}

	return b
}

// subject is the transform under the conformance suite and the fuzzer.
// Scratch is the one block Decode's buffer holds past the declared length.
func subject() transformtest.Subject {
	return transformtest.Subject{
		Factory:         build,
		Settings:        map[string]any{"level": 3},
		LengthAffecting: []map[string]any{{"level": -5}, {"level": 6}, {"level": 19}},
		Max:             testMax,
		WorstCase:       random,
		Scratch:         maxBlock,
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

// LengthKey is the level as one signed byte, 3's when none is given, the
// same with and without with_encryption: accept, under which every body is
// the same too. Catches an unsigned or wider key, and a setting leaking into
// the chain ID or the output.
func TestLengthKey(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		settings map[string]any
		want     byte
	}{
		{map[string]any{"level": -128}, 0x80},
		{map[string]any{"level": -1}, 0xff},
		{map[string]any{"level": 0}, 0x00},
		{map[string]any{"level": 3}, 0x03},
		{map[string]any{"level": 22}, 0x16},
		{map[string]any{}, 0x03},
	} {
		plain, consent := mustBuild(t, c.settings), mustBuild(t, with(c.settings, "with_encryption", "accept"))
		for _, tr := range []transform.Transform{plain, consent} {
			if got := tr.LengthKey(); !bytes.Equal(got, []byte{c.want}) {
				t.Errorf("LengthKey under %v = %x, want %02x", c.settings, got, c.want)
			}
		}

		for _, in := range [][]byte{make([]byte, 5000), fixtureInput(t, "level3-text.json"), random(5000)} {
			a, b := encode(t, plain, in), encode(t, consent, in)
			if a.Applied != b.Applied || !bytes.Equal(a.Body, b.Body) {
				t.Errorf("under %v, with_encryption: accept changes the body of a %d-byte input", c.settings, len(in))
			}
		}
	}
}

// Level 0 encodes as zstd defines it, as level 3, under its own LengthKey.
// Catches level 0 written at the fastest speed.
func TestLevelZeroEncodesAsLevelThree(t *testing.T) {
	prof.Watch(t, prof.Options{})

	zero, three := mustBuild(t, map[string]any{"level": 0}), mustBuild(t, map[string]any{"level": 3})
	for _, in := range [][]byte{fixtureInput(t, "level3-text.json"), fixtureInput(t, "level3-source.json")} {
		if a, b := encode(t, zero, in), encode(t, three, in); !bytes.Equal(a.Body, b.Body) {
			t.Errorf("a %d-byte input: level 0 writes another body than level 3", len(in))
		}
	}
}

// with is s with k set to v, s unchanged.
func with(s map[string]any, k string, v any) map[string]any {
	c := map[string]any{k: v}
	for sk, sv := range s {
		c[sk] = sv
	}

	return c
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
	return fixture(t, name).Input
}

func fixture(t *testing.T, name string) transformtest.Fixture {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("testdata/fixtures/v1", name))
	if err != nil {
		t.Fatal(err)
	}

	var f transformtest.Fixture
	if err := f.UnmarshalJSON(raw); err != nil {
		t.Fatalf("%s: %v", name, err)
	}

	return f
}

// Random bytes, and an incompressible chunk beginning with zstd's frame
// magic, are declined, so they pass on unchanged; a chunk the body would
// shrink by just under 1/16 is declined too.
func TestDeclines(t *testing.T) {
	prof.Watch(t, prof.Options{})

	tr := mustBuild(t, map[string]any{})
	for _, in := range [][]byte{random(1), random(100), random(testMax), magic(random(4096))} {
		if enc := encode(t, tr, in); enc.Applied || enc.Body != nil {
			t.Errorf("Encode of %d random bytes: Applied = %v and a %d-byte body, want declined", len(in), enc.Applied, len(enc.Body))
		}
	}
}

// magic is b beginning with zstd's frame magic.
func magic(b []byte) []byte {
	copy(b, []byte{0x28, 0xb5, 0x2f, 0xfd})
	return b
}

// The settings a level of −129, 23, 3.5 or "3", an unknown key or a
// with_encryption other than "accept" fail the build.
func TestRefusedSettings(t *testing.T) {
	for _, s := range []map[string]any{
		{"level": -129}, {"level": 23}, {"level": 3.5}, {"level": "3"},
		{"levle": 3}, {"with_encryption": true}, {"with_encryption": "Accept"},
	} {
		if _, err := build(t.Context(), s, keystest.NewMemory()); err == nil {
			t.Errorf("build(%v) passed, want it refused", s)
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

// Through NewChain, a compressible chunk's envelope names 0x0001 and its
// census holds the transform's entry; an incompressible one, beginning with
// zstd's frame magic, names nothing; both decode back through the chain, by
// a chain configured without zstd. Catches a wrong ID, a missing
// registration, and a declined chunk read back as a frame because it looks
// like one (RFC 5 Appendix D, D1).
func TestThroughTheChain(t *testing.T) {
	prof.Watch(t, prof.Options{})

	enc := mustChain(t, transform.Config{Name: "zstd", Settings: map[string]any{"level": 3}})
	dec := mustChain(t)

	for _, c := range []struct {
		name  string
		plain []byte
		ids   []byte // the envelope's IDs
	}{
		{"zeros", make([]byte, 300<<10), []byte{0x00, 0x01}},
		{"an incompressible chunk beginning with the frame magic", magic(random(64 << 10)), nil},
	} {
		b, census := chainEncode(t, enc, c.plain)

		want := append([]byte{1, byte(len(c.ids) / 2)}, c.ids...)
		if !bytes.HasPrefix(b, want) {
			t.Errorf("%s: the body opens %x, want the envelope %x", c.name, b[:min(len(b), 4)], want)
		}

		if len(census) != len(c.ids)/2 || (len(census) == 1 && (census[0].ID != id || census[0].Version != 1)) {
			t.Errorf("%s: census %+v, want %d entries of ID %#04x, version 1", c.name, census, len(c.ids)/2, id)
		}

		out, err := dec.Decode(t.Context(), ns, nil, [32]byte{}, b, testMax, census)
		if err != nil || !bytes.Equal(out, c.plain) {
			t.Errorf("%s: Chain.Decode = %d bytes, %v, want the %d-byte chunk back", c.name, len(out), err, len(c.plain))
		}
	}
}

// A level of −129 or 23 fails NewChain; with_encryption: accept builds.
func TestNewChainRefusesALevelOutOfRange(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, level := range []int{-129, 23} {
		if _, err := newChain(t, transform.Config{Name: "zstd", Settings: map[string]any{"level": level}}); err == nil {
			t.Errorf("NewChain with zstd level %d passed, want it refused", level)
		}
	}

	mustChain(t, transform.Config{Name: "zstd", Settings: map[string]any{"with_encryption": "accept"}})
}

// The fixture bodies at levels −128 and 22, which a chain at that level
// writes, decode through a chain with no compressor configured, whose decode
// set builds zstd with default settings. Catches a level recorded in the
// body and required on decode (RFC 5 Appendix A).
func TestTheDefaultBuildDecodesEveryLevel(t *testing.T) {
	prof.Watch(t, prof.Options{})

	dec := mustChain(t)

	for _, name := range []string{"level-minus128-text.json", "level22-text.json", "level-minus128-source.json", "level22-source.json"} {
		f := fixture(t, name)
		at := mustChain(t, transform.Config{Name: "zstd", Settings: f.Settings})

		b, census := chainEncode(t, at, f.Input)
		if want := append([]byte{1, 1, 0x00, 0x01}, f.Body...); !bytes.Equal(b, want) {
			t.Fatalf("%s: the chain at %v writes another body than the fixture's", name, f.Settings)
		}

		out, err := dec.Decode(t.Context(), ns, nil, f.Hash, b, testMax, census)
		if err != nil || !bytes.Equal(out, f.Input) {
			t.Errorf("%s: decoded by the default build = %d bytes, %v, want its %d-byte input", name, len(out), err, len(f.Input))
		}
	}
}

// The codecs start no goroutine: a build of every speed and a decode leave
// the goroutine count where it was. The profile watch around every test
// checks the same, against the whole test.
func TestTheCodecsStartNoGoroutine(t *testing.T) {
	prof.Watch(t, prof.Options{})

	before := runtime.NumGoroutine()

	for _, level := range []int{-128, 3, 6, 22} {
		tr := mustBuild(t, map[string]any{"level": level})
		enc := encode(t, tr, make([]byte, 1<<16))

		if _, err := tr.Decode(t.Context(), ns, nil, [32]byte{}, enc.Body, testMax, keystest.NewMemory()); err != nil {
			t.Fatalf("level %d: Decode: %v", level, err)
		}
	}

	if after := runtime.NumGoroutine(); after != before {
		t.Errorf("%d goroutines after building and running every codec, %d before", after, before)
	}
}
