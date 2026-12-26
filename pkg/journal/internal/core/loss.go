package core

// LossRingSize is how many loss events the journal keeps for a poller, the
// newest. An older one is overwritten, and the gap shows in the events'
// SeqNum.
//
// ponytail: the ring's size is fixed. Upgrade to a configured size when a
// poller is seen to miss events in practice.
const LossRingSize = 256

// LossEvent is an extent the journal stopped holding without being asked.
type LossEvent struct {
	// SeqNum is the event's sequence number in the loss ring, from 1, not
	// the sequence number of the record it dropped.
	SeqNum uint64

	Share   ShareTag
	File    FileID
	Extent  Extent
	Version Version
	Reason  LossReason

	// Offloaded is whether the extent's offloaded bit was set.
	Offloaded bool

	// Synced is whether the dropped record was synced when it was dropped.
	// It is false for a failed window, a read-only failure and any other
	// unsynced drop, and for a withdrawal (Withdrawal), whatever the
	// withdrawn copy's own sync.
	Synced bool

	// ReadOnly reports that the read-only transition failed the record. The
	// failure is reported by a SyncError wrapping ErrJournalReadOnly, or by
	// the bare refusal when a named file also has a header-only record the
	// transition undid (RFC 1 §5.4).
	ReadOnly bool

	// AtOpen reports that the event was found at open, from a loss record
	// still on disk, or is an open's own loss.
	AtOpen bool

	// Deferred reports that no loss record exists yet: the copy that
	// retires the dropped record's segment writes it.
	Deferred bool
}

// LossReason is why the journal stopped holding an extent. The zero
// LossReason names none.
type LossReason uint8

// The loss reasons.
const (
	// LossCorrupt is an extent dropped as corrupt.
	LossCorrupt LossReason = iota + 1

	// LossStale is an extent dropped as older than offloaded content.
	LossStale

	// LossFailedWindow is an extent dropped because its sync window failed.
	LossFailedWindow

	// LossSuperseded is an extent dropped because metadata holds newer
	// content under it. It never raises the generation.
	LossSuperseded

	// LossAcknowledged is an extent an operator acknowledged as unreadable.
	LossAcknowledged
)

// Withdrawal reports whether a loss record of reason r with synced bit synced,
// found at open, is a withdrawal: of a repack copy an abandoned unit left on
// disk, or of a source record a published kept copy took over. It is
// superseded with the synced bit clear, a pair no other record the journal
// writes carries, for the reconcile's drop always sets the bit. A withdrawal
// drops the named record whole at open and publishes no loss event, for it
// reports nothing lost: a withdrawn copy's source, or a withdrawn source's
// published copy, still holds the bytes.
//
// decision: the pair is the withdrawal's mark on disk rather than a reason of
// its own, which would change the loss record's format. Overturned by any
// other writer of a superseded record with the synced bit clear.
func Withdrawal(r LossReason, synced bool) bool { return r == LossSuperseded && !synced }

// OwedReason is why the metadata reconcile is owed (RFC 1 section 3.7): the
// figure Stats.Recovery answers with Owed, for the journal's
// `journal_unreconciled` condition names why its engine re-run stands.
type OwedReason uint8

// The owed reasons. Zero names none: no reconcile is owed.
const (
	// OwedReasonNone is the reason of a journal that owes no reconcile.
	OwedReasonNone OwedReason = iota
	// OwedReasonHold: a snapshot hold keeps a reconcile-retained piece, so
	// the settle waits for the hold to end.
	OwedReasonHold
	// OwedReasonEnding: a piece's retention ended by an event that appended
	// no record, so the settle waits for the next open's re-run.
	OwedReasonEnding
	// OwedReasonHeadroom: a settling step the headroom refused, so the
	// settle waits for the headroom to return.
	OwedReasonHeadroom
	// OwedReasonNotDone: the reconcile is not yet done — the walk has not
	// covered its scope, or a step has not run.
	OwedReasonNotDone
)
