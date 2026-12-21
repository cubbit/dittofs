package reclaim

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
	"github.com/cubbit/dittofs/pkg/journal/internal/unread"
)

// ReadSource reads one record of seg whole through the unread set, the same
// read the pass's own first phase makes of every source, so a test can drive
// one record's read exactly as the copier does.
func (c *Copier) ReadSource(ctx context.Context, seg core.SegmentID, file core.FileID, rec index.RecordAt) ([]byte, error) {
	return c.readSource(ctx, unread.Ref{
		SegmentRange: core.SegmentRange{Segment: seg, Off: int64(rec.Offset), Len: format.RecordHeaderSize},
		Kind:         unread.Content,
		File:         file,
	})
}

// SetAfterSnapshot sets a hook that runs between Select's ledger snapshot and
// its claims.
func (s *Selector) SetAfterSnapshot(fn func()) { s.afterSnapshot = fn }

// SetAfterClaim sets a hook that runs in claim once a segment is recorded as
// claimed and before its pin is read.
func (s *Selector) SetAfterClaim(fn func(core.SegmentID)) { s.afterClaim = fn }

// LivePlacementsOf answers how many live registrations the registry holds of
// rec's identity in rec's own segment — the original, the copy a carry or a
// rebuild placed — read from tests to observe the identity class the class
// hold rule keeps: a registration spent by a re-test or a retirement, or one
// a rebuild never placed, answers zero, without handing tests the registry
// itself. The record locates by its segment rather than its whole key so a
// test reads a placement whose location the caller it drove did not report.
func (t *Tracker) LivePlacementsOf(rec Rec) int {
	t.rm.Lock()
	defer t.rm.Unlock()
	n := 0
	for r := range t.identities[identityOf(rec)][rec.Seg] {
		if rs, ok := t.recs[r.File]; ok {
			n += rs[r]
		}
	}
	return n
}

// Retested answers how many registered records the re-test walks have
// visited since the tracker was built.
func (t *Tracker) Retested() int64 { return t.retested.Load() }

// Underflows answers how many count releases found their counter already at
// zero since the tracker was built.
func (t *Tracker) Underflows() uint64 { return t.underflows.Load() }

// ForgetPendingOf reports whether rec's forget is still pending.
func (t *Tracker) ForgetPendingOf(rec Rec) bool { return t.forgetPendingOf(rec) }

// ForgetSnapshotOf returns a clone of rec's forget snapshot.
func (t *Tracker) ForgetSnapshotOf(rec Rec) []core.SegmentID { return t.forgetSnapshotOf(rec) }

// HasLiveHeader reports whether seg holds a registered record a pass would
// carry, for the zero-scope seal's guard.
func (t *Tracker) HasLiveHeader(seg core.SegmentID) bool { return t.hasLiveHeader(seg) }

// WorthSealing reports worthSealing over rows, so a test can decide a row no
// stream can be driven to hold: an active segment holding no record. The
// optional liveHeader answers whether a header-only segment holds a record a
// pass would carry.
func (s *Sealer) WorthSealing(rows []segment.Row, id core.SegmentID, liveHeader ...func(core.SegmentID) bool) bool {
	var live func(core.SegmentID) bool
	if len(liveHeader) > 0 {
		live = liveHeader[0]
	}
	return s.worthSealingLive(rows, id, live)
}
