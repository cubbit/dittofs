package enginetest

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// A refused Share hands nothing to opened and answers a nil handle.
func TestARefusedShareHandsNothingOn(t *testing.T) {
	h, err := wrapJournal(
		engine.JournalOf(&journal.Journal{}),
		new(atomic.Bool),
		func(journal.ShareTag, engine.Handle) {
			t.Error("opened called for a refused Share, want it not called")
		},
		nil,
	).Share(1, 0, journal.Version{})
	if !errors.Is(err, journal.ErrNotImplemented) || h != nil {
		t.Errorf("Share = %v, %v; want nil, the journal's error", h, err)
	}
}

// RFC 1 §9.4: the fake answers Share as the journal does. Tag 0, a negative
// limit and a floor of another epoch are refused and raise nothing. A Share
// of a tag whose handle is open returns that handle, its limit replaced, the
// counter raised above the new floor and a file it holds nothing of read as
// of that floor (§3.4), so one Close closes it for both callers; a Share
// after that Close makes a new handle.
func TestShareAgreesWithTheJournal(t *testing.T) {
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
		t.Run(c.name, func(t *testing.T) { shareTwice(t, c.open(t)) })
	}
}

func shareTwice(t *testing.T, j engine.Journal) {
	const floor, refused = 1 << 20, 1 << 30
	ctx := t.Context()
	id := journal.NewFileID([16]byte{'s'})
	p := []byte("sixsix")

	if _, err := j.Share(0, 0, journal.Version{Counter: refused}); !errors.Is(err, journal.ErrInvalidSetting) {
		t.Errorf("Share of tag 0 = %v, want ErrInvalidSetting", err)
	}
	if _, err := j.Share(1, 0, journal.Version{Epoch: 1, Counter: refused}); !errors.Is(err, journal.ErrUnknownFormat) {
		t.Errorf("Share with a floor of epoch 1 = %v, want ErrUnknownFormat", err)
	}
	if _, err := j.Share(1, -1, journal.Version{Counter: refused}); !errors.Is(err, journal.ErrInvalidSetting) {
		t.Errorf("Share with a negative limit = %v, want ErrInvalidSetting", err)
	}

	h, err := j.Share(1, 1, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	var ns *journal.NoSpaceError
	if _, err := h.WriteAt(ctx, id, 0, p, 7); !errors.As(err, &ns) || ns.Limit != journal.LimitShare {
		t.Errorf("a write past the first Share's limit = %v, want a NoSpaceError naming the share's limit", err)
	}

	again, err := j.Share(1, 0, journal.Version{Counter: floor})
	if err != nil {
		t.Fatal(err)
	}
	if again != h {
		t.Fatal("a second Share of an open tag returned a new handle")
	}
	none := journal.NewFileID([16]byte{'n'})
	if _, _, _, asOf, err := h.ReadAt(ctx, none, 0, make([]byte, 1)); err != nil || asOf.Compare(journal.Version{Counter: floor}) != 0 {
		t.Errorf("a read of a file the journal holds nothing of = %v, %v; want as of the second Share's floor %d", asOf, err, floor)
	}
	v, err := h.WriteAt(ctx, id, 0, p, 7)
	if err != nil {
		t.Fatalf("a write through the first caller's handle under the second Share's limit: %v", err)
	}
	if v.Counter != floor+1 {
		t.Errorf("a write after the second Share is at %d, want %d", v.Counter, floor+1)
	}
	if got, want := j.NextVersion(), (journal.Version{Counter: floor + 2}); got != want {
		t.Errorf("NextVersion after the write = %v, want %v", got, want)
	}

	if err := again.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, id, 0, p, 7); !errors.Is(err, journal.ErrClosed) {
		t.Errorf("a write through the first caller's handle after the second's Close = %v, want ErrClosed", err)
	}

	fresh, err := j.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	if fresh == h {
		t.Error("a Share after the handle's Close returned the closed handle")
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("close the journal: %v", err)
	}
	if got := j.NextVersion(); got != (journal.Version{}) {
		t.Errorf("NextVersion after the journal closed = %v, want zero", got)
	}
}

// seen is what Since yields for one held piece of a write, without its
// version, which the fake and the journal number differently.
type seen struct {
	e    journal.Extent
	over []journal.Extent
}

