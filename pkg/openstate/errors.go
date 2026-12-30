package openstate

import (
	"errors"
	"fmt"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate/state"
)

// The filesystem service maps each of these once to its own neutral errors.
var (
	ErrBadState   = errors.New("openstate: reference names no record")
	ErrStaleState = errors.New("openstate: state lost with its shard's open state")
	ErrNotYours   = errors.New("openstate: state held by another client or principal")
	// ErrNotYoursSessioned is ErrNotYours for state created on a session,
	// presented by a call with none: the state's own mark refuses it, so the
	// adapter answers it without reading a client record. It wraps
	// ErrNotYours, so a mapper tests it first.
	ErrNotYoursSessioned = fmt.Errorf("%w: state created on a session, presented without one", ErrNotYours)
	ErrOldState          = errors.New("openstate: reference sequence older than the state's")
	ErrStaleClient       = errors.New("openstate: client expired, or owes a reclaim it must confirm again for")
	ErrClientInUse       = errors.New("openstate: client name held by another principal")
	ErrClientBusy        = errors.New("openstate: client still holds a session or state")
	ErrNoRecall          = errors.New("openstate: acknowledgement of a grant with no recall in flight")
	ErrInvalid           = errors.New("openstate: request out of bounds")
	ErrDelay             = errors.New("openstate: retry later")
	ErrGrace             = errors.New("openstate: in grace period") // as *GraceError, with its end
	// ErrNoReclaim refuses one reclaim from a client that still owes
	// reclaims somewhere: in a shard its record does not list, a dropped
	// one, or of state the shard does not hold; and a reconnect whose open
	// is gone, in grace or not. The client goes on reclaiming the rest.
	ErrNoReclaim = errors.New("openstate: nothing to reclaim in this shard")
	// ErrNoGrace refuses a reclaim from a client with nothing left to
	// reclaim: no shard its record lists is in a grace instance it has not
	// finished. It is judged on the client, before the shard's own checks.
	ErrNoGrace = errors.New("openstate: the client has nothing left to reclaim")

	ErrReclaimConflict = errors.New("openstate: reclaim conflicts with state already reclaimed")
	ErrStopped         = errors.New("openstate: table not started, or stopped")

	ErrShareViolation = errors.New("openstate: deny mode conflict")
	ErrDeletePending  = errors.New("openstate: file is delete pending")
	ErrNotEmpty       = errors.New("openstate: directory is not empty")
	ErrFileOpen       = errors.New("openstate: file has an open, so it is not released")
	ErrReleasing      = errors.New("openstate: file is being released") // answered as for a released file, stale
	ErrAccess         = errors.New("openstate: the open was not granted the access the request needs, or is another principal's, or a replay's lease key fails its match")
	ErrLocked         = state.ErrLocked // as *LockedError from a lock request, naming the holder
	ErrRangeNotLocked = errors.New("openstate: unlock of a range the owner does not hold")
	ErrBadSeqID       = errors.New("openstate: owner sequence out of order")
	ErrLocksHeld      = errors.New("openstate: the owner or lock state still holds locks")
	ErrCreateInUse    = errors.New("openstate: create ID names another open of the client")                                          // an SMB create's CreateGuid, held by an open its create did not make
	ErrRevoked        = errors.New("openstate: state revoked, by a recall past its deadline or an administrator, and not yet freed") // as *RevokedError, naming the cause
	ErrOpenMode       = errors.New("openstate: I/O or a size change the open or delegation was not granted")

	// ErrInstanceVersion is a create refused because the open of its app
	// instance it would replace carries a version not below its own; it is
	// a deny conflict too.
	ErrInstanceVersion = fmt.Errorf("openstate: app instance version not above its open's: %w", ErrShareViolation)

	// ErrRecordChanged is the store's own: AddSession hands its refusal on
	// as it is, with the current record.
	ErrRecordChanged = entity.ErrRecordChanged

	// ErrLost is a flush through an open across a loss of the file's
	// acknowledged writes; the service maps it to the content error it
	// shares with the engine.
	//
	// ponytail: declared here, as the engine declares no such error yet.
	// Alias it from the engine's, or move both to a shared leaf package, so
	// errors.Is holds both ways, once the engine declares one.
	ErrLost = errors.New("openstate: acknowledged writes lost since the open last flushed")
)

// DelayError is a retry-later. errors.Is(err, ErrDelay) holds for it, and its
// Cause says why.
type DelayError struct{ Cause DelayCause }

// DelayCause is why a call is to be retried.
//
// decision: each cause is one RFC 17's service carries on, so the adapters
// answer it as that one: DelayRecall as DelayRecall; DelayResources, a cap
// reached, as DelayResources, answered at once (NFS4ERR_DELAY,
// STATUS_INSUFFICIENT_RESOURCES); DelayFrozen as DelayFrozen; DelayCommit,
// a record the store has not landed, as DelayCommit; and DelayConflict
// as DelayConflict, which only a numbered NFSv4.0 owner's request meets, so
// it is NFS's alone and answered NFS4ERR_DELAY.
// Split a cause here if an adapter is found needing to answer two of its
// refusals apart.
type DelayCause uint8

const (
	DelayRecall    DelayCause = iota + 1 // a caching grant is being recalled
	DelayResources                       // a cap: pending proposals per node or per source, recalls not yet sent, or a client's opens, locks, owners, waiters, watches or grants
	DelayFrozen                          // the shard is not served here yet: its start or takeover is still installing it
	DelayCommit                          // the store is not landing a write: a durable open's record is still to be written again
	DelayConflict                        // another numbered request of the same owner is between its check and its answer
)

func (e *DelayError) Error() string        { return ErrDelay.Error() }
func (e *DelayError) Is(target error) bool { return target == ErrDelay }

// GraceError is a refusal for a shard in grace. errors.Is(err, ErrGrace) holds
// for it, and Until is when that grace ends if no client ends it earlier.
type GraceError struct{ Until time.Time }

func (e *GraceError) Error() string        { return ErrGrace.Error() }
func (e *GraceError) Is(target error) bool { return target == ErrGrace }

// RevokedError names revoked state. errors.Is(err, ErrRevoked) holds for it,
// and Cause is why it was revoked: RevokedByAdmin or RevokedGrant.
type RevokedError struct{ Cause RevokeReason }

func (e *RevokedError) Error() string        { return ErrRevoked.Error() }
func (e *RevokedError) Is(target error) bool { return target == ErrRevoked }
