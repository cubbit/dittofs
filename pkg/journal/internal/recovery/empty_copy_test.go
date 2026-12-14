package recovery

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/reclaim"
)

// An emptying copies a partially live content record whole, dead bytes
// included, so a removal, release or loss that cuts those bytes has to be
// carried with it; any other kind drops on its own rule.
func TestCutsCopiedWhole(t *testing.T) {
	id, other := core.NewFileID([16]byte{1}), core.NewFileID([16]byte{2})
	pair := func(seq core.Seq) index.Numbers {
		return index.Numbers{Version: core.Version{Counter: 1}, Seq: seq}
	}
	whole := []index.Record{{
		Kind: index.RecWrite, File: id, Off: 0, Len: 10, Numbers: pair(1),
	}}
	cases := []struct {
		name string
		rec  reclaim.Rec
		want bool
	}{
		{"release over the copied record", reclaim.Rec{Kind: format.KindRelease, File: id, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(2)}, true},
		{"release below the copied pair", reclaim.Rec{Kind: format.KindRelease, File: id, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(0)}, false},
		{"release of another file", reclaim.Rec{Kind: format.KindRelease, File: other, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(2)}, false},
		{"release past the copied bytes", reclaim.Rec{Kind: format.KindRelease, File: id, Ext: core.Extent{Off: 10, Len: 5}, Pair: pair(2)}, false},
		{"zero-length release inside the copy", reclaim.Rec{Kind: format.KindRelease, File: id, Ext: core.Extent{Off: 5}, Pair: pair(2)}, false},
		{"truncate cuts the copied tail", reclaim.Rec{Kind: format.KindTruncate, File: id, Ext: core.Extent{Off: 5}, Pair: pair(2)}, true},
		{"delete cuts everything", reclaim.Rec{Kind: format.KindDelete, File: id, Pair: pair(2)}, true},
		{"synced loss over the copied record", reclaim.Rec{Kind: format.KindLoss, File: id, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(2), Synced: true}, true},
		{"unsynced loss naming the copied record", reclaim.Rec{Kind: format.KindLoss, File: id, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(2), Named: 1}, true},
		{"unsynced loss naming another record", reclaim.Rec{Kind: format.KindLoss, File: id, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(2), Named: 99}, false},
		{"a stamp drops on its own rule", reclaim.Rec{Kind: format.KindStamp, File: id, Ext: core.Extent{Off: 5, Len: 5}, Pair: pair(2)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cutsCopiedWhole(tc.rec, whole); got != tc.want {
				t.Fatalf("cutsCopiedWhole(%v, %v) = %v, want %v", tc.rec.Kind, tc.rec.Ext, got, tc.want)
			}
		})
	}
}
