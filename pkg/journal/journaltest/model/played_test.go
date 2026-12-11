package model

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"slices"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal"
)

// refuseOther is the journal's answer to a call through tag on id when
// another share has the file: refused while it holds anything, otherwise
// accepted.
func refuseOther(j *Model, id journal.FileID, tag journal.ShareTag) error {
	if f := j.files[id]; f != nil && f.tag != tag && f.holdsAnything() {
		return journal.ErrOtherShare
	}
	return nil
}

// offerAll is the offer a journal played by model j makes for file id through
// through: every dirty run at or below it, with the bytes it holds.
func offerAll(j *Model, id journal.FileID, through journal.Version) journal.Offer {
	st := j.current(id)
	o := journal.Offer{ID: id}
	bytes := offered{}
	for _, r := range st.runs() {
		if r.offloaded || r.ver.Compare(through) > 0 {
			continue
		}
		if n := len(o.Dirty); n > 0 && o.Dirty[n-1].Version == r.ver && end(o.Dirty[n-1].Extent) == r.ext.Off {
			o.Dirty[n-1].Extent.Len += r.ext.Len
		} else {
			o.Dirty = append(o.Dirty, journal.OfferedExtent{Extent: r.ext, Version: r.ver})
		}
		if len(o.Dirty) == 1 || r.ver.Compare(o.Oldest) < 0 {
			o.Oldest = r.ver
		}
		o.Newest = maxVersion(o.Newest, r.ver)
		for off := r.ext.Off; off < end(r.ext); off++ {
			bytes[off] = st.cells()[off].b
		}
	}
	o.Offered = bytes
	return o
}

// limitOffer cuts o to its first limit bytes, the last extent kept cut short,
// as a journal keeping to a limit above zero does.
func limitOffer(o journal.Offer, limit int64) journal.Offer {
	if limit <= 0 || len(o.Dirty) == 0 {
		return o
	}
	var kept []journal.OfferedExtent
	for _, d := range o.Dirty {
		if limit <= 0 {
			break
		}
		d.Extent.Len = min(d.Extent.Len, limit)
		limit -= d.Extent.Len
		kept = append(kept, d)
	}
	o.Dirty = kept
	o.Oldest, o.Newest = kept[0].Version, kept[0].Version
	for _, d := range kept {
		if d.Version.Compare(o.Oldest) < 0 {
			o.Oldest = d.Version
		}
		o.Newest = maxVersion(o.Newest, d.Version)
	}
	return o
}

// loseUnsynced makes the state of a journal played by model j, just crashed
// and reopened, a random one of those the crash allows: each uncertain write
// or fill split at a random point, and each piece and uncertain record kept or
// lost.
func loseUnsynced(j *Model, rng *rand.Rand, kind CrashKind) {
	for _, id := range sortedIDs(j) {
		f := j.files[id]
		if !f.unresolved {
			continue
		}
		var recs []*record
		for _, r := range f.recs {
			if r.uncertain && len(r.data) > 1 && rng.IntN(2) == 0 {
				k := 1 + rng.IntN(len(r.data)-1)
				recs = append(recs, r.piece(0, k), r.piece(k, len(r.data)))
				continue
			}
			recs = append(recs, r)
		}
		f.recs = recs
		before := slices.Clone(recs) // adopt filters f.recs, and so recs, in place
		durable := map[*record]bool{}
		for _, r := range recs {
			// Durable before the crash, which a reordering or torn crash
			// does not make of the pieces it keeps.
			durable[r] = !r.uncertain
		}
		candidate{items: f.items(), mask: rng.Uint32()}.adopt(f, kind == CrashLost)
		keepPrefixes(f, before, durable, kind)
	}
}

// keepPrefixes makes the journal's state one a crash can leave: a write comes
// back as a prefix of itself, since a later piece's segment is taken only once
// the earlier piece's was sealed and synced. Of the pieces in before, the
// state f was resolved from, every piece after one that was lost goes too,
// except one durable before the crash. A crash that reorders keeps a fill's
// pieces independently, as prefixBroken allows.
func keepPrefixes(f *file, before []*record, durable map[*record]bool, kind CrashKind) {
	have := map[*record]bool{}
	for _, r := range f.recs {
		have[r] = true
	}
	pieces := slices.Clone(before)
	slices.SortFunc(pieces, func(a, b *record) int { return cmp.Compare(a.ext.Off, b.ext.Off) })
	cut := map[uint64]bool{}
	for _, r := range pieces {
		if r.data == nil {
			continue
		}
		switch {
		case r.kind == kindFill && kind.reorders():
			// A fill's pieces are independent writes under this crash.
		case durable[r]:
			// Durable before the crash, and so is every piece before it.
		case cut[r.seq]:
			delete(have, r)
		case !have[r]:
			cut[r.seq] = true
		}
	}
	f.recs = slices.DeleteFunc(f.recs, func(r *record) bool { return !have[r] })
	f.countLive()
}

