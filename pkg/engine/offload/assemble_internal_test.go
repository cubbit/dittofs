package offload

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// RFC 6 §5.2, RFC 8 E40: a plan's keys are recomputed from its refs, each
// file's keys once and the block's only when it carries a chunk, and a plan
// over K is refused with its count and handed on to nothing, while the plans
// after it, its own file's included, still are. A row at K passes, one at K + 1 is refused: a lone
// over-K chunk handed on, the block's keys charged to a zero-ref commit, or
// a file's keys charged per ref, fails a row.
func TestTakeRefusesAPlanOverK(t *testing.T) {
	b := entity.Budget{K: 20, NewRef: 4, Replaced: 7, Block: 3, File: 2}
	a, c := entity.FileID{1}, entity.FileID{2}
	ref := func(f entity.FileID, keys int, zero bool) carver.ChunkInfo {
		return carver.ChunkInfo{File: f, Keys: keys, Zero: zero, Chunk: carver.Chunk{Hash: entity.ChunkHash{byte(keys)}}}
	}
	for _, r := range []struct {
		name  string
		plan  carver.BlockPlan
		keys  int
		taken bool
	}{
		{"a carried chunk at K", carver.BlockPlan{Carried: []carver.ChunkInfo{ref(a, 15, false)}, Refs: []carver.ChunkInfo{ref(a, 15, false)}}, 20, true},
		{"a carried chunk at K + 1", carver.BlockPlan{Carried: []carver.ChunkInfo{ref(a, 16, false)}, Refs: []carver.ChunkInfo{ref(a, 16, false)}}, 21, false},
		{"zero refs at K, no block keys", carver.BlockPlan{Refs: []carver.ChunkInfo{ref(a, 9, true), ref(a, 9, true)}}, 20, true},
		{"zero refs at K + 1", carver.BlockPlan{Refs: []carver.ChunkInfo{ref(a, 9, true), ref(a, 10, true)}}, 21, false},
		{"two files at K + 1, both refused", carver.BlockPlan{
			Carried: []carver.ChunkInfo{ref(a, 5, false), ref(c, 5, false)},
			Refs:    []carver.ChunkInfo{ref(a, 5, false), ref(a, 4, true), ref(c, 5, false)}}, 21, false},
		{"two files, each file's keys once", carver.BlockPlan{
			Carried: []carver.ChunkInfo{ref(a, 4, false), ref(c, 5, false)},
			Refs:    []carver.ChunkInfo{ref(a, 4, false), ref(a, 4, true), ref(c, 5, false)}}, 20, true},
	} {
		t.Run(r.name, func(t *testing.T) {
			if got := planKeys(r.plan, b); got != r.keys {
				t.Errorf("planKeys %d, want %d", got, r.keys)
			}
			var handed []carver.BlockPlan
			as := &assembly{budget: b, refused: map[entity.FileID]error{}, planned: func(pl carver.BlockPlan) error {
				handed = append(handed, pl)
				return nil
			}}
			// The next plan is file a's too: a refused block holds back no other.
			next := carver.BlockPlan{Refs: []carver.ChunkInfo{ref(a, 1, true)}}
			for _, pl := range []carver.BlockPlan{r.plan, next} {
				if err := as.take(pl); err != nil {
					t.Fatalf("take: %v, want a refusal to end no pass", err)
				}
			}
			want := 1 // the next plan
			if r.taken {
				want = 2
			}
			if len(handed) != want || handed[len(handed)-1].Refs[0] != next.Refs[0] {
				t.Fatalf("%d plans handed on, want %d, the next plan of the same file last", len(handed), want)
			}
			if r.taken && !slices.Equal(handed[0].Refs, r.plan.Refs) {
				t.Errorf("handed on refs %v, want the plan's own %v", handed[0].Refs, r.plan.Refs)
			}
			err := as.refused[a]
			switch {
			case r.taken && (err != nil || as.refused[c] != nil):
				t.Errorf("refused %v, %v, want the plan taken", err, as.refused[c])
			case !r.taken && !errors.Is(err, errOverK):
				t.Errorf("file's refusal %v, want errOverK", err)
			case !r.taken && !strings.Contains(fmt.Sprint(err), fmt.Sprintf("%d keys, over K %d", r.keys, b.K)):
				t.Errorf("refusal %q, want it to name %d keys and K %d", err, r.keys, b.K)
			}
			for _, ref := range r.plan.Refs {
				if !r.taken && !errors.Is(as.refused[ref.File], errOverK) {
					t.Errorf("file %s of the refused plan: %v, want errOverK", ref.File, as.refused[ref.File])
				}
			}
		})
	}
}