func piecesOf(cs []journal.Change) []seen {
	var out []seen
	for _, c := range cs {
		out = append(out, seen{c.Extent, c.Over})
	}

	return out
}

// RFC 1 §3.10: the fake yields the same pieces and Over as the journal for
// the same writes, before and after a Settle, so the fake's own tests of Over
// hold it to the journal. The journal cannot reopen on its segments yet, so
// the reopen stays with the fake's own test.
func TestSinceYieldsOverAsTheJournalDoes(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(t *testing.T) engine.Handle
	}{
		{"fake", func(t *testing.T) engine.Handle {
			_, h := fake(t, 0)

			return h
		}},
		{"journal", func(t *testing.T) engine.Handle {
			j := engine.JournalOf(journaltest.New(t).J)
			w := wrapJournal(j, new(atomic.Bool), func(journal.ShareTag, engine.Handle) {}, nil)

			h, err := w.Share(1, 0, journal.Version{})
			if err != nil {
				t.Fatal(err)
			}

			return h
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := c.open(t)
			v1 := write(t, h, fileA, 0, "aaaaaaaa")
			write(t, h, fileA, 4, "bbbbbbbb")
			v3 := write(t, h, fileA, 2, "cccc")

			// The runs are those of the fake's own test, for the same three writes.
			all := []seen{
				{ext(0, 2), nil},
				{ext(6, 6), []journal.Extent{ext(6, 2)}},
				{ext(2, 4), []journal.Extent{ext(2, 4)}},
			}
			if got := piecesOf(changes(t, h, fileA, journal.Version{})); !slices.EqualFunc(got, all, sameSeen) {
				t.Errorf("Since(0) = %v, want %v", got, all)
			}

			after := []seen{{ext(6, 6), nil}, {ext(2, 4), []journal.Extent{ext(4, 2)}}}
			if got := piecesOf(changes(t, h, fileA, v1)); !slices.EqualFunc(got, after, sameSeen) {
				t.Errorf("Since(v1) = %v, want %v", got, after)
			}

			h.Settle(fileA, v3)

			for i := range all {
				all[i].over = nil
			}

			if got := piecesOf(changes(t, h, fileA, journal.Version{})); !slices.EqualFunc(got, all, sameSeen) {
				t.Errorf("Since(0) after Settle = %v, want %v", got, all)
			}
		})
	}
}

func sameSeen(a, b seen) bool { return a.e == b.e && slices.Equal(a.over, b.over) }

// An opened fake journal with a generous version limit, as the fake's own
// tests use it.
func openedFake(t *testing.T) engine.Journal {
	t.Helper()
	j := NewFakeJournal()
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 40}); err != nil {
		t.Fatal(err)
	}
	return j
}

// An opened fake journal with its segment model on.
func openedFakeWithSegments(t *testing.T) engine.Journal {
	t.Helper()
	j := openedFake(t).(*FakeJournal)
	j.SegmentCap(1<<20, 0)
	return j
}

// An opened journal fixture with the engine's journal wrapper, so the Share
// and Sync callbacks are wired as the engine sees them.
func openedJournal(t *testing.T) engine.Journal {
	t.Helper()
	return wrapJournal(engine.JournalOf(journaltest.New(t).J), new(atomic.Bool), func(journal.ShareTag, engine.Handle) {}, nil)
}

// RFC 1 §3: the fake answers Forget as the journal does. Tag 0 is refused,
// an open handle refuses the call with the tag whole, a done context changes
// nothing, and a successful forget drops every file of the tag, clears it
// from Stats().Shares and can be repeated; after Close the journal refuses
// the call.
func TestForgetAgreesWithTheJournal(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(t *testing.T) engine.Journal
	}{
		{"fake", openedFake},
		{"fake with segments", openedFakeWithSegments},
		{"journal", openedJournal},
	} {
		t.Run(c.name, func(t *testing.T) { forgetRules(t, c.open(t)) })
	}
}

