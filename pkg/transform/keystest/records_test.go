package keystest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// Records passes the view suite, and RunKeyRecords runs every row, each on a
// fresh view.
func TestRecordsPassesTheSuite(t *testing.T) {
	prof.Watch(t, prof.Options{})

	var built []string

	RunKeyRecords(t, func(t *testing.T) RecordStore[*Records] {
		built = append(built, t.Name())
		return storeOf(NewRecords())
	})

	var want []string
	for _, r := range recordRows {
		want = append(want, t.Name()+"/"+r.name)
	}

	if !slices.Equal(built, want) {
		t.Errorf("RunKeyRecords built views for %q, want one for each of %q", built, want)
	}
}

// storeOf is the store a Records is: every view over it is the Records itself.
func storeOf(r *Records) RecordStore[*Records] {
	return RecordStore[*Records]{
		View: func() *Records { return r },
		AddNamespace: func(_ context.Context, ns entity.NamespaceID, store [16]byte) error {
			return r.AddNamespace(ns, store)
		},
		DeleteNamespace: func(_ context.Context, ns entity.NamespaceID) error {
			r.RemoveNamespace(ns)
			return nil
		},
	}
}

// brokenStore is the store under a broken view: wrap wraps the Records the
// namespaces are added to, each call a fresh view.
func brokenStore(wrap func(*Records) view) RecordStore[view] {
	r := NewRecords()
	st := storeOf(r)
	return RecordStore[view]{View: func() view { return wrap(r) }, AddNamespace: st.AddNamespace, DeleteNamespace: st.DeleteNamespace}
}

// dropsConcurrent returns nil, running no fn, from an Update that enters
// while another is in flight: it loses a concurrent Update with no error.
type dropsConcurrent struct {
	*Records
	inFlight *atomic.Int32
}

func (v dropsConcurrent) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	defer v.inFlight.Add(-1)
	if v.inFlight.Add(1) > 1 {
		return nil
	}
	return v.Records.Update(ctx, ns, fn)
}

// dropsConflict runs fn once and returns nil whether or not its commit
// conflicted: it loses the second of two conflicting Updates with no error.
type dropsConflict struct{ *Records }

func (v dropsConflict) Update(_ context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	rows, seen, seq := v.snapshot(ns)

	next, out, err := fn(seq, rows)
	if err != nil {
		return err
	}

	for _, row := range out {
		if err := checkNames(row); err != nil {
			return err
		}
	}

	v.commit(ns, seen, next, out)

	return nil
}

// noConflict commits each Update over whatever committed since its snapshot.
type noConflict struct{ *Records }

func (v noConflict) Update(_ context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	rows, _, seq := v.snapshot(ns)

	next, out, err := fn(seq, rows)
	if err != nil {
		return err
	}

	for _, row := range out {
		if err := checkNames(row); err != nil {
			return err
		}
	}

	for {
		if _, now, _ := v.snapshot(ns); v.commit(ns, now, next, out) {
			return nil
		}
	}
}

// firstRaiseUntracked commits an Update of a namespace with no records and
// no sequence over whatever committed since its snapshot, as a view reading
// an absent sequence untracked does.
type firstRaiseUntracked struct{ *Records }

func (v firstRaiseUntracked) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	if _, seen, _ := v.snapshot(ns); seen != 0 {
		return v.Records.Update(ctx, ns, fn)
	}
	return noConflict(v).Update(ctx, ns, fn)
}

// onePerKind deletes, on each write, the records of the written rows' kinds
// that the write did not return.
type onePerKind struct{ *Records }

func (v onePerKind) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	var out []record

	err := v.Records.Update(ctx, ns, func(seq uint64, rows []record) (uint64, []record, error) {
		var (
			next uint64
			err  error
		)
		next, out, err = fn(seq, rows)
		return next, out, err
	})
	if err != nil {
		return err
	}

	returned := make(map[recordSlot]bool, len(out))
	for _, row := range out {
		returned[recordSlot{row.Kind, row.ID}] = true
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	for _, row := range out {
		for slot := range v.sets[ns].rows {
			if slot.kind == row.Kind && !returned[slot] {
				delete(v.sets[ns].rows, slot)
			}
		}
	}

	return nil
}

// anyLength raises any fingerprint's count, padding a short one to 32 bytes.
type anyLength struct{ *Records }

