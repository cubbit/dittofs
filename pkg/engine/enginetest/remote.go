package enginetest

import "github.com/cubbit/dittofs/pkg/sim"

// FaultRemote makes the remote store the syncer option composes consult s
// before every put, get and delete, as the store's fault wrapper applies it:
// the op is "put", "get" or "delete" and the key the object's name, so a
// rule holds, fails, corrupts or denies one by operation and name. It is the
// remote store's counterpart of FaultStore, and refuses by name until the
// fixture composes the remote store under its fault wrapper.
func (f *Fixture) FaultRemote(s sim.Fault) {
	f.t.Helper()
	f.t.Fatal(refuse("the remote store's fault wrapper"))
}

// DeleteRemote deletes the object name from the remote store the syncer
// option composes, as a delete issued earlier and delayed in flight lands. It
// refuses by name until the fixture composes the remote store.
func (f *Fixture) DeleteRemote(name string) error {
	f.t.Helper()
	f.t.Fatal(refuse("the remote store"))
	return nil
}
