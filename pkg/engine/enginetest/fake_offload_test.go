package enginetest

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// RFC 1 §3.3: the fake offers and reports as the journal does. A file is
// offered only at or below its Through, in offset order, a gap left out; the
// limit cuts the last extent short; Offered reads the offered bytes and
// refuses a gap; report refuses an extent not offered, and both refuse once
// the callback returned; a reported extent is not offered again, until a
// write over it makes it dirty.
func TestOffloadManyAgreesWithTheJournal(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(t *testing.T) engine.Journal
	}{
		{"fake", func(t *testing.T) engine.Journal {
			j := NewFakeJournal()
			if err := j.SetVersionLimit(journal.Version{Counter: 1 << 40}); err != nil {
				t.Fatal(err)
			}
			return j
		}},
		{"journal", func(t *testing.T) engine.Journal {
			j := engine.JournalOf(journaltest.New(t).J)
			return wrapJournal(j, new(atomic.Bool), func(journal.ShareTag, engine.Handle) {}, nil)
		}},
	} {
		t.Run(c.name, func(t *testing.T) { offloadThrough(t, c.open(t)) })
	}
}

// offered is what one OffloadMany call offered of the one file it captured.
type offered struct {
	dirty []journal.Extent
	bytes []byte // every offered extent's bytes, in order
}

