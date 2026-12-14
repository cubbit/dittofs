package recovery

import (
	"context"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/raw"
)

// An emptying copies a partially live content record whole, dead bytes
// included, into a target the repoint alone leaves rangeless. The target
// must be noted for the whole extent, or a release in another segment that
// cuts those dead bytes becomes droppable once the source is unlinked, and
// the next open serves them again.
func TestEmptyingNotesAWholeCopyForTheDropQuery(t *testing.T) {
	file := tailFile()
	tag := core.ShareTag(7)
	r := newRig(t)
	r.writeFormat()
	r.plantSeg(1, damageHeader(buildSeg(1, collectWrite(tag, file, 1, 1, 0, 16))))
	rel := rec(3, func(r *raw.Record) {
		r.Tag = uint32(tag)
		r.FileID = file.Bytes()
		r.Seq, r.Version = 2, raw.Version{Counter: 1}
		r.Offset, r.Length = 0, 8
	})
	sealed, _ := buildSealed(2, rel)
	r.plantSeg(2, sealed)

	ctx := context.Background()
	st, err := Run(ctx, r.runDeps(), core.Version{}, journalID, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	h := newEmptyingHarness(t, r, &st, segment.Targets{Reserve: 1})
	rd := newReader(ctx, r.seam.FS(), r.clk, nil)
	empty := &emptying{deps: h.deps, rd: rd, st: &st, identity: journalID}
	if err := empty.runRetire(ctx); err != nil {
		t.Fatalf("the retire step: %v", err)
	}
	if !slices.Contains(r.listing(), format.SegmentName(1)) {
		t.Fatal("the ended segment was retired before the emptying, want it standing for its copy")
	}
	if err := empty.runEmptying(ctx); err != nil {
		t.Fatalf("the emptying step: %v", err)
	}
	if slices.Contains(r.listing(), format.SegmentName(1)) {
		t.Fatal("the ended segment's file is still on disk, want the emptying to have unlinked it")
	}
	// The retirer's durable signal drops the gone segment's ranges; the
	// harness's Retire does not relay it, so the test does.
	st.Rebuilt.Index.SegmentGone(file, 1)

	pair := index.Numbers{Version: core.Version{Counter: 1}, Seq: 2}
	if !st.Rebuilt.Index.MayOutrank(file, 2, core.Extent{Off: 0, Len: 8}, pair) {
		t.Fatal("the release in segment 2 outranks nothing after the emptying: the whole copy's target was not noted, so the release is droppable and its bytes come back")
	}
}
