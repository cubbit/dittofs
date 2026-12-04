package index

import (
	"slices"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
)

// LiftSuperseded stops retaining what the record of version v whose header
// names extent e superseded in id: the superseding record is synced, so the
// older content has nothing left to be kept for. A write split across
// segments has several records of one version, each superseding only the
// pieces inside its own extent, so a lift by version alone would drop what a
// sibling record, not yet synced, still has to hold. It changes nothing, and
// takes the file's lock only shared, for a v that superseded nothing, and
// creates no entry for a file that has none. Otherwise it takes the lock
// exclusively.
//
// A piece a live hold mark covers stays retained past the sync that
// superseded it, until the hold ends (RFC 1 §3.11) — the same exemption
// the rebuild's fold and DropOlder give marked content, so a reopen
// answers what the running journal does. The lift flags it KeptBySnapshot: its own
// retention has ended, and the hold's end or its offload commit drops it.
//
// It also returns the ids of the segments whose retained counters the lift
// lowered, distinct and ascending, nil when it lowered none.
func (ix *Index) LiftSuperseded(id core.FileID, v core.Version, e core.Extent) (HeldDelta, []core.SegmentID, error) {
	var any bool
	if !ix.fs.view(id, func(f *file) {
		any = slices.ContainsFunc(f.retained.pieces, supersededBy(v, e))
	}) || !any {
		return HeldDelta{}, nil, nil
	}
	var m touched
	hd, err := ix.fs.update(id, func(f *file) error {
		f.retained.touched = &m
		defer func() { f.retained.touched = nil }()
		f.retained.drop(whole, f.markSupersededBy(v, e), nil)
		f.retained.keep(supersededBy(v, e))
		return nil
	})
	return hd, m.named(), err
}

// FailedWindow is what failing a window did to one file.
type FailedWindow struct {
	// Dropped are the held pieces the window's records stopped holding, each
	// with its record and offloaded bit, in the order they were cut.
	Dropped []Piece
	// Covers are the newer records the window's superseded parts were handed
	// to: the caller lifts by each one it knows has synced, since that sync
	// would otherwise have dropped them.
	Covers []Cover
}

// FailWindow drops exactly the window's records of id and holds again what
// they superseded, so a read serves the last synced write, then drops the
// parts left under no newer content. It takes the file's lock exclusively. A
// file with no entry, or none of whose records are in the window, changes
// nothing.
//
// A part a failed record superseded that a live hold mark covers is held
// again like any other, the last synced write a read serves (RFC 1 §3.11).
// The mark's keeping shows in the residual drop alone: a covered piece left
// under no newer content whose offloaded bit is unset stays retained as a
// plain superseded piece, never reconcile-retained, so no settle gate or
// Stats answer counts it; the mark, not the failed record, decides when it
// leaves.
func (ix *Index) FailWindow(id core.FileID, window []WindowRecord) (FailedWindow, HeldDelta, error) {
	var fw FailedWindow
	if !ix.fs.view(id, func(*file) {}) {
		return fw, HeldDelta{}, nil
	}
	d, err := ix.fs.update(id, func(f *file) error {
		_, fw.Covers, fw.Dropped = f.failWindow(window, nil)
		// The residual drop keeps a piece a live hold mark covers: the mark,
		// not the failed record that superseded it, decides when it leaves,
		// and the kept piece stays a plain superseded one — reconcile-
		// retained is reserved for the reconcile's own keeping, which no
		// settle or Stats answer gates on (RFC 1 §3.11).
		f.retained.drop(whole, f.markUncoveredByAny(window), nil)
		f.retained.keep(supersededByAny(window))
		return nil
	})
	return fw, d, err
}