func (v anyLength) RaiseWrapCount(ctx context.Context, masterKeyFP []byte, n, limit uint64) (bool, error) {
	if len(masterKeyFP) < 32 {
		masterKeyFP = append(slices.Clip(masterKeyFP), make([]byte, 32-len(masterKeyFP))...)
	}

	return v.Records.RaiseWrapCount(ctx, masterKeyFP[:32], n, limit)
}

// raisesWhileBelow raises a count by n whenever it is below the limit, past
// the limit included.
type raisesWhileBelow struct{ *Records }

func (v raisesWhileBelow) RaiseWrapCount(_ context.Context, masterKeyFP []byte, n, limit uint64) (bool, error) {
	if len(masterKeyFP) != 32 {
		return false, fmt.Errorf("a %d-byte fingerprint", len(masterKeyFP))
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	if v.counts[string(masterKeyFP)] >= limit {
		return false, nil
	}

	v.counts[string(masterKeyFP)] += n

	return true, nil
}

// oneNamespace keeps every namespace's records as one namespace's.
type oneNamespace struct{ *Records }

func (v oneNamespace) Load(ctx context.Context, _ entity.NamespaceID) ([]record, error) {
	return v.Records.Load(ctx, entity.NamespaceID{})
}

func (v oneNamespace) Update(ctx context.Context, _ entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	return v.Records.Update(ctx, entity.NamespaceID{}, fn)
}

// loadsAll returns from Load every namespace's records.
type loadsAll struct{ *Records }

func (v loadsAll) Load(ctx context.Context, _ entity.NamespaceID) ([]record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	var rows []record
	for _, set := range v.sets {
		for _, row := range set.rows {
			rows = append(rows, row)
		}
	}

	return rows, nil
}

// loadsPastCancel reads the records whether or not ctx has ended.
type loadsPastCancel struct{ *Records }

func (v loadsPastCancel) Load(_ context.Context, ns entity.NamespaceID) ([]record, error) {
	return v.Records.Load(context.Background(), ns)
}

// anyName writes rows of any kind and state.
type anyName struct{ *Records }

func (v anyName) Update(_ context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	for {
		rows, seen, seq := v.snapshot(ns)

		next, out, err := fn(seq, rows)
		if err != nil {
			return err
		}

		if v.commit(ns, seen, next, out) {
			return nil
		}
	}
}

// seqOutside reads the sequence once, before the transaction, and writes it
// after the commit, so the conflict covers the records but not the sequence.
type seqOutside struct{ *Records }

func (v seqOutside) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	_, _, seq := v.snapshot(ns)

	var next uint64

	err := v.Records.Update(ctx, ns, func(stored uint64, rows []record) (uint64, []record, error) {
		var (
			out []record
			err error
		)
		next, out, err = fn(seq, rows)
		return stored, out, err
	})
	if err != nil {
		return err
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	v.sets[ns].seq = next

	return nil
}

// seqInView keeps each namespace's sequence in the view rather than the
// store, committed with the records, so a fresh view reads every sequence as
// 0.
type seqInView struct {
	*Records
	seqs map[entity.NamespaceID]uint64 // under Records.mu
}

func newSeqInView(r *Records) view { return seqInView{r, make(map[entity.NamespaceID]uint64)} }

func (v seqInView) Update(_ context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	for {
		rows, seen, _ := v.snapshot(ns)

		v.mu.Lock()
		seq := v.seqs[ns]
		v.mu.Unlock()

		next, out, err := fn(seq, rows)
		if err != nil {
			return err
		}

		for _, row := range out {
			if err := checkNames(row); err != nil {
				return err
			}
		}

		v.mu.Lock()
		ok := v.commitLocked(ns, seen, next, out)
		if ok {
			v.seqs[ns] = next
		}
		v.mu.Unlock()

		if ok {
			return nil
		}
	}
}

// listsLoaded lists only the namespaces of a store that an Update has
// touched.
type listsLoaded struct{ *Records }

func (v listsLoaded) Namespaces(_ context.Context, store [16]byte) ([]entity.NamespaceID, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	var out []entity.NamespaceID
	for ns := range v.sets {
		if v.stores[ns] == store {
			out = append(out, ns)
		}
	}

	return out, nil
}

// anyStore lists every namespace added, whatever store it was added under.
type anyStore struct{ *Records }

func (v anyStore) Namespaces(context.Context, [16]byte) ([]entity.NamespaceID, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	var out []entity.NamespaceID
	for ns := range v.stores {
		out = append(out, ns)
	}

	return out, nil
}

// indexOnly lists only the namespaces whose record names the store, so a
// deleted namespace's key records drop out of the listing.
type indexOnly struct{ *Records }

func (v indexOnly) Namespaces(_ context.Context, store [16]byte) ([]entity.NamespaceID, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	var out []entity.NamespaceID
	for ns, s := range v.stores {
		if s == store {
			out = append(out, ns)
		}
	}

	return out, nil
}

// deletedWithSeq lists a deleted namespace that holds only a sequence as if
// it held key records.
type deletedWithSeq struct{ *Records }

func (v deletedWithSeq) Namespaces(ctx context.Context, store [16]byte) ([]entity.NamespaceID, error) {
	out, err := v.Records.Namespaces(ctx, store)

	v.mu.Lock()
	defer v.mu.Unlock()

	for ns, set := range v.sets {
		if _, recorded := v.stores[ns]; !recorded && len(set.rows) == 0 {
			out = append(out, ns)
		}
	}

	return out, err
}

// seqOnRefusal records the sequence fn returned even when the Update fails.
type seqOnRefusal struct{ *Records }

func (v seqOnRefusal) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	var next uint64

	err := v.Records.Update(ctx, ns, func(seq uint64, rows []record) (uint64, []record, error) {
		n, out, err := fn(seq, rows)
		next = n
		return n, out, err
	})
	if err != nil {
		v.mu.Lock()
		defer v.mu.Unlock()

		if v.sets[ns] == nil {
			v.sets[ns] = &recordSet{rows: make(map[recordSlot]record)}
		}
		v.sets[ns].seq = next
	}

	return err
}