func offloadThrough(t *testing.T, j engine.Journal) {
	ctx := t.Context()
	id := journal.NewFileID([16]byte{'o'})
	h, err := j.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	write := func(off int64, p string) journal.Version {
		t.Helper()
		v, err := h.WriteAt(ctx, id, off, []byte(p), 1)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// offer runs one OffloadMany of id through through at limit, calling
	// in with the offer and its report while the callback runs.
	offer := func(through journal.Version, limit int64, in func(o journal.Offer, report func(...journal.Extent) error)) offered {
		t.Helper()
		var got offered
		err := h.OffloadMany(ctx, []journal.Capture{{ID: id, Through: through}}, limit, 0, func(_ context.Context, offers []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
			for _, o := range offers {
				if o.ID != id || len(o.Dirty) == 0 {
					continue
				}
				for _, d := range o.Dirty {
					got.dirty = append(got.dirty, d.Extent)
					p := make([]byte, d.Extent.Len)
					if _, err := o.Offered.ReadAt(p, d.Extent.Off); err != nil {
						t.Errorf("Offered.ReadAt over the offered %+v: %v", d.Extent, err)
					}
					got.bytes = append(got.bytes, p...)
				}
				if in != nil {
					in(o, func(xs ...journal.Extent) error { return report(id, xs) })
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("OffloadMany through %v: %v", through, err)
		}
		return got
	}
	x := func(off, n int64) journal.Extent { return journal.Extent{Off: off, Len: n} }

	write(0, "aaaa")
	v2 := write(8, "bbbb")
	v3 := write(16, "cccc")

	if got, want := offer(v2, 1<<20, nil), (offered{[]journal.Extent{x(0, 4), x(8, 4)}, []byte("aaaabbbb")}); !equalOffered(got, want) {
		t.Errorf("offer through the second write = %+v, want %+v: nothing above Through", got, want)
	}
	if got, want := offer(v3, 6, nil), (offered{[]journal.Extent{x(0, 4), x(8, 2)}, []byte("aaaabb")}); !equalOffered(got, want) {
		t.Errorf("offer at limit 6 = %+v, want %+v: the last extent cut at the limit", got, want)
	}
	if got, want := offer(v3, 0, nil), (offered{[]journal.Extent{x(0, 4), x(8, 4), x(16, 4)}, []byte("aaaabbbbcccc")}); !equalOffered(got, want) {
		t.Errorf("offer at limit 0 = %+v, want %+v: a limit of 0 bounds nothing", got, want)
	}

	dirty := j.Stats().Shares[1].DirtyBytes
	var late journal.Offer
	var lateReport func(...journal.Extent) error
	offer(v3, 1<<20, func(o journal.Offer, report func(...journal.Extent) error) {
		if _, err := o.Offered.ReadAt(make([]byte, 2), 3); !errors.Is(err, journal.ErrNotOffered) {
			t.Errorf("Offered.ReadAt across the gap at 4 = %v, want ErrNotOffered", err)
		}
		if err := report(x(4, 2)); !errors.Is(err, journal.ErrNotOffered) {
			t.Errorf("report of the gap = %v, want ErrNotOffered", err)
		}
		if err := report(x(0, 4)); err != nil {
			t.Errorf("report of the first extent: %v", err)
		}
		late, lateReport = o, report
	})
	if got := j.Stats().Shares[1].DirtyBytes; got != dirty-4 {
		t.Errorf("DirtyBytes after reporting [0, 4) = %d, want %d", got, dirty-4)
	}
	if _, err := late.Offered.ReadAt(make([]byte, 1), 0); !errors.Is(err, journal.ErrOfferEnded) {
		t.Errorf("Offered.ReadAt after the callback = %v, want ErrOfferEnded", err)
	}
	if err := lateReport(x(8, 4)); !errors.Is(err, journal.ErrOfferEnded) {
		t.Errorf("report after the callback = %v, want ErrOfferEnded", err)
	}

	if got, want := offer(v3, 1<<20, nil), (offered{[]journal.Extent{x(8, 4), x(16, 4)}, []byte("bbbbcccc")}); !equalOffered(got, want) {
		t.Errorf("offer after reporting the first extent = %+v, want %+v: a reported extent is not offered again", got, want)
	}
	v4 := write(0, "dddd")
	if got, want := offer(v4, 1<<20, nil), (offered{[]journal.Extent{x(0, 4), x(8, 4), x(16, 4)}, []byte("ddddbbbbcccc")}); !equalOffered(got, want) {
		t.Errorf("offer after a write over the reported extent = %+v, want %+v: the write is dirty", got, want)
	}

	// One call over two files: the limit spans both, the first offered
	// whole and the second cut short.
	id2 := journal.NewFileID([16]byte{'p'})
	v5, err := h.WriteAt(ctx, id2, 0, []byte("eeee"), 1)
	if err != nil {
		t.Fatal(err)
	}
	per := map[journal.FileID][]journal.Extent{}
	err = h.OffloadMany(ctx, []journal.Capture{{ID: id, Through: v4}, {ID: id2, Through: v5}}, 14, 0, func(_ context.Context, offers []journal.Offer, _ func(journal.FileID, []journal.Extent) error) error {
		for _, o := range offers {
			for _, d := range o.Dirty {
				per[o.ID] = append(per[o.ID], d.Extent)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("OffloadMany over two files: %v", err)
	}
	if got, want := per[id], []journal.Extent{x(0, 4), x(8, 4), x(16, 4)}; !slices.Equal(got, want) {
		t.Errorf("first file's offer at limit 14 = %v, want %v", got, want)
	}
	if got, want := per[id2], []journal.Extent{x(0, 2)}; !slices.Equal(got, want) {
		t.Errorf("second file's offer at limit 14 = %v, want %v: the limit spans the files", got, want)
	}

	// One report over two adjacent offered writes marks both: a report is
	// intersected with what was offered, never matched against one extent.
	id3 := journal.NewFileID([16]byte{'q'})
	if _, err := h.WriteAt(ctx, id3, 0, []byte("ffff"), 1); err != nil {
		t.Fatalf("WriteAt %v: %v", id3, err)
	}
	v6, err := h.WriteAt(ctx, id3, 4, []byte("gggg"), 1)
	if err != nil {
		t.Fatalf("WriteAt %v: %v", id3, err)
	}
	dirty = j.Stats().Shares[1].DirtyBytes
	err = h.OffloadMany(ctx, []journal.Capture{{ID: id3, Through: v6}}, 0, 0, func(_ context.Context, _ []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
		return report(id3, []journal.Extent{x(0, 8)})
	})
	if err != nil {
		t.Errorf("a report of [0, 8) over the offered writes [0, 4) and [4, 8): %v, want both marked", err)
	}
	if got := j.Stats().Shares[1].DirtyBytes; got != dirty-8 {
		t.Errorf("DirtyBytes after reporting [0, 8) = %d, want %d", got, dirty-8)
	}
}

func equalOffered(a, b offered) bool {
	return slices.Equal(a.dirty, b.dirty) && string(a.bytes) == string(b.bytes)
}
