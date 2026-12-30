// Package vfserr holds the filesystem's error values and the types they
// name: the sentinels, the typed errors with every value of their kinds, and
// the write verifier and copy extent the content engine shares with the
// service. It imports only the standard library, so the engine returns these
// errors without importing the service's contract, and an adapter importing
// that contract, which aliases all of this, compiles no engine.
package vfserr

import (
	"errors"
	"time"
)

// The service's errors, in no protocol's terms: each adapter maps every one
// of them to its own.
var (
	ErrNotFound    = errors.New("vfs: no such entry")
	ErrExist       = errors.New("vfs: entry exists")
	ErrNotEmpty    = errors.New("vfs: directory not empty")
	ErrNotDir      = errors.New("vfs: not a directory")
	ErrIsDir       = errors.New("vfs: is a directory")
	ErrAccess      = errors.New("vfs: access denied") // as *AccessError where an adapter tells the cause apart
	ErrPerm        = errors.New("vfs: not permitted whatever the caller's access")
	ErrStale       = errors.New("vfs: handle names nothing")
	ErrReadOnly    = errors.New("vfs: mutation where only reading is admitted")
	ErrNameTooLong = errors.New("vfs: name too long")
	ErrInvalid     = errors.New("vfs: arguments cannot be honoured as given") // as *InvalidError when an adapter answers the cause apart
	ErrNoSpace     = errors.New("vfs: no space without operator action")
	ErrQuota       = errors.New("vfs: quota exceeded") // as *QuotaError, naming the scope

	ErrLocked         = errors.New("vfs: range locked by another")
	ErrRangeNotLocked = errors.New("vfs: unlock of a range the owner does not hold")
	ErrShareViolation = errors.New("vfs: deny mode conflict")
	ErrDeletePending  = errors.New("vfs: file is delete pending")
	ErrGrace          = errors.New("vfs: in grace period")
	ErrDelay          = errors.New("vfs: retry shortly") // as *Delay, naming the cause
	ErrBlocked        = errors.New("vfs: lock waits, granted through LockWaitOver")
	ErrWrongSecurity  = errors.New("vfs: flavour not admitted by the share")
	ErrState          = errors.New("vfs: state cannot be used as given")     // as *StateError, naming the kind
	ErrCross          = errors.New("vfs: call spans what cannot be spanned") // as *CrossError, naming the boundary
	ErrIncomplete     = errors.New("vfs: file incomplete in its snapshot")
	ErrInconsistent   = errors.New("vfs: store invariant broken")

	ErrLost        = errors.New("vfs: acknowledged writes lost")
	ErrUnavailable = errors.New("vfs: unavailable")
	ErrCorrupt     = errors.New("vfs: content corrupt")
	ErrIO          = errors.New("vfs: the local device failed a read") // answered at once, the bytes kept

	ErrPastEnd = errors.New("vfs: offset at or past the end of the file")

	ErrLogonFailure     = errors.New("vfs: sign-in credential wrong, or its account cannot sign in")
	ErrUnknownPrincipal = errors.New("vfs: no principal holds the spelling, or none in the scheme asked")
)

// ErrFileOpen is a release a holder aborted in its phase 1, reached only by a
// durable open no table of this primary admitted, as the mark keeps every
// other open out. The file stays, but the journal's Delete has already
// dropped its held extents, so its bytes not offloaded read Lost, reported
// as data loss naming the file (RFC 8 §2.5, step 3).
//
// decision: ErrFileOpen passes only between the engine and the filesystem,
// which answers an unlink or a rename before a pending release's outcome is
// known (RFC 17 §5.3), so no adapter ever sees it. It is therefore not one of
// the values vfs.Errors lists for adapters' tables to cover. Overturned if a
// call ever answers an adapter with a release's outcome.
var ErrFileOpen = errors.New("vfs: release aborted by a holder")

// AccessError is an ErrAccess with its cause. Under errors.Is it matches
// ErrAccess and any *AccessError equal to it: every field is part of the
// kind.
type AccessError struct{ Cause AccessCause }

