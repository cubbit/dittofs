package capacity

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// The credit a lane leases at a time: enough that a stream's writes cross the
// capacity mutex once per this many, few enough that what the lanes hold is a
// small part of any bound a test or a reservation meets — and every refusal
// recalls it first, so it never refuses a write the bound has room for.
const (
	leaseVersions = 64
	leaseEntries  = 128
)

// lane is one append stream's share of the admission: the room granted on the
// stream, and the versions and index entries the stream has leased from the
// journal-wide figures, so a write that fits its stream's room is admitted
// under the lane alone and never crosses the capacity mutex.
//
// The leased credit stays counted in the journal-wide figures — versions in
// heldVersions, entries in pendingEntries — exactly as a reservation's are, so
// no other admission can spend it; a take that would refuse for want of either
// first recalls every lane's credit (reclaim), so leased credit never refuses a
// write the bound has room for. What a lane's takes drew and its grants handed
// to the index stays counted there too, as drawn and claimed, until a fold
// lowers the figures by it: the figures stand above the truth by those amounts
// until then, so a check against them fails closed, and every refusal folds
// first.
//
// decision: mu is a leaf of the capacity domain: a take on the lane takes it
// alone and acquires nothing under it — the index's pre-check runs before it,
// the room is an atomic load and the version draw one compare and swap. Only
// a holder of the capacity mutex takes it beside other locks: a section holds
// its own lane's and may recall the others' under it, and a fold or a recall
// takes each in turn. Every path that holds two lane locks holds the capacity
// mutex first, so lane locks cannot form a cycle among themselves, and
// nothing is ever acquired under a lane lock outside the capacity mutex. It
// is a plain mutex, unranked, as core.TagCells' leaf is: RFC 1 §8.3 forbids
// holding two ranked locks of one domain, which a ranked lane lock under the
// capacity mutex would be, so the lockorder recorder does not see it.
// Overturned by any lock other than another lane's acquired under mu.
type lane struct {
	mu sync.Mutex

	// room is the room bytes granted on the stream and not yet appended: the
	// room a later take sees is what the stream names less this. A take moves
	// it up under mu, so two takes never claim one window; a landing and a
	// release move it down with no lock, which only ever leaves a take
	// reading more granted than is, failing closed.
	room atomic.Int64

	// covered is the lane's open covered grants. freeSlots recycles their
	// protection storage; both are guarded by mu.
	covered   map[*claimSlot]struct{}
	freeSlots []*claimSlot
	// spareHolders counts the lane's open grants that can displace a
	// covered claim: a take whose bytes pass the room, and a reservation
	// draw. While one is open, a covered take protects itself. It is atomic
	// because a grant's release moves it without the lane lock.
	spareHolders atomic.Int64

	// versions is the version credit the lane holds, counted in
	// heldVersions; drawn is what the lane's takes drew of it since the last
	// fold, still counted there. Both move only under mu; versions is an
	// atomic so a take can see an empty lane before it asks the index.
	versions atomic.Uint64
	drawn    uint64

	// entries is the index entry credit the lane holds, counted in
	// pendingEntries: leased, or handed back by a grant that never published
	// it. claimed is what the lane's grants handed to the index since the last
	// fold, still counted there. A take spends entries under mu; a release
	// and a publish add to them with no lock; a fold swaps them out under mu
	// and the capacity mutex.
	entries, claimed atomic.Int64

	// seeded names the tags whose share figure the admission has seeded, so
	// a take on this lane knows it without the capacity mutex. A tag once
	// seeded stays so (seedFor). Guarded by mu.
	seeded map[core.ShareTag]bool

	// The lanes of neighbouring streams are written by different cores on
	// every write: the pad keeps one lane's words off the next one's line.
	_ [64]byte
}

// claimSlot is a covered grant's protection storage, recycled on its lane so
// the grant stays on the caller's stack. pins and done, guarded by the lane's
// mu, keep a protector off a recycled slot.
//
// decision: freeSlots grows to the lane's peak concurrent covered grants and
// never shrinks, so recycling keeps the grant on the caller's stack without
// unbounded storage. A slot returns only when its owner is done and its pins
// are zero.
type claimSlot struct {
	lane  *lane
	state grantState
	pins  int
	done  bool
}

// coveredSlotLocked pops a reusable slot; the caller holds mu.
func (ln *lane) coveredSlotLocked() *claimSlot {
	if n := len(ln.freeSlots); n > 0 {
		s := ln.freeSlots[n-1]
		ln.freeSlots[n-1] = nil
		ln.freeSlots = ln.freeSlots[:n-1]
		return s
	}
	return &claimSlot{lane: ln}
}

