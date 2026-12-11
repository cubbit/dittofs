package journal

import (
	"errors"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// The journal's errors, declared in internal/core so the internal packages can
// return them. Each one's contract is documented at its declaration.
var (
	ErrNotImplemented    = core.ErrNotImplemented
	ErrOpenRefused       = core.ErrOpenRefused
	ErrClosed            = core.ErrClosed
	ErrHandleOpen        = core.ErrHandleOpen
	ErrNotEmpty          = core.ErrNotEmpty
	ErrNoJournal         = core.ErrNoJournal
	ErrUnidentified      = core.ErrUnidentified
	ErrIdentityMismatch  = core.ErrIdentityMismatch
	ErrUnknownFormat     = core.ErrUnknownFormat
	ErrCorrupt           = core.ErrCorrupt
	ErrStaleFill         = core.ErrStaleFill
	ErrNotOffloaded      = core.ErrNotOffloaded
	ErrNotOffered        = core.ErrNotOffered
	ErrOfferEnded        = core.ErrOfferEnded
	ErrStranded          = core.ErrStranded
	ErrZeroLength        = core.ErrZeroLength
	ErrInvalidExtent     = core.ErrInvalidExtent
	ErrSyncFailed        = core.ErrSyncFailed
	ErrNoSpace           = core.ErrNoSpace
	ErrOtherShare        = core.ErrOtherShare
	ErrInvalidSetting    = core.ErrInvalidSetting
	ErrNoClock           = core.ErrNoClock
	ErrJournalReadOnly   = core.ErrJournalReadOnly
	ErrUnsuitableStorage = core.ErrUnsuitableStorage
	ErrUnreadable        = core.ErrUnreadable

	// ErrStockExceedsDevice is an open's refusal when the configured first
	// spare stock — the headroom, the repack reserve, the reconcile spare and
	// the content spares, each one segment cap — is larger than the device
	// holding the journal. The pool would otherwise fill the device trying
	// to make it.
	ErrStockExceedsDevice = errors.New("journal: the first spare stock does not fit the device")

	// ErrReservationExhausted is a reserved write's refusal when what its
	// reservation still holds does not cover the write. It is not a NoSpaceError:
	// no journal limit was met, the caller asked for less than it then wrote.
	ErrReservationExhausted = core.ErrReservationExhausted
)

type (
	Limit                 = core.Limit
	Unit                  = core.Unit
	NoSpaceError          = core.NoSpaceError
	OtherShareError       = core.OtherShareError
	IdentityError         = core.IdentityError
	SyncError             = core.SyncError
	NotOffloadedError     = core.NotOffloadedError
	ReadOnlyState         = core.ReadOnlyState
	UnreadableRangesError = core.UnreadableRangesError
	RefusedOpen           = core.RefusedOpen
)

// The limits a NoSpaceError names; see Limit.
const (
	LimitShare    = core.LimitShare
	LimitJournal  = core.LimitJournal
	LimitIndex    = core.LimitIndex
	LimitHeadroom = core.LimitHeadroom
	LimitVersion  = core.LimitVersion
	LimitSpare    = core.LimitSpare
)

// The units a NoSpaceError counts in; see Unit.
const (
	UnitBytes    = core.UnitBytes
	UnitEntries  = core.UnitEntries
	UnitVersions = core.UnitVersions
	UnitSegments = core.UnitSegments
)
