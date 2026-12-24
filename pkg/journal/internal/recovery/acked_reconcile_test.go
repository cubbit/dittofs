package recovery

import (
	"slices"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// TestReconcileAckedLossesLatestRecordWinsPerByte pins the collection of
// synced acknowledged loss records: a later record (higher header sequence)
// supersedes earlier ones over its extent for the same file and version,
// splitting what remains of an earlier event, so a settlement's corrected or
// split report wins over the placement record written before the cut waited.
func TestReconcileAckedLossesLatestRecordWinsPerByte(t *testing.T) {
	file := kindsFile(1)
	v := core.Version{Counter: 3}
	acked := func(headerSeq, dropped uint64, off, n int64, offloaded bool, version core.Version) decoded {
		return decoded{
			h: format.RecordHeader{Kind: format.KindLoss, File: file, Extent: core.Extent{Off: off, Len: n},
				Seq: core.Seq(headerSeq), Version: version, Tag: 1},
			l: format.Loss{Dropped: core.Seq(dropped), Synced: true, Offloaded: offloaded, Reason: format.LossAcknowledged},
		}
	}
	type want struct {
		dropped  core.Seq
		ext      core.Extent
		offloads bool
	}
	check := func(t *testing.T, got []OpenLoss, ws ...want) {
		t.Helper()
		if len(got) != len(ws) {
			t.Fatalf("reconciled losses = %+v, want %d events", got, len(ws))
		}
		for _, w := range ws {
			i := slices.IndexFunc(got, func(lo OpenLoss) bool {
				return lo.Dropped == w.dropped && lo.Ev.Extent == w.ext && lo.Ev.Offloaded == w.offloads
			})
			if i < 0 {
				t.Errorf("reconciled losses %+v hold no event Dropped %d extent %v Offloaded %v", got, w.dropped, w.ext, w.offloads)
			}
		}
	}

	t.Run("correction supersedes the placement record", func(t *testing.T) {
		got := reconcileAckedLosses([]decoded{
			acked(10, 3, 0, 16, true, v),
			acked(11, 3, 0, 16, false, v),
		})
		check(t, got, want{dropped: 3, ext: core.Extent{Off: 0, Len: 16}, offloads: false})
	})

	t.Run("parts supersede the whole", func(t *testing.T) {
		got := reconcileAckedLosses([]decoded{
			acked(10, 3, 0, 16, false, v),
			acked(11, 3, 0, 8, true, v),
			acked(12, 3, 8, 8, false, v),
		})
		check(t, got,
			want{dropped: 3, ext: core.Extent{Off: 0, Len: 8}, offloads: true},
			want{dropped: 3, ext: core.Extent{Off: 8, Len: 8}, offloads: false})
	})

	t.Run("a partial overlap of the same record splits the earlier extent", func(t *testing.T) {
		got := reconcileAckedLosses([]decoded{
			acked(10, 3, 0, 16, false, v),
			acked(11, 3, 8, 16, true, v),
		})
		check(t, got,
			want{dropped: 3, ext: core.Extent{Off: 0, Len: 8}, offloads: false},
			want{dropped: 3, ext: core.Extent{Off: 8, Len: 16}, offloads: true})
	})

	t.Run("different dropped records keep their own pieces", func(t *testing.T) {
		got := reconcileAckedLosses([]decoded{
			acked(10, 3, 0, 16, false, v),
			acked(11, 5, 0, 16, true, v),
		})
		check(t, got,
			want{dropped: 3, ext: core.Extent{Off: 0, Len: 16}, offloads: false},
			want{dropped: 5, ext: core.Extent{Off: 0, Len: 16}, offloads: true})
	})

	t.Run("a carried copy reports once and disjoint versions stay apart", func(t *testing.T) {
		other := core.Version{Counter: 4}
		got := reconcileAckedLosses([]decoded{
			acked(10, 3, 0, 16, false, v),
			acked(10, 3, 0, 16, false, v),
			acked(12, 7, 0, 16, true, other),
		})
		check(t, got,
			want{dropped: 3, ext: core.Extent{Off: 0, Len: 16}, offloads: false},
			want{dropped: 7, ext: core.Extent{Off: 0, Len: 16}, offloads: true})
	})
}
