package codec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform"
)

// decodeFault is a fault wrapper around a real chain: Decode passes through
// while fault is empty; on "flip" it returns the chain's output with one byte
// changed and no error, and on "large" it returns the error the chain reports
// for a step's transform.ErrTooLarge. It is set between reads, never during
// one.
type decodeFault struct {
	transform.Chain
	fault string
}

func (f *decodeFault) Decode(ctx context.Context, ns entity.NamespaceID, dst []byte, hash [32]byte, body []byte, max int, census []transform.Encoded) ([]byte, error) {
	out, err := f.Chain.Decode(ctx, ns, dst, hash, body, max, census)
	if err != nil {
		return out, err
	}
	switch f.fault {
	case "flip":
		out[len(out)/2] ^= 0x01
	case "large":
		return nil, fmt.Errorf("%w: decoding with transform %#04x: past its bound", transform.ErrTooLarge, transform.ID(0x0010))
	}
	return out, nil
}

// newFaultRig is a get rig over aes-gcm whose codec decodes through a
// decodeFault around the rig's real chain.
func newFaultRig(t *testing.T) (*getRig, *decodeFault) {
	t.Helper()
	var f *decodeFault
	g := newGetRig(t, []string{aesGCM}, func(c *Config) {
		f = &decodeFault{Chain: c.Chain}
		c.Chain = f
	})
	return g, f
}

// A chunk the chain decodes without error to the wrong bytes fails the
// plaintext hash check, whole-block and ranged: ErrCorrupt of kind hash, no
// chunk yielded, the failure counted once per chunk. With the fault off the
// same block reads back.
func TestGetChecksTheHashAfterTheChain(t *testing.T) {
	prof.Watch(t, prof.Options{})
	g, f := newFaultRig(t)
	cs := chunks(3, 500)
	name, ranges := g.put(t, cs)

	f.fault = "flip"
	reads := [][]remote.ChunkRange{nil}
	for i := range ranges {
		reads = append(reads, ranges[i:i+1])
	}
	for _, want := range reads {
		_, before := g.rec.snapshot()
		r := g.get(t, name, want)
		n := len(want)
		if want == nil {
			n = len(cs)
		}
		if len(r.chunks) != 0 {
			t.Errorf("ranged %v: Get yielded %d chunks of changed bytes, want none", want != nil, len(r.chunks))
		}
		if len(r.errs) != n {
			t.Fatalf("ranged %v: Get yielded errors %v, want %d", want != nil, r.errs, n)
		}
		for _, err := range r.errs {
			if !errors.Is(err, remote.ErrCorrupt) {
				t.Errorf("ranged %v: Get yielded %v, want ErrCorrupt", want != nil, err)
			}
		}
		if _, after := g.rec.snapshot(); !slices.Equal(after[len(before):], slices.Repeat([]string{"hash"}, n)) {
			t.Errorf("ranged %v: failures recorded %q, want %d of kind hash", want != nil, after[len(before):], n)
		}
	}

	f.fault = ""
	r := g.get(t, name, nil)
	if len(r.errs) != 0 || !slices.EqualFunc(r.chunks, cs, func(a, b remote.Chunk) bool { return a.Hash == b.Hash && string(a.Bytes) == string(b.Bytes) }) {
		t.Errorf("fault off: Get yielded %d chunks and errors %v, want the %d chunks put", len(r.chunks), r.errs, len(cs))
	}
}

// A transform's ErrTooLarge on decode reaches the caller as ErrCorrupt, and
// transform.ErrTooLarge is not reachable through it, whole-block and ranged.
func TestGetTooLargeIsCorrupt(t *testing.T) {
	prof.Watch(t, prof.Options{})
	g, f := newFaultRig(t)
	name, ranges := g.put(t, chunks(2, 500))
	f.fault = "large"
	for _, want := range [][]remote.ChunkRange{nil, ranges[:1], ranges[1:]} {
		r := g.get(t, name, want)
		if len(r.chunks) != 0 || len(r.errs) == 0 {
			t.Fatalf("ranged %v: Get yielded %d chunks and errors %v, want no chunk and an error", want != nil, len(r.chunks), r.errs)
		}
		for _, err := range r.errs {
			if !errors.Is(err, remote.ErrCorrupt) || errors.Is(err, transform.ErrTooLarge) {
				t.Errorf("ranged %v: Get yielded %v, want ErrCorrupt and no transform.ErrTooLarge", want != nil, err)
			}
		}
	}
}
