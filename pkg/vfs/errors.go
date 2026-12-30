package vfs

import (
	"fmt"

	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The service's errors, in no protocol's terms, declared in vfserr so the
// engine returns them without importing this package: each adapter maps
// every one of them, as Errors lists them, to its own.
var (
	ErrNotFound    = vfserr.ErrNotFound
	ErrExist       = vfserr.ErrExist
	ErrNotEmpty    = vfserr.ErrNotEmpty
	ErrNotDir      = vfserr.ErrNotDir
	ErrIsDir       = vfserr.ErrIsDir
	ErrAccess      = vfserr.ErrAccess
	ErrPerm        = vfserr.ErrPerm
	ErrStale       = vfserr.ErrStale
	ErrReadOnly    = vfserr.ErrReadOnly
	ErrNameTooLong = vfserr.ErrNameTooLong
	ErrInvalid     = vfserr.ErrInvalid
	ErrNoSpace     = vfserr.ErrNoSpace
	ErrQuota       = vfserr.ErrQuota

	ErrLocked         = vfserr.ErrLocked
	ErrRangeNotLocked = vfserr.ErrRangeNotLocked
	ErrShareViolation = vfserr.ErrShareViolation
	ErrDeletePending  = vfserr.ErrDeletePending
	ErrGrace          = vfserr.ErrGrace
	ErrDelay          = vfserr.ErrDelay
	ErrBlocked        = vfserr.ErrBlocked
	ErrWrongSecurity  = vfserr.ErrWrongSecurity
	ErrState          = vfserr.ErrState
	ErrCross          = vfserr.ErrCross
	ErrIncomplete     = vfserr.ErrIncomplete
	ErrInconsistent   = vfserr.ErrInconsistent

	ErrLost        = vfserr.ErrLost
	ErrUnavailable = vfserr.ErrUnavailable
	ErrCorrupt     = vfserr.ErrCorrupt
	ErrIO          = vfserr.ErrIO

	ErrPastEnd = vfserr.ErrPastEnd

	ErrLogonFailure     = vfserr.ErrLogonFailure
	ErrUnknownPrincipal = vfserr.ErrUnknownPrincipal
)

// ErrGuardFailed answers a SetAttr whose ctime guard no longer holds. It wraps
// ErrInvalid, so a caller that maps ErrInvalid needs no row of its own, and
// one that tells the guard apart, NFSv3's NOT_SYNC, matches it first. It is no
// value of Errors, which lists each error matching its own sentinel alone.
var ErrGuardFailed = fmt.Errorf("vfs: the ctime guard no longer holds: %w", ErrInvalid)

// ErrInstanceVersion refuses an open whose app instance's version is not above
// that of the open it names, held by another client. It wraps
// ErrShareViolation, so a caller that maps ErrShareViolation needs no row of its
// own, and one that tells the two apart, as SMB will for
// STATUS_FILE_FORCED_CLOSED, matches it first. It is no value of Errors, for
// ErrGuardFailed's reason.
var ErrInstanceVersion = fmt.Errorf("vfs: an app instance's version not above its open's: %w", ErrShareViolation)

// PartialError answers a SetAttr that applied part of its change before a
// later step failed: Applied names the attributes the store applied, and Err
// is the failure. It unwraps to Err, so an adapter maps it as Err, and one
// whose reply says what was set, NFSv4's SETATTR, reads Applied. It is no
// value of Errors, as it matches only Err's sentinels.
type PartialError struct {
	Applied AttrMask
	Err     error
}

func (e *PartialError) Error() string {
	return fmt.Sprintf("vfs: a change applied in part (mask %#x): %v", uint16(e.Applied), e.Err)
}

func (e *PartialError) Unwrap() error { return e.Err }

// The typed errors and their kinds, and the write verifier and copy extent
// the engine shares with the service.
type (
	AccessError  = vfserr.AccessError
	AccessCause  = vfserr.AccessCause
	InvalidError = vfserr.InvalidError
	InvalidCause = vfserr.InvalidCause
	QuotaError   = vfserr.QuotaError
	QuotaScope   = vfserr.QuotaScope
	Delay        = vfserr.Delay
	Grace        = vfserr.Grace
	DelayCause   = vfserr.DelayCause
	StateError   = vfserr.StateError
	StateKind    = vfserr.StateKind
	CrossError   = vfserr.CrossError
	CrossKind    = vfserr.CrossKind
	TypeError    = vfserr.TypeError
	Verifier     = vfserr.Verifier
	Extent       = vfserr.Extent
)

const (
	AccessReadOnly       = vfserr.AccessReadOnly
	AccessSystemSecurity = vfserr.AccessSystemSecurity
)

const (
	TooBig  = vfserr.TooBig
	BadName = vfserr.BadName
)

const (
	QuotaShare   = vfserr.QuotaShare
	QuotaProject = vfserr.QuotaProject
	QuotaUser    = vfserr.QuotaUser
	QuotaGroup   = vfserr.QuotaGroup
)

const (
	DelayRecall    = vfserr.DelayRecall
	DelayClone     = vfserr.DelayClone
	DelayConflict  = vfserr.DelayConflict
	DelayFrozen    = vfserr.DelayFrozen
	DelayCapacity  = vfserr.DelayCapacity
	DelayCommit    = vfserr.DelayCommit
	DelayResources = vfserr.DelayResources
	DelayJournal   = vfserr.DelayJournal
)

const (
	StateClientInUse     = vfserr.StateClientInUse
	StateClientBusy      = vfserr.StateClientBusy
	StateRecordChanged   = vfserr.StateRecordChanged
	StateAdapterVersion  = vfserr.StateAdapterVersion
	StateStaleClient     = vfserr.StateStaleClient
	StateStaleState      = vfserr.StateStaleState
	StateOldState        = vfserr.StateOldState
	StateBadState        = vfserr.StateBadState
	StateNoReclaim       = vfserr.StateNoReclaim
	StateNoGrace         = vfserr.StateNoGrace
	StateReclaimConflict = vfserr.StateReclaimConflict
	StateLocksHeld       = vfserr.StateLocksHeld
	StateBadSeqID        = vfserr.StateBadSeqID
	StateNoRecall        = vfserr.StateNoRecall
	StateCreateInUse     = vfserr.StateCreateInUse
	StateStaleChannel    = vfserr.StateStaleChannel
	StateNotYours        = vfserr.StateNotYours
	StateRevoked         = vfserr.StateRevoked
	StateOpenMode        = vfserr.StateOpenMode
)

const (
	CrossNamespace = vfserr.CrossNamespace
	CrossShare     = vfserr.CrossShare
	CrossProject   = vfserr.CrossProject
	OtherShard     = vfserr.OtherShard
)

// Errors is every sentinel, and one value of every kind of each typed error,
// so an adapter's error table can be checked total.
func Errors() []error {
	errs := []error{
		ErrNotFound, ErrExist, ErrNotEmpty, ErrNotDir, ErrIsDir, ErrAccess, ErrPerm, ErrStale,
		ErrReadOnly, ErrNameTooLong, ErrInvalid, ErrNoSpace, ErrQuota, ErrLocked, ErrRangeNotLocked,
		ErrShareViolation, ErrDeletePending, ErrGrace, ErrDelay, ErrBlocked, ErrWrongSecurity, ErrState,
		ErrCross, ErrIncomplete, ErrInconsistent, ErrLost, ErrUnavailable, ErrCorrupt, ErrIO, ErrPastEnd,
		ErrLogonFailure, ErrUnknownPrincipal,
	}
	for c := AccessCause(1); c.Valid(); c++ {
		errs = append(errs, &AccessError{Cause: c})
	}
	for c := InvalidCause(1); c.Valid(); c++ {
		errs = append(errs, &InvalidError{Cause: c})
	}
	for s := QuotaScope(1); s.Valid(); s++ {
		errs = append(errs, &QuotaError{Scope: s})
	}
	for c := DelayCause(1); c.Valid(); c++ {
		errs = append(errs, &Delay{Cause: c})
	}
	errs = append(errs, &Delay{Cause: DelayFrozen, Moved: true})
	for k := StateKind(1); k.Valid(); k++ {
		errs = append(errs, &StateError{Kind: k})
	}
	errs = append(errs, &StateError{Kind: StateRevoked, Admin: true}, &StateError{Kind: StateNotYours, Sessioned: true})
	for k := CrossKind(1); k.Valid(); k++ {
		errs = append(errs, &CrossError{Kind: k})
	}
	return append(errs,
		&TypeError{Err: ErrNotDir, Symlink: true}, &TypeError{Err: ErrNotDir},
		&TypeError{Err: ErrInvalid, Symlink: true}, &TypeError{Err: ErrInvalid},
		&TypeError{Err: ErrIsDir})
}