// seqWritesOnly makes only a writer of the sequence conflict with another
// write of it: a writer that leaves the sequence as it read it commits over
// a raise made since its snapshot, as an untracked read of it would.
type seqWritesOnly struct {
	*Records
	seqVersions map[entity.NamespaceID]uint64 // under Records.mu
}

func newSeqWritesOnly(r *Records) view { return seqWritesOnly{r, make(map[entity.NamespaceID]uint64)} }

func (v seqWritesOnly) Update(_ context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	for {
		rows, seen, seq := v.snapshot(ns)

		v.mu.Lock()
		seenSeq := v.seqVersions[ns]
		v.mu.Unlock()

		next, out, err := fn(seq, rows)
		if err != nil {
			return err
		}

		for _, row := range out {
			if err := checkNames(row); err != nil {
				return err
			}
		}

		v.mu.Lock()
		set := v.sets[ns]
		if set == nil {
			set = &recordSet{rows: make(map[recordSlot]record)}
			v.sets[ns] = set
		}

		ok := set.version == seen && (next == seq || v.seqVersions[ns] == seenSeq)
		if ok {
			for _, row := range out {
				set.rows[recordSlot{row.Kind, row.ID}] = row
			}
			if len(out) > 0 {
				set.version++
			}
			if next != seq {
				set.seq = next
				v.seqVersions[ns]++
			}
		}
		v.mu.Unlock()

		if ok {
			return nil
		}
	}
}