// played is a Target played by a second model: it answers every call as the
// RFC allows, and after a crash keeps a random state of those the crash
// allows. It is the honest journal the runner's own tests drive.
//
// It keeps a file's tag while its records may be on disk, as a journal does:
// a call through another share is refused until a repack has run since the
// file last took a record and no longer holds anything, and accepted after.
type played struct {
	t     testing.TB
	j     *Model
	floor journal.Version

	// dropped holds the files a repack ran over after they held nothing:
	// their records are gone, and another share may claim them.
	dropped map[journal.FileID]bool

	// reservations are the model's records of the reservations granted.
	reservations []*Reserved

	// figure is the mark of each stream's last sync, as SyncMarks serves
	// them; recorded is what the caller recorded, the latest of each stream,
	// which a restart hands the open. Both keep what they were given.
	// armed is whether a window failure waits for its sync; ring is the loss
	// events it has reported, oldest first.
	armed bool
	ring  []journal.LossEvent

	// torn is whether the next write is torn, faulted whether one was since
	// the target was asked, and spent the version the torn write drew.
	torn, faulted bool
	spent         journal.Version

	figure   map[uint32]journal.SyncMark
	recorded map[uint32]journal.SyncMark
	seq      uint64
}

func newPlayed(t testing.TB) *played {
	return &played{t: t, j: New(), dropped: map[journal.FileID]bool{}, figure: map[uint32]journal.SyncMark{}, recorded: map[uint32]journal.SyncMark{}}
}

// refuse is the journal's answer to a call through tag on id when another
// share has the file. A call it does not refuse may append a record, so the
// file is no longer one a repack dropped.
func (p *played) refuse(id journal.FileID, tag journal.ShareTag) error {
	f := p.j.files[id]
	if f != nil && f.tag != tag && (f.holdsAnything() || !p.dropped[id]) {
		return journal.ErrOtherShare
	}
	delete(p.dropped, id)
	return nil
}

// Forget drops every file of the share's tag, as a journal does.
func (p *played) Forget(_ context.Context, i int) error {
	p.lose(tagOf(i))
	for _, id := range p.j.Forget(tagOf(i)) {
		delete(p.dropped, id)
	}
	return nil
}

// Repack drops the records of every file that holds nothing.
func (p *played) Reconciled(context.Context) error { return nil }

func (p *played) Repack(context.Context) error {
	for id, f := range p.j.files {
		if !f.holdsAnything() {
			p.dropped[id] = true
		}
	}
	return nil
}

// lose drops every reservation of share i's tag, or of every share, as the
// handle closing does.
func (p *played) lose(tag journal.ShareTag) {
	for _, r := range p.reservations {
		if tag == 0 || r.tag == tag {
			r.Lose()
		}
	}
}

func (p *played) Share(i int) Handle                     { return playedHandle{p, tagOf(i)} }
func (p *played) View(i int) View                        { return modelView{p.j, tagOf(i)} }
func (p *played) Floor() journal.Version                 { return p.floor }
func (p *played) Reopen() error                          { return p.restart(CrashLost, 0) }
func (p *played) Crash(kind CrashKind, arg uint64) error { return p.restart(kind, arg) }

// restart crashes the journal and reopens it with a floor above every version
// issued, keeping a state the crash allows that seed chooses.
func (p *played) restart(kind CrashKind, seed uint64) error {
	p.armed, p.ring, p.torn = false, nil, false
	p.lose(0)
	p.must(p.j.CrashOf(kind))
	p.floor = journal.Version{Counter: p.j.issued.Counter + 1}
	p.must(p.j.Reopen(p.floor))
	loseUnsynced(p.j, rand.New(rand.NewPCG(seed, ^seed)), kind)
	return nil
}

// must fails the test when the model playing the journal refuses its own
// answer: the played journal, not the journal under test, is wrong.
func (p *played) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatalf("the played journal refused its own answer: %v", err)
	}
}

// issue returns the next version the journal issues: above every version it
// issued, every version on disk and the floor. held is the versions the call
// may not spend; the error is the refusal for the version limit when it
// leaves fewer.
func (p *played) issue(held uint64) (journal.Version, error) {
	if p.j.owed(held, 1) {
		return journal.Version{}, &journal.NoSpaceError{Limit: journal.LimitVersion, Missing: 1, Unit: journal.UnitVersions}
	}
	return journal.Version{Counter: p.j.Issued().Counter + 1}, nil
}