// AccessCause is why access was refused, where the adapter tells one apart.
type AccessCause uint8

const (
	AccessReadOnly       AccessCause = iota + 1 // the read-only marker refused a delete
	AccessSystemSecurity                        // an open or a create was refused the system-security right

	accessCauseEnd
)

var accessCauses = [...]string{AccessReadOnly: "read-only", AccessSystemSecurity: "system security"}

// Valid reports whether c is a declared cause.
func (c AccessCause) Valid() bool { return c >= 1 && c < accessCauseEnd }

func (e *AccessError) Error() string {
	return ErrAccess.Error() + ": " + kindName(accessCauses[:], e.Cause)
}
func (e *AccessError) Is(target error) bool {
	if t, ok := target.(*AccessError); ok {
		return t != nil && *t == *e
	}
	return target == ErrAccess
}

// InvalidError is an ErrInvalid with its cause, where an adapter answers it
// apart. Under errors.Is it matches ErrInvalid and any *InvalidError equal to
// it: every field is part of the kind.
type InvalidError struct{ Cause InvalidCause }

// InvalidCause is why arguments were refused, where an adapter tells one
// apart.
type InvalidCause uint8

const (
	TooBig  InvalidCause = iota + 1 // a value past its bound: an extended attribute's, past the share's value bound
	BadName                         // a name the share's name rule refuses: an entry's, or an extended attribute's

	invalidCauseEnd
)

var invalidCauses = [...]string{TooBig: "too big", BadName: "bad name"}

// Valid reports whether c is a declared cause.
func (c InvalidCause) Valid() bool { return c >= 1 && c < invalidCauseEnd }

func (e *InvalidError) Error() string {
	return ErrInvalid.Error() + ": " + kindName(invalidCauses[:], e.Cause)
}
func (e *InvalidError) Is(target error) bool {
	if t, ok := target.(*InvalidError); ok {
		return t != nil && *t == *e
	}
	return target == ErrInvalid
}

// QuotaError is an ErrQuota naming the first scope exceeded. Under
// errors.Is it matches ErrQuota and any *QuotaError equal to it: every field
// is part of the kind.
type QuotaError struct{ Scope QuotaScope }

// QuotaScope is what a quota limits, in the order a refusal names the first
// one exceeded.
type QuotaScope uint8

const (
	QuotaShare QuotaScope = iota + 1
	QuotaProject
	QuotaUser
	QuotaGroup

	quotaScopeEnd
)

var quotaScopes = [...]string{QuotaShare: "share", QuotaProject: "project", QuotaUser: "user", QuotaGroup: "group"}

// Valid reports whether s is a declared scope.
func (s QuotaScope) Valid() bool { return s >= 1 && s < quotaScopeEnd }

func (e *QuotaError) Error() string {
	return ErrQuota.Error() + ": " + kindName(quotaScopes[:], e.Scope)
}
func (e *QuotaError) Is(target error) bool {
	if t, ok := target.(*QuotaError); ok {
		return t != nil && *t == *e
	}
	return target == ErrQuota
}

// Delay is an ErrDelay. Its Cause selects how long an adapter holds the
// request and its final status. Under errors.Is it matches ErrDelay and any
// *Delay of the same Cause and Moved, which change the adapter's answer;
// Until is the freeze's bound, not its kind, so it is not compared. A zero
// Cause is no cause and matches only another zero Cause.
type Delay struct {
	Cause DelayCause
	Until time.Time // DelayFrozen: the freeze's bound; zero otherwise
	Moved bool      // DelayFrozen: the share's namespace moved away
}

// DelayCause is why a call is to be retried. Its values are not open
// state's DelayCause values, so one is mapped to the other, never converted.
type DelayCause uint8

