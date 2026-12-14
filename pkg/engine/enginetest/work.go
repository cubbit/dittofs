package enginetest

import (
	"bytes"
	"context"
	"errors"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
)

// BlockNextRun makes the next Run the engine's work scheduler dispatches for
// source's items of shard ignore its ctx and block until release is called,
// keeping its slot; a row calls it once per slot it holds. The test's cleanup
// should call release, so a row that fails first leaves no run blocked. It
// refuses by name until the engine runs its sources on the work scheduler.
func (f *Fixture) BlockNextRun(source string, shard entity.ShardID) (release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the engine's work queue"))
	return nil
}

// Liveness is the watchdog's verdict over the engine's work scheduler loops
// (RFC 25 §3.5), as the node's liveness probe reads it, on the fixture's
// clock: nil while every loop turns, else the error naming the loop that
// did not. It refuses by name until the fixture runs the scheduler under a
// watchdog.
func (f *Fixture) Liveness() error {
	f.t.Helper()
	f.t.Fatal(refuse("the work scheduler's watchdog"))
	return nil
}

// SalvageTo sets the engine's salvage.path to dir, live, so the next export
// of a stranded tag writes there, and a retried one too. It refuses by name
// until the engine exports stranded tags.
func (f *Fixture) SalvageTo(dir string) {
	f.t.Helper()
	f.t.Fatal(refuse("the salvage export"))
}

// LeaveTag writes n bytes on the real journal under tag, which no share
// record names, so the next restart finds the tag stranded. It refuses by
// name until the engine exports stranded tags.
func (f *Fixture) LeaveTag(tag journal.ShareTag, n int64) {
	f.t.Helper()
	f.t.Fatal(refuse("the stranded tag"))
}

// PutRecord writes value at key in the fixture's store, under no
// transaction of the engine's, as a record a bug or a bit flip left behind
// would be; restore puts back what key held before, or deletes it if it held
// nothing. The test's cleanup restores it too, so the fixture's close never
// meets it.
func (f *Fixture) PutRecord(key, value []byte) (restore func()) {
	f.t.Helper()

	var old []byte
	err := f.kv.Update(f.t.Context(), func(tx kv.Txn) error {
		v, err := tx.Get(key)
		switch {
		case errors.Is(err, kv.ErrNotFound):
			old = nil
		case err != nil:
			return err
		default:
			old = bytes.Clone(v) // the store may reuse v once the transaction ends
		}
		return tx.Set(key, value)
	})
	if err != nil {
		f.t.Fatalf("fixture: put the record at %x: %v", key, err)
	}

	done := false
	restore = func() {
		f.t.Helper()
		if done {
			return
		}
		done = true
		// Not the test's context: the cleanup runs once it is cancelled.
		if err := f.kv.Update(context.WithoutCancel(f.t.Context()), func(tx kv.Txn) error {
			if old == nil {
				return tx.Delete(key)
			}
			return tx.Set(key, old)
		}); err != nil {
			f.t.Errorf("fixture: restore the record at %x: %v", key, err)
		}
	}
	f.t.Cleanup(restore)

	return restore
}