// Draw issues a version, as the journal does beside the reservations' held.
func (p *played) Draw() (journal.Version, error) {
	v, err := p.issue(p.j.heldVersions())
	p.must(p.j.Draw(v, err))
	return v, err
}

// Spent is the version a torn write drew, which the journal issues to no
// file: the played journal retries nothing.
func (p *played) Spent() journal.Version { return p.spent }

// ReservationSpent is none, as Spent is.
func (p *played) ReservationSpent() int { return 0 }

func (p *played) NextVersion() journal.Version {
	return journal.Version{Counter: p.j.Issued().Counter + 1}
}

// RecordMarks keeps the latest mark of each stream, as a caller does.
func (p *played) RecordMarks(marks []journal.SyncMark) {
	for _, m := range marks {
		if m.Sequence > p.recorded[m.Stream].Sequence {
			p.recorded[m.Stream] = m
		}
	}
}

func (p *played) Losses() []journal.LossEvent { return slices.Clone(p.ring) }

// ReadOnly is never: a played journal fails a window and stays writable.
func (p *played) ReadOnly() (bool, []IndexPiece) { return false, nil }

// streamOf is the stream a played journal appends file id to: the parity of
// the model's file number, which ends the ID, so two of a sequence's four
// files share each.
func streamOf(id journal.FileID) byte {
	b := id.Bytes()
	return b[len(b)-1] & 1
}

// fail fails the window of the stream of the first file of a Sync that holds
// unsynced content, when one is armed: every unsynced write and fill of every
// file of that stream is dropped, each as the events its live pieces make, or
// its whole extent when it has none live. A played journal has no segments, so
// the stream stands in for the segment a window belongs to.
func (p *played) fail(tag journal.ShareTag, ids []journal.FileID) {
	unsynced := func(r *record) bool {
		return !r.durable && !r.dropped && (r.kind == kindWrite || r.kind == kindFill) && len(r.data) > 0
	}
	trigger := slices.IndexFunc(ids, func(id journal.FileID) bool {
		f := p.j.files[id]
		return f != nil && f.tag == tag && slices.ContainsFunc(f.recs, unsynced)
	})
	if !p.armed || trigger < 0 {
		return
	}
	p.armed = false
	var events []journal.LossEvent
	for _, id := range sortedIDs(p.j) {
		f := p.j.files[id]
		if streamOf(id) != streamOf(ids[trigger]) {
			continue
		}
		live := derive(f, all).spans
		for _, r := range f.recs {
			if !unsynced(r) {
				continue
			}
			named := false
			for _, s := range live {
				if s.rec == r {
					events = append(events, journal.LossEvent{Share: f.tag, File: id, Extent: s.ext, Version: r.ver, Reason: journal.LossFailedWindow})
					named = true
				}
			}
			if !named {
				events = append(events, journal.LossEvent{Share: f.tag, File: id, Extent: r.ext, Version: r.ver, Reason: journal.LossFailedWindow})
			}
		}
	}
	for _, ev := range events {
		ev.SeqNum = uint64(len(p.ring)) + 1
		p.ring = append(p.ring, ev)
		p.must(p.j.Lose(ev))
	}
}

// FailWindow arms the played journal's next window failure when it holds any
// content.
func (p *played) FailWindow() bool {
	for _, f := range p.j.files {
		if derive(f, all).holds() {
			p.armed = true
			return true
		}
	}
	return false
}

// FailWrite arms the played journal's next write to be torn when it holds
// any content.
func (p *played) FailWrite(int) bool {
	for _, f := range p.j.files {
		if derive(f, all).holds() {
			p.torn = true
			return true
		}
	}
	return false
}

func (p *played) WriteFaulted() bool {
	f := p.faulted
	p.faulted = false
	return f
}

// Advance does nothing: a played journal has no timer.
func (p *played) Advance(int) {}

func (p *played) SyncMarks() []journal.SyncMark {
	return slices.SortedFunc(maps.Values(p.figure), func(a, b journal.SyncMark) int { return cmp.Compare(a.Stream, b.Stream) })
}

