package enginetest

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// WithDevices runs the fixture over n journal devices, one journal each. The
// fixture's own share stays on the first device, Dir, which every per-device
// control (Seam, RefuseOpens, FailReads, Reinit) acts on, and the second
// share is bound to the second device, which DeviceOf names. A count of one
// is the fixture as it is; above one New refuses it by name, opening
// nothing, until the fixture runs a second device.
func WithDevices(n int) Option {
	return func(f *Fixture) {
		if n > 1 {
			f.t.Helper()
			f.t.Fatal(refuse("a second journal device"))
		}
	}
}

// DeviceOf is the directory of the journal device share s is bound to. It
// refuses by name until the fixture runs a second device.
func (f *Fixture) DeviceOf(s entity.ShareID) string {
	f.t.Helper()
	f.t.Fatal(refuse("a second journal device"))
	return ""
}

// AcknowledgeLoss is the operator's acknowledgement that the journal of
// device dir is lost: the store's record bound to the lost journal's
// identity, so the next open of dir serves its shares over a new journal
// rather than refusing them. It answers the store's refusal as its error,
// and refuses by name until the fixture records the acknowledgement.
func (f *Fixture) AcknowledgeLoss(dir string) error {
	return errors.New(refuse("the lost-journal acknowledgement"))
}

// AcknowledgeRange is the operator's acknowledgement that n bytes at off of
// segment, the name the journal's journal_range_unreadable condition gives,
// on device dir are lost, so the retried open drops them as lost rather than
// waiting for them to read. It refuses by name until the fixture records the
// acknowledgement.
func (f *Fixture) AcknowledgeRange(dir, segment string, off, n int64) error {
	return errors.New(refuse("the unread range's acknowledgement"))
}

// ReopenOwingReconcile stops the process and starts a new one over a journal
// that owes the metadata reconcile (RFC 8 §2.5), as a restore of the store
// underneath it leaves it, Start handed the shares a restart hands it. It
// refuses by name until the fixture can leave a journal owing a reconcile.
func (f *Fixture) ReopenOwingReconcile() {
	f.t.Helper()
	f.t.Fatal(refuse("a journal owing a reconcile"))
}

// HoldNextVisit holds the next visit of file id, the metadata reconcile's or
// the reseed's, once it begins, until release is called; entered is closed
// once the visit reaches the hold. It refuses as ReopenOwingReconcile does, the
// control it is built with, so a row arming it first meets the same check.
func (f *Fixture) HoldNextVisit(id entity.FileID) (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("a journal owing a reconcile"))
	return nil, nil
}

// HoldReconcileAfterMarkCheck holds the reconcile at the end of a share's
// visit, right after it took the lock under which it finds the share's mark
// set and before it releases it, until release is called; entered is closed
// once it reaches the hold. It refuses by name until the fixture can reopen
// a journal owing a reconcile.
func (f *Fixture) HoldReconcileAfterMarkCheck() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("a journal owing a reconcile"))
	return nil, nil
}

// HoldReconcileBeforeClose holds the reconcile at the end of a share's
// visit, between its release of the lock and its Close of the share's
// handle, until release is called; entered is closed once it reaches the
// hold. It refuses by name until the fixture can reopen a journal owing a
// reconcile.
func (f *Fixture) HoldReconcileBeforeClose() (entered <-chan struct{}, release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("a journal owing a reconcile"))
	return nil, nil
}

// ImportRef writes a committed ref for the first chunk of file id in share,
// at journal version counter version of the share's epoch, as an import of
// the share's content from elsewhere would, so the ref's version is above any
// the journal issued. It refuses by name until the fixture composes Refs.
func (f *Fixture) ImportRef(share entity.ShareID, id entity.FileID, version uint64) {
	f.t.Helper()
	f.t.Fatal(refuse("the import of a ref"))
}

// DropRefs deletes every committed ref record of file id from the store,
// behind the engine and the journal, so a restart finds offloaded bits no ref
// justifies. It refuses by name until the fixture composes Refs.
func (f *Fixture) DropRefs(id entity.FileID) {
	f.t.Helper()
	f.t.Fatal(refuse("the deletion of a file's refs"))
}
