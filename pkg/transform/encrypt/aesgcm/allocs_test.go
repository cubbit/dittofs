package aesgcm

import (
	"bytes"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/transform/keystest"
)

// allocsInput is the input size the allocation tests run at.
const allocsInput = 64 << 10

// The allocations each call makes at allocsInput with a caller's dst of ample
// capacity, measured when the tests landed:
//
//   - the derivations of the salt key, salt, chunk key and nonce key: 60,
//     crypto/hkdf's and crypto/hmac's states and outputs;
//   - the cipher: 2, the AES key schedule and GCM;
//   - keystest.Memory's Get: 8, the provider's own, the copy of the key it
//     hands out among them;
//   - the chunk AAD: 1;
//   - Decode only: 2 more, the key ID read from the header and its MaterialID;
//   - Encode only: the nonce input's head and BLAKE3's keyed hash, which the
//     library allocates in proportion to its input, 35 at 64 KiB.
//
// ponytail: the counts are exact for one Go version and one BLAKE3 library;
// a change of either moves them. Measure them again, and state the new
// sources, when the toolchain or the library changes.
const (
	encodeAllocs = 106
	decodeAllocs = 73
)

// allocsSetup is a transform over a Memory holding one data key, and an input
// of allocsInput bytes sealed under it.
func allocsSetup(t *testing.T) (*keystest.Memory, []keys.MaterialID, []byte, []byte) {
	t.Helper()
	mem := keystest.NewMemory()
	pin := []keys.MaterialID{mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{0x77}, 32))}
	plain := bytes.Repeat([]byte("allocation"), allocsInput/10+1)[:allocsInput]
	enc, err := build(t, mem).Encode(t.Context(), testNS, pin, nil, [32]byte{}, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return mem, pin, plain, enc.Body
}

// TestAllocsAESGCMEncode holds Encode, into a dst of ample capacity, to its
// counted allocations.
func TestAllocsAESGCMEncode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	mem, pin, plain, _ := allocsSetup(t)
	tr, ctx := build(t, mem), t.Context()
	dst := make([]byte, 0, tr.MaxEncodedLen(len(plain), pin))
	if got := testing.AllocsPerRun(100, func() {
		if _, err := tr.Encode(ctx, testNS, pin, dst, [32]byte{}, plain); err != nil {
			t.Fatalf("Encode: %v", err)
		}
	}); got != encodeAllocs {
		t.Errorf("Encode of %d bytes allocated %v times, want %d", len(plain), got, encodeAllocs)
	}
}

// TestAllocsAESGCMDecode holds Decode, into a dst of ample capacity, to its
// counted allocations.
func TestAllocsAESGCMDecode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	mem, _, plain, body := allocsSetup(t)
	tr, ctx := build(t, mem), t.Context()
	dst := make([]byte, 0, len(plain))
	if got := testing.AllocsPerRun(100, func() {
		if _, err := tr.Decode(ctx, testNS, dst, [32]byte{}, body, len(plain), mem); err != nil {
			t.Fatalf("Decode: %v", err)
		}
	}); got != decodeAllocs {
		t.Errorf("Decode of %d bytes allocated %v times, want %d", len(plain), got, decodeAllocs)
	}
}
