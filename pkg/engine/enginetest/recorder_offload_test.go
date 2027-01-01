//go:build engine_offload

package enginetest

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver/carve"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
)

// recordedChunk is the one chunk's length the recorder row puts.
const recordedChunk = 4 << 10

// A read through the share's flow of a block whose stored bytes were
// corrupted fails the codec's verification, and Recorder names the failure:
// what the codec under the fixture's syncer recorded.
func TestWithOffloadRecorderNamesAVerifyFailure(t *testing.T) {
	f := New(t, WithCarver(), WithChain(), WithSyncer())
	ctx := t.Context()
	ns := f.Share.Namespace
	settings, err := f.Offload.Carver.Settings(ctx, ns)
	if err != nil {
		t.Fatalf("the share's carver settings: %v", err)
	}
	pin, err := f.remote.chain.Pin(ctx, ns)
	if err != nil {
		t.Fatalf("Pin: %v", err)
	}
	defer pin.Release()

	body := bytes.Repeat([]byte{7}, recordedChunk)
	id := carve.ChunkID(settings, body)
	nonce := [16]byte{1}
	name := remote.Name(carve.BlockName(ns, nonce, pin.ID(), []entity.ChunkHash{id}))
	put := f.remote.codec.NewPut(name, nonce, pin, func(yield func(remote.Chunk, error) bool) {
		yield(remote.Chunk{Hash: id, Bytes: slices.Clone(body)}, nil)
	})
	if err := put.Attempt(ctx, remote.Meter{}); err != nil {
		t.Fatalf("put: %v", err)
	}
	ranges, _ := put.Stored()
	if len(ranges) == 0 {
		t.Fatal("the put stored no chunk")
	}
	f.Remote().Inject(memory.Rule{Op: "get"}, memory.Flip(ranges[0].Range.Off))

	flow := f.remote.flow()
	var failed error
	for _, err := range flow.Fetch(ctx, name, ranges, nil) {
		if err != nil {
			failed = err
			break
		}
	}
	if !errors.Is(failed, remote.ErrCorrupt) {
		t.Fatalf("the fetch of the corrupted chunk = %v, want remote.ErrCorrupt", failed)
	}
	// Which check the flipped byte fails, the header's or the chunk's hash,
	// depends on where the codec lays the chunk out; either is a failure.
	if got := f.Recorder().VerifyFailures(); len(got) == 0 {
		t.Error("Recorder recorded no verification failure of the corrupted read")
	}
}
