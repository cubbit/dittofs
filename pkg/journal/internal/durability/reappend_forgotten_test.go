package durability

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// publishTagged is publish under the share tag given, not the rig's own.
func (r *rig) publishTagged(t *testing.T, f core.FileID, tag core.ShareTag, off int64, payload string) (segment.Location, core.Version) {
	t.Helper()
	v, err := r.d.counters.Draw()
	if err != nil {
		t.Fatalf("Draw: %v", err)
	}
	seq, err := r.d.counters.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	x := core.Extent{Off: off, Len: int64(len(payload))}
	r.lastSeq.Store(uint64(seq))
	unlock := r.domains.Lock(f)
	defer unlock()
	p, err := r.streams.For(f).Append(format.RecordHeader{
		Kind: format.KindWrite, File: f, Extent: x, Seq: seq, Version: v, Tag: tag,
	}, format.RecordBody{Payload: []byte(payload), MTime: 1})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	placed := index.Placed{Extent: x, Record: index.RecordAt{Segment: p.Loc.Segment, Offset: uint32(p.Loc.Off)}, Version: v}
	if _, err := r.ix.WriteRetain(tag, f, placed, seq); err != nil {
		t.Fatalf("WriteRetain: %v", err)
	}
	return p.Loc, v
}

// TestAFailedWindowNeverReappendsAForgottenFilesRecord covers a window whose
// segment's sync failed after the forget of one tag returned durable: the
// tag's record below the forget's sequence number is settled in the ledger
// without a copy, while a record of another tag beside it is re-appended as
// ever.
func TestAFailedWindowNeverReappendsAForgottenFilesRecord(t *testing.T) {
	prof.Watch(t, prof.Options{})
	fr := newFailRig(t, nil)
	forgotten, kept := file(1), file(2)
	const forgottenTag, keptTag = core.ShareTag(7), core.ShareTag(8)
	a, _ := fr.publishTagged(t, forgotten, forgottenTag, 0, "aaaa")
	seqForgotten := core.Seq(fr.lastSeq.Load())
	_, _ = fr.publishTagged(t, kept, keptTag, 0, "bbbb")
	seqKept := core.Seq(fr.lastSeq.Load())
	fr.d.NoteForgotten(forgottenTag, seqKept+1)
	fr.failSyncKeepingPages(t, a.Segment, errors.New("sync boom"))
	ch := fr.syncAsync(context.Background(), kept)
	fr.awaitResolved(t)
	if err := mustReturn(t, "Sync of the kept file", ch); err != nil {
		t.Fatalf("Sync of the kept file = %v, want nil: its record is re-appended", err)
	}

	outside := fr.writesOutside(t, a.Segment)
	if _, ok := outside[seqForgotten]; ok {
		t.Errorf("seq %d of the forgotten tag was re-appended, want it settled without a copy", seqForgotten)
	}
	if _, ok := outside[seqKept]; !ok {
		t.Errorf("seq %d of the other tag was not re-appended, want it re-appended", seqKept)
	}
	if fr.ledgerHolds(forgotten, seqForgotten) {
		t.Errorf("the ledger still holds seq %d of the forgotten tag, want it settled", seqForgotten)
	}
}