// freeSlotLocked recycles s; the caller holds mu and no other reference remains.
func (ln *lane) freeSlotLocked(s *claimSlot) {
	s.state.handle = segment.Hold{}
	s.state.hold.Store(nil)
	s.state.life.Store(0)
	s.done = false
	ln.freeSlots = append(ln.freeSlots, s)
}

// unpin drops a protector's pin and recycles s once the owner has finished.
func (s *claimSlot) unpin() {
	ln := s.lane
	ln.mu.Lock()
	s.pins--
	if s.pins == 0 && s.done {
		ln.freeSlotLocked(s)
	}
	ln.mu.Unlock()
}

// laneOf returns the stream's lane, or nil when no take has made it yet.
func (c *Capacity) laneOf(stream int) *lane {
	if ls := c.lanes.Load(); ls != nil && stream >= 0 && stream < len(*ls) {
		return (*ls)[stream]
	}
	return nil
}

// ensureLane returns the stream's lane, making it first. Called with mu held.
func (c *Capacity) ensureLane(stream int) *lane {
	if ln := c.laneOf(stream); ln != nil {
		return ln
	}
	var old []*lane
	if ls := c.lanes.Load(); ls != nil {
		old = *ls
	}
	grown := make([]*lane, max(stream+1, len(old)))
	copy(grown, old)
	for i := range grown {
		if grown[i] == nil {
			grown[i] = &lane{seeded: make(map[core.ShareTag]bool)}
		}
	}
	c.lanes.Store(&grown)
	return grown[stream]
}

// fold lowers the journal-wide figures (an unsigned subtract is an add of
// the complement) by what the lane's takes drew and its
// grants claimed since the last fold. Called with mu and ln.mu held.
func (c *Capacity) fold(ln *lane) {
	c.heldVersions.Add(^(ln.drawn - 1))
	ln.drawn = 0
	c.pendingEntries.Store(max(c.pendingEntries.Load()-ln.claimed.Swap(0), 0))
}

// reclaim folds every lane and recalls its credit, so the journal-wide figures
// hold what reservations and in-flight grants hold and nothing a lane merely
// leased: the exact figures a refusal decides on. held is a lane the caller
// already holds the lock of, or nil. Called with mu held.
func (c *Capacity) reclaim(held *lane) {
	ls := c.lanes.Load()
	if ls == nil {
		return
	}
	for _, ln := range *ls {
		if ln != held {
			ln.mu.Lock()
		}
		c.fold(ln)
		c.heldVersions.Add(^(ln.versions.Swap(0) - 1))
		c.pendingEntries.Store(max(c.pendingEntries.Load()-ln.entries.Swap(0), 0))
		if ln != held {
			ln.mu.Unlock()
		}
	}
}

// versionsShort reports whether want versions are missing beside what
// heldVersions holds, after recalling the lanes' credit when they first seem
// to be. Called with mu held.
func (c *Capacity) versionsShort(want uint64) bool {
	if c.cfg.VersionsLeft() >= c.heldVersions.Load()+want {
		return false
	}
	c.reclaim(nil)
	return c.cfg.VersionsLeft() < c.heldVersions.Load()+want
}

// topUp folds the lane, records the tag as seeded, and leases the lane fresh
// credit from what the journal-wide figures leave free, never more than they
// leave. Called with mu and ln.mu held, after the take's own reservation moved.
func (c *Capacity) topUp(ln *lane, tag core.ShareTag) {
	c.fold(ln)
	ln.seeded[tag] = true
	if ln.versions.Load() == 0 {
		if left, held := c.cfg.VersionsLeft(), c.heldVersions.Load(); left > held {
			n := min(uint64(leaseVersions), left-held)
			ln.versions.Store(n)
			c.heldVersions.Add(n)
		}
	}
	if have := ln.entries.Load(); have < leaseEntries/2 {
		if free := c.cfg.EntriesLeft() - c.heldEntries.Load() - c.pendingEntries.Load(); free > 0 {
			n := min(leaseEntries-have, free)
			ln.entries.Add(n)
			c.pendingEntries.Add(n)
		}
	}
}

// indexCheck is the index pre-check's answer, carried from a take's lane
// attempt into its section so the check runs once per take: the index counts
// its own refusals.
type indexCheck struct {
	ran  bool // the lane asked the index; the fields below are its answer
	adds int64
	err  error
}

