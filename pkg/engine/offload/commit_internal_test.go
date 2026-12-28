package offload

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RFC 8 §6.3 ("Snapshot holds"), RFC 6 §6.5: each ref is born at the newest
// cut among the stamped dirty extents under it; an unstamped extent, and a
// neighbour, give the zero cut. Its versions span every offered byte under
// it, dirty and neighbours both, in whatever order the versions run. A born
// taken from the first extent alone, from an unstamped extent's cut or from
// a neighbour, or a version taken from the first or last extent, fails a row.
func TestFileCommitsBornIsTheNewestStampedCut(t *testing.T) {
	const span = 100 // each offered extent's bytes
	id := entity.FileID{1}
	ver := func(n uint64) journal.Version { return journal.Version{Counter: n} }
	dirty := func(off int64, n uint64, cut journal.SnapshotCut, stamped bool) journal.OfferedExtent {
		return journal.OfferedExtent{Extent: journal.Extent{Off: off, Len: span}, Version: ver(n), Cut: cut, Stamped: stamped}
	}
	offers := map[journal.FileID]journal.Offer{journal.NewFileID(id): {
		Dirty: []journal.OfferedExtent{
			dirty(0, 1, 3, true),
			dirty(span, 4, 7, true),
			dirty(2*span, 2, 9, false),
			dirty(3*span, 3, 5, true),
		},
		Neighbours: []journal.Held{{Extent: journal.Extent{Off: 4 * span, Len: span}, Version: ver(5)}},
	}}
	for _, r := range []struct {
		name           string
		off            int64
		born           entity.SnapshotCut
		oldest, newest uint64
	}{
		{"one stamped extent", 0, 3, 1, 1},
		{"the newest of two stamped", span / 2, 7, 1, 4},
		{"an older extent after a newer one", span + span/2, 7, 2, 4},
		{"an unstamped extent gives zero", 2 * span, 0, 2, 2},
		{"stamped beside unstamped", 2*span + span/2, 5, 2, 3},
		{"a neighbour adds no cut", 3*span + span/2, 5, 3, 5},
		{"neighbours alone", 4 * span, 0, 5, 5},
	} {
		t.Run(r.name, func(t *testing.T) {
			ref := carver.ChunkInfo{File: id, Chunk: carver.Chunk{Offset: r.off, Length: span}}
			fcs, err := fileCommits(Pass{}, offers, []carver.ChunkInfo{ref})
			if err != nil || len(fcs) != 1 || len(fcs[0].Refs) != 1 {
				t.Fatalf("fileCommits: %v, %+v; want one file of one ref", err, fcs)
			}
			got := fcs[0].Refs[0]
			if got.Born != r.born {
				t.Errorf("born %d, want %d", got.Born, r.born)
			}
			if want := entity.JournalVersion(ver(r.oldest).Bytes()); got.Oldest != want {
				t.Errorf("oldest %v, want %v", got.Oldest, want)
			}
			if want := entity.JournalVersion(ver(r.newest).Bytes()); got.Newest != want {
				t.Errorf("newest %v, want %v", got.Newest, want)
			}
		})
	}
}
