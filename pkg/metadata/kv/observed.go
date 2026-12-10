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

// Observer is told what an Observed KV's transactions did. Both methods are
// called from the transaction's goroutine, so they must not block.
type Observer interface {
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
}

// Observed wraps a KV and reports each transaction to Observer: the time of
// each read call and of the commit, and once the call returns, what its last
// attempt touched and how often it conflicted.
type Observed struct {
	KV
	Observer Observer
}

func (o *Observed) Update(ctx context.Context, fn func(Txn) error) error {
	var last tally
	attempts := 0
	var ended time.Time // when the last attempt's fn returned nil, so its commit began
	err := o.KV.Update(ctx, func(t Txn) error {
		attempts++
		last, ended = tally{obs: o.Observer}, time.Time{}
		err := fn(&countingTxn{Txn: t, c: &last})
		if err == nil {
			ended = time.Now()
		}
		return err
	})
	if !ended.IsZero() {
		o.Observer.Call(CallCommit, time.Since(ended))
	}
	conflicts := max(attempts-1, 0)
	if errors.Is(err, ErrConflict) {
		conflicts++
	}
	kind := last.writeKind
	if kind == 0 {
		kind = last.readKind
	}
	o.Observer.Done(Done{Update: true, Counts: last.Counts, Bytes: last.bytes, Kind: kind,
		Attempts: attempts, Conflicts: conflicts, Err: err})
	return err
}

func (o *Observed) View(ctx context.Context, fn func(Reader) error) error {
	last := tally{obs: o.Observer}
	attempts := 0
	err := o.KV.View(ctx, func(r Reader) error {
		attempts++
		return fn(&countingReader{Reader: r, c: &last})
	})
	o.Observer.Done(Done{Counts: last.Counts, Kind: last.readKind, Attempts: attempts, Err: err})
	return err
}
