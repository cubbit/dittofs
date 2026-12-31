package datapath

import (
	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/index"
)

// Settle drops the removal and loss markers of file id at or below v, and
// never a held extent, then re-tests the records registered live of the
// file with the liveness tracker: a removal, release or loss record whose
// marker the settle covered may now be droppable, and its release is what
// lets its segment retire. It appends nothing, persists nothing, takes the
// file's index lock for the settle and the tracker's registry lock for the
// re-test. It does nothing on a closed handle, and leaves another share's
// markers untouched — the re-test names only records already droppable by
// the index's own answer, the same answer any later event of the file
// would give.
//
// v is also the caller's word that metadata has committed every change of
// the file up to it (RFC 1 §3.10), so it ends, as a stamp reaching it would,
// what an existence-committed version was kept for until a successor at or
// below v committed — the word a removal, which no offer carries, gives
// only here. That ending moves the file's bytes, so it holds the file's
// append domain as every mover does; Settle itself never waits on that
// domain, which a write holds across its append: the word is recorded at
// once, moving no byte, so every later drop reads it, and the drop it owes
// now runs aside, as one more call of the share that Close drains — only
// when the word ends a keep of a file the share owns, the rare case of a
// successor whose stamp was lost.
//
// decision: Settle never waits on the file's append domain — a write holds
// that domain across its append, so waiting there would block the caller's
// commit behind every in-flight write — and the keep-ending drop the word
// owes runs as one more share call that Close drains, the word published
// first so every later drop reads it. Overturned by a caller that must know
// the drop's outcome before its next step, which would need the wait.
func (c *Core) Settle(s *Share, id core.FileID, v core.Version) {
	exit, err := s.enter()
	if err != nil {
		return
	}
	defer exit()
	c.index.SettleFor(s.Tag, id, v)
	if c.checkTag(s, id) == nil && c.index.RaiseCommitted(id, v) {
		if exitWord, err := s.enter(); err == nil {
			go func() {
				defer exitWord()
				unlock := c.domains.Lock(id)
				c.commitWord(id, v)
				unlock()
			}()
		}
	}
	// The settle's relay to the liveness tracker, fired only after the
	// index settle ran: the re-test event a registered removal or loss
	// record of the file waits to be released by.
	c.liveness.Retest(id)
}

// Extents returns the extents of file id the journal holds, in offset order.
// Neighbouring pieces of one record that differ only in their offloaded bit
// come back as one extent.
func (c *Core) Extents(s *Share, id core.FileID) ([]core.Extent, error) {
	exit, err := s.enter()
	if err != nil {
		return nil, err
	}
	defer exit()
	if err := c.checkTag(s, id); err != nil {
		return nil, err
	}
	var placedBuf [spanScratchPieces]index.Placed
	var missingBuf [spanScratchPieces]core.Extent
	placed, _ := c.index.SpanInto(id, core.Extent{Off: 0, Len: 1<<63 - 1}, placedBuf[:0], missingBuf[:0])
	var out []core.Extent
	for _, p := range placed {
		out = append(out, p.Extent)
	}
	return out, nil
}

// Files returns the share's files that hold an extent, an unsettled marker or
// an unread header-only record, each once, in no order; nothing once the
// handle is closed. The unread set is read before the index: a record that
// reads puts its marker in the index before it leaves the set, so its file is
// never missed between the two.
func (c *Core) Files(s *Share) []core.FileID {
	exit, err := s.enter()
	if err != nil {
		return nil
	}
	defer exit()
	unread := c.unread.Files(s.Tag)
	files := c.index.Files(s.Tag)
	if len(unread) == 0 {
		return files
	}
	listed := make(map[core.FileID]bool, len(files))
	for _, id := range files {
		listed[id] = true
	}
	for _, id := range unread {
		if !listed[id] {
			files = append(files, id)
		}
	}
	return files
}

// Unsynced returns what of id no completed sync covers yet, with an unread
// record of the file or its share owed as a Sync would refuse it; the zero
// answer once the handle is closed. Unlike Sync it does not check the file's
// tag: id must be a file of s, and one of another share is answered with its
// own state.
func (c *Core) Unsynced(s *Share, id core.FileID) core.Unsynced {
	exit, err := s.enter()
	if err != nil {
		return core.Unsynced{}
	}
	defer exit()

	u := c.dur.Unsynced(id)
	u.Owed = u.Owed || c.unread.FilesUnread(id) || c.unread.TagsUnread(s.Tag) ||
		len(c.unread.ContentRefs(id)) > 0

	return u
}

// LiveRecords reports how many header-only record registrations the journal's
// liveness registry holds live. It is the read-out the inspection surface
// serves its callers; see the tracker's own LiveRecords for what the count
// is.
func (c *Core) LiveRecords() int { return c.liveness.LiveRecords() }
