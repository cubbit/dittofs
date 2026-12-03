package journal

import "context"

// Hold records, for snapshot cut cut of the handle's share, a hold mark per
// file: the version each file's existence has committed up to. Content at or
// below a file's mark whose offloaded bit is unset is kept, and offered as
// superseded, until it is offloaded under the cut, whatever supersedes it.
// The marks are durable before Hold returns, and recovery rebuilds them.
//
// A zero cut, an empty marks map or a zero version is refused with
// ErrInvalidSetting, and a file of another share with an OtherShareError,
// before anything is recorded. Its records are refused with a NoSpaceError
// naming LimitHeadroom once less than half the reserved headroom remains.
//
// A Hold that fails after its first record landed — an append refused part
// way, or a record that never became durable — may leave the marks of the
// records that landed raised, and a reopen may fold them as live. The
// remedy is the caller's: repeat the Hold of the cut, which raises every
// mark, or Unhold the cut, which releases what landed.
//
// decision: Hold, Unhold and Held name no share. The handle is attached to one
// share and the journal keeps no share identity of its own, so a share
// parameter could only be ignored — the handle's share answered whatever was
// named — or refused for a mismatch the journal cannot see. Overturned by a
// journal that serves several shares' holds through one handle, which would
// need a share-to-tag map and the parameter back.
func (h *Handle) Hold(ctx context.Context, cut SnapshotCut, marks map[FileID]Version) error {
	return h.j.core.Hold(ctx, h.s, cut, marks)
}

// Unhold releases cut's hold of the handle's share, when the cut is aborted
// or its snapshot deleted, keeping what another live cut's hold still
// covers. Released content nothing else keeps is reclaimable like any
// superseded record. Its record is durable before Unhold returns.
func (h *Handle) Unhold(ctx context.Context, cut SnapshotCut) error {
	return h.j.core.Unhold(ctx, h.s, cut)
}

// Held returns the share's retained bytes, from a maintained counter: the
// superseded content the journal still keeps, which counts what the share's
// holds keep, and with it what a sync window keeps until the superseding
// record syncs, a metadata reconcile's kept pieces, and an existence-
// committed version kept for its successor's commit. It never undercounts
// what the holds keep.
func (h *Handle) Held() int64 {
	return h.j.core.Held(h.s)
}

// Stamp records the cut an existence commit read, for every version of file
// id it covered up to through. An offer carries it with each extent, as
// OfferedExtent.Cut, for the offload commit to copy into the ref as born. It
// is a record made durable by the file's next Sync. It carries a version
// already issued, so the version limit never refuses it; it is refused with
// a NoSpaceError naming LimitHeadroom once less than half the reserved
// headroom remains, and a refused or failed Stamp records nothing.
//
// A stamp also keeps and ends retained content (RFC 1 §3.11): a version it
// covers that a newer version supersedes is kept until the newer version's
// existence commits, and a stamp reaching that newer version ends the keep —
// as does Settle's word, for a successor whose stamp was lost.
func (h *Handle) Stamp(ctx context.Context, id FileID, through Version, cut SnapshotCut) error {
	return h.j.core.Stamp(ctx, h.s, id, through, cut)
}
