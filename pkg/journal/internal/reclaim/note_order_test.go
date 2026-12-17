package reclaim_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// TestPassCopyTargetCannotRetireBeforeItsNote drives the race a repack copy
// faces when the segment it lands in is sealed before its index note is
// published: the copy is durable by the hook, the segment holds nothing the
// index counts, and a retirement that reads Held would unlink it before the
// pass notes and repoints the copy. The hook takes the retirement the
// worker's own gate would admit; the piece must still read back whole after
// the pass.
func TestPassCopyTargetCannotRetireBeforeItsNote(t *testing.T) {
	p := newPassFixture(t)
	file := copyFile(3)
	payload := []byte("the write the repack carries")
	src := p.plantSealed(t, file, payload)

	var target core.SegmentID
	p.f.core.SetAfterCopies(func(seg core.SegmentID) {
		if seg != src {
			return
		}
		st := p.f.core.Streams().For(file)
		id, ok := st.OpenSegment()
		if !ok {
			t.Fatal("the file's stream has no open segment after the copy append")
		}
		target = id
		if _, err := st.Seal(true); err != nil {
			t.Fatalf("sealing the copy's segment %d: %v", id, err)
		}
		if !p.f.core.Liveness().Held(id) {
			if _, err := p.f.core.Retirer().Retire(id, segment.NotHeld); err != nil {
				t.Fatalf("retiring the unheld copy segment %d: %v", id, err)
			}
		}
	})

	if _, err := p.repack(context.Background(), copySegCap*8, src); err != nil {
		t.Fatalf("Repack over the sealed source %d: %v", src, err)
	}
	if target == 0 {
		t.Fatal("the after-copies hook never ran")
	}
	got := p.readAll(t, file, 0, int64(len(payload)))
	if !bytes.Equal(got, payload) {
		t.Fatalf("the file after the pass reads %q, want %q", got, payload)
	}
	placed, ok := p.f.ix.Lookup(file, 0)
	if !ok {
		t.Fatal("the index names nothing of the file after the pass")
	}
	if _, _, err := p.f.ix.LoseSuperseded(file, core.Extent{Len: int64(len(payload))}, placed.Version, placed.Seq); err != nil {
		t.Fatalf("LoseSuperseded: %v", err)
	}
	if p.f.core.Liveness().Held(target) {
		t.Fatalf("segment %d reads as held after its piece left the index, want the unit's copy pins released", target)
	}
}
