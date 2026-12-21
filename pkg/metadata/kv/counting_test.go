package kv_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/sim"
)

func TestCountingFlagsGuardOnlyUpdates(t *testing.T) {
	s, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	c := &kv.Counting{KV: s}
	ctx := context.Background()
	if err := c.Update(ctx, func(tx kv.Txn) error { return tx.Guard([]byte("k")) }); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, func(tx kv.Txn) error {
		if err := tx.GuardRange([]byte("p/")); err != nil {
			return err
		}
		return tx.Set([]byte("k"), []byte("v"))
	}); err != nil {
		t.Fatal(err)
	}
	if got := c.Take(); got.GuardOnly != 1 || got.Guards != 1 || got.RangeGuards != 1 || got.Sets != 1 {
		t.Fatalf("counts %+v, want one guard-only Update of two", got)
	}
}

// TakeUpdates counts the Updates, not the Views, and the most keys one of
// them set or deleted, and resets both.
func TestCountingCountsUpdatesAndTheMostKeysOneWrote(t *testing.T) {
	s, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()

	c := &kv.Counting{KV: s}
	ctx := context.Background()
	write := func(sets, deletes []string) func(kv.Txn) error {
		return func(tx kv.Txn) error {
			for _, k := range sets {
				if err := tx.Set([]byte(k), []byte("v")); err != nil {
					return err
				}
			}

			for _, k := range deletes {
				if err := tx.Delete([]byte(k)); err != nil {
					return err
				}
			}

			return nil
		}
	}

	for _, fn := range []func(kv.Txn) error{
		write([]string{"a", "b"}, []string{"c", "d"}),
		write([]string{"e", "f", "g"}, nil),
	} {
		if err := c.Update(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}

	if err := c.View(ctx, func(r kv.Reader) error {
		_, err := r.Get([]byte("a"))

		return err
	}); err != nil {
		t.Fatal(err)
	}

	want := kv.UpdateCounts{
		Updates:    2,
		MostWrites: 4,
	}

	if got := c.TakeUpdates(); got != want {
		t.Errorf("TakeUpdates() = %+v, want %+v", got, want)
	}

	if got := c.TakeUpdates(); got != (kv.UpdateCounts{}) {
		t.Errorf("TakeUpdates() after a take = %+v, want zero", got)
	}
}

// TakeReads counts each read call once, however many keys a GetMany names,
// and resets.
func TestCountingCountsReadCalls(t *testing.T) {
	s, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	c := &kv.Counting{KV: s}
	if err := c.Update(context.Background(), func(tx kv.Txn) error {
		if _, err := tx.GetMany([][]byte{[]byte("a"), []byte("b"), []byte("c")}); err != nil {
			return err
		}
		if _, err := tx.Get([]byte("a")); err != nil && err != kv.ErrNotFound {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := c.TakeReads(); got != 2 {
		t.Errorf("read calls for a GetMany of three keys and a Get: %d, want 2", got)
	}
	if got := c.TakeReads(); got != 0 {
		t.Errorf("read calls after TakeReads: %d, want 0", got)
	}
}

// lastDone is an Observer keeping the last transaction's report.
type lastDone struct{ done kv.Done }

func (*lastDone) Begin()                      {}
func (*lastDone) Call(kv.Call, time.Duration) {}
func (l *lastDone) Done(d kv.Done)            { l.done = d }

// A View retried after a conflict counts its last attempt's reads alone, and
// reports the retry and the conflict.
func TestRetriedViewCountsItsLastAttempt(t *testing.T) {
	s, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	obs := &lastDone{}
	c := &kv.Counting{KV: &kv.Observed{KV: s, Observer: obs}}
	runs := 0
	if err := c.View(context.Background(), func(r kv.Reader) error {
		if _, err := r.Get([]byte("a")); err != kv.ErrNotFound {
			return err
		}
		if runs++; runs == 1 {
			return kv.ErrConflict
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := c.Take().Gets; got != 1 {
		t.Errorf("Counting counted %d Gets, want the last attempt's 1", got)
	}
	if d := obs.done; d.Counts.Gets != 1 || d.Attempts != 2 || d.Conflicts != 1 {
		t.Errorf("Observed reported %d Gets, %d attempts and %d conflicts, want 1, 2 and 1", d.Counts.Gets, d.Attempts, d.Conflicts)
	}
}

// A call, an update or a view, its caller cancelled has not failed, whatever
// the backend answered, while one its caller's deadline cut has: FoundationDB
// answers both as a deadline, a transaction it cancelled once the caller's
// context was done.
func TestObservedLeavesACancelledCallUnfailed(t *testing.T) {
	s, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	faults := kvtest.NewFaultKV(s)
	obs := &lastDone{}
	o := &kv.Observed{KV: faults, Observer: obs}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	late, stop := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer stop()
	asDeadline := fmt.Errorf("%w: %w", context.DeadlineExceeded, errors.New("transaction_cancelled"))
	sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: kvtest.OpUpdate, Key: "*", Action: sim.FaultAction{Err: asDeadline}},
		sim.Rule{Op: kvtest.OpView, Key: "*", Action: sim.FaultAction{Err: asDeadline}})
	if err != nil {
		t.Fatal(err)
	}
	faults.SetFault(sched)
	for _, c := range []struct {
		name string
		ctx  context.Context
		view bool
		want bool
	}{
		{"an update its caller cancelled", cancelled, false, false},
		{"an update its caller's deadline cut", late, false, true},
		{"a view its caller cancelled", cancelled, true, false},
		{"a view its caller's deadline cut", late, true, true},
	} {
		var err error
		if c.view {
			err = o.View(c.ctx, func(kv.Reader) error { return nil })
		} else {
			err = o.Update(c.ctx, func(kv.Txn) error { return nil })
		}
		if d := obs.done; d.Failed != c.want || !errors.Is(d.Err, err) {
			t.Errorf("%s: Done reported Failed %v with %v, want Failed %v with the call's %v", c.name, d.Failed, d.Err, c.want, err)
		}
	}
}

// Observed reports a call's error as the backend's only when fn did not
// return it, or fn returned it after one of its reads answered the backend's
// error: fn's own error, and a read's ErrNotFound it passes on, are fn's.
func TestObservedTellsTheBackendsFailureFromFns(t *testing.T) {
	s, err := badgerkv.Open(badgerkv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	faults := kvtest.NewFaultKV(s)
	obs := &lastDone{}
	o := &kv.Observed{KV: faults, Observer: obs}
	ctx := context.Background()
	own, injected := errors.New("fn's own error"), errors.New("injected store failure")
	read := func(r kv.Reader) error {
		_, err := r.Get([]byte("missing"))
		return err
	}
	for _, c := range []struct {
		name string
		op   string // the op the injected failure is on; "" injects none
		call func() error
		want bool
	}{
		{"an update returning fn's own error", "", func() error { return o.Update(ctx, func(kv.Txn) error { return own }) }, false},
		{"a view passing on a read's ErrNotFound", "", func() error { return o.View(ctx, read) }, false},
		{"an update the backend fails", kvtest.OpUpdate, func() error { return o.Update(ctx, func(kv.Txn) error { return nil }) }, true},
		{"a view the backend fails", kvtest.OpView, func() error { return o.View(ctx, read) }, true},
		{"a failed read fn wraps", kvtest.OpGet, func() error {
			return o.View(ctx, func(r kv.Reader) error { return fmt.Errorf("lookup: %w", read(r)) })
		}, true},
		{"a failed read fn handles", kvtest.OpGet, func() error {
			return o.View(ctx, func(r kv.Reader) error { _ = read(r); return nil })
		}, false},
		{"a failed read an update's fn wraps", kvtest.OpGet, func() error {
			return o.Update(ctx, func(tx kv.Txn) error { return fmt.Errorf("lookup: %w", read(tx)) })
		}, true},
		{"a failed scan fn wraps", kvtest.OpScan, func() error {
			return o.View(ctx, func(r kv.Reader) error {
				for _, err := range r.Scan([]byte("p"), nil) {
					if err != nil {
						return fmt.Errorf("listing: %w", err)
					}
				}
				return nil
			})
		}, true},
	} {
		var fault sim.Fault
		if c.op != "" {
			sched, err := sim.NewSchedule(1, nil, sim.Rule{Op: c.op, Key: "*", Action: sim.FaultAction{Err: injected}})
			if err != nil {
				t.Fatal(err)
			}
			fault = sched
		}
		faults.SetFault(fault)
		err := c.call()
		if d := obs.done; d.Failed != c.want || !errors.Is(d.Err, err) {
			t.Errorf("%s: Done reported Failed %v with %v, want Failed %v with the call's %v", c.name, d.Failed, d.Err, c.want, err)
		}
	}
}
