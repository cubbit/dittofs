package core

// AckResult is what an acknowledgement of unreadable ranges found that its
// caller must act on: HoldFiles names each file whose unread hold record it
// met, or whose dropped extent lay at or below a live hold mark, so the
// engine fails the snapshots of the file's share holding it; Unnamed says a
// part of a range named no record, so any held record may be content the
// range superseded and every snapshot with a live hold on the journal fails.
type AckResult struct {
	HoldFiles []FileID
	Unnamed   bool
}
