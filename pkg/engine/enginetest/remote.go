package enginetest

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
)

// Remote is the remote store the fixture's share names, as the syncer option
// composes it: RFC 4's in-memory store under its fault wrapper, so a row
// injects a rule and an effect (Fail, Lose, Cut, Flip, Hold) on a put or a
// get by name, deletes through the store's own Delete, and reads what it
// holds through List and Get. It refuses by name in a fixture that did not
// ask for the syncer.
func (f *Fixture) Remote() *memory.Wrapper {
	f.t.Helper()
	if f.remote.w == nil {
		f.t.Fatal(refuse("the remote store"))
	}
	return f.remote.w
}

// FlowHealth is the share's syncer flow's Health(d) (RFC 3 §2.8), the store's
// own state in direction d as the engine reads it: nil while healthy, else
// the cause. It refuses by name in a fixture that did not ask for the
// syncer, and fails the test while the running engine holds no flow on the
// share's store.
func (f *Fixture) FlowHealth(d remote.Direction) error {
	f.t.Helper()
	if f.remote.sy == nil {
		f.t.Fatal(refuse("the share's syncer flow"))
	}
	f.remote.mu.Lock()
	fl := f.remote.flows[f.Share.Store]
	f.remote.mu.Unlock()
	if fl == nil {
		f.t.Fatalf("fixture: the running engine opened no flow on store %d", f.Share.Store)
	}
	return fl.Health(d)
}

// BlockRecords reports whether the store holds a put intent for block name in
// the share's namespace, and whether it holds a block record for it, live or
// retired, read from the store's keys.
func (f *Fixture) BlockRecords(name entity.BlockName) (intent, block bool) {
	f.t.Helper()

	ns := f.Share.Namespace
	has := func(r kv.Reader, kind byte) bool {
		_, err := r.Get(keys.ID(keys.ID([]byte{kind}, ns[:]), name[:]))
		if err != nil && !errors.Is(err, kv.ErrNotFound) {
			f.t.Fatalf("fixture: read the records of block %v: %v", name, err)
		}
		return err == nil
	}
	if err := f.kv.View(f.t.Context(), func(r kv.Reader) error {
		intent, block = has(r, keys.KindI), has(r, keys.KindB)
		return nil
	}); err != nil {
		f.t.Fatalf("fixture: read the records of block %v: %v", name, err)
	}

	return intent, block
}
