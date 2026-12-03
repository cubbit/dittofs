package metadata

import (
	"context"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// RFC 6 §3.5: a zero ref reads as a hole to every allocation answer, except
// under a newer overwrite record, where its current bytes are data.
func TestAllocation(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(0)
	a := chunk(1)
	f.exist(file, write(1, 0, 4*mib), write(2, 10*mib, mib))
	f.commit(file, carry(a), ref(0, mib, entity.ChunkHash{}, 1, 1), ref(mib, 3*mib, a, 1, 1))
	type run struct {
		start, end int64
		hole       bool
	}
	check := func(step string, want []run) {
		t.Helper()
		for _, w := range want {
			got, hole, err := f.s.Existence().Allocation(ctx, f.share, file, w.start, 0)
			if err != nil || got != entity.ExtentOf(w.start, w.end) || hole != w.hole {
				t.Errorf("%s at %d: %v hole %v %v, want [%d,%d) hole %v", step, w.start, got, hole, err, w.start, w.end, w.hole)
			}
		}
	}
	check("carved", []run{{0, mib, true}, {mib, 4 * mib, false}, {4 * mib, 10 * mib, true}, {10 * mib, 11 * mib, false}, {11 * mib, 11 * mib, false}})
	f.exist(file, write(3, 0, mib/2))
	check("zero ref under an overwrite", []run{{0, mib / 2, false}, {mib / 2, mib, true}})

	big := f.file(0)
	f.exist(big, write(1, 0, 300*mib))
	check2, hole, err := f.s.Existence().Allocation(ctx, f.share, big, 5, 0)
	if err != nil || hole || check2 != entity.ExtentOf(5, 300*mib) {
		t.Errorf("a run past several windows: %v hole %v %v", check2, hole, err)
	}
}

// RFC 17 §5.2: a limit stops the run at off+limit where the run reaches past
// it, inside the first window and across several, and leaves a run that ends
// first, or a limit of 0, at the run's own end.
func TestAllocationStopsAtItsLimit(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	big := f.file(0)
	f.exist(big, write(1, 0, 300*mib))
	for _, c := range []struct {
		name       string
		off, limit int64
		end        int64
	}{
		{"inside the first window", 5, mib, 5 + mib},
		{"across several windows", 5, 200 * mib, 5 + 200*mib},
		{"at the run's end", 5, 300*mib - 5, 300 * mib},
		{"past the run's end", 5, 400 * mib, 300 * mib},
		{"no limit", 5, 0, 300 * mib},
	} {
		got, hole, err := f.s.Existence().Allocation(ctx, f.share, big, c.off, c.limit)
		if err != nil || hole || got != entity.ExtentOf(c.off, c.end) {
			t.Errorf("%s: Allocation(%d, limit %d) = %v hole %v %v, want [%d,%d) data", c.name, c.off, c.limit, got, hole, err, c.off, c.end)
		}
	}
}

// RFC 6 §3.3: pruning deletes an overwrite record only once refs at or
// above its version cover every part outside the holes, never one with a
// part no ref covers.
func TestPruneOverwrites(t *testing.T) {
	f := newContentFix(t, nil)
	ctx := context.Background()
	file := f.file(0)
	a, b := chunk(1), chunk(2)
	f.exist(file, write(1, 0, 4*mib))
	f.commit(file, carry(a), ref(0, 4*mib, a, 1, 1))
	f.exist(file, write(2, mib, 2*mib))
	prune := func() {
		t.Helper()
		if _, err := f.s.Existence().PruneOverwrites(ctx, f.share, file); err != nil {
			t.Fatal(err)
		}
	}
	prune() // the old ref is below the record: nothing goes
	f.want(file, "under the old ref", "carved[0,1) uncarved[1,3)@2 carved[3,4)")
	f.commit(file, carry(b), ref(mib, mib, b, 2, 2))
	prune() // half the record still has no ref at its version
	f.want(file, "half covered", "carved[0,1) carved[1,2) uncarved[2,3)@2 carved[3,4)")
	f.commit(file, carry(b), ref(2*mib, mib, b, 2, 2))
	prune()
	_ = f.s.kv.View(ctx, func(r kv.Reader) error {
		for _, err := range r.Scan(overwritesPrefix(f.share, file), nil) {
			if err == nil {
				t.Error("a covered record survived the prune")
			}
		}
		return nil
	})
	f.checkCounts()
}

// BenchmarkAllocationPerMiB is the Seek a READ_PLUS makes per 1 MiB it reads
// of a 1 GiB file of data with no hole: the run bounded at 1 MiB at the
// file's start and at its end, and, beside them, unbounded from its start. A
// bounded run whose time at the start passes its time at the end costs what
// remains of the file, which the limit is there to stop.
func BenchmarkAllocationPerMiB(b *testing.B) {
	const size = 1 << 30
	f := newContentFix(b, nil)
	file := f.file(0)
	ops := make([]PendingOp, 0, size/mib)
	for i := range int64(size / mib) {
		ops = append(ops, write(uint64(i+1), i*mib, mib))
	}
	f.exist(file, ops...)
	for _, c := range []struct {
		name       string
		off, limit int64
	}{
		{"bounded-at-start", 0, mib},
		{"bounded-at-end", size - mib, mib},
		{"unbounded-at-start", 0, 0},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := f.s.Existence().Allocation(b.Context(), f.share, file, c.off, c.limit); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