const (
	DelayRecall    DelayCause = iota + 1 // a caching grant is being recalled
	DelayClone                           // a running clone or copy chunk holds the extent past the call's hold
	DelayConflict                        // a metadata conflict still unresolved at the call's deadline, or another numbered request of the same open-state owner in flight
	DelayFrozen                          // the share is quiesced, frozen for a move, or moved away; or the node has not bound it, or refused it; or the open-state shard is not yet served here
	DelayCapacity                        // the journal's capacity, or a share's journal limit
	DelayCommit                          // a metadata commit is not landing, a durable open's record included; or a stable write's sync may have lost it
	DelayResources                       // a node memory pool or an open-state cap is spent
	DelayJournal                         // the local journal refuses writes for now: read-only for a cause that may pass

	delayCauseEnd
)

var delayCauses = [...]string{
	DelayRecall: "recall", DelayClone: "clone", DelayConflict: "conflict", DelayFrozen: "frozen",
	DelayCapacity: "capacity", DelayCommit: "commit", DelayResources: "resources",
	DelayJournal: "journal",
}

// Valid reports whether c is a declared cause.
func (c DelayCause) Valid() bool { return c >= 1 && c < delayCauseEnd }

func (e *Delay) Error() string {
	if e.Moved {
		return ErrDelay.Error() + ": " + kindName(delayCauses[:], e.Cause) + ", moved away"
	}
	return ErrDelay.Error() + ": " + kindName(delayCauses[:], e.Cause)
}

func (e *Delay) Is(target error) bool {
	if t, ok := target.(*Delay); ok {
		return t != nil && t.Cause == e.Cause && t.Moved == e.Moved
	}
	return target == ErrDelay
}

// Grace is an ErrGrace that says when the grace ends, which bounds how long an
// adapter holds the request. Under errors.Is it matches ErrGrace and any *Grace:
// Until is a bound, not a kind, so it is not compared.
type Grace struct{ Until time.Time }

func (e *Grace) Error() string { return ErrGrace.Error() }

func (e *Grace) Is(target error) bool {
	if t, ok := target.(*Grace); ok {
		return t != nil
	}
	return target == ErrGrace
}

// StateError is an ErrState naming why: a client-held name of state cannot
// be used as given. Admin tells, for StateRevoked, an administrator's revoke
// from a recall missed. Sessioned tells, for StateNotYours, state created on
// a session presented by a call with none, which the state's own mark
// refuses whatever the caller's principal. Under errors.Is it matches
// ErrState and any *StateError equal to it: every field is part of the kind.
type StateError struct {
	Kind      StateKind
	Admin     bool
	Sessioned bool
}

// StateKind is why a name of state was refused.
type StateKind uint8

const (
	StateClientInUse     StateKind = iota + 1 // a client name another principal holds
	StateClientBusy                           // Destroy with state left
	StateRecordChanged                        // the record's adapter bytes changed since read: reread and decide again
	StateAdapterVersion                       // adapter bytes of a version this node cannot read
	StateStaleClient                          // a client that expired, or must propose and confirm again after a shard's loss
	StateStaleState                           // state that may have been lost with its shard's open state
	StateOldState                             // a stateid seqid older than the state's
	StateBadState                             // a reference whose record is missing: expired, freed, a removed or moved share's, never issued
	StateNoReclaim                            // one reclaim refused while its client still owes reclaims: a shard its record does not list, state the shard does not hold, or a reconnect whose open is gone
	StateNoGrace                              // a reclaim from a client with nothing left to reclaim: no shard its record lists is in a grace instance it has not finished
	StateReclaimConflict                      // a reclaim conflicting with one already reclaimed in this grace
	StateLocksHeld                            // an owner released, or a lock state freed, still holding locks
	StateBadSeqID                             // an owner sequence out of order
	StateNoRecall                             // an acknowledgement of a grant with no recall in flight
	StateCreateInUse                          // an SMB create naming a create ID another open of its client holds
	StateStaleChannel                         // an SMB request whose channel sequence is stale, or that replays one still in flight under an earlier sequence
	StateNotYours                             // state another client or principal holds
	StateRevoked                              // state in its client's revoked set, not yet freed
	StateOpenMode                             // I/O or a size change the open or delegation was not granted

	stateKindEnd
)