// Every view row fails on the broken views written for it and on no other,
// and passes on Records; and every row has a broken view.
func TestEachBrokenViewFailsItsRow(t *testing.T) {
	prof.Watch(t, prof.Options{})

	covered := make(map[string]bool)

	for _, c := range []struct {
		name string
		view func(*Records) view
		want []string
	}{
		{"Records", func(r *Records) view { return r }, nil},
		{"an Update without the conflict", func(r *Records) view { return noConflict{r} }, []string{"conflict", "lock"}},
		{"an Update deleting a record it did not return", func(r *Records) view { return onePerKind{r} }, []string{"replace"}},
		{"a raise past the limit", func(r *Records) view { return raisesWhileBelow{r} }, []string{"wrapcount"}},
		{"records shared across namespaces", func(r *Records) view { return oneNamespace{r} }, []string{"namespaces", "sequence", "listing", "deleted"}},
		{"a Load returning every namespace's records", func(r *Records) view { return loadsAll{r} }, []string{"namespaces", "listing"}},
		{"any kind and state written", func(r *Records) view { return anyName{r} }, []string{"refusals"}},
		{"a sequence read outside the transaction", func(r *Records) view { return seqOutside{r} }, []string{"lock"}},
		{"a sequence kept in the view", newSeqInView, []string{"sequence"}},
		{"a listing of the namespaces loaded", func(r *Records) view { return listsLoaded{r} }, []string{"listing", "deleted"}},
		{"a listing of every store's namespaces", func(r *Records) view { return anyStore{r} }, []string{"listing", "deleted"}},
		{"a listing of the store index alone", func(r *Records) view { return indexOnly{r} }, []string{"deleted"}},
		{"a listing of deleted namespaces holding only a sequence", func(r *Records) view { return deletedWithSeq{r} }, []string{"deleted"}},
		{"a sequence recorded by a refused Update", func(r *Records) view { return seqOnRefusal{r} }, []string{"refusals"}},
		{"a sequence read untracked", newSeqWritesOnly, []string{"lock"}},
		{"an absent sequence read untracked", func(r *Records) view { return firstRaiseUntracked{r} }, []string{"conflict", "lock"}},
		{"a concurrent Update lost with no error", func(r *Records) view { return dropsConcurrent{r, new(atomic.Int32)} }, []string{"conflict", "namespaces", "lock"}},
		{"a conflicting commit dropped with no error", func(r *Records) view { return dropsConflict{r} }, []string{"conflict", "lock"}},
		{"a Load past an ended ctx", func(r *Records) view { return loadsPastCancel{r} }, []string{"cancel"}},
	} {
		var failed []string

		for _, r := range recordRows {
			if err := r.check(t.Context(), brokenStore(c.view)); err != nil {
				failed = append(failed, r.name)
				t.Logf("%s, row %s: %v", c.name, r.name, err)
			}
		}

		if !slices.Equal(failed, c.want) {
			t.Errorf("%s: rows failed %q, want %q", c.name, failed, c.want)
		}

		for _, name := range c.want {
			covered[name] = true
		}
	}

	for _, r := range recordRows {
		if !covered[r.name] {
			t.Errorf("row %s has no broken view that must fail it", r.name)
		}
	}
}

// Each broken view fails its row on the check written for it, not on an
// earlier one.
func TestEachBrokenViewFailsOnItsCheck(t *testing.T) {
	prof.Watch(t, prof.Options{})

	for _, c := range []struct {
		name string
		view func(*Records) view
		row  func(context.Context, RecordStore[view]) error
		want string
	}{
		{"an Update without the conflict", func(r *Records) view { return noConflict{r} }, onView(conflicting), "want exactly one of them"},
		{"an Update deleting a record it did not return", func(r *Records) view { return onePerKind{r} }, onView(replacing), "Load after rewriting"},
		{"a raise past the limit", func(r *Records) view { return raisesWhileBelow{r} }, onView(wrapCount), `, 2, 3) = true, want false`},
		{"a fingerprint of any length", func(r *Records) view { return anyLength{r} }, onView(wrapCount), "RaiseWrapCount of a 0-byte fingerprint = true"},
		{"records shared across namespaces", func(r *Records) view { return oneNamespace{r} }, onView(namespacesApart), "want once each"},
		{"a Load returning every namespace's records", func(r *Records) view { return loadsAll{r} }, onView(namespacesApart), "want only"},
		{"any kind and state written", func(r *Records) view { return anyName{r} }, onView(refusals), "a kind RFC 5 does not name succeeded"},
		{"a sequence read outside the transaction", func(r *Records) view { return seqOutside{r} }, onView(locking), "both claimed one sequence"},
		{"a sequence kept in the view", newSeqInView, sequenceKept, "want the 9223372041149743111 written"},
		{"a listing of the namespaces loaded", func(r *Records) view { return listsLoaded{r} }, listing, "Namespaces(61000000000000000000000000000000)"},
		{"a listing of every store's namespaces", func(r *Records) view { return anyStore{r} }, listing, "Namespaces(62000000000000000000000000000000)"},
		{"a listing of the store index alone", func(r *Records) view { return indexOnly{r} }, deletedListed, "Namespaces(61000000000000000000000000000000) after deleting"},
		{"a listing of deleted namespaces holding only a sequence", func(r *Records) view { return deletedWithSeq{r} }, deletedListed, "Namespaces(61000000000000000000000000000000) after deleting"},
		{"a sequence recorded by a refused Update", func(r *Records) view { return seqOnRefusal{r} }, onView(refusals), "left the sequence at"},
		{"a sequence read untracked", newSeqWritesOnly, onView(locking), "its read of the sequence was not tracked"},
		{"an absent sequence read untracked", func(r *Records) view { return firstRaiseUntracked{r} }, onView(locking), "from no sequence: two Updates each raising the sequence from 0"},
		{"a concurrent Update lost with no error", func(r *Records) view { return dropsConcurrent{r, new(atomic.Int32)} }, onView(conflicting), "want each fn run at least once"},
		{"a conflicting commit dropped with no error", func(r *Records) view { return dropsConflict{r} }, onView(conflicting), "its conflict was dropped"},
		{"a Load past an ended ctx", func(r *Records) view { return loadsPastCancel{r} }, onView(cancelledLoad), "Load with an ended ctx"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := c.row(t.Context(), brokenStore(c.view))
			if got := fmt.Sprint(err); err == nil || !strings.Contains(got, c.want) {
				t.Errorf("%s: row error %q, want one containing %q", c.name, got, c.want)
			}
		})
	}
}

