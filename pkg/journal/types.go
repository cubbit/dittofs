package journal

import (
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// decision: the value types are declared in internal/core and re-exported
// here as aliases. The journal's internal packages need them, and this package
// imports those internal packages, so declaring the types here would be an
// import cycle. The cost is that documentation shows them as declared in
// internal/core.
type (
	Version        = core.Version
	TimeMask       = core.TimeMask
	FileID         = core.FileID
	Extent         = core.Extent
	Held           = core.Held
	ShareTag       = core.ShareTag
	ShareID        = core.ShareID
	SnapshotCut    = core.SnapshotCut
	JournalID      = core.JournalID
	InstallationID = core.InstallationID
	SegmentID      = core.SegmentID
	CloneSpec      = core.CloneSpec
	ChangeKind     = core.ChangeKind
	Change         = core.Change
	LossEvent      = core.LossEvent
	LossReason     = core.LossReason
	OwedReason     = core.OwedReason
	SyncMark       = core.SyncMark
	Unsynced       = core.Unsynced
	SegmentRange   = core.SegmentRange
	AckResult      = core.AckResult
	AckDrop        = core.AckDrop
)

// The journal format versions this binary reads and writes; see
// WithFormatVersion.
const (
	MinFormatVersion = format.MinFormatVersion
	FormatVersion    = format.FormatVersion
)

// The suspended-times mask bits; see TimeMask.
const (
	TimeModify = core.TimeModify
	TimeAccess = core.TimeAccess
)

// The loss reasons; see LossReason.
const (
	LossCorrupt      = core.LossCorrupt
	LossStale        = core.LossStale
	LossFailedWindow = core.LossFailedWindow
	LossSuperseded   = core.LossSuperseded
	LossAcknowledged = core.LossAcknowledged
)

// The owed reasons; see OwedReason.
const (
	OwedReasonNone     = core.OwedReasonNone
	OwedReasonHold     = core.OwedReasonHold
	OwedReasonEnding   = core.OwedReasonEnding
	OwedReasonHeadroom = core.OwedReasonHeadroom
	OwedReasonNotDone  = core.OwedReasonNotDone
)

// NewFileID returns the FileID of the file whose identifier is id. It is the
// only way to build a FileID other than the zero value.
func NewFileID(id [16]byte) FileID {
	return core.NewFileID(id)
}

// VersionFromBytes is the inverse of Version.Bytes.
func VersionFromBytes(b [16]byte) Version {
	return core.VersionFromBytes(b)
}
