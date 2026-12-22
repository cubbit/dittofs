package segment

import (
	"context"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
)

// SetSyncAtGapHook sets the hook in SyncAt between its checks and its sync.
func SetSyncAtGapHook(f func()) { syncAtGapHook = f }

// SetOpenWaitHook sets the instance's hook where BeginOpen parks a writer on
// the opening turn, holding openMu. The hook must not block or call back.
func (s *Stream) SetOpenWaitHook(f func()) { s.openWaitHook = f }

// SetRollTakeHook sets the instance's hook between the roll's spare take and
// its read of the old segment: the staging a racing seal needs.
func (s *Stream) SetRollTakeHook(f func()) { s.rollTakeHook = f }

// SetAfterSealBroadcastHook sets the instance's hook right after the
// broadcast that releases the successor's syncs in sealBehind.
func (s *Stream) SetAfterSealBroadcastHook(f func()) { s.afterSealBroadcast = f }

// SetAfterSealWriteUnlockHook sets the instance's hook sealWrite calls after
// releasing appendMu on its success path.
func (s *Stream) SetAfterSealWriteUnlockHook(f func()) { s.afterSealWriteUnlock = f }

// SetCloseWaitHook sets the cache's hook Close runs each time it parks on a
// segment's drain, holding the cache mutex. The hook must not call back.
func (c *Descriptors) SetCloseWaitHook(f func()) { c.closeWaitHook = f }

// SetRollWaitHook sets the instance's hook where the roll has just read a
// sealing state and is about to park on the drain: the confirmation a row
// holds a finishing seal on.
func (s *Stream) SetRollWaitHook(f func()) { s.rollWaitHook = f }

// SetSealDrainHook sets the instance's hook where the seal has taken the
// segment and is about to park on the drain, holding appendMu. The hook must
// not block or call back.
func (s *Stream) SetSealDrainHook(f func()) { s.sealDrainHook = f }

// SetSealResumedHook sets the instance's hook where the seal's drain has let
// it through, before any seal I/O, holding appendMu. The hook must not block
// or call back.
func (s *Stream) SetSealResumedHook(f func()) { s.sealResumedHook = f }

// SetRolledHook sets the instance's hook that runs once a roll has installed
// its segment, before the append relocks for its reservation.
func (s *Stream) SetRolledHook(f func()) { s.rolledHook = f }

// SetRollerFirstHook sets the instance's hook that runs when an append parks
// behind a roller whose new segment awaits the roller's record.
func (s *Stream) SetRollerFirstHook(f func()) { s.rollerFirstHook = f }

// SetRollStartHook sets the instance's hook that runs as a roll begins,
// before its spare take, holding no lock.
func (s *Stream) SetRollStartHook(f func()) { s.rollStartHook = f }

// SetLeaveParkHook sets the instance's hook that runs, with no lock held, when
// LeaveEnded parks on another caller's roll.
func (s *Stream) SetLeaveParkHook(f func()) { s.leaveParkHook = f }

// SetPinnedHook sets the instance's hook that runs once an append has left the
// drain with its record pinned, holding no lock: where a seal can first run.
func (s *Stream) SetPinnedHook(f func()) { s.pinnedHook = f }

// SetRefillClassHook sets the instance's hook that runs once a refill pass
// has chosen the class it fills and left the pool's mutex. It must run before
// Start.
func (p *Pool) SetRefillClassHook(f func()) { p.classHook = f }

// SetPassHook sets the instance's hook the retirement worker runs at the end
// of every pass, so a test knows a pass finished and what it left. It must run
// before Start.
func (r *Retirer) SetPassHook(f func()) { r.passHook = f }

// KickPendingForTest reports whether a kick sits unconsumed in the worker's
// one-slot channel, so a test knows no further pass is owed.
func (r *Retirer) KickPendingForTest() bool { return len(r.kick) > 0 }

// SeedRecordBufs hands n distinct buffers to the pool class of a record of
// len(stale) bytes, each holding stale at its head as an earlier record's
// encode leaves it. It draws all n before putting any back, since a put and
// the next draw on one P trade the same buffer, so the class's next draw on
// this goroutine is one of these. It returns each buffer's whole backing
// array, so a test sees what an append that drew one encoded there.
func SeedRecordBufs(stale []byte, n int) [][]byte {
	ps := make([]*[]byte, n)
	out := make([][]byte, n)
	for i := range ps {
		ps[i] = getRecordBuf(int64(len(stale)))
		*ps[i] = append((*ps[i])[:0], stale...)
		out[i] = (*ps[i])[:cap(*ps[i])]
	}
	for _, p := range ps {
		putRecordBuf(p)
	}
	return out
}

// OpenedForTest drops the pool's opening spare from its goal, as a stream's
// first roll does before its take, and reports whether it dropped it.
func (p *Pool) OpenedForTest() bool { return p.opened() }

// OpeningRefusedForTest gives the opening spare back, as a first roll that
// installed no content segment does.
func (p *Pool) OpeningRefusedForTest() { p.openingRefused() }

// EntriesCapForTest reports the capacity of the stream's catalog entries
// under appendMu, so a test sees whether a segment's reservations grew it.
func (s *Stream) EntriesCapForTest() int {
	s.appendMu.Lock()
	defer s.appendMu.Unlock()
	return cap(s.entries)
}

// EntriesForTest returns the stream's active catalog entries and its recycled
// spare, so a check can hold a backing array alive while comparing identities.
func (s *Stream) EntriesForTest() (entries, spare []format.CatalogEntry) {
	s.appendMu.Lock()
	defer s.appendMu.Unlock()
	return s.entries, s.entriesSpare
}

// EntriesOffsetsForTest reports the active segment's catalog entries'
// record offsets in the order the stream keeps them.
func (s *Stream) EntriesOffsetsForTest() []int64 {
	s.appendMu.Lock()
	defer s.appendMu.Unlock()
	offs := make([]int64, len(s.entries))
	for i := range s.entries {
		offs[i] = s.entries[i].RecordOffset
	}
	return offs
}

// DirtyForTest reports whether the reference's descriptor has a write no sync
// has covered.
func (r Ref) DirtyForTest() bool { return r.e.dirty() }

// CondChunk is the most one write of zeros covers, FillPiece how many bytes
// of a conditioned make's zeros are written between two syncs, and
// ConditionPiece the same for a conditioning.
const (
	CondChunk      = condChunk
	FillPiece      = fillPiece
	ConditionPiece = condPiece
)

// MakeConditioned is the pool's conditioned make, halted once halt is done.
func (m *Maker) MakeConditioned(halt context.Context) (core.SegmentID, error) {
	return m.makeConditioned(halt)
}