// AddNamespace refuses what the metadata store's PutNamespace refuses: a
// namespace naming no store, and one moved to another store, which keeps its
// first. A Records that lists a namespace under a store its record never
// named fails here.
func TestRecordsAddNamespaceRefusals(t *testing.T) {
	r := NewRecords()
	ns := entity.NamespaceID{1}
	a, b := [16]byte{'a'}, [16]byte{'b'}

	if err := r.AddNamespace(ns, [16]byte{}); err == nil {
		t.Errorf("AddNamespace naming no store = nil, want a refusal")
	}
	if err := r.AddNamespace(ns, a); err != nil {
		t.Fatalf("AddNamespace: %v", err)
	}
	if err := r.AddNamespace(ns, a); err != nil {
		t.Errorf("AddNamespace again under the same store = %v, want nil", err)
	}
	if err := r.AddNamespace(ns, b); err == nil {
		t.Errorf("AddNamespace moving the namespace to another store = nil, want a refusal")
	}
	if got, _ := r.Namespaces(t.Context(), b); len(got) != 0 {
		t.Errorf("Namespaces(b) after the refused move = %v, want none", got)
	}
}

// errRefusedEarly is what refusesBeforeFn answers for its namespace.
var errRefusedEarly = errors.New("Update refused before fn")

// refusesBeforeFn refuses every Update of ns without running fn, a fault on a
// working view.
type refusesBeforeFn struct {
	*Records
	ns entity.NamespaceID
}

func (v refusesBeforeFn) Update(ctx context.Context, ns entity.NamespaceID, fn func(uint64, []record) (uint64, []record, error)) error {
	if ns == v.ns {
		return errRefusedEarly
	}
	return v.Records.Update(ctx, ns, fn)
}

// When one Update of a pair returns without running fn, the other stops
// holding its snapshot open at once, and pair returns that Update's error
// alone, leaving no goroutine behind.
func TestPairReleasesWhenAnUpdateReturnsBeforeFn(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := NewRecords()
	for _, ns := range []entity.NamespaceID{namespace(1), namespace(2)} {
		if err := r.AddNamespace(ns, [16]byte{1}); err != nil {
			t.Fatalf("AddNamespace(%v): %v", ns, err)
		}
	}
	a := record{"data-key", "a", "current", []byte("a")}

	runsA, runsB, err := pair(t.Context(), refusesBeforeFn{r, namespace(2)}, namespace(1), namespace(2), onlyIfNone(a), onlyIfNone(a))
	if !errors.Is(err, errRefusedEarly) {
		t.Errorf("pair with namespace 2 refused: error %v, want it to wrap %v", err, errRefusedEarly)
	}
	if err != nil && strings.Contains(err.Error(), "never took its snapshot") {
		t.Errorf("pair with namespace 2 refused: error %q, want no wait on an Update that ran no fn", err)
	}
	if runsA != 1 || runsB != 0 {
		t.Errorf("pair with namespace 2 refused: fn ran %d and %d times, want 1 and 0", runsA, runsB)
	}
}
