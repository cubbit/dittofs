package offload_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/engine/offload"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/transform/keys"
	"github.com/cubbit/dittofs/pkg/workqueue"
)

// aesKeyLen is an aes-gcm data key's length (RFC 5 §2.4).
const aesKeyLen = 32

// abandonedOnce checks the pass's one attempt was put and its intent
// abandoned into a retired record, so its object is the deleter's.
func abandonedOnce(t *testing.T, f *enginetest.Fixture, c *carving) {
	t.Helper()
	names := c.puts.Flow.Names()
	if len(names) != 1 {
		t.Fatalf("Upload called for %x, want the one refused attempt", names)
	}
	if intent, block := f.BlockRecords(entity.BlockName(names[0])); intent || !block {
		t.Errorf("refused block %x: intent %v, record %v; want its intent abandoned into a retired record", names[0], intent, block)
	}
}

// underOnly checks every span of file id over [0, size) is carved in a block
// whose encodings name data key want and no other material.
func underOnly(t *testing.T, f *enginetest.Fixture, id entity.FileID, size int64, want keys.MaterialID) {
	t.Helper()
	for _, s := range spans(t, f, id, size) {
		var got []string
		for _, e := range s.Loc.Encodings {
			for _, m := range e.Material {
				got = append(got, m.ID)
			}
		}
		if s.Class != entity.Carved || !slices.Equal(got, []string{want.ID}) {
			t.Errorf("span [%d, +%d) %v in block %x under %v, want carved under %s alone", s.Offset, s.Length, s.Class, s.Loc.Block, got, want.ID)
		}
	}
}

// RFC 8 §10.4, R44, D12: a pass whose block's data key has its record marked
// destroyed is put, refused at its commit, its attempt abandoned and its
// content left Dirty, the file Retry with the refusal, counted as a failed
// commit is (D12's decision); the next pass, under
// the namespace's new current data key, commits it whole. A commit that
// landed under the destroyed key, or a refusal left with its intent, fails a
// check.
func TestCommitUnderDestroyedMaterialIsAbandonedAndOfferedAgain(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{Encrypt: true}, 91, shortFile)
	c.puts.MarkRecordDestroyed(t, c.puts.DataKey)
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, metadata.ErrCommitUnderDestroyedMaterial) {
		t.Fatalf("results %v, want the file Retry with ErrCommitUnderDestroyedMaterial", rs)
	}
	stillDirty(t, f, id, content)
	abandonedOnce(t, f, c)

	next := c.puts.NewDataKey(t, c.p.Namespace, "data-key-2")
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("pass under the new data key: results %v, want the file Done", rs)
	}
	size := int64(len(content))
	if got := f.Offloaded(id); !slices.Equal(got, whole(size)) {
		t.Errorf("Offloaded after the second pass %v, want the whole file", got)
	}
	underOnly(t, f, id, size, next)
}

// D11's decision, D12: a block naming a data key with no key record is
// refused as ErrInconsistent, its attempt abandoned and its content left
// Dirty, the file Retry with an error that is no throttled put, so the pass
// counts against the file.
func TestCommitNamingMaterialWithNoRecordIsAbandoned(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{Encrypt: true}, 92, shortFile)
	c.puts.Keys.Give(c.p.Namespace, keys.KindDataKey, "unrecorded", make([]byte, aesKeyLen))
	rs := offload.Run(t.Context(), c.d, c.p)

	if len(rs) != 1 || rs[0].Outcome != workqueue.Retry || !errors.Is(rs[0].Err, metadata.ErrInconsistent) || errors.Is(rs[0].Err, remote.ErrThrottled) {
		t.Fatalf("results %v, want the file Retry with ErrInconsistent, counted against it", rs)
	}
	stillDirty(t, f, id, content)
	abandonedOnce(t, f, c)
}

// RFC 8 §10.4, E11, R51: a file offloaded under data key k1, k1 destroyed
// and its extents unmarked as the destroy notice does, then bytes written
// next to them and the whole offered again at the versions it had, lands
// every span in a block under the new key alone, the chunks the re-offer
// carries again repointed to it. A commit that adopted the old block's
// chunks leaves spans under k1, which no key reads any more. The carver cuts
// the re-offer's unchanged bytes as before, so no kept ref straddles a new
// chunk here; the store's rows cover that case.
func TestReofferAfterADestroyLandsUnderCurrentMaterial(t *testing.T) {
	f, c, id, content := agedPass(t, enginetest.PutsOptions{Encrypt: true}, 93, shortFile)
	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("first pass: results %v, want the file Done", rs)
	}
	size := int64(len(content))
	c.puts.Keys.Destroy(c.puts.DataKey)
	c.puts.MarkRecordDestroyed(t, c.puts.DataKey)
	next := c.puts.NewDataKey(t, c.p.Namespace, "data-key-2")
	h, ok := f.Handle().(interface {
		Unmark(ctx context.Context, id journal.FileID, extents []journal.Extent) error
	})
	if !ok {
		t.Fatalf("the share's handle %T cannot unmark", f.Handle())
	}
	if err := h.Unmark(t.Context(), journal.NewFileID(id), []journal.Extent{{Off: 0, Len: size}}); err != nil {
		t.Fatalf("Unmark the destroyed key's extents: %v", err)
	}
	more := random(94, shortFile/2)
	write(t, f, id, size, more)
	f.Clock.Advance(maxAge)

	if rs := offload.Run(t.Context(), c.d, c.p); len(rs) != 1 || rs[0].Outcome != workqueue.Done || rs[0].Err != nil {
		t.Fatalf("re-offer: results %v, want the file Done", rs)
	}
	total := size + int64(len(more))
	if got := f.Offloaded(id); !slices.Equal(got, whole(total)) {
		t.Errorf("Offloaded after the re-offer %v, want the whole file", got)
	}
	underOnly(t, f, id, total, next)
}
