package core

// AckResult is what an acknowledgement of unreadable ranges found that its
// caller must act on: HoldFiles names each file whose unread hold record it
// met, or whose dropped extent lay at or below a live hold mark, so the
// engine fails the snapshots of the file's share holding it; Unnamed says a
// part of a range named no record, so any held record may be content the
// range superseded and every snapshot with a live hold on the journal fails.
// Dropped lists every file the acknowledgement dropped an extent of, with
// the extents it dropped, so the caller can report what the drop took.
type AckResult struct {
	HoldFiles []FileID
	Unnamed   bool
	Dropped   []AckDrop
}

// AckDrop is one file an acknowledgement dropped held extents of, each
// through a loss record of reason acknowledged, in the order they dropped.
type AckDrop struct {
	File    FileID
	Extents []Extent
}
