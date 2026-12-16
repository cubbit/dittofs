package metadata

import (
	"context"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// More moves than one transaction holds are stored in several, none past the
// budget.
func TestMoveAccessKeepsToTheKeyBudget(t *testing.T) {
	const budget = 2
	var w *writesKV
	f := newContentFix(t, func(db kv.KV) kv.KV { w = &writesKV{KV: db}; return w })
	var ids []entity.FileID
	var moves []AccessMove
	to := time.Unix(1<<32, 0)
	for range 2*budget + 1 {
		ids = append(ids, f.file(0))
		moves = append(moves, AccessMove{File: entity.NewHandle(f.share, ids[len(ids)-1]), To: to})
	}
	f.s.SetKeyBudget(budget)
	w.max = 0
	if err := f.s.Files().MoveAccess(context.Background(), moves); err != nil {
		t.Fatal(err)
	}
	if w.max != budget {
		t.Errorf("the largest transaction wrote %d keys, want the budget of %d", w.max, budget)
	}
	for i, id := range ids {
		if got := f.get(id).Access; !got.Equal(to) {
			t.Errorf("file %d: access %v after MoveAccess, want %v", i, got, to)
		}
	}
}
