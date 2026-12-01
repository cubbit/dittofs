package codec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
	"github.com/cubbit/dittofs/pkg/transform/keys"
)

// decodeFault is a fault wrapper around a real chain, the codec's seam to its
// transforms. Decode passes through while both cues are off. With flip on it
// returns the real chain's output with one byte changed and no error; with
// tooLarge on it decodes under a bound of one byte, so the real aes-gcm
// reports transform.ErrTooLarge and the real chain maps it. Cues are set
// between reads, never during one.
type decodeFault struct {
	transform.Chain
	flip, tooLarge bool
}

func (f *decodeFault) Decode(ctx context.Context, ns entity.NamespaceID, dst []byte, hash [32]byte, body []byte, max int, census []transform.Encoded) ([]byte, error) {
	if f.tooLarge {
		max = 1
	}
	out, err := f.Chain.Decode(ctx, ns, dst, hash, body, max, census)
	if err == nil && f.flip && len(out) > 0 {
		out[len(out)/2] ^= 0x01
	}
	return out, err
}

// newFaultRig is a get rig over aes-gcm whose codec decodes through a
// decodeFault around the rig's real chain, with n chunks put as one block.
func newFaultRig(t *testing.T, n int) (g *getRig, f *decodeFault, cs []remote.Chunk, name remote.Name, reads [][]remote.ChunkRange) {
	t.Helper()
	g = newGetRig(t, []string{aesGCM}, func(c *Config) {
		f = &decodeFault{Chain: c.Chain}
		c.Chain = f
	})
	cs = chunks(n, 500)
	name, ranges := g.put(t, cs)
	reads = [][]remote.ChunkRange{nil, ranges} // the whole block, every range as one run, then each chunk ranged
	for i := range ranges {
		reads = append(reads, ranges[i:i+1])
	}
	return g, f, cs, name, reads
}

// notCorrupt is every sentinel a plain ErrCorrupt must not reach: the other
// store sentinels, ErrMalformed (never re-got, unlike ErrCorrupt), the
// transform errors the codec must not let through, and the key material
// errors the codec returns as themselves, never beside a store sentinel.
var notCorrupt = []error{
	remote.ErrMalformed, remote.ErrNotFound, remote.ErrInvalid, remote.ErrDenied, remote.ErrTransient,
	transform.ErrTooLarge, transform.ErrMalformed,
	keys.ErrMaterialUnavailable, keys.ErrMaterialDestroyed, keys.ErrUnknownMaterial,
}

// transformNames are the texts that name aes-gcm, the transform the rigs
// configure: its name, as registered and as its errors spell it, and its ID.
var transformNames = []string{aesGCM, "aesgcm", "0x0010"}

// namesNoTransform asserts that err, returned above the codec, names no
// configured transform (RFC 5 §2.7).
func namesNoTransform(t *testing.T, what string, err error) {
	t.Helper()
	for _, n := range transformNames {
		if err != nil && strings.Contains(err.Error(), n) {
			t.Errorf("%s: returned %q, which names transform %q, want no transform named above the codec", what, err, n)
		}
	}
}

// failsEveryChunk asserts that a read of want (nil: the whole block of cs)
// yields, per chunk asked and in order, one ErrCorrupt reaching nothing in
// notCorrupt, carrying the chunk's hash and no byte, recorded as one
// verification failure of kind and none verified.
func failsEveryChunk(t *testing.T, g *getRig, name remote.Name, want []remote.ChunkRange, cs []remote.Chunk, kind string) {
	t.Helper()
	var hashes [][32]byte
	for _, c := range cs {
		hashes = append(hashes, c.Hash)
	}
	if want != nil {
		hashes = hashes[:0]
		for _, w := range want {
			hashes = append(hashes, w.Hash)
		}
	}
	verified, before := g.rec.snapshot()
	var got [][32]byte
	for c, err := range g.s.Get(t.Context(), name, want, remote.Meter{}) {
		if err == nil || len(c.Bytes) != 0 {
			t.Errorf("Get(%v): yielded chunk %x with %d bytes and error %v, want no byte and an error", want, c.Hash, len(c.Bytes), err)
		}
		if !errors.Is(err, remote.ErrCorrupt) {
			t.Errorf("Get(%v): yielded %v, want ErrCorrupt", want, err)
		}
		namesNoTransform(t, fmt.Sprintf("Get(%v)", want), err)
		for _, other := range notCorrupt {
			if errors.Is(err, other) {
				t.Errorf("Get(%v): yielded %v, which reaches %v, want plain ErrCorrupt alone", want, err, other)
			}
		}
		got = append(got, c.Hash)
	}
	if !slices.Equal(got, hashes) {
		t.Errorf("Get(%v): failed chunks %x, want one per chunk asked, in order: %x", want, got, hashes)
	}
	v, after := g.rec.snapshot()
	if v != verified {
		t.Errorf("Get(%v): verified count moved from %d to %d, want unmoved", want, verified, v)
	}
	if !slices.Equal(after[len(before):], slices.Repeat([]string{kind}, len(hashes))) {
		t.Errorf("Get(%v): failures recorded %q, want %d of kind %s", want, after[len(before):], len(hashes), kind)
	}
}

// readsBack asserts that a whole-block read yields cs, verified, in order.
func readsBack(t *testing.T, g *getRig, name remote.Name, cs []remote.Chunk) {
	t.Helper()
	r := g.get(t, name, nil)
	if len(r.errs) != 0 || !slices.EqualFunc(r.chunks, cs, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && bytes.Equal(a.Bytes, b.Bytes) }) {
		t.Errorf("cue off: Get yielded %d chunks and errors %v, want the %d chunks put", len(r.chunks), r.errs, len(cs))
	}
}

// A chunk the chain decodes without error to the wrong bytes fails the
// plaintext hash check, whole-block and ranged: ErrCorrupt of kind hash, no
// chunk yielded, the failure counted once per chunk. With the cue off the
// same block reads back.
func TestGetChecksTheHashAfterTheChain(t *testing.T) {
	prof.Watch(t, prof.Options{})
	g, f, cs, name, reads := newFaultRig(t, 3)
	readsBack(t, g, name, cs)
	f.flip = true
	for _, want := range reads {
		failsEveryChunk(t, g, name, want, cs, "hash")
	}
	f.flip = false
	readsBack(t, g, name, cs)
}

// A transform's ErrTooLarge on decode reaches the caller as ErrCorrupt, and
// no transform error is reachable through it, whole-block and ranged.
func TestGetTooLargeIsCorrupt(t *testing.T) {
	prof.Watch(t, prof.Options{})
	g, f, cs, name, reads := newFaultRig(t, 2)
	readsBack(t, g, name, cs)
	f.tooLarge = true
	first := reads[2][0]
	rc, _, err := g.mem.Get(t.Context(), name, first.Range)
	if err != nil {
		t.Fatalf("Get(%x, %+v) from the store: %v", name, first.Range, err)
	}
	body, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("reading the stored body of chunk %x: %v", first.Hash, err)
	}
	if _, err := f.Decode(t.Context(), testNS, nil, first.Hash, body, g.s.cfg.MaxChunk, g.recs.m[name]); !errors.Is(err, transform.ErrTooLarge) {
		t.Fatalf("cue on: decoding chunk %x through the chain gave %v, want transform.ErrTooLarge", first.Hash, err)
	}
	for _, want := range reads {
		failsEveryChunk(t, g, name, want, cs, "malformed")
	}
	if !strings.Contains(g.logs.String(), "0x0010") {
		t.Errorf("the codec's log %q, want the failure's cause naming transform 0x0010", g.logs.String())
	}
}