// mark is the mark a sync of a file through tag returns: the share's own
// stream, its one segment, and a position that grows with every sync. The
// double always uses segment 1, so the consistency check's cross-segment
// branch is never exercised by it; the journal-side rows cover that.
func (p *played) mark(tag journal.ShareTag) journal.SyncMark {
	p.seq++
	m := journal.SyncMark{Stream: uint32(tag), Segment: 1, Through: int64(p.seq) * 8, Offset: int64(p.seq) * 8, Sequence: p.seq}
	p.figure[m.Stream] = m
	return m
}

func (p *played) SetVersionLimit(mark journal.Version) error {
	var err error
	if mark.Epoch != 0 {
		err = journal.ErrUnknownFormat
	}
	p.must(p.j.SetVersionLimit(mark, err))
	return err
}

type playedHandle struct {
	p   *played
	tag journal.ShareTag
}

func (h playedHandle) WriteAt(_ context.Context, id journal.FileID, off int64, b []byte, mtime int64) (journal.Version, error) {
	var v journal.Version
	err := h.p.refuse(id, h.tag)
	switch {
	case err == nil && len(b) == 0:
		err = journal.ErrZeroLength
	case err == nil:
		v, err = h.p.issue(h.p.j.heldVersions())
	}
	if err == nil && h.p.torn {
		// The tear fires on the first write that reaches a segment: the
		// version it drew is spent, and the write returns the device's error.
		// Spent goes first, for the torn record the model now holds carries
		// the version the counter then sits at.
		h.p.torn, h.p.faulted, h.p.spent = false, true, v
		h.p.must(h.p.j.Spent(v))
		h.p.must(h.p.j.WriteTorn(h.tag, id, off, b, mtime, syscall.EIO))
		return journal.Version{}, syscall.EIO
	}
	h.p.must(h.p.j.WriteAt(h.tag, id, off, b, mtime, v, err))
	return v, err
}

func (h playedHandle) Sync(_ context.Context, ids ...journal.FileID) ([]journal.SyncMark, error) {
	var err error
	for _, id := range ids {
		err = cmp.Or(err, h.p.refuse(id, h.tag))
	}
	if err == nil {
		h.p.fail(h.tag, ids)
		if owed := h.p.j.unreportedAmong(h.tag, ids); len(owed) > 0 {
			err = &journal.SyncError{Files: owed, Err: errors.New("played: the window's sync failed")}
		}
	}
	h.p.must(h.p.j.Sync(h.tag, ids, err))
	if err != nil {
		return nil, err
	}
	return []journal.SyncMark{h.p.mark(h.tag)}, nil
}

func (h playedHandle) ReadAt(ctx context.Context, id journal.FileID, off int64, b []byte) (int, []journal.Extent, []journal.Held, journal.Version, error) {
	if err := h.p.refuse(id, h.tag); err != nil {
		return 0, nil, nil, journal.Version{}, err
	}
	return modelView{h.p.j, h.tag}.ReadAt(ctx, id, off, b)
}

func (h playedHandle) Fill(_ context.Context, id journal.FileID, off int64, b []byte, asOf, v journal.Version) error {
	err := h.p.refuse(id, h.tag)
	if err == nil && h.p.j.current(id).change.Compare(asOf) > 0 {
		err = journal.ErrStaleFill
	}
	h.p.must(h.p.j.Fill(h.tag, id, off, b, asOf, v, err))
	return err
}

func (h playedHandle) Offload(ctx context.Context, id journal.FileID, through journal.Version, limit, widen int64, fn func(context.Context, journal.Offer, func([]journal.Extent) error) error) error {
	j := h.p.j
	if err := h.p.refuse(id, h.tag); err != nil {
		h.p.must(j.EndOffer(h.tag, id, through, nil, err))
		return err
	}
	o := limitOffer(offerAll(j, id, through), limit)
	if len(o.Dirty) == 0 {
		h.p.must(j.EndOffer(h.tag, id, through, nil, nil))
		return nil
	}
	h.p.must(j.Offer(h.tag, id, through, limit, widen, o))
	ended := false
	report := func(es []journal.Extent) error {
		var err error
		for _, e := range es {
			switch {
			case ended:
				err = journal.ErrOfferEnded
			case e.Len <= 0:
				err = cmp.Or(err, journal.ErrZeroLength)
			case !slices.ContainsFunc(o.Dirty, func(d journal.OfferedExtent) bool { _, ok := intersect(d.Extent, e); return ok }):
				err = journal.ErrNotOffered
			}
		}
		h.p.must(j.Report(h.tag, id, es, err))
		return err
	}
	err := fn(ctx, o, report)
	ended = true
	h.p.must(j.EndOffer(h.tag, id, through, err, err))
	return err
}

