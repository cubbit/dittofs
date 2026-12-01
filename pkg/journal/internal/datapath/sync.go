package datapath

import (
	"context"
	"fmt"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Sync returns once every record of the named files appended before the call
// is durable, through the durability layer's Sync, whose answers it returns as
// they are: the per-stream marks on success, a *core.SyncError for a failed
// window, reported once per file, ctx.Err() when ctx is done first,
// core.ErrClosed once the layer stopped.
//
// A done ctx is refused first, then a handle whose close began, then a file
// of another share, with core.ErrOtherShare naming both tags; a refusal syncs
// nothing, clears no file's mark and returns no marks, the files of this share
// it names included. No lock domain is held across the wait: the tag checks
// release the file index before it, and the file's append domain is never
// taken, since the layer's worker takes it to complete the sync. The call
// counts as in flight on the handle, so the handle's Close waits for it.
func (c *Core) Sync(ctx context.Context, s *Share, ids ...core.FileID) ([]core.SyncMark, error) {
	exit, err := beginCall(ctx, s)
	if err != nil {
		return nil, err
	}
	defer exit()
	for _, id := range ids {
		if err := c.checkTag(s, id); err != nil {
			return nil, err
		}
	}
	// A Sync naming a file with an unread header-only record fails with
	// ErrUnreadable and syncs nothing: committing the file past the record
	// could answer a write whose effect the record names, and the journal
	// never commits or offloads an unread file. The gate is retried first —
	// an unread record that reads and verifies is re-applied on the spot
	// (retryGatedUnread) — and a forget-shaped record gates the share tag
	// instead of a file.
	for _, id := range ids {
		if err := c.retryGatedUnread(ctx, id, s.Tag); err != nil {
			return nil, err
		}
		if c.unread.FilesUnread(id) || c.unread.TagsUnread(s.Tag) {
			return nil, fmt.Errorf("%w: file %x holds an unread record", core.ErrUnreadable, id.Bytes())
		}
		// A content record is applied by the read of its own extent, so a
		// Sync naming its file does not wait for anyone to re-apply it:
		// the applied notion its gate would serve is metadata's, which a
		// durability-marked Sync cannot answer while the journal can name
		// no record metadata could (the applied-source split the Since site
		// names). The reference calls Sync over what the index holds — so
		// an unread record it names does not exist — and a Sync naming such
		// a file defers, in line with its read's ErrUnreadable, because the
		// content-codec cannot mark what whose bytes it cannot transfer.
		// decision: the live half is Index.Names — a ref the index no
		// longer names is dead (superseded in place, its bytes never
		// serve), and a file whose only unread records are dead must not
		// gate on them until a reclaim pass prunes. The content arm is
		// read-driven: no re-apply exists for content kinds, so the gate
		// lifts only after a ReadAt of the file named the record and read
		// its bytes — a Sync that finds itself gated retries nothing but
		// fails, and any retry of the Sync is the caller's own (a caller
		// that retries after its read answers is the natural one, not a
		// behaviour this method claims to exist).
		if c.unread.FilesHoldingContentUnread(id, func(ats []index.RecordAt) bool {
			if len(ats) == 0 {
				return false
			}
			for _, at := range ats {
				if c.index.Names(id, at) {
					return true
				}
			}
			return false
		}) {
			return nil, fmt.Errorf("%w: file %x holds an unread record", core.ErrUnreadable, id.Bytes())
		}
	}
	// decision: a read-only journal adds no refusal of its own here; the
	// layer's answers are RFC 1's. A file whose header-only record the
	// transition undid fails every Sync with the bare ErrJournalReadOnly
	// (§5.4: "every Sync that waits on one fails"); a file with a write in a
	// failed window gets that failure once, as a SyncError wrapping the
	// refusal, and the Sync after it reports only what happened since (§5.3);
	// a file whose records were all synced before the transition, or a Sync
	// naming no file, answers nil with its marks, since nothing it waits on
	// was failed. The engine reads the bare refusal as "the removal was
	// undone" and retries a removal whose Sync answered nil, so a blanket
	// refusal here would fail removals the journal made durable. Overturned
	// if RFC 1 §5.4 comes to refuse every Sync on a read-only journal, which
	// would change the engine's undid contract with it.
	return c.dur.Sync(ctx, ids...)
}

// latestRecord returns the whole place of the file's newest record the index
// names, and that record's sequence number: Config.Latest, which a Sync that
// names a file holding nothing unsynced takes its mark from. The index keeps
// the newest place it names per file (Index.Newest) but not the record's
// number or length, so the record's header is read through its stream, which
// the caller never holds and which no file's append domain is held across. A
// header that does not read leaves the file unmarked: a mark is built only
// from numbers the storage itself names.
func (c *Core) latestRecord(id core.FileID) (segment.Location, core.Seq, bool) {
	best, ok := c.index.Newest(id)
	if !ok {
		return segment.Location{}, 0, false
	}
	head := make([]byte, format.RecordHeaderSize)
	if _, err := c.streams.For(id).ReadAt(best.Segment, head, int64(best.Offset)); err != nil {
		return segment.Location{}, 0, false
	}
	h, err := format.DecodeRecordHeader(head, c.identity, best.Segment, int64(best.Offset))
	if err != nil {
		return segment.Location{}, 0, false
	}
	return segment.Location{Segment: best.Segment, Off: int64(best.Offset), Len: h.Size()}, h.Seq, true
}