// takeLane admits r under its stream's lane alone when the lane's credit and
// the stream's room cover it: a plain write of a share with no limit, whose
// tag is seeded, that fits the room its stream has left. It returns a grant,
// or a refusal, or neither — then the take runs the capacity section, with the
// index's answer when the lane already asked it.
//
// The decision is the section's, in the section's order, over figures the
// lane's credit stands for: the headroom was checked by the caller; the
// version limit passes because the lane holds a version no other admission
// can draw; the index's own bound is the pre-check's; the entries it adds are
// spent from the lane's credit, which no other admission can spend; a share
// with no limit is not checked; and a write that fits its room needs no spare
// and seats nothing against the journal's maximum.
//
// decision: a share with a limit takes the section on every write. Its check
// reads the share's tally beside its reserved bytes, and a lane's landing
// moves the two as two atomics, so a limit checked beside it could see the
// tally risen and the reservation not yet fallen and refuse a write the share
// has room for. Overturned by a profile of limited shares where the section
// shows; the upgrade is one per-tag figure of the two together, moved in one
// add, with leased share bytes.
func (c *Capacity) takeLane(ctx context.Context, r Request, dst *Grant) (bool, indexCheck, error) {
	ln := c.laneOf(r.Stream)
	if ln == nil || r.Fill || r.ShareLimit > 0 || r.Payload <= 0 {
		return false, indexCheck{}, nil
	}
	// A lane with no version to give, or a limit lowered below the held
	// versions, sends the take to the section before the index is asked, so
	// the version limit is checked first, as the section's order says.
	if ln.versions.Load() == 0 || c.cfg.VersionsLeft() < c.heldVersions.Load() {
		return false, indexCheck{}, nil
	}
	// The pre-check takes the file index's lock, which the lane's leaf
	// promise keeps out from under it.
	//
	// decision: the pre-check runs after a lock-free look at the lane's
	// version credit, not under the lane's lock, and the index counts its own
	// refusals. So when another writer of the stream spends the lane's last
	// version between the look and the lock, while the version limit is
	// exhausted and the index full, the write is refused naming the version
	// limit, as the section's order says, and the index's own counter has
	// counted it too. Only the index's refusal count moves, by one per such
	// write; Take's count and the refusal it names are the section's.
	// Overturned by an index check that does not count, which the lane would
	// call in its place.
	adds, ierr := c.cfg.CheckIndex(r.File, r.Extent)
	pre := indexCheck{ran: true, adds: adds, err: ierr}
	ln.mu.Lock()
	// The lane's version passes the version limit while the limit still
	// leaves every held version: a limit lowered below them sends the take to
	// the section, which decides it exactly.
	versionOK := ln.seeded[r.Tag] && ln.versions.Load() > 0 && c.cfg.VersionsLeft() >= c.heldVersions.Load()
	if ierr != nil {
		ln.mu.Unlock()
		if !versionOK {
			return false, pre, nil
		}
		// The version limit passes, so the index's refusal is the first the
		// section would name.
		if ns := asNoSpace(ierr); ns != nil {
			return false, indexCheck{}, c.refuse(ctx, *ns)
		}
		return false, indexCheck{}, ierr
	}
	if !versionOK || adds <= 0 || adds > ln.entries.Load() ||
		c.cfg.EntriesLeft() < c.heldEntries.Load()+c.pendingEntries.Load() {
		ln.mu.Unlock()
		return false, pre, nil
	}
	roomNow := c.cfg.Room(r.Stream)
	roomLeft := roomNow - ln.room.Load()
	if r.Payload > roomLeft {
		ln.mu.Unlock()
		return false, pre, nil
	}
	// A covered take behind an open spare-holder protects itself, which
	// needs the section's cleanup if the protection cannot be installed:
	// leave the lane to it. A thief that opens after this section sees the
	// registration below and protects the grant itself.
	if c.cfg.HandleInto != nil && c.cfg.TransferSlack != nil && ln.spareHolders.Load() > 0 {
		ln.mu.Unlock()
		return false, pre, nil
	}
	v, err := c.cfg.DrawVersion()
	if err != nil {
		// The counter refused under the lane's credit: a limit lowered since
		// the lease. The section names the refusal.
		ln.mu.Unlock()
		return false, pre, nil
	}
	if h := c.hook; h != nil {
		h()
	}
	// The same figures the section moves for a write its room covers: the
	// record's bytes and its footer entry, no slack (see Take).
	bytes := recordSplitFor(c.formatVersion(), r.Payload, roomNow, c.cfg.SegmentCap)
	roomPart := min64(bytes+format.CatalogEntrySize, roomLeft)
	dst.c = c
	dst.tag = r.Tag
	dst.stream = r.Stream
	dst.lane = ln
	dst.bytes = bytes
	dst.left = bytes
	dst.roomPart = roomPart
	dst.version = v
	dst.heldEntries = adds
	if c.cfg.HandleInto != nil && c.cfg.TransferSlack != nil {
		c.registerCovered(dst, ln)
	}
	ln.room.Add(roomPart)
	ln.versions.Add(^uint64(0))
	ln.drawn++
	ln.entries.Add(-adds)
	ln.mu.Unlock()
	c.reserved.Add(bytes)
	c.reservedTagged.Add(r.Tag, bytes)
	return true, indexCheck{}, nil
}
