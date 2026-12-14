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

// DestroyDataKey destroys namespace ns's current data key at the key
// provider, marks its key record destroyed, and installs a fresh data key as
// the namespace's current material, so a re-offer has material to run
// under. It returns once the destroy is recorded and waits for nothing the
// engine does about it: the engine's notice then unmarks, on its own, the
// extents whose blocks the destroyed key covers, which a row waits on
// through the journal's bits. It refuses by name until the fixture composes
// the chain's key provider.
func (f *Fixture) DestroyDataKey(ns entity.NamespaceID) {
	f.t.Helper()
	f.t.Fatal(refuse("the destruction of a data key"))
}

// DestroyMasterKey destroys the master key wrapping every data key at the
// key provider, and installs no replacement. It refuses by name until the
// fixture composes the chain's key provider.
func (f *Fixture) DestroyMasterKey() {
	f.t.Helper()
	f.t.Fatal(refuse("the destruction of the master key"))
}

// MarkRecordDestroyed marks the key record of namespace ns's current
// material destroyed, the key itself kept, as an operator's declared loss
// does, and installs a fresh data key as the namespace's current material,
// so a re-offer has material to run under. It refuses by name until the
// fixture composes the chain's key records.
func (f *Fixture) MarkRecordDestroyed(ns entity.NamespaceID) {
	f.t.Helper()
	f.t.Fatal(refuse("the destroyed mark of a key record"))
}

// DestroyCurrent destroys namespace ns's current material and, unlike
// DestroyDataKey, installs no replacement: the namespace has no current
// material after it. It refuses by name until the fixture composes the
// chain's key provider.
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
// closed once the attempt reaches the hold. The hold holds no lock a destroy
// notice's Unmark takes, so a destroy made while it holds can unmark. It
// refuses by name until the fixture composes the offload pass.
func (f *Fixture) HoldBetweenCommitAndMark() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold between an attempt's commit and its mark"))
	return nil, nil
}

// HoldNextUnmark holds the engine's next Unmark, the one a destroy notice
// makes of the extents the destroyed material covered, before it reaches the
// journal, until release is called; entered is closed once the Unmark
// reaches the hold. The hold also ends when the engine's context does, so a
// Crash under it stops the old engine at once; a crash while it holds leaves
// the bits set for the restart's reseed. It refuses by name until the fixture can hold the
// notice's Unmark.
func (f *Fixture) HoldNextUnmark() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the hold of a destroy notice's unmark"))
	return nil, nil
}