var stateKinds = [...]string{
	StateClientInUse: "client in use", StateClientBusy: "client busy", StateRecordChanged: "record changed",
	StateAdapterVersion: "adapter version", StateStaleClient: "stale client", StateStaleState: "stale state",
	StateOldState: "old state", StateBadState: "bad state", StateNoReclaim: "no reclaim", StateNoGrace: "no grace",
	StateReclaimConflict: "reclaim conflict", StateLocksHeld: "locks held", StateBadSeqID: "bad seqid",
	StateNoRecall: "no recall", StateCreateInUse: "create in use", StateStaleChannel: "stale channel", StateNotYours: "not yours", StateRevoked: "revoked",
	StateOpenMode: "open mode",
}

// Valid reports whether k is a declared kind.
func (k StateKind) Valid() bool { return k >= 1 && k < stateKindEnd }

func (e *StateError) Error() string {
	switch {
	case e.Admin:
		return ErrState.Error() + ": " + kindName(stateKinds[:], e.Kind) + " by an administrator"
	case e.Sessioned:
		return ErrState.Error() + ": " + kindName(stateKinds[:], e.Kind) + ", created on a session, presented without one"
	}
	return ErrState.Error() + ": " + kindName(stateKinds[:], e.Kind)
}

func (e *StateError) Is(target error) bool {
	if t, ok := target.(*StateError); ok {
		return t != nil && *t == *e
	}
	return target == ErrState
}

// CrossError is an ErrCross naming the boundary. Under errors.Is it matches
// ErrCross and any *CrossError equal to it: every field is part of the kind.
type CrossError struct{ Kind CrossKind }

// CrossKind is the boundary a call spans. The first three are boundaries a
// client can see; OtherShard is placement, which it cannot, so an adapter
// falls back rather than report it.
type CrossKind uint8

const (
	CrossNamespace CrossKind = iota + 1 // a copy or clone between namespaces
	CrossShare                          // a rename or link between shares
	CrossProject                        // a rename or link across tree quotas
	OtherShard                          // a clone whose source and destination lie in different shards

	crossKindEnd
)

var crossKinds = [...]string{CrossNamespace: "namespace", CrossShare: "share", CrossProject: "project", OtherShard: "other shard"}

// Valid reports whether k is a declared kind.
func (k CrossKind) Valid() bool { return k >= 1 && k < crossKindEnd }

func (e *CrossError) Error() string { return ErrCross.Error() + ": " + kindName(crossKinds[:], e.Kind) }

func (e *CrossError) Is(target error) bool {
	if t, ok := target.(*CrossError); ok {
		return t != nil && *t == *e
	}
	return target == ErrCross
}

// TypeError is the typed value of ErrNotDir, ErrIsDir and ErrInvalid when a
// call is refused for the type of a file one of its handles names, or of the
// file an Open opens; any other refusal for an entry met by name carries
// none. Under errors.Is it matches Err and any *TypeError equal to it: every
// field is part of the kind.
type TypeError struct {
	Err     error // ErrNotDir, ErrIsDir or ErrInvalid: the sentinel it matches
	Symlink bool  // that file is a symbolic link
}

func (e *TypeError) Error() string {
	switch {
	case e.Err == nil:
		return "vfs: refused for a file's type: unknown"
	case e.Symlink:
		return e.Err.Error() + ": the symbolic link the call acts on"
	}
	return e.Err.Error() + ": the file the call acts on"
}

func (e *TypeError) Is(target error) bool {
	if t, ok := target.(*TypeError); ok {
		return t != nil && *t == *e
	}
	return target != nil && target == e.Err
}

// kindName is the name of kind k, or "unknown" for a kind no name is
// declared for, the zero value of a kind numbered from one included.
func kindName[K ~uint8](names []string, k K) string {
	if int(k) < len(names) && names[k] != "" {
		return names[k]
	}
	return "unknown"
}

// Verifier is the write verifier: it changes whenever unstable writes may
// have been lost.
type Verifier [8]byte

// Extent is one range Copy or Clone moves.
type Extent struct{ SrcOff, DstOff, Len int64 }
