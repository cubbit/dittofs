package kv

import (
	"context"
	"errors"
	"time"
)

// Call is a backend call a transaction waits on, as Observed times it. Set,
// Delete, Guard and GuardRange are not calls: a backend buffers them until
// the commit, which is.
type Call uint8

const (
	CallGet Call = iota
	CallGetMany
	CallScan
	CallBefore
	CallVersions
	CallCommit
	NumCalls // the number of calls, not a call
)

var callNames = [NumCalls]string{"get", "get_many", "scan", "before", "versions", "commit"}

// String is the call's metric label.
func (c Call) String() string { return callNames[c] }

// Observer is told what an Observed KV's transactions did. Every method is
// called from the transaction's goroutine, so they must not block.
type Observer interface {
	// Begin is one Update starting, before the backend is called; its Done
	// follows once it returns.
	Begin()
	// Call is one backend call's duration. A Scan's excludes the time the
	// caller spent between records.
	Call(c Call, d time.Duration)
	// Done is one View or Update, once it returns.
	Done(d Done)
}

// Done is what one View or Update did. Counts, Bytes and Kind are its last
// attempt's.
type Done struct {
	Update bool
	Counts Counts
	// Bytes is what the last attempt counted toward TxnLimits.TxnBytes: zero
	// for a View, which has no such limit.
	Bytes int
	// Kind is the first byte of the first key the last attempt wrote, or read
	// when it wrote none, plus one; zero when it touched none.
	Kind int
	// Attempts is how many times fn ran, and Conflicts how many of those
	// ended in a conflict: each attempt that was retried, and the last when
	// the call returned one.
	Attempts, Conflicts int
	// Err is what the call returned.
	Err error
	// Failed is whether Err is the backend's rather than fn's: the call
	// returned an error fn did not, or fn returned one after a read call of
	// its last attempt answered the backend's, and its caller did not cancel
	// it.
	Failed bool
}

// Observed wraps a KV and reports each transaction to Observer: the time of
// each read call and of the commit, and once the call returns, what its last
// attempt touched and how often it conflicted.
//
// ponytail: an attempt is counted when fn runs. A backend that retries
// before running fn, as fdbkv does when its read version is too old or when
// it reads back the mark of a commit whose outcome was unknown, retries
// uncounted, and the commit's time then spans those attempts. Have the
// backend report its attempts when a FoundationDB deployment needs its
// conflict rate exact.
type Observed struct {
	KV
	Observer Observer
}

// observedTxn is one observed call's state, in one allocation: the tally,
// the wrapper fn sees, and the attempts.
type observedTxn struct {
	last     tally
	txn      countingTxn
	reader   countingReader
	fn       func(Txn) error
	fnErr    error // what fn last returned
	attempts int
	ended    time.Time // when the last attempt's fn returned nil, so its commit began
}

func (x *observedTxn) attempt(t Txn) error {
	x.attempts++
	x.last, x.ended = tally{obs: x.last.obs}, time.Time{}
	x.txn = countingTxn{Txn: t, c: &x.last}
	err := x.fn(&x.txn)
	x.fnErr = err
	if err == nil {
		x.ended = time.Now()
	}
	return err
}

// failed is whether err, what the call returned, is the backend's. A backend
// may wrap fn's error, so an error that wraps it is fn's unless one of the
// last attempt's reads failed. A call its caller cancelled has not failed,
// whatever the backend answered: FoundationDB answers a cancelled transaction
// as a deadline.
func (x *observedTxn) failed(ctx context.Context, err error) bool {
	return err != nil && !errors.Is(ctx.Err(), context.Canceled) && (x.last.failed || !errors.Is(err, x.fnErr))
}

// conflicts is how many attempts ended in a conflict, for a call that
// returned err.
func (x *observedTxn) conflicts(err error) int {
	n := max(x.attempts-1, 0)
	if errors.Is(err, ErrConflict) {
		n++
	}
	return n
}

func (o *Observed) Update(ctx context.Context, fn func(Txn) error) error {
	x := &observedTxn{last: tally{obs: o.Observer}, fn: fn}
	o.Observer.Begin()
	ended := false
	defer func() {
		// A panic out of fn, which a caller may recover, still ends the
		// update, or the observer counts it outstanding for good.
		if !ended {
			o.Observer.Done(Done{Update: true, Attempts: x.attempts})
		}
	}()
	err := o.KV.Update(ctx, x.attempt)
	ended = true
	if !x.ended.IsZero() {
		o.Observer.Call(CallCommit, time.Since(x.ended))
	}
	kind := x.last.writeKind
	if kind == 0 {
		kind = x.last.readKind
	}
	o.Observer.Done(Done{Update: true, Counts: x.last.Counts, Bytes: x.last.bytes, Kind: kind,
		Attempts: x.attempts, Conflicts: x.conflicts(err), Err: err, Failed: x.failed(ctx, err)})
	return err
}

func (o *Observed) View(ctx context.Context, fn func(Reader) error) error {
	x := &observedTxn{last: tally{obs: o.Observer}}
	err := o.KV.View(ctx, func(r Reader) error {
		x.attempts++
		x.last = tally{obs: o.Observer}
		x.reader = countingReader{Reader: r, c: &x.last}
		x.fnErr = fn(&x.reader)
		return x.fnErr
	})
	o.Observer.Done(Done{Counts: x.last.Counts, Kind: x.last.readKind,
		Attempts: x.attempts, Conflicts: x.conflicts(err), Err: err, Failed: x.failed(ctx, err)})
	return err
}