func (h playedHandle) Release(_ context.Context, id journal.FileID, es []journal.Extent) error {
	err := h.p.refuse(id, h.tag)
	if err == nil {
		st := h.p.j.current(id)
		for off := range st.cells() {
			if !st.bits()[off] && slices.ContainsFunc(es, func(e journal.Extent) bool { return covers(e, off) }) {
				err = journal.ErrNotOffloaded
				break
			}
		}
	}
	h.p.must(h.p.j.Release(h.tag, id, es, err))
	return err
}

// remove answers a removal: refused through another share, and for a
// zero-length extent, otherwise given the next version.
func (h playedHandle) remove(id journal.FileID, zero bool, apply func(v journal.Version, err error) error) (journal.Version, error) {
	var v journal.Version
	err := h.p.refuse(id, h.tag)
	switch {
	case err == nil && zero:
		err = journal.ErrZeroLength
	case err == nil:
		v, err = h.p.issue(h.p.j.heldVersions())
	}
	h.p.must(apply(v, err))
	return v, err
}

func (h playedHandle) Truncate(_ context.Context, id journal.FileID, size int64) (journal.Version, error) {
	return h.remove(id, false, func(v journal.Version, err error) error { return h.p.j.Truncate(h.tag, id, size, v, err) })
}

func (h playedHandle) Deallocate(_ context.Context, id journal.FileID, e journal.Extent) (journal.Version, error) {
	return h.remove(id, e.Len == 0, func(v journal.Version, err error) error { return h.p.j.Deallocate(h.tag, id, e, v, err) })
}

func (h playedHandle) CloneTarget(_ context.Context, id journal.FileID, spec journal.CloneSpec) (journal.Version, error) {
	return h.remove(id, spec.Len == 0, func(v journal.Version, err error) error { return h.p.j.CloneTarget(h.tag, id, spec, v, err) })
}

func (h playedHandle) Delete(_ context.Context, id journal.FileID) (journal.Version, error) {
	return h.remove(id, false, func(v journal.Version, err error) error { return h.p.j.Delete(h.tag, id, v, err) })
}

func (h playedHandle) Settle(id journal.FileID, v journal.Version) {
	h.p.must(h.p.j.Settle(h.tag, id, v))
}

func (h playedHandle) DropOlder(_ context.Context, id journal.FileID, e journal.Extent, below journal.Version) (err error) {
	if e.Len == 0 {
		return journal.ErrZeroLength
	}
	if e.Off < 0 {
		return journal.ErrInvalidExtent
	}
	if rerr := h.p.refuse(id, h.tag); rerr != nil {
		return rerr
	}
	h.p.must(h.p.j.DropOlder(h.tag, id, e, below, nil))
	return nil
}

// Reserve grants every ask of something the version limit leaves versions for.
func (h playedHandle) Reserve(n int64, writes int) (Reservation, error) {
	var err error
	if n <= 0 || writes <= 0 {
		err = journal.ErrInvalidExtent
	}
	if err == nil && h.p.j.owed(h.p.j.heldVersions(), uint64(writes)) {
		err = &journal.NoSpaceError{Limit: journal.LimitVersion, Missing: 1, Unit: journal.UnitVersions}
	}
	r, mis := h.p.j.Reserve(h.tag, n, writes, err)
	h.p.must(mis)
	if err != nil {
		return nil, err
	}
	h.p.reservations = append(h.p.reservations, r)
	return playedReservation{h, r}, nil
}

type playedReservation struct {
	h playedHandle
	r *Reserved
}

// WriteAt answers as the journal does, in its order: a dropped reservation
// first, then another share's file, a zero-length write, a closed
// reservation, and last the reservation's own holding, where it takes the
// write whenever the model allows it.
func (r playedReservation) WriteAt(_ context.Context, id journal.FileID, off int64, b []byte, mtime int64) (journal.Version, error) {
	var v journal.Version
	err := r.h.p.refuse(id, r.r.tag)
	n := int64(len(b))
	switch {
	case r.r.state == reservedGone:
		err = journal.ErrClosed
	case err != nil || n == 0:
	case r.r.state == reservedClosed:
		err = journal.ErrClosed
	case r.r.certainlyShort(n):
		err = journal.ErrReservationExhausted
	default:
		v, err = r.h.p.issue(0)
	}
	r.h.p.must(r.h.p.j.ReservationWrite(r.r, id, off, b, mtime, v, err))
	return v, err
}

func (r playedReservation) Close() error {
	var err error
	if r.r.state != reservedLive {
		err = journal.ErrClosed
	}
	r.h.p.must(r.h.p.j.ReservationClose(r.r, err))
	return err
}
