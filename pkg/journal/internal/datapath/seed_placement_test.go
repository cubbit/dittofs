package datapath

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// TestSeedPlacementOrderAndFallback holds the open's placement seed to its
// fixed order, whatever order the maps iterate in: a segment's own header
// word before a mark's, ascending ids inside each, the first word standing
// with the disagreement logged, and a segment nothing names seeding its files
// to the hash stream the earlier placement gave them.
func TestSeedPlacementOrderAndFallback(t *testing.T) {
	shared, hashed, onlyMarked := testFile(1), testFile(2), testFile(3)
	files := map[core.SegmentID][]core.FileID{
		// A copy target a mark names stream 1, and a segment whose own
		// header names stream 0: the shared file has records in both.
		7: {shared, onlyMarked},
		9: {shared},
		// Nothing names this one.
		11: {hashed},
	}
	placed := map[core.FileID]uint32{}
	var logged bytes.Buffer

	for range 50 {
		clear(placed)
		logged.Reset()
		seedPlacement(placementSeed{
			Header:  map[core.SegmentID]uint32{9: 0},
			Named:   map[core.SegmentID]uint32{7: 1, 9: 0},
			Unnamed: []core.SegmentID{11},
			FilesOf: func(seg core.SegmentID) []core.FileID { return files[seg] },
			Seeded: func(f core.FileID) (int, bool) {
				no, ok := placed[f]
				return int(no), ok
			},
			Seed: func(f core.FileID, no uint32) {
				if _, ok := placed[f]; !ok {
					placed[f] = no
				}
			},
			Hash: func(core.FileID) uint32 { return 5 },
			Log:  slog.New(slog.NewTextHandler(&logged, nil)),
		})
		if placed[shared] != 0 {
			t.Fatalf("a file with records in a header-named segment on stream 0 and a mark-named one on stream 1 seeded to stream %d, want 0: the header's word stands", placed[shared])
		}
		if placed[onlyMarked] != 1 {
			t.Fatalf("a file only a mark names seeded to stream %d, want the mark's 1", placed[onlyMarked])
		}
		if placed[hashed] != 5 {
			t.Fatalf("a file in a segment nothing names seeded to stream %d, want the hash's 5", placed[hashed])
		}
		if !strings.Contains(logged.String(), "other than the one a file's earlier records seeded") {
			t.Fatalf("the disagreement between the header and the mark was not logged: %q", logged.String())
		}
	}
}
