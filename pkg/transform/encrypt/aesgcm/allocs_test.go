package aesgcm

import (
	"bytes"
	"runtime"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/transform"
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
//   - the chunk AAD: 3, its slice grown from nil;
//   - Encode only: the nonce, 1, which escapes to the heap through the AEAD
//     interface, and the nonce input's head and BLAKE3's keyed hash, 32 at
//     64 KiB, which the library allocates in proportion to its input.
//
// ponytail: the counts are exact for one Go toolchain and one BLAKE3
// library. Measure them again, and restate the sources, when the toolchain
// moves or the BLAKE3 library is chosen again.
const (
	encodeAllocs = 106
	decodeAllocs = 73
)

// allocsSetup is a transform over a Memory holding one data key, the pinned
// key, an input of allocsInput seeded random bytes and its body.
func allocsSetup(t *testing.T) (transform.Transform, *keystest.Memory, []keys.MaterialID, []byte, []byte) {
	t.Helper()
	mem := keystest.NewMemory()
	pin := []keys.MaterialID{mem.Give(testNS, keys.KindDataKey, "d", bytes.Repeat([]byte{0x77}, 32))}
	tr, plain := build(t, mem), benchInput(allocsInput)
	enc, err := tr.Encode(t.Context(), testNS, pin, nil, [32]byte{}, plain)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return tr, mem, pin, plain, enc.Body
}

// allocRuns is how many calls checkAllocs counts, and allocSlack how many
// mallocs of the runtime's own it allows among them.
const (
	allocRuns  = 100
	allocSlack = allocRuns / 10
)

// checkAllocs holds call, named op, to want allocations on every one of
// allocRuns calls after a warm-up, counting every malloc of the runs together
// on one P, since testing.AllocsPerRun rounds its average down and so hides
// an allocation made on fewer than every call.
func checkAllocs(t *testing.T, op string, want uint64, call func() error) {
	t.Helper()
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	if err := call(); err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range allocRuns {
		if err := call(); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
	}
	runtime.ReadMemStats(&after)
	// decision: the runtime itself allocates now and then while the calls
	// run, a few mallocs in thousands of calls, so the total may exceed want
	// per call by allocSlack: an allocation on every tenth call or more still
	// fails. Narrow it if the runtime's own allocations are ever excluded.
	if got := after.Mallocs - before.Mallocs; got < want*allocRuns || got > want*allocRuns+allocSlack {
		t.Errorf("%d calls of %s of %d bytes allocated %d times, want %d each, %d in all, up to %d more", allocRuns, op, allocsInput, got, want, want*allocRuns, allocSlack)
	}
}

// TestAllocsAESGCMEncode holds Encode, into a dst of ample capacity, to its
// counted allocations.
func TestAllocsAESGCMEncode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	tr, _, pin, plain, _ := allocsSetup(t)
	ctx, dst := t.Context(), make([]byte, 0, tr.MaxEncodedLen(len(plain), pin))
	checkAllocs(t, "Encode", encodeAllocs, func() error {
		_, err := tr.Encode(ctx, testNS, pin, dst, [32]byte{}, plain)
		return err
	})
}

// TestAllocsAESGCMDecode holds Decode, into a dst of ample capacity, to its
// counted allocations.
func TestAllocsAESGCMDecode(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector allocates on its own; unit/transform-allocs runs this without it")
	}
	prof.Watch(t, prof.Options{})

	tr, mem, _, plain, body := allocsSetup(t)
	ctx, dst := t.Context(), make([]byte, 0, len(plain))
	checkAllocs(t, "Decode", decodeAllocs, func() error {
		_, err := tr.Decode(ctx, testNS, dst, [32]byte{}, body, len(plain), mem)
		return err
	})
}
