package vfs

import (
	"errors"
	"fmt"
	"syscall"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// storeCodes is the service's error for each store error code a call can
// meet.
//
// decision: the store's ErrNotSupported and ErrDeadlock are not mapped, so
// either answers ErrUnavailable, a retry, though each is a final answer: the
// service has no error that means either, and no call meets one yet. Map
// each to its own error once the service has one and a call can meet it.
var storeCodes = map[merrs.ErrorCode]error{
	merrs.ErrNotFound:          vfs.ErrNotFound,
	merrs.ErrAccessDenied:      vfs.ErrAccess,
	merrs.ErrAuthRequired:      vfs.ErrAccess,
	merrs.ErrPermissionDenied:  vfs.ErrPerm,
	merrs.ErrPrivilegeRequired: vfs.ErrPerm,
	merrs.ErrAlreadyExists:     vfs.ErrExist,
	merrs.ErrNotEmpty:          vfs.ErrNotEmpty,
	merrs.ErrIsDirectory:       vfs.ErrIsDir,
	merrs.ErrNotDirectory:      vfs.ErrNotDir,
	merrs.ErrInvalidArgument:   vfs.ErrInvalid,
	merrs.ErrNameTooLong:       vfs.ErrNameTooLong,
	merrs.ErrNoSpace:           vfs.ErrNoSpace,
	merrs.ErrQuotaExceeded:     vfs.ErrQuota,
	merrs.ErrReadOnly:          vfs.ErrReadOnly,
	merrs.ErrInvalidHandle:     vfs.ErrStale,
	merrs.ErrStaleHandle:       vfs.ErrStale,
	merrs.ErrLocked:            vfs.ErrLocked,
	merrs.ErrLockConflict:      vfs.ErrLocked,
	merrs.ErrGracePeriod:       vfs.ErrGrace,
	merrs.ErrConflict:          &vfs.Delay{Cause: vfs.DelayConflict},
	merrs.ErrCrossShare:        &vfs.CrossError{Kind: vfs.CrossShare},
}

// storeErr is the service's error for an error a call met below it, the
// cause kept in its text. One of the service's own passes unchanged, and
// anything the service does not name is ErrUnavailable: the store failed,
// not the call.
//
// decision: the store's ErrDelay is always DelayFrozen, though the store
// also answers it for an extent a running clone still writes, which is
// DelayClone: both are the same bare sentinel, so nothing here tells them
// apart. Both are retried, so only the cause a client logs is wrong.
// Overturned by the store answering the clone's refusal with its own error.
func storeErr(err error) error {
	var se *merrs.StoreError
	switch {
	case err == nil || neutral(err):
		return err
	case errors.Is(err, merrs.ErrInDoubt): // it may have committed, whatever it met after: not a call to run again, nor one refused
		return fmt.Errorf("%w: %v", vfs.ErrUnavailable, err)
	// decision: a handle the store places in another share than the call's is
	// answered stale, not kept apart as the store keeps it, so a client drops
	// the handle and looks the name up again. The service refuses a rename or
	// link across shares as CrossShare before the store (same, in names.go),
	// and admission takes the share from the handle, so the store meets one
	// only when a handle outlived its share's binding. Withdraw it if a caller
	// can reach the store with a share it chose apart from the handle.
	case errors.Is(err, entity.ErrStale), errors.Is(err, entity.ErrWrongShare):
		return fmt.Errorf("%w: %v", vfs.ErrStale, err)
	case errors.Is(err, entity.ErrInvalidName):
		return fmt.Errorf("%w: %v", &vfs.InvalidError{Cause: vfs.BadName}, err)
	case errors.Is(err, entity.ErrInvalidACL):
		return fmt.Errorf("%w: %v", vfs.ErrInvalid, err)
	case errors.Is(err, entity.ErrNameTooLong):
		return fmt.Errorf("%w: %v", vfs.ErrNameTooLong, err)
	case errors.Is(err, entity.ErrXattrTooBig):
		return fmt.Errorf("%w: %v", &vfs.InvalidError{Cause: vfs.TooBig}, err)
	case errors.Is(err, entity.ErrCrossProject):
		return &vfs.CrossError{Kind: vfs.CrossProject}
	case errors.Is(err, entity.ErrDelay):
		return &vfs.Delay{Cause: vfs.DelayFrozen}
	case errors.Is(err, merrs.ErrTxnConflict): // still in conflict at the call's deadline, with nothing committed
		return fmt.Errorf("%w: %v", &vfs.Delay{Cause: vfs.DelayConflict}, err)
	case errors.Is(err, entity.ErrInconsistent), errors.Is(err, metadata.ErrInconsistent):
		return fmt.Errorf("%w: %v", vfs.ErrInconsistent, err)
	case errors.Is(err, syscall.ENOSPC): // the store's device is full
		return fmt.Errorf("%w: %v", vfs.ErrNoSpace, err)
	case errors.Is(err, entity.ErrReadOnlyMarker): // the marker's refusal of a delete keeps its cause (RFC 7 §7.9)
		return fmt.Errorf("%w: %v", &vfs.AccessError{Cause: vfs.AccessReadOnly}, err)
	case errors.Is(err, entity.ErrSystemSecurity): // so does a create's, naming the audit list (RFC 17 §4.3)
		return fmt.Errorf("%w: %v", &vfs.AccessError{Cause: vfs.AccessSystemSecurity}, err)
	case errors.As(err, &se) && storeCodes[se.Code] != nil:
		return fmt.Errorf("%w: %v", storeCodes[se.Code], err)
	}
	return fmt.Errorf("%w: %v", vfs.ErrUnavailable, err)
}

// typeErr is sentinel, refusing a call for the type of f, a file one of the
// call's handles names or the file an Open opens, as RFC 17 §4.3's
// TypeError, its Symlink set for a symbolic link.
func typeErr(sentinel error, f vfs.File) error {
	return &vfs.TypeError{Err: sentinel, Symlink: f.IsSymlink()}
}

// neutral reports whether err is, or wraps, one of the service's errors.
func neutral(err error) bool {
	for _, e := range vfs.Errors() {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// openCodes is the service's error for each of open state's sentinels.
var openCodes = []struct {
	is   error
	then error
}{
	{openstate.ErrBadState, &vfs.StateError{Kind: vfs.StateBadState}},
	{openstate.ErrStaleState, &vfs.StateError{Kind: vfs.StateStaleState}},
	{openstate.ErrNotYoursSessioned, &vfs.StateError{Kind: vfs.StateNotYours, Sessioned: true}}, // before ErrNotYours, which it wraps
	{openstate.ErrNotYours, &vfs.StateError{Kind: vfs.StateNotYours}},
	{openstate.ErrOldState, &vfs.StateError{Kind: vfs.StateOldState}},
	{openstate.ErrStaleClient, &vfs.StateError{Kind: vfs.StateStaleClient}},
	{openstate.ErrClientInUse, &vfs.StateError{Kind: vfs.StateClientInUse}},
	{openstate.ErrClientBusy, &vfs.StateError{Kind: vfs.StateClientBusy}},
	{openstate.ErrNoRecall, &vfs.StateError{Kind: vfs.StateNoRecall}},
	{openstate.ErrOpenMode, &vfs.StateError{Kind: vfs.StateOpenMode}},
	{openstate.ErrNoReclaim, &vfs.StateError{Kind: vfs.StateNoReclaim}},
	{openstate.ErrNoGrace, &vfs.StateError{Kind: vfs.StateNoGrace}},
	{openstate.ErrReclaimConflict, &vfs.StateError{Kind: vfs.StateReclaimConflict}},
	{openstate.ErrBadSeqID, &vfs.StateError{Kind: vfs.StateBadSeqID}},
	{openstate.ErrLocksHeld, &vfs.StateError{Kind: vfs.StateLocksHeld}},
	{openstate.ErrCreateInUse, &vfs.StateError{Kind: vfs.StateCreateInUse}},
	{openstate.ErrRecordChanged, &vfs.StateError{Kind: vfs.StateRecordChanged}},
	{openstate.ErrInvalid, vfs.ErrInvalid},
	{openstate.ErrGrace, vfs.ErrGrace},
	{openstate.ErrInstanceVersion, vfs.ErrInstanceVersion}, // before ErrShareViolation, which it wraps
	{openstate.ErrShareViolation, vfs.ErrShareViolation},
	{openstate.ErrDeletePending, vfs.ErrDeletePending},
	{openstate.ErrNotEmpty, vfs.ErrNotEmpty},
	{openstate.ErrAccess, vfs.ErrAccess},
	{openstate.ErrLocked, vfs.ErrLocked},
	{openstate.ErrRangeNotLocked, vfs.ErrRangeNotLocked},
	{openstate.ErrLost, vfs.ErrLost},
	{openstate.ErrStopped, vfs.ErrUnavailable},
	{openstate.ErrReleasing, vfs.ErrStale}, // an open of a file being released meets it as released
}

// openCause is err as open state names it: the sentinel the service's error
// err stands for (openCodes), or err itself where it stands for none.
func openCause(err error) error {
	for _, c := range openCodes {
		if errors.Is(err, c.then) {
			return c.is
		}
	}
	return err
}

// openDelays is the service's cause for each of open state's delays.
var openDelays = map[openstate.DelayCause]vfs.DelayCause{
	openstate.DelayRecall:    vfs.DelayRecall,
	openstate.DelayResources: vfs.DelayResources,
	openstate.DelayFrozen:    vfs.DelayFrozen,
	openstate.DelayCommit:    vfs.DelayCommit,
	openstate.DelayConflict:  vfs.DelayConflict,
}

// openErr is the service's error for one open state answered; anything open
// state does not name goes on to storeErr, as open state hands the store's
// failures on. A lock conflict keeps the *LockedError naming the holder,
// which a protocol's denial reports.
//
// decision: ErrStopped is ErrUnavailable, the answer a draining filesystem
// gives: open state stops only after the filesystem has drained, so a call
// meeting it is one the node is shutting down under. Overturned by an answer
// of its own for it in the service's error set.
func openErr(err error) error {
	var delay *openstate.DelayError
	var grace *openstate.GraceError
	var revoked *openstate.RevokedError
	var locked *openstate.LockedError
	switch {
	case err == nil || neutral(err):
		return err
	case errors.As(err, &locked):
		return fmt.Errorf("%w: %w", vfs.ErrLocked, locked)
	case errors.As(err, &delay):
		return &vfs.Delay{Cause: openDelays[delay.Cause]}
	case errors.As(err, &grace):
		return &vfs.Grace{Until: grace.Until}
	case errors.As(err, &revoked):
		return &vfs.StateError{Kind: vfs.StateRevoked, Admin: revoked.Cause == openstate.RevokedByAdmin}
	case errors.Is(err, openstate.ErrRevoked):
		return &vfs.StateError{Kind: vfs.StateRevoked}
	}
	for _, c := range openCodes {
		if errors.Is(err, c.is) {
			return c.then
		}
	}
	return storeErr(err)
}
