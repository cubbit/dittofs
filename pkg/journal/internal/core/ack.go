package core

// AckResult is what an acknowledgement of unreadable ranges found that its
// caller must act on: HoldFiles names each file whose unread hold record it
// met, or whose dropped extent lay at or below a live hold mark, so the
// engine fails the snapshots of the file's share holding it; Unnamed says a
// part of a range named no record, so any held record may be content the
// range superseded and every snapshot with a live hold on the journal fails.
// Dropped lists every file the acknowledgement dropped an extent of, with
// the extents it dropped, so the caller can report what the drop took and
// tell a loss from what the remote store still holds.
type AckResult struct {
	HoldFiles []FileID
	Unnamed   bool
	// decision: no caller reads Dropped until the engine reports an
	// acknowledgement's operation; it is kept so the journal's API and its
	// statement in the RFC are fixed now, and the engine's report reads what
	// the drop itself saw rather than a second walk of the loss ring.
	// Overturned if the engine's report is built from another source.
	Dropped []AckDrop
}

// AckDrop is one file an acknowledgement dropped held extents of, each
// through a loss record of reason acknowledged. Extents are the bytes no
// remote store holds, lost; Repairable the offloaded ones, which the next
// read fetches again. Each list is sorted by offset with touching and
// overlapping extents merged: a cut that named a repack unit's source and
// then took the copy took the same bytes twice, and a copy split across
// segments took them in parts. A byte listed both ways is listed lost only,
// the safe answer. An extent covers the dropped content's
// bytes, so a newer write over part of it since the drop is no loss and
// still serves.
type AckDrop struct {
	File       FileID
	Extents    []Extent
	Repairable []Extent
}
