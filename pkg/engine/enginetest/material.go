package enginetest

import "github.com/cubbit/dittofs/pkg/metadata/entity"

// WithoutGates turns off what only policy gates, suspension, pins and health
// gating, and makes eviction as eager as it can be, so a row checks that no
// gate is what keeps it safe (RFC 8 §3.2). New refuses it by name, before any
// component's refusal, until the fixture has the gates' switch.
func WithoutGates() Option {
	return func(f *Fixture) {
		f.t.Helper()
		f.t.Fatal(refuse("the gates' switch"))
	}
}

// CrashAll is Crash, except that the restart's Start is handed every share
// the fixture had bound, the second included, so whatever start resumes on
// either runs in Start rather than at a later Bind. It refuses by name until
// the fixture's restart binds every share.
func (f *Fixture) CrashAll() {
	f.t.Helper()
	f.t.Fatal(refuse("the restart of every bound share"))
}

// DestroyDataKey destroys namespace ns's current data key at the key
// provider and marks its key record destroyed, and waits for nothing the
// engine does about it. It refuses by name until the fixture composes the
// chain's key provider.
func (f *Fixture) DestroyDataKey(ns entity.NamespaceID) {
	f.t.Helper()
	f.t.Fatal(refuse("the destruction of a data key"))
}

// DestroyMasterKey destroys the master key wrapping every data key at the
// key provider. It refuses by name until the fixture composes the chain's
// key provider.
func (f *Fixture) DestroyMasterKey() {
	f.t.Helper()
	f.t.Fatal(refuse("the destruction of the master key"))
}

// MarkRecordDestroyed marks the key record of namespace ns's current
// material destroyed, the key itself kept, as an operator's declared loss
// does. It refuses by name until the fixture composes the chain's key
// records.
func (f *Fixture) MarkRecordDestroyed(ns entity.NamespaceID) {
	f.t.Helper()
	f.t.Fatal(refuse("the destroyed mark of a key record"))
}

// DestroyCurrent destroys namespace ns's current material and installs no
// replacement. It refuses by name until the fixture composes the chain's key
// provider.
func (f *Fixture) DestroyCurrent(ns entity.NamespaceID) {
	f.t.Helper()
	f.t.Fatal(refuse("the destruction of the current material"))
}

// HoldBetweenPinAndCommit holds the next offload attempt after it pinned its
// material and before its commit transaction, until release is called;
// entered is closed once the attempt reaches the hold. It refuses by name
// until the fixture composes the offload pass.
func (f *Fixture) HoldBetweenPinAndCommit() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold between an attempt's pin and its commit"))
	return nil, nil
}

// HoldBetweenCommitAndMark holds the next offload attempt after its commit
// transaction and before its Mark, until release is called; entered is
// closed once the attempt reaches the hold. It refuses by name until the
// fixture composes the offload pass.
func (f *Fixture) HoldBetweenCommitAndMark() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold between an attempt's commit and its mark"))
	return nil, nil
}