func forgetRules(t *testing.T, j engine.Journal) {
	t.Helper()
	ctx := t.Context()

	if err := j.Forget(ctx, 0); !errors.Is(err, journal.ErrInvalidSetting) {
		t.Errorf("Forget of tag 0 = %v, want ErrInvalidSetting", err)
	}
	if err := j.Forget(ctx, 2); err != nil {
		t.Errorf("Forget of a tag that holds nothing = %v, want nil", err)
	}

	other, err := j.Share(3, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, other, fileB, 0, "two")
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	otherUsed := j.Stats().Shares[3].UsedBytes

	h, err := j.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, h, fileA, 0, "hello")
	if err := j.Forget(ctx, 1); !errors.Is(err, journal.ErrHandleOpen) {
		t.Errorf("Forget with a handle of the tag open = %v, want ErrHandleOpen", err)
	}
	if got := j.Stats().Shares[1].HeldBytes; got != 5 {
		t.Errorf("the refused Forget left held bytes %d, want 5", got)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := j.Forget(canceled, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("Forget with a done context = %v, want context.Canceled", err)
	}
	if got := j.Stats().Shares[1].HeldBytes; got != 5 {
		t.Errorf("the Forget with a done context left held bytes %d, want 5", got)
	}

	if err := j.Forget(ctx, 1); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if _, ok := j.Stats().Shares[1]; ok {
		t.Error("the forgotten tag is still listed in Stats().Shares")
	}
	if err := j.Forget(ctx, 1); err != nil {
		t.Errorf("a second Forget = %v, want nil", err)
	}
	if got := j.Stats().Shares[3]; got.HeldBytes != 3 || got.DirtyBytes != 3 || got.UsedBytes != otherUsed {
		t.Errorf("the other tag after forgetting tag 1 = %+v, want held and dirty 3 and used %d", got, otherUsed)
	}
	other, err = j.Share(3, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for id := range other.Files() {
		if id == fileB {
			found = true
		}
	}
	if !found {
		t.Error("forgetting tag 1 dropped the other tag's file")
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}

	h, err = j.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	for id := range h.Files() {
		t.Errorf("the forgotten tag still holds file %v", id)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if got := j.Stats(); !reflect.DeepEqual(got, journal.Stats{}) {
		t.Errorf("Stats after Close = %+v, want the zero Stats", got)
	}
	if err := j.Forget(ctx, 1); !errors.Is(err, journal.ErrClosed) {
		t.Errorf("Forget after Close = %v, want ErrClosed", err)
	}
}

// RFC 1 §3.7: the fake reports Stats().Shares as the journal does. A tag is
// listed while its handle is open or its records are on disk, with the
// handle's limit while open and no limit once closed, and its held, dirty and
// used bytes; a tag with only an empty closed handle is not listed, a forget
// drops its tag, and a closed journal reports no shares.
func TestStatsSharesAgreeWithTheJournal(t *testing.T) {
	for _, c := range []struct {
		name string
		open func(t *testing.T) engine.Journal
	}{
		{"fake", openedFake},
		{"fake with segments", openedFakeWithSegments},
		{"journal", openedJournal},
	} {
		t.Run(c.name, func(t *testing.T) { statsShares(t, c.open(t)) })
	}
}

func statsShares(t *testing.T, j engine.Journal) {
	t.Helper()
	ctx := t.Context()

	if got := j.Stats().Shares; len(got) != 0 {
		t.Errorf("a fresh journal lists shares %v, want none", got)
	}

	const limit = 1 << 20
	h, err := j.Share(1, limit, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	empty, ok := j.Stats().Shares[1]
	if !ok {
		t.Fatalf("Stats().Shares lacks the open handle's tag: %v", j.Stats().Shares)
	}
	if empty.Limit != limit || empty.HeldBytes != 0 || empty.DirtyBytes != 0 || empty.UsedBytes != 0 {
		t.Errorf("an open empty share = %+v, want limit %d and zero bytes", empty, limit)
	}

	other, err := j.Share(2, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := j.Stats().Shares[2]; !ok {
		t.Fatalf("Stats().Shares lacks another open handle's tag: %v", j.Stats().Shares)
	}

	write(t, h, fileA, 0, "hello")
	attached := j.Stats().Shares[1]
	if attached.Limit != limit || attached.HeldBytes != 5 || attached.DirtyBytes != 5 || attached.UsedBytes == 0 {
		t.Errorf("an attached share with five bytes = %+v, want limit %d, held and dirty 5 and used > 0", attached, limit)
	}
	res, err := h.Reserve(64, 1)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if got := j.Stats().Shares[1].ReservedBytes; got <= 0 {
		t.Errorf("the share's ReservedBytes = %d with a reservation open, want it counted", got)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Reservation.Close: %v", err)
	}
	if got := j.Stats().Shares[1].ReservedBytes; got != 0 {
		t.Errorf("the share's ReservedBytes = %d after the reservation closed, want 0", got)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	closed := j.Stats().Shares[1]
	if closed.Limit != 0 || closed.HeldBytes != 5 || closed.DirtyBytes != 5 || closed.UsedBytes != attached.UsedBytes {
		t.Errorf("a closed handle's tag with records = %+v, want limit 0, held and dirty 5 and used %d", closed, attached.UsedBytes)
	}

	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := j.Stats().Shares[2]; ok {
		t.Error("a tag with only a closed empty handle is still listed in Stats().Shares")
	}

	third, err := j.Share(3, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	write(t, third, fileB, 0, "two")
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
	thirdUsed := j.Stats().Shares[3].UsedBytes
	if err := j.Forget(ctx, 1); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if _, ok := j.Stats().Shares[1]; ok {
		t.Error("the forgotten tag is still listed in Stats().Shares")
	}
	if got := j.Stats().Shares[3]; got.HeldBytes != 3 || got.DirtyBytes != 3 || got.UsedBytes != thirdUsed {
		t.Errorf("the other tag after forgetting tag 1 = %+v, want held and dirty 3 and used %d", got, thirdUsed)
	}

	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	if got := j.Stats(); !reflect.DeepEqual(got, journal.Stats{}) {
		t.Errorf("Stats after Close = %+v, want the zero Stats", got)
	}
}

// TestReconciledSettlesWhateverIsOwed holds the fake to the real journal's
// own contract: Reconciled settles whatever is owed, because the caller is
// the one that decides which debt may be settled. A fake that kept an
// unnamed debt would hide an engine fail-open instead of exercising it.
func TestReconciledSettlesWhateverIsOwed(t *testing.T) {
	for _, tc := range []struct {
		name string
		open func(t *testing.T) engine.Journal
	}{
		{"fake", func(t *testing.T) engine.Journal {
			j := NewFakeJournal()
			j.OweReconcile() // unnamed: a reconcile with no per-range record
			return j
		}},
		{"journal", func(t *testing.T) engine.Journal {
			f := journaltest.New(t)
			f.Shutdown()
			// A bare reconcile record, no per-range record following it: the
			// shape whose debt is unnamed on the next open.
			journaltest.PlantBareReconcile(t, f, 1000, 400)
			if err := f.TryReopen(); err != nil {
				t.Fatalf("reopen over the bare reconcile record: %v", err)
			}
			return engine.JournalOf(f.J)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := tc.open(t)
			if !j.Stats().Recovery.Owed {
				t.Fatalf("the journal does not owe the reconcile before Reconciled")
			}
			if err := j.Reconciled(t.Context()); err != nil {
				t.Fatalf("Reconciled: %v", err)
			}
			if j.Stats().Recovery.Owed {
				t.Fatalf("Reconciled left the debt owed, want it settled")
			}
		})
	}
}

// The fake's Extents answers as the journal's: one extent per held piece in
// offset order, an overwrite splitting the piece it lands in and a truncate
// narrowing the last, nothing for a file the tag holds nothing of, a file of
// another tag refused as the journal refuses it, a write split by offload
// marks still one extent beside a later write's, and a closed handle refused
// with ErrClosed, as is its second Close.
func TestExtentsAgreesWithTheJournal(t *testing.T) {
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
		{"journal", func(t *testing.T) engine.Journal { return engine.JournalOf(journaltest.New(t).J) }},
	} {
		t.Run(c.name, func(t *testing.T) { extentsOf(t, c.open(t)) })
	}
}

func extentsOf(t *testing.T, j engine.Journal) {
	ctx := t.Context()
	id, other := journal.NewFileID([16]byte{'e'}), journal.NewFileID([16]byte{'o'})
	h, err := j.Share(1, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	h2, err := j.Share(2, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct {
		off int64
		n   int
	}{{0, 10}, {3, 3}, {20, 8}} {
		if _, err := h.WriteAt(ctx, id, w.off, make([]byte, w.n), 7); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Truncate(ctx, id, 25); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.WriteAt(ctx, other, 0, make([]byte, 4), 7); err != nil {
		t.Fatal(err)
	}

	got, err := h.Extents(id)
	want := []journal.Extent{{Off: 0, Len: 3}, {Off: 3, Len: 3}, {Off: 6, Len: 4}, {Off: 20, Len: 5}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("Extents after two writes, an overwrite and a truncate = %v, %v; want %v", got, err, want)
	}
	if got, err := h.Extents(journal.NewFileID([16]byte{'n'})); err != nil || len(got) != 0 {
		t.Errorf("Extents of a file the tag holds nothing of = %v, %v; want none", got, err)
	}
	var owner *journal.OtherShareError
	if _, err := h.Extents(other); !errors.As(err, &owner) {
		t.Errorf("Extents of another tag's file = %v, want an OtherShareError", err)
	}

	marked := journal.NewFileID([16]byte{'m'})
	v, err := h.WriteAt(ctx, marked, 0, make([]byte, 8), 7)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.WriteAt(ctx, marked, 8, make([]byte, 4), 7); err != nil {
		t.Fatal(err)
	}
	mark := func(x journal.Extent) {
		t.Helper()
		err := h.OffloadMany(ctx, []journal.Capture{{ID: marked, Through: v}}, 0, 0, func(_ context.Context, _ []journal.Offer, report func(journal.FileID, []journal.Extent) error) error {
			return report(marked, []journal.Extent{x})
		})
		if err != nil {
			t.Fatalf("offload %+v of the first write: %v", x, err)
		}
	}
	split := []journal.Extent{{Off: 0, Len: 8}, {Off: 8, Len: 4}}
	mark(journal.Extent{Off: 2, Len: 2})
	if got, err := h.Extents(marked); err != nil || !slices.Equal(got, split) {
		t.Errorf("Extents of a write marked offloaded in its middle, beside a later write = %v, %v; want %v", got, err, split)
	}
	mark(journal.Extent{Off: 0, Len: 2})
	mark(journal.Extent{Off: 4, Len: 4})
	if got, err := h.Extents(marked); err != nil || !slices.Equal(got, split) {
		t.Errorf("Extents of a write marked offloaded piece by piece, beside a later write = %v, %v; want %v", got, err, split)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Extents(id); !errors.Is(err, journal.ErrClosed) {
		t.Errorf("Extents through a closed handle = %v, want ErrClosed", err)
	}
	if err := h.Close(); !errors.Is(err, journal.ErrClosed) {
		t.Errorf("a second Close of the handle = %v, want ErrClosed", err)
	}
	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Error(err)
	}
}

// The in-memory journal's Fill agrees with the journal's (RFC 1 §3.4): it
// fills only what nothing holds, at the fill's version and offloaded, so the
// share's dirty bytes are the write's alone; it moves no asOf; it is refused
// as stale, holding nothing, once the file changed after the asOf it names;
// and a share's limit refuses it as a write. The fill's version is not the
// write's beside it, so a fill held at any version but its own shows; and a
// fill of a file the journal holds nothing of claims it.
func TestFillAgreesWithTheJournal(t *testing.T) {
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
			return engine.JournalOf(journaltest.New(t).J)
		}},
	} {
		t.Run(c.name, func(t *testing.T) { fillBeside(t, c.open(t)) })
	}
}

func fillBeside(t *testing.T, j engine.Journal) {
	const tag, tight = 1, 2 // a share with no limit, and one whose limit is a byte
	ctx := t.Context()
	id := journal.NewFileID([16]byte{'f'})
	h, err := j.Share(tag, 0, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	filled, err := h.WriteAt(ctx, id, 100, []byte("q"), 7) // the version the fill names, below the write's
	if err != nil {
		t.Fatal(err)
	}
	wrote, err := h.WriteAt(ctx, id, 2, []byte("c"), 7)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, asOf, err := h.ReadAt(ctx, id, 0, make([]byte, 6))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Fill(ctx, id, 0, []byte("XXXXXX"), asOf, filled); err != nil {
		t.Fatalf("Fill over a held write between two gaps: %v", err)
	}
	got := make([]byte, 6)
	_, missing, held, after, err := h.ReadAt(ctx, id, 0, got)
	if err != nil || string(got) != "XXcXXX" || len(missing) != 0 {
		t.Errorf("read after the fill = %q, missing %v, %v; want \"XXcXXX\", none missing", got, missing, err)
	}
	wantHeld := []journal.Held{
		{Extent: journal.Extent{Off: 0, Len: 2}, Version: filled},
		{Extent: journal.Extent{Off: 2, Len: 1}, Version: wrote},
		{Extent: journal.Extent{Off: 3, Len: 3}, Version: filled},
	}
	if !reflect.DeepEqual(held, wantHeld) {
		t.Errorf("held after the fill = %+v, want %+v", held, wantHeld)
	}
	if after != asOf {
		t.Errorf("asOf after the fill = %v, want %v unmoved", after, asOf)
	}
	if st := j.Stats().Shares[tag]; st.HeldBytes != 7 || st.DirtyBytes != 2 {
		t.Errorf("share stats after the fill: held %d, dirty %d; want 7 held, 2 dirty (the filled bytes offloaded)", st.HeldBytes, st.DirtyBytes)
	}

	// A file the journal holds nothing of, as a cold read finds it.
	cold := journal.NewFileID([16]byte{'c'})
	_, _, _, coldAsOf, err := h.ReadAt(ctx, cold, 0, make([]byte, 4))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Fill(ctx, cold, 0, []byte("UUUU"), coldAsOf, filled); err != nil {
		t.Fatalf("Fill of a file the journal holds nothing of: %v", err)
	}
	got = make([]byte, 4)
	if _, missing, held, _, err := h.ReadAt(ctx, cold, 0, got); err != nil || string(got) != "UUUU" || len(missing) != 0 ||
		!reflect.DeepEqual(held, []journal.Held{{Extent: journal.Extent{Off: 0, Len: 4}, Version: filled}}) {
		t.Errorf("read of the filled cold file = %q, missing %v, held %+v, %v; want \"UUUU\" held whole at %v", got, missing, held, err, filled)
	}
	if st := j.Stats().Shares[tag]; st.HeldBytes != 11 || st.DirtyBytes != 2 {
		t.Errorf("share stats after the cold fill: held %d, dirty %d; want 11 held, 2 dirty", st.HeldBytes, st.DirtyBytes)
	}

	if _, err := h.WriteAt(ctx, id, 10, []byte("d"), 7); err != nil {
		t.Fatal(err)
	}
	if err := h.Fill(ctx, id, 20, []byte("YY"), asOf, filled); !errors.Is(err, journal.ErrStaleFill) {
		t.Errorf("Fill under an asOf the file changed after = %v, want ErrStaleFill", err)
	}
	if err := h.Fill(ctx, id, 20, []byte("YY"), journal.Version{Epoch: asOf.Epoch + 1}, filled); !errors.Is(err, journal.ErrStaleFill) {
		t.Errorf("Fill under an asOf of a later epoch and an earlier counter = %v, want ErrStaleFill: staleness compares counters", err)
	}
	if _, missing, _, _, err := h.ReadAt(ctx, id, 20, make([]byte, 2)); err != nil || len(missing) != 1 {
		t.Errorf("read of the stale fill's extent: missing %v, %v; want it missing", missing, err)
	}

	small, err := j.Share(tight, 1, journal.Version{})
	if err != nil {
		t.Fatal(err)
	}
	other := journal.NewFileID([16]byte{'o'})
	_, _, _, asOf, err = small.ReadAt(ctx, other, 0, make([]byte, 6))
	if err != nil {
		t.Fatal(err)
	}
	var ns *journal.NoSpaceError
	if err := small.Fill(ctx, other, 0, []byte("ZZZZZZ"), asOf, filled); !errors.As(err, &ns) || ns.Limit != journal.LimitShare {
		t.Errorf("Fill past the share's limit = %v, want a NoSpaceError naming the share's limit", err)
	}
}
