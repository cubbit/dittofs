package journal

import "context"

// Hold records, for snapshot cut cut of share, a hold mark per file: the
// version each file's existence has committed up to. Content at or below a
// file's mark whose offloaded bit is unset is kept, and offered as
// superseded, until it is offloaded under the cut, whatever supersedes it.
// The marks are durable before Hold returns, and recovery rebuilds them.
//
// A zero cut, an empty marks map or a zero version is refused with
// ErrInvalidSetting, and a file of another share with an OtherShareError.
// Its records are refused with a NoSpaceError naming LimitHeadroom once less
// than half the reserved headroom remains. A refused Hold raises no mark.
//
// decision: share names the share this handle serves: the journal keys every
// record by the handle's tag and keeps no share identity of its own, so it
// neither checks nor records share, and a hold through a handle is the
// handle's share's hold. Overturned by a journal that serves several
// shares' holds through one handle, which would need a share-to-tag map.
func (h *Handle) Hold(ctx context.Context, share ShareID, cut SnapshotCut, marks map[FileID]Version) error {
	return h.j.core.Hold(ctx, h.s, cut, marks)
}

// Unhold releases cut's hold of share, when the cut is aborted or its
// snapshot deleted, keeping what another live cut's hold still covers.
// Released content nothing else keeps is reclaimable like any superseded
// record. Its record is durable before Unhold returns. As for Hold, share
// names the handle's own share.
func (h *Handle) Unhold(ctx context.Context, share ShareID, cut SnapshotCut) error {
	return h.j.core.Unhold(ctx, h.s, cut)
}

// Held returns the bytes share's holds keep, from a maintained counter. As
// for Hold, share names the handle's own share.
func (h *Handle) Held(share ShareID) int64 {
	return h.j.core.Held(h.s)
}

// Stamp records the cut an existence commit read, for every version of file
// id it covered up to through. An offer carries it with each extent, as
// OfferedExtent.Cut, for the offload commit to copy into the ref as born. It
// is a record made durable by the file's next Sync. It carries a version
// already issued, so the version limit never refuses it; it is refused with
// a NoSpaceError naming LimitHeadroom once less than half the reserved
// headroom remains, and a refused or failed Stamp records nothing.
func (h *Handle) Stamp(ctx context.Context, id FileID, through Version, cut SnapshotCut) error {
	return h.j.core.Stamp(ctx, h.s, id, through, cut)
}
