package kvtest

import (
	"context"

	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// Limited is a kv.KV over another that reports lim as its limits and holds
// every Update to its Key, Value, TxnBytes and TxnEntries as kv.Txn's
// contract says: the call that would take a transaction past them gets
// kv.ErrTooLarge. A test lowers a backend's limits with it to limits the
// backend itself cannot be configured to; TestLimited runs the suite over it.
// Age is the inner store's to enforce, so lim's Age should be the inner
// store's, and its other limits no larger.
type Limited struct {
	kv.KV
	lim kv.TxnLimits
}

// NewLimited is Limited over inner, reporting and enforcing lim.
func NewLimited(inner kv.KV, lim kv.TxnLimits) Limited { return Limited{KV: inner, lim: lim} }

func (l Limited) Limits() kv.TxnLimits { return l.lim }

func (l Limited) Update(ctx context.Context, fn func(kv.Txn) error) error {
	return l.KV.Update(ctx, func(t kv.Txn) error {
		return fn(&limitedTxn{Txn: t, lim: l.lim})
	})
}

// limitedTxn charges each call what kv.TxnLimits counts: a Set its key and
// value bytes and an entry, a Delete its key bytes and an entry, and a Get,
// GetMany, Guard or GuardRange each key's or prefix's bytes, its conflict
// range.
type limitedTxn struct {
	kv.Txn
	lim            kv.TxnLimits
	bytes, entries int
}

// track charges n bytes of conflict range, refusing them past TxnBytes.
func (t *limitedTxn) track(n int) error {
	if t.bytes+n > t.lim.TxnBytes {
		return kv.ErrTooLarge
	}
	t.bytes += n
	return nil
}

// write charges a Set or a Delete, refusing it past any limit.
func (t *limitedTxn) write(key, value []byte) error {
	l := t.lim
	if len(key) > l.Key || len(value) > l.Value ||
		(l.TxnEntries > 0 && t.entries+1 > l.TxnEntries) || t.bytes+len(key)+len(value) > l.TxnBytes {
		return kv.ErrTooLarge
	}
	t.entries++
	t.bytes += len(key) + len(value)
	return nil
}

func (t *limitedTxn) Get(key []byte) ([]byte, error) {
	if err := t.track(len(key)); err != nil {
		return nil, err
	}
	return t.Txn.Get(key)
}

func (t *limitedTxn) GetMany(keys [][]byte) ([][]byte, error) {
	for _, k := range keys {
		if err := t.track(len(k)); err != nil {
			return nil, err
		}
	}
	return t.Txn.GetMany(keys)
}

func (t *limitedTxn) Guard(key []byte) error {
	if err := t.track(len(key)); err != nil {
		return err
	}
	return t.Txn.Guard(key)
}

func (t *limitedTxn) GuardRange(prefix []byte) error {
	if err := t.track(len(prefix)); err != nil {
		return err
	}
	return t.Txn.GuardRange(prefix)
}

func (t *limitedTxn) Set(key, value []byte) error {
	if err := t.write(key, value); err != nil {
		return err
	}
	return t.Txn.Set(key, value)
}

func (t *limitedTxn) Delete(key []byte) error {
	if err := t.write(key, nil); err != nil {
		return err
	}
	return t.Txn.Delete(key)
}
