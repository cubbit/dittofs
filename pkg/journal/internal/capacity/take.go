// Package capacity holds the journal's admission: the one function every
// appending call asks once before it draws a version or writes a byte, the
// counters its reservations move, and the named refusals a limit answers
// with.
//
// decision: the package owns one lock domain — capacity, RFC 1 §8.2's — a
// single store-wide mutex over the reservation counters. Every injected fact
// is a plain func or value and every produced type is concrete: no interface
// sits between this package and the datapath that calls it, because both
// run in the same domain and an interface would only hide which side holds
// it. The segment package's hold the grant carries is the one type from
// outside, taken as the concrete pointer the pool returns.
package capacity

import (
	"context"
	"errors"
	"math"
	"sync/atomic"

	"github.com/cubbit/dittofs/pkg/journal/internal/core"
	"github.com/cubbit/dittofs/pkg/journal/internal/format"
	"github.com/cubbit/dittofs/pkg/journal/internal/lockorder"
	"github.com/cubbit/dittofs/pkg/journal/internal/segment"
)

// Config is the facts a Capacity is built over: the injected plain funcs of
// the layers it reads, and the constants of the journal it serves. Every
// func is required; a nil one panics at construction, which is a wiring bug
// and reads as one.
//
// decision: Config is plain data — no lock of its own and none taken while
// it is read — because every field is set once at construction and never
// after; the funcs it carries are the wiring's lock discipline to keep, and
// the ones that take a capacity-domain lock (the pool's ReadySpares and
// MakingSpares, the headroom's BelowHalf, the set's Footprint and
// ShareFigures) are called as snapshots outside the decision section, never
// under it.
type Config struct {
	// Admit is the read-only check: a non-nil error is the sentinel that
	// journal-wide state carries, and a write is refused with it at once,
	// consulting no limit and reserving nothing.
	Admit func() error

	// CheckIndex predicts the index entries a write would add and its
	// refusal against the index's bound, without reserving: its error is
	// returned untouched as the check made it. Take reads the count it
	// returns to refuse a write whose own entries would eat the ones open
	// reservations hold.
	CheckIndex func(file core.FileID, e core.Extent) (int64, error)

	// CheckFillIndex predicts the index entries a fill of an extent would add
	// and its refusal against the index's bound, without reserving: its error
	// is returned untouched, and its count is read as CheckIndex's is. Take
	// runs it in CheckIndex's place for a request whose Fill flag is set.
	CheckFillIndex func(file core.FileID, e core.Extent) (int64, error)

	// VersionsLeft reports how many versions remain below the version
	// limit; zero means the next draw is refused.
	VersionsLeft func() uint64

	// DrawVersion issues the version one write carries, or refuses with the
	// counter's named NoSpaceError. The wiring accepts the counters' own
	// Draw. It takes no lock of this domain — the counter is one atomic
	// swap — so the admission calls it inside its section, where the version
	// check and the draw are one step: a plain write cannot spend a version a
	// reservation holds between the check and the draw.
	DrawVersion func() (core.Version, error)

	// EntriesLeft reports how many placement index entries remain below the
	// index's bound; zero means the next entry is refused. It takes no lock:
	// the index reads its count and limit as two atomic loads.
	EntriesLeft func() int64

	// Footprint reports the journal's accounted used bytes: every segment
	// and every spare at its cap.
	Footprint func() (used int64)

	// ShareFigures reads, under the reporting layer's one lock, the share
	// tag's settled record bytes beside its cumulative retired record
	// bytes — the monotone figure of what retirements and recycles have
	// released of the tag. It is read twice — to seed the tag's own tally,
	// and by Retired to count the retirements since — and never under the
	// capacity mutex, for its lock is of this same domain.
	ShareFigures func(tag core.ShareTag) (settled, retired int64)

	// Room reports the payload bytes the stream's active segment can still
	// take: the figure Take grants against, read inside its decision
	// section. The stream publishes the figure under its append mutex and
	// Room loads it without that lock, so the read under Take's own mutex
	// takes no lock and makes no I/O.
	Room func(stream int) int64

	// FormatVersion is the active journal format version whose record sizes
	// the admission charges; zero uses the newest this binary reads.
	FormatVersion uint16

	// ReadySpares reports the content spares an unreserved take can reach:
	// the ready ones less those owed to open holds.
	ReadySpares func() int

	// MakingSpares reports the content spares being made, counted from before
	// the maker reserves their cap until the spare lands or fails: no take can
	// reach them yet, and a snapshot can see one whose cap is not in Footprint
	// yet. A write whose uncovered need they would cover is refused naming the
	// spare pool (retry-later), not the journal's maximum. A make seen before
	// its cap is reserved makes that answer transient; the next attempt
	// re-reads both.
	MakingSpares func() int

	// Hold reserves n content spares from the pool for the grant, returned
	// when the write no longer needs them; slack of them are borrowed —
	// held without the pool's content goal making a segment for them (see
	// Pool.Hold).
	Hold func(n, slack int) (*segment.Hold, error)

	// HoldInto is Hold storing the hold in caller-owned h.
	HoldInto func(h *segment.Hold, n, slack int) error

	// HandleInto seats a covered grant's empty handle in the grant's own
	// storage, so a spare-holding take can transfer a borrowed spare into
	// it. Nil leaves covered grants unprotected, as a rig that wires no
	// pool.
	HandleInto func(*segment.Hold)
	// TransferSlack moves one borrowed spare between holds of the pool.
	// Nil leaves covered grants unprotected.
	TransferSlack func(from, to *segment.Hold) bool
	// LendSpare moves one spare from a reservation's own hold into a covered
	// grant's handle and replaces the giver's count against the pool, so a
	// tight pool can still protect the covered claims a reservation draw
	// would spend without refusing the draw. Nil leaves them unprotected.
	LendSpare func(from, to *segment.Hold) bool

	// BelowHalf reports whether the headroom's drawing side — its size
	// without the open reserve — has fallen below half while the journal
	// holds its limit: the content-write throttle. It takes the headroom's
	// own mutex, never held across a pool or set read, and Take reads it as
	// a snapshot outside the decision section, so it never runs under
	// Take's mutex.
	BelowHalf func() bool

	// Tracer opens the spans the refusals are recorded in; nil traces
	// nothing.
	Tracer core.Tracer

	// MaxBytes is the journal's configured maximum, in bytes. Zero or
	// negative bounds nothing.
	MaxBytes int64

	// SegmentCap is the size a segment is accounted at, in bytes.
	SegmentCap int64
}

// Request is one write's ask: the record bytes it will append and the
// limits that govern it.
//
// decision: Request is plain data — no lock of its own — because the
// caller builds it, hands it to Take once and never reads it again. The
// figures it carries are plain facts of the write; the room its stream
// holds is not one of them — it is read inside the section, so it moves
// under the same order every other grant does.
type Request struct {
	// Tag is the share the write runs as.
	Tag core.ShareTag
	// File is the file the write names.
	File core.FileID
	// Stream is the write's append stream, for the per-stream room grant.
	Stream int
	// Extent is the bytes of the file the write covers.
	Extent core.Extent
	// Payload is the bytes of the file the write carries. The section
	// draws the split its own room read names and sums the pieces' record
	// bytes — headers, body bytes and padding — into the ask it admits:
	// the caller names the bytes it writes, and the admission owns the
	// figure of what they will cost.
	Payload int64
	// ShareLimit is the share's record-byte limit as the call read it.
	// Zero or negative bounds nothing.
	ShareLimit int64
	// Fill marks the request a fill's admission, not a client write's: the
	// version limit does not gate it and CheckFillIndex runs in CheckIndex's
	// place, every other limit unchanged. It is set by the journal's own
	// fill path alone, for the public Fill carries no such parameter.
	Fill bool
}

// Capacity is the journal's admission function and its reservation
// counters. It is safe from any goroutine.
//
// decision: every counter the admission reads and moves sits under one
// mutex — the capacity domain of RFC 1 §8.2 — so each take's read and
// decision are one critical section and no reservation can pass between
// two takes' reads (a design that reads a counter and then decides is not
// conformant, RFC 1 §6). The hold itself runs after the section releases:
// the pool's lock is of the same domain, and no two locks of it are held
// at once (RFC 1 §8.3).
//
// A plain write of a share with no limit that fits its stream's room is
// admitted, landed and claimed under its stream's lane instead (lanes.go): the
// lane leases versions and index entries from the figures below, under mu, and
// spends them under its own leaf lock, so such a write crosses mu once per
// lease rather than three times per write.
//
// ponytail: a write of a share with a limit, a fill, and a write that rolls
// still take mu on every Take, and a limited share's landing on every Wrote.
// Upgrade to leased share bytes over one per-tag figure of tally and reserved
// bytes together once a profile of limited shares shows the mutex.
type Capacity struct {
	cfg Config

	// decision: mu is the capacity domain, rank capacity in the lock order —
	// the one domain held while no other lock of it exists — and it guards
	// every field below. The one lock taken inside it is the leaf mutex of
	// reservedTagged when a tag first appears (see core.TagCells), which holds
	// no I/O and takes nothing.
	mu lockorder.Mutex

	// reserved is the record bytes open grants hold and their records have
	// not yet filled — the ReservedBytes gauge (RFC 1 §3.7). A take moves it
	// under mu with the admission checks that read it; a lane grant's Wrote
	// and Release move it with no lock. It is an atomic so a stats read takes
	// no lock; the same holds for reservedTagged and refused.
	// The two gauges are separate atomics a stats read loads one after the
	// other, so no bound between them is
	// promised: the one bound promised, ReservedBytes >= 0, holds whatever order they
	// move in, since a release returns only what its reservation took.
	reserved atomic.Int64

	// reservedTagged is reserved broken down by share tag, so a refusal
	// can say what this write's share still holds in flight.
	reservedTagged core.TagTally

	// shareTally is the share's record-byte figure this package owns,
	// seeded once per tag from the set's settled bytes: raised by Wrote as
	// records land (under mu only for a limited share's grant), lowered by
	// Retired as the retirement of a segment frees the tag's record bytes.
	shareTally core.TagTally

	// seeded names the tags whose figure has been seeded from the set
	// already, so the seed happens once per tag, before its first take's
	// section and never inside it.
	seeded map[core.ShareTag]bool

	// seeding names the tags whose seed is between its set read and its
	// store, and seedPending is what Landed and CopiesTransfer took for
	// such a tag meanwhile: the seed adds it to the figure it stores, for
	// the stale figure it read may not hold those bytes.
	seeding     map[core.ShareTag]bool
	seedPending map[core.ShareTag]int64

	// retiredSeen is the tag's cumulative retired record bytes that the
	// tally's arithmetic has already taken into account — the figure of a
	// Retired call or the seed's own pair read, whichever names more — so
	// every later call subtracts only its positive delta: the retirements
	// whose bytes the tally still holds. The max, never the last value,
	// keeps a call that races the seed with an older read from rolling
	// the baseline back.
	retiredSeen map[core.ShareTag]int64

	// copies is the repack copies' record bytes per source segment and tag,
	// held out of the share tallies until the source's retirement hands
	// them to the tag's figure, and copyHeld their sum per tag. Both are
	// guarded by mu and created on first use; see copies.go.
	copies   map[core.SegmentID]map[core.ShareTag]int64
	copyHeld map[core.ShareTag]int64

	// lanes is every stream's lane, by stream index, made by the first take
	// on the stream under mu and read without it; see lanes.go. A lane holds
	// the room granted on its stream.
	lanes atomic.Pointer[[]*lane]

	// refused is the reservation_refused counter: every refusal Take
	// returns, its own and the injected checks', counted exactly once
	// each.
	refused atomic.Uint64

	// heldEntries is the placement index entries open reservations hold and
	// no write of theirs has drawn yet: Take and Reserve size their own asks
	// against what the index has left after these. It, pendingEntries and
	// heldVersions move only under mu; they are atomics so a lane's take can
	// check them against a lowered bound without it.
	heldEntries atomic.Int64

	// pendingEntries is the index entries admitted plain grants hold and have
	// not yet handed to the index by publishing a piece. A plain Take reserves
	// the entries its pieces will publish here, in its own section, so a
	// reservation taken beside a plain write still in flight sees them spent:
	// without it the write's own admission could pass and its publish then eat
	// the entries the reservation counted as free. Grant.Claimed hands them
	// over piece by piece as the index admits the publishes, and Release
	// returns what a failed or shortened write never published. Take and
	// Reserve both size against heldEntries + pendingEntries.
	pendingEntries atomic.Int64

	// heldVersions is the versions open reservations hold and no write of
	// theirs has drawn yet, counted beside VersionsLeft the same way.
	heldVersions atomic.Uint64

	// reservedAsk is the journal-side bytes open reservations hold that the
	// footprint does not: their payload bytes and the footer entry per piece
	// while the hold is being served, and afterwards only what no held spare
	// covers. It is charged against the journal's maximum beside the footprint,
	// so two reservations cannot claim one room. It is separate from reserved,
	// whose grants' bytes sit inside allocated segments and so already in the
	// footprint.
	reservedAsk int64

	// pendingSeats is the whole segments open admissions have reserved
	// against the journal's maximum whose spares no hold has served yet.
	// A take whose coverage falls short of its need reserves the
	// difference here inside the decision section, so a second take in the
	// window before the first's hold answers cannot claim the same room
	// (RFC 1 §6: the journal must not accept bytes that exceed the
	// maximum, however its callers interleave). Not every hold-less take
	// before the first's hold answers is covered — a refused hold's seats
	// return only once its own take has heard the pool's answer, and an
	// admission the journal's maximum refused never seats anything — so
	// the figure is a conservative window, not a ledger of every admission
	// in flight. The hold's answer settles it: a served hold's spares are
	// real segments in the footprint, and a refused one returns its
	// reservation whole. It can never go negative: it moves only under mu,
	// and each take's clearing runs exactly once per admission.
	pendingSeats int

	// hook is a test seam that runs inside the decision section, after the
	// counters' read and before the reservation moves. It is nil outside
	// tests.
	//
	// decision: it is a field of the Capacity and not of Config so that no
	// production wiring can set it.
	hook func()

	// wroteHook is a test seam that runs in Wrote after the move, with the
	// reserved figure: inside mu for a limited share's grant, with no lock
	// for a lane grant. Nil outside tests.
	wroteHook func(stream int, n, reserved int64)
}

// New returns a Capacity over cfg. A nil injected func is a wiring bug and
// panics here.
func New(cfg Config) *Capacity {
	if cfg.Admit == nil || cfg.CheckIndex == nil || cfg.CheckFillIndex == nil ||
		cfg.VersionsLeft == nil || cfg.DrawVersion == nil || cfg.EntriesLeft == nil ||
		cfg.Footprint == nil || cfg.ShareFigures == nil || cfg.Room == nil ||
		cfg.ReadySpares == nil || cfg.MakingSpares == nil || cfg.Hold == nil || cfg.HoldInto == nil ||
		cfg.BelowHalf == nil {
		panic("capacity: the admission needs every injected fact")
	}
	if cfg.SegmentCap <= 0 {
		panic("capacity: a segment cap of nothing divides the spares by zero")
	}
	return &Capacity{
		cfg:         cfg,
		seeded:      make(map[core.ShareTag]bool),
		seeding:     make(map[core.ShareTag]bool),
		seedPending: make(map[core.ShareTag]int64),
		retiredSeen: make(map[core.ShareTag]int64),
	}
}

// SetRecorder installs the lock-order recorder the admission's mutex reports
// to, with its capacity rank. Every injected fact that takes a lock was
// snapshotted before the decision section, so no nested call reaches another
// lock of this domain: with a recorder installed, a nested one would be
// recorded as a same-domain hold. It runs before the Capacity is shared —
// before any concurrent Take, Wrote or Release — and a nil recorder leaves
// the mutex a plain one, so production behaviour is unchanged.
func (c *Capacity) SetRecorder(rec *lockorder.Recorder) {
	c.mu.Init(lockorder.Capacity, rec)
}

// SetTakeHook installs the test seam that runs inside the decision section,
// under the admission's mutex and after the counters' read. It is the one
// place a test can observe what the calling goroutine holds while Take
// decides; set per instance — never a package variable — and nil in
// production, where it changes no behaviour. It must be called before the
// Capacity is shared, before any concurrent Take.
func (c *Capacity) SetTakeHook(h func()) {
	c.hook = h
}

// Grant is one admitted write's reservation: the record bytes held against
// the share's limit and the journal's maximum, the room granted on its
// stream, and the content spares held for the bytes beyond that room. The
// append that asked for it owns it; a spare-holding take may top up a
// covered grant's hold from another goroutine, which the grant's atomic
// life and hold pointer order.
//
// decision: the hold's protection state is atomic rather than guarded by a
// grant mutex, so no capacity-domain lock is acquired under one: the pool's
// lock and the lane's are the capacity domain's (RFC 1 §8.3), and a grant
// lock held across either would be a second lock of that domain. The
// protector and Release each set their bit with one atomic read-modify-write;
// the second to run sees the first's bit and closes the handle, so a
// transferred spare is never stranded. Overturned by a lock order that can
// move a grant's hold under the capacity mutex instead.
type Grant struct {
	c      *Capacity
	tag    core.ShareTag
	stream int

	// lane is the stream's lane for an admitted write's grant, nil for a
	// drawn one: it holds the room the grant claimed, and takes back the
	// entries the write claims or never publishes.
	lane *lane
	// limited reports a grant of a share with a limit: its landing moves
	// the share's figures under mu, where the limit's check reads them.
	limited bool

	// bytes is the record bytes the grant reserved: the split's.
	bytes int64
	// left is what Release still has to return: it falls by each Wrote.
	left int64
	// roomPart is the room bytes of the grant covered by the stream's
	// active segment, returned to the stream only by Release when the
	// write never appended them; Wrote consumes them as the records land.
	roomPart int64
	// spares is the content spares the bytes beyond the room need, held
	// for the grant; zero when the write fit the room.
	spares int
	// hold is a non-covered grant's hold; a covered grant's hold and
	// protection state live in slot, on the lane's recycled list, so the
	// grant stays on the caller's stack.
	hold *segment.Hold
	slot *claimSlot
	// released marks the first Release.
	released bool
	// spareHolder marks a grant counted in its lane's spareHolders, and
	// coveredReg one seated in the lane's covered registry. Both are set
	// before the grant is published and read by its own release.
	spareHolder bool
	coveredReg  bool

	// version is the version the write carries: the one the admission drew in
	// its section, or the one a reservation drew for its write.
	version core.Version

	// reservation is the reservation the grant was drawn from, nil for an
	// admitted write's grant: a drawn grant borrows its reservation's hold and
	// returns its unlanded bytes to the reservation rather than to the pool.
	reservation *Reservation

	// heldEntries is the index entries a grant still has to hand to the index
	// as it publishes pieces: for a drawn grant the reservation's held figure
	// keeps them until the publish claims them; for an admitted grant the
	// pendingEntries its Take reserved. Either way a plain write beside it sees
	// them spent only once the index holds the piece.
	heldEntries int64
}

// grantState is a covered grant's handle, hold and protection state, atomic
// because protect callbacks touch it from another goroutine.
type grantState struct {
	// handle is the empty handle hold points at before self-protection.
	handle segment.Hold
	// hold points at handle until self-protection replaces it with a pool hold.
	hold atomic.Pointer[segment.Hold]
	// life carries grantReleased, grantProtected and grantProtecting.
	life atomic.Uint32
}

// registerCovered puts g's protection state in a lane slot and registers it;
// the caller holds the lane's mu.
func (c *Capacity) registerCovered(g *Grant, ln *lane) {
	s := ln.coveredSlotLocked()
	c.cfg.HandleInto(&s.state.handle)
	s.state.hold.Store(&s.state.handle)
	g.slot = s
	g.coveredReg = true
	if ln.covered == nil {
		ln.covered = map[*claimSlot]struct{}{}
	}
	ln.covered[s] = struct{}{}
}

const (
	grantReleased uint32 = 1 << iota
	grantProtected
	grantProtecting
)

// claimProtection wins the one protection of a covered grant. It answers
// false when the grant is released, already protected, or another
// protector is filling its hold.
func (s *grantState) claimProtection() (*segment.Hold, bool) {
	for {
		st := s.life.Load()
		if st&(grantReleased|grantProtected|grantProtecting) != 0 {
			return nil, false
		}
		if s.life.CompareAndSwap(st, st|grantProtecting) {
			return s.hold.Load(), true
		}
	}
}

// finishProtection settles a claim: a transferred spare is the grant's
// protection, and one transferred after Release has read the grant is
// returned here. The caller holds no lock.
func (s *grantState) finishProtection(to *segment.Hold, transferred bool) {
	if !transferred {
		s.life.And(^grantProtecting)
		return
	}
	old := s.life.Or(grantProtected)
	s.life.And(^grantProtecting)
	if old&grantReleased != 0 {
		to.Close()
	}
}

// isProtected reports whether the grant's hold carries a transferred or
// self-held spare.
func (g *Grant) isProtected() bool {
	return g.slot != nil && g.slot.state.life.Load()&grantProtected != 0
}

// isReleased reports whether Release has begun.
func (g *Grant) isReleased() bool { return g.released }

// Take is the one admission function: it reserves r's record bytes against
// the share's limit, the journal's maximum and the stream's room in one
// decision section, and holds — outside that section — the content spares
// the bytes beyond the room need, so no appending call ever draws a
// version, writes a byte or publishes in part what a limit would have
// refused. It runs with no file-index lock held.
//
// A refusal is a *core.NoSpaceError naming the limit that refused, in this
// order: the read-only sentinel, then the headroom threshold — a content
// write below half the headroom's drawing side, first among the limits
// because only the engine's own reclaim clears it — then the version
// limit, the index bound, the share's limit, the journal's maximum, and
// the spare pool last — naming its own missing amount and unit. A refusal
// performs no I/O, never waits and never evicts; each is counted by
// RefusedCount and opened as one reserve_refused span. A fill request (Request.Fill) is
// gated by the same limits in the same order, with two differences: a fill
// draws no version, so the version limit passes it, and CheckFillIndex runs
// in CheckIndex's place. An error the
// filesystem itself returned (ENOSPC from a spare the pool reached for) is
// passed through as itself and counts nothing.
//
// decision: Hold runs outside the critical section because the pool's lock
// is of the same capacity domain and no two locks of one domain are held
// at once (RFC 1 §8.3): the reservation is visible while Hold runs, so a
// concurrent Take may be refused by bytes a refused Hold then returns —
// the share's limit or the maximum another write briefly holds. That
// fails closed, and is accepted, because the alternative holds the
// section across the pool's lock.
//
// decision: under the section's own lock only two other layers are read,
// both allowed by the rank order of RFC 1 §8.3 (file append → capacity →
// file index): the injected CheckIndex takes the file index's lock, which
// sits below capacity in that order, and VersionsLeft is a wiring-supplied
// counter read that takes no lock of this domain — the Config says each
// injected fact must be a plain read, and the wiring that supplies a
// locking one moves it to a snapshot above, as the pool's, the set's and
// the share's are. Nothing else is read under mu: the pool's ReadySpares
// and MakingSpares, the set's Footprint and ShareFigures are snapshotted
// before the section, Hold runs after it, and the reservation counters are
// this package's own.
//
// decision: Reserve takes a reservation ahead of several writes as its own
// type, not as this one grant: one grant is one write, drawn in the write's own
// section, while a reservation holds its bytes, entries, versions and spares
// across many draws and returns what they do not use at Release. The two share
// this package's counters, which is why Take and Reserve size against the same
// held and pending figures.
//
// decision: tests alone call Take; production stores its grant in caller-owned
// storage through TakeInto, so no interface holds this signature up.
func (c *Capacity) Take(ctx context.Context, r Request) (*Grant, error) {
	g := new(Grant)
	if err := c.TakeInto(ctx, r, g); err != nil {
		return nil, err
	}
	return g, nil
}

// TakeInto is Take storing the grant in caller-owned dst, zeroed on refusal.
func (c *Capacity) TakeInto(ctx context.Context, r Request, dst *Grant) error {
	if err := c.take(ctx, r, dst); err != nil {
		dst.reset()
		return err
	}
	return nil
}

func (g *Grant) reset() {
	*g = Grant{}
}

func (c *Capacity) take(ctx context.Context, r Request, dst *Grant) error {
	dst.reset()
	// The read-only check consults no limit, so it needs no counter and
	// runs before the section: a read-only journal answers at once,
	// reading nothing of the reservation state it refuses to move.
	if err := c.cfg.Admit(); err != nil {
		return err
	}
	// A request of negative payload names no write that could exist, so it
	// is a caller bug rather than a limit's refusal: refused here,
	// consulting no limit, counted by none.
	if r.Payload < 0 {
		return core.ErrInvalidExtent
	}

	// The capacity-domain facts of other layers are read before the
	// section, as snapshots: the pool's ReadySpares and MakingSpares and the
	// set's Footprint each take a lock of this same capacity domain, and no
	// two locks of one domain are held at once (RFC 1 §8.3) — the section
	// would nest c.mu over them. Footprint is read before MakingSpares
	// because the pool counts a make from before it reserves its cap: a make
	// that starts between the two reads is in the making snapshot but not the
	// footprint, so it can only turn the answer into the spare pool's
	// retry-later; the reverse order read the cap without the make and
	// refused the journal's maximum while the make was in flight. ReadySpares
	// is read after both, so a make that landed in between is seen as ready
	// rather than as a cap in the footprint with no spare beside it. A
	// snapshot is safe to decide on because the reservation of uncovered segments
	// below and the hold's own all-or-nothing refusal are what keep it
	// honest: a snapshot that overstates the ready spares or understates the
	// footprint admits an uncovered need whose hold the pool then refuses
	// whole, and both directions fail closed. The deadlocked alternative —
	// holding c.mu across the pool's or the set's own lock — is what the
	// ordering forbids.
	//
	// The headroom's gate reads the set's footprint without a lock, and a
	// read in the middle of a recycle errs high, never low, so the gate fails
	// closed; it joins the snapshots all the same: never under the section.
	belowHalf := c.cfg.BelowHalf()
	// The headroom threshold: a content write is refused while the journal
	// holds its limit and the headroom's drawing side has fallen below
	// half — one entry short, nothing held, the one limit only the
	// engine's own reclaim clears.
	if belowHalf {
		return c.refuse(ctx, *refuseHeadroom(1))
	}
	// A write its stream's lane covers is admitted there, without the
	// section; pre carries the index's answer when the lane asked it.
	accepted, pre, err := c.takeLane(ctx, r, dst)
	if err != nil {
		return err
	}
	if accepted {
		return nil
	}
	footSnap := c.cfg.Footprint()
	makingSnap := c.cfg.MakingSpares()
	readySnap := c.cfg.ReadySpares()
	// The share's settled figure is seeded once per tag, read from the set
	// before the section — the set's lock is of this same domain, so the
	// seed never runs under mu — and every move after the seed is this
	// package's own: Wrote raises it (under mu only for a limited share's
	// grant), Retired lowers it, the admission adds its ask. A landing concurrent with the seed is whole
	// the moment its own Wrote runs. The read is a pair — the tag's
	// settled bytes beside its cumulative retired bytes, under the set's
	// one lock — so every retirement the seed takes into account it takes
	// exactly once: a retirement whose set-decrement landed before the
	// read is already out of the settled figure and inside the retired
	// one, and one whose call beat this commit shows in retiredSeen above
	// the pair's own figure and is subtracted from the settled figure
	// read, so whichever side of the read a retirement falls on, the
	// seeded tally carries it once.
	//
	// decision: the share figure is owned here rather than re-read from the
	// set per take, because a record lands in two steps — the append that
	// counts it in the set and the Wrote that hands it over here — and no
	// pair of reads, one of each layer, straddles that pair exactly: a take
	// between the steps saw the record in neither and admitted past the
	// limit, and a take after both steps but on a stale first read counted
	// it twice. Owned outright, the figure moves only under mu and the
	// boundary is exact between reservations. What the ownership gives up
	// is any record a path other than WriteAt appends under the tag, and
	// two exist: the durability layer's re-append of a failed window's
	// records, which carries the record's original tag, and its loss
	// records, which carry the dropped record's share — both land in the
	// set's settled figure and never in the tally, for no grant of theirs
	// ever ran a Wrote. While their bytes are live the tally undercounts:
	// the share's limit fails OPEN by exactly them, and it takes a window
	// that failed a sync, or a record the layer dropped, to append them —
	// the re-append of no record runs on a journal whose syncs all
	// complete. Their segment's retirement then fails open further still:
	// the retirement moves their bytes from the settled figure into the
	// retired one, and the Retired call below subtracts a delta the tally
	// never held, driving it lower by up to the re-appended and loss
	// record bytes the segment carried. The marker names the bound: writes
	// the share's limit admits past it sum to at most the re-appended and
	// loss record bytes retired under the tag, on a journal that has
	// already failed a sync or dropped a record. Closed by feeding those
	// appends into the tally — a per-tag cumulative added counter in the
	// set, seeded and reconciled beside the retired pair — or by driving
	// them through this admission. Overturned by either.
	c.mu.Lock()
	c.seedFor(r.Tag)

	// Version limit: a write with no version left to draw is refused
	// naming it before any byte is reserved. The versions open reservations
	// hold are not the write's to spend, so the check sees them beside the
	// counter.
	//
	// decision: a fill skips this check because it draws no version — its
	// content lands under the version the caller read at — so the version
	// limit does not gate it. Withdraw the skip if a fill ever draws one.
	if !r.Fill {
		if c.versionsShort(1) {
			c.mu.Unlock()
			return c.refuse(ctx, core.NoSpaceError{Limit: core.LimitVersion, Missing: 1, Unit: core.UnitVersions})
		}
	}

	// Index bound: the pre-check's refusal is forwarded as the check
	// returned it, and counts as Take's refusal once. The index counts it
	// in its own counter too — that is its count of the refusals its bound
	// caused, and this one is Take's of the reservation it refused; neither
	// counts the other's, so the one reservation is never counted twice
	// here. A fill's request runs the fill pre-check here, in the write's
	// place.
	check := c.cfg.CheckIndex
	if r.Fill {
		check = c.cfg.CheckFillIndex
	}
	adds, err := int64(0), error(nil)
	if pre.ran {
		adds, err = pre.adds, pre.err
	} else {
		adds, err = check(r.File, r.Extent)
	}
	if err != nil {
		c.mu.Unlock()
		if ns := asNoSpace(err); ns != nil {
			return c.refuse(ctx, *ns)
		}
		return err
	}
	checked := adds // the pre-check's own count, before the pieces below

	// The room grant and the spares. The room is read inside the section,
	// through the injected Room func: it loads the figure the stream
	// publishes under its append mutex, takes no lock, makes no I/O, and
	// always returns a figure the stream's appends still stand under, so
	// the section's grant never trusts a room a later landing has already
	// spent.
	//
	// decision: the room is read inside the section rather than snapshotted
	// by the caller, because a concurrent write on the same stream can
	// append — and hand its Wrote in — between a caller's snapshot and the
	// take, lowering the room the snapshot still trusted, so the take would
	// grant one window to two writers whose combined pieces then meet a
	// refused roll after their versions are drawn. Inside the section the
	// read is ordered against every other take's grant and every landing's
	// Wrote, and the section's grants below are what keep two takes on one
	// stream from claiming one window. The read stays honest against a roll a
	// landing is still making only because the stream publishes no room
	// between a fresh segment's install and the roller's own reservation:
	// the record that rolled owns that window. A stream that published it
	// here hands a take a window its own pending record consumes, and the
	// grant sizes its hold a spare short of the rolls its write makes.
	// The stream's lane is held from the room's read to the grant's move, so
	// a take on the lane alone cannot claim the window this one reads.
	ln := c.ensureLane(r.Stream)
	ln.mu.Lock()
	roomNow := c.cfg.Room(r.Stream)
	// The record bytes the write will append: the payload's split drawn
	// from the room the section just read — the first record at most the
	// room, every later one at most an empty segment's — each piece
	// carrying its own header, fixed body bytes and padding.
	//
	// decision: the sum is the split's record bytes alone, with no slack
	// for a piece the split does not know of. The room between this take
	// and this write's appends can be spent by more than another admitted
	// writer: the idle sealer seals the active segment and leaves the
	// stream none; the durability layer appends re-appended records and
	// its loss records under their tags with no reservation of their own;
	// and a same-stream writer whose grant holds spares reserves for its
	// first piece whatever room it finds. Whatever spent the room, only
	// the write's first cut moves (every later cut falls at an empty
	// segment's edge), so such a write draws at most one piece beyond the
	// split. That piece's header is outside the charge: its share-limit
	// overshoot is at most one record header per write whose room was
	// spent by something outside the admission, in the fail-open
	// direction and bounded. A reserved write's piece takes a replacement
	// spare instead of meeting the pool's refusal, but its header is still
	// outside this charge; the overshoot closes with the room a stream
	// promises between a take and an append, which no interleaving caller
	// can. The premise holding the bound is the stream's own split: a
	// stream that cut a payload anywhere but an empty segment's edge could
	// draw more than one extra piece, and the overshoot would exceed one
	// header.
	bytes := recordSplitFor(c.formatVersion(), r.Payload, roomNow, c.cfg.SegmentCap)
	// The room this grant can claim is what the stream names less what
	// the grants still open on it already hold. The split a write's
	// appends can draw is bounded by that claim twice over: the bytes the
	// charge sums are the split the room the section read names, and the
	// spares below are sized by the pieces the stream's own split draws
	// past the claimable room — an earlier grant lands at most what it
	// claimed, record bytes against a payload figure, so the room this
	// write's appends find never falls below roomLeft and its rolls never
	// exceed the pieces sized here.
	roomLeft := roomNow - ln.room.Load()
	var (
		roomPart    int64 // the room bytes this grant covers
		sparesN     int   // the spares the pieces beyond the room need, slack included
		slack       int   // the spares of them beyond the split: held, never seated against the maximum
		covered     bool  // the whole write sits in the room: a spare-holder can displace it
		selfProtect bool
		spareHolder bool // the grant holds spares: it can displace a covered claim
		victims     []*claimSlot
	)
	switch {
	case r.Payload <= roomLeft:
		covered = true
		// The whole write sits in the room this grant can claim: one
		// record, no spare. decision: the claim is the record's bytes
		// plus the footer entry its landing also takes from Room — exactly
		// what the landing lowers the stream's room by, no slack — so two
		// writes that together fit the segment are both granted from the
		// room, and two takes can never grant one window; clamped at the
		// room left, the ledger claims no window an earlier grant holds.
		// The spare count and the journal-maximum seats below keep no
		// slack of their own: a covered write's protection is borrowed
		// only while a spare-holder is open on its lane.
		//
		// decision: a covered write carries an empty hold, not a spare. A
		// spare-holding take transfers one borrowed spare into each
		// covered claim open on its lane, so the roll a displaced covered
		// write draws is reserved; a covered take that finds a
		// spare-holder already open holds the spare itself. A pool that
		// cannot serve the protection refuses the take or the displacer
		// at admission, so the window is closed in the tight regime too.
		//
		// decision: while a spare-holder is open, every covered take on
		// its lane borrows one free content spare, so a run of covered
		// writes can borrow the pool's whole free content stock; a pool
		// with none left refuses those takes. Withdrawn when admission
		// can bound the borrows a lane has outstanding.
		roomPart = min64(bytes+format.CatalogEntrySize, max(roomLeft, 0))
	case roomLeft > 0:
		spareHolder = true
		roomPart = roomLeft
		// The hold carries the pieces the split draws past the claimable
		// room, and one spare more: the piece a displaced write draws
		// beyond them. The room between this take and this write's appends
		// can be spent by more than the room's own writers (see the split's
		// comment above): whatever spent it, only the write's first cut
		// moves, so its appends draw at most one piece beyond the split —
		// an unreserved roll when the hold carries exactly the split's
		// pieces, which on a pool the pool cannot refill meets the write
		// mid-flight, past the pieces it already landed. The extra spare
		// is held for that one piece and returns with the grant's at
		// Release when nothing displaced the write; a held spare costs
		// the pool only while the write is in flight. The whole-record
		// covered case above holds none of its own: its protection is a
		// borrowed spare transferred only while a spare-holder is open
		// on its lane, and it is likewise never seated against the
		// journal's maximum.
		//
		// The slack spare is held but never seated against the journal's
		// maximum below: the pool excludes it from its content goal, so the
		// refill builds no segment for it and it borrows one of the ready
		// set instead — a spare whose cap the footprint already counts —
		// and the piece it insures may never draw, so no segment the
		// maximum must afford exists on its account. A hold that cannot
		// serve the slack answers with the pool's own refusal at once.
		sparesN = sparesBeyondRoomFor(c.formatVersion(), r.Payload, roomLeft, c.cfg.SegmentCap) + 1
		slack = 1
	default:
		spareHolder = true
		sparesN = sparesBeyondRoomFor(c.formatVersion(), r.Payload, 0, c.cfg.SegmentCap)
	}
	if slack > 0 {
		// decision: the slack spare rides the hold only while the pool's
		// snapshot says it can serve the whole of it. A pool that cannot —
		// the tight regime at a share's or the journal's limit, where the
		// ready set runs exactly at the split's pieces — answers the write
		// exactly as before, and its displaced writes can still meet the
		// pool's refusal mid-flight; the narrower waives the guarantee for
		// the one regime that already refuses whole writes at the hold, and
		// is withdrawn when an admission may take the slack from holds
		// ahead of an unreserved take instead.
		//
		// decision: the check reads the snapshot taken before the
		// section, while the Hold itself runs outside the section after
		// it, so two takes on one pool can both pass it on the same
		// snapshot and the second hold is then refused whole — although
		// sparesN-1 would have been served. Both halves fail closed: the
		// refused write answers at once and is retried, and it carries no
		// slack past a hold that could not serve it whole.
		cover := readySnap - c.pendingSeats
		if cover < 0 {
			cover = 0
		}
		if readySpares(cover, sparesN) < sparesN {
			sparesN--
			slack = 0
		}
	}

	// The pieces the write will publish: one record per segment its split can
	// reach. A write that rolls publishes one index entry per piece, never one
	// for the whole extent — pieces never join at run time — so a plain
	// write's real adds are the pre-check's count plus one per extra piece, and
	// each of those must be held as pending: otherwise a Reserve taken while
	// the write is in flight counts on entries its later pieces will take. The
	// publish count mirrors the three ways the split above names: a write the
	// room covers publishes one piece; one the room only partly covers
	// publishes its head there and one more per segment past it; a roomless one
	// publishes one per spare, the first included. Only the partly covered case
	// adds the room's own piece back — sparesBeyondRoom leaves it out there, and
	// already counts it when the stream has no room at all. adds of zero — a
	// fill or a net-zero write — publishes nothing, so this adds nothing for it.
	//
	// decision: the pieces are counted whenever the write adds an entry, with
	// nothing held or pending too, so pendingEntries holds every piece the
	// write will publish. A write whose split the room merely partly covers is
	// charged one more entry than the pre-check names, and a multi-piece write
	// near the bound is therefore refused at Take where an earlier admission
	// let it pass and refused it at publish: the stricter, consistent refusal,
	// and it fails closed.
	if adds > 0 {
		var published int64
		switch {
		case r.Payload <= max(roomLeft, 0):
			published = 1
		case roomLeft > 0:
			published = 1 + int64(sparesBeyondRoomFor(c.formatVersion(), r.Payload, roomLeft, c.cfg.SegmentCap))
		default:
			published = int64(max(sparesBeyondRoomFor(c.formatVersion(), r.Payload, 0, c.cfg.SegmentCap), 1))
		}
		adds += published - 1
	}
	// decision: the pieces are counted from the split the room the section read
	// names, so one piece of a plain write can still be unpredicted: a write
	// whose room something else spent between this take and its append — the
	// idle sealer sealing the active segment, a durability re-append or loss
	// record that never passed the admission, another same-stream writer whose
	// own grant reserved the room — appends one piece beyond the split. That
	// piece's entry is admitted by the index against its own count alone, which
	// cannot see the held or pending entries, so it can eat a reservation's
	// entry. The ceiling is that one unpredicted piece per such write, the same
	// window the byte accounting names at the share limit, and it closes
	// nothing else: an index that cannot reserve against held entries cannot be
	// made to. Overturned by the index exposing a reserve against the held and
	// pending figures, or by a stream promising the room it measured.
	// The lanes' leased credit sits in the pending figure: before a refusal
	// it is recalled, so only what reservations and grants in flight hold
	// refuses.
	held, pending := c.heldEntries.Load(), c.pendingEntries.Load()
	if (held > 0 || pending > 0) && (adds == 0 || c.cfg.EntriesLeft()-held-pending < adds) {
		c.reclaim(ln)
		held, pending = c.heldEntries.Load(), c.pendingEntries.Load()
	}
	// With nothing held, the pre-check's own count is named against the
	// index's again, under the section: a publish since the pre-check — taken
	// by the lane, or here, with a grant's claim reaching its lane and not this
	// mutex — may have spent the entries it counted, and the fold above then
	// left nothing pending to stand for them.
	if held == 0 && pending == 0 && checked > 0 {
		if left := c.cfg.EntriesLeft(); left < checked {
			ln.mu.Unlock()
			c.mu.Unlock()
			return c.refuse(ctx, core.NoSpaceError{Limit: core.LimitIndex, Missing: checked - left, Unit: core.UnitEntries})
		}
	}
	if held > 0 || pending > 0 {
		// The entries open reservations hold, and those other plain grants have
		// admitted but not yet published, are not the write's to spend: the
		// pre-check sized the write's own entries against the index's count,
		// and this names them, the extra pieces included, against the room
		// those leave. A write that covers a held piece — an overwrite that
		// supersedes and splits, up to two entries where a plain write names
		// one — is refused where it alone would have fitted and would have
		// spent entries a reservation holds.
		//
		// decision: a write that adds nothing — a zero-gap fill or a net-zero
		// write — is refused naming the index while a reservation or another
		// plain grant holds entries, although it publishes nothing. A fill
		// cannot prove its gap will not grow a piece its supersede splits, and
		// a write that spends none of the held entries but might grow one is
		// refused rather than admitted past a bound it cannot yet see. The
		// refusal fails closed and closes when the pre-check reports the
		// entries a fill's real pieces add. A write that adds something names
		// its adds against the room the held and pending entries leave, after
		// the pre-check's own test named them against the whole count; the
		// stricter refusal answers.
		left := c.cfg.EntriesLeft() - held - pending
		if adds > 0 && left < adds {
			// A reserved publish can raise the index count before Claimed
			// lowers heldEntries; recall leased credit before refusing on that
			// transient.
			c.reclaim(ln)
			held, pending = c.heldEntries.Load(), c.pendingEntries.Load()
			left = c.cfg.EntriesLeft() - held - pending
		}
		if adds == 0 {
			missing := int64(1)
			if left < 0 {
				missing = 1 - left
			}
			ln.mu.Unlock()
			c.mu.Unlock()
			return c.refuse(ctx, core.NoSpaceError{Limit: core.LimitIndex, Missing: missing, Unit: core.UnitEntries})
		}
		if left < adds {
			missing := adds - left
			ln.mu.Unlock()
			c.mu.Unlock()
			return c.refuse(ctx, core.NoSpaceError{Limit: core.LimitIndex, Missing: missing, Unit: core.UnitEntries})
		}
	}

	// Share limit: the share's settled record bytes — this package's own
	// tally — plus the record bytes its open grants hold, plus this
	// write's, must fit the limit. Every figure moves only under mu, so
	// the boundary is exact between reservations: two writers at the last
	// byte resolve in the order their sections take the mutex, never both
	// granted and never both refused.
	//
	// decision: the ask the share's limit sees is the split's record
	// bytes and no more, so a reservation of exactly the remaining space
	// is granted (RFC 1 §6, §9.2). The limit can be passed by at most one
	// record header per write whose room was spent by something outside
	// the admission and which therefore drew a piece beyond its split:
	// fail-open and bounded. A reserved write's piece takes a replacement
	// spare rather than a refusal, but its header is still outside this
	// charge. Overturned by a stream that can promise the room it
	// measured, which no interleaving caller can.
	if r.ShareLimit > 0 {
		if held := c.shareTally.Get(r.Tag) + c.reservedTagged.Get(r.Tag) + bytes; held > r.ShareLimit {
			missing := held - r.ShareLimit
			tally, copies := c.shareTally.Get(r.Tag), c.copyHeld[r.Tag]
			ln.mu.Unlock()
			c.mu.Unlock()
			return c.refuse(ctx, core.NoSpaceError{
				Limit: core.LimitShare, Missing: missing, Unit: core.UnitBytes,
				Stale: c.staleFigure(r.Tag, tally, copies),
			})
		}
	}
	// Journal maximum: the whole segments the bytes beyond the room need
	// that no ready spare covers, counted at their cap against the
	// maximum. A ready spare is already in the footprint, so it covers a
	// need without moving UsedBytes; the seats other admitted takes
	// reserve and no hold has served yet cover none of the snapshot, and
	// this take's own shortfall is the part it reserves: creating a
	// segment reserves its cap against the maximum (RFC 1 §6), and the
	// reservation is honoured from the section that admits it, never from
	// the pool's answer alone. The part of an open reservation's ask
	// no held spare covers is not the write's to spend either: it rides beside
	// the footprint.
	var seats int
	if sparesN > 0 && c.cfg.MaxBytes > 0 {
		cover := readySnap - c.pendingSeats
		if cover < 0 {
			cover = 0
		}
		// The need the maximum sees is the split's pieces alone: the slack
		// spare is an already-ready segment the footprint counts, held by
		// the pool's own answer below rather than seated here.
		// The need is the split's pieces alone — slack never seats: the
		// wave-off above established cover ≥ sparesN before slack counted,
		// so the whole hold, slack included, finds ready coverage whenever
		// the need below is nonzero.
		if uncovered := sparesN - readySpares(cover, sparesN); uncovered > 0 {
			seats = uncovered
			// The reserved need is k whole segments at the cap, the
			// maximum's remaining room is headroom bytes, and the
			// refusal names the shortfall of the one against the other.
			// Both are taken in the overflow-safe form: the need's bytes
			// divide first, so a need whose own bytes would wrap the sum
			// still refuses with the largest missing an int64 can name
			// rather than a wrapped negative.
			k := int64(c.pendingSeats + uncovered)
			headroom := c.cfg.MaxBytes - footSnap - c.reservedAsk
			if k > headroom/c.cfg.SegmentCap {
				// decision: a make counted before it reserves its cap can
				// name the spare pool here where the journal's maximum
				// would refuse once the make lands and its cap takes the
				// room: the pool counts a make before reserving and the
				// two snapshots cannot share one lock. It fails safe to
				// retry-later; the next attempt re-reads both and names
				// the maximum, or sees a failed make gone. Overturned by
				// one snapshot reading both the pool's makes and the
				// ledger's footprint together.
				if k-int64(makingSnap) <= headroom/c.cfg.SegmentCap {
					ln.mu.Unlock()
					c.mu.Unlock()
					return c.refuse(ctx, core.NoSpaceError{Limit: core.LimitSpare, Missing: int64(uncovered), Unit: core.UnitSegments})
				}
				missing := k*c.cfg.SegmentCap - headroom
				if missing < 0 {
					missing = int64(math.MaxInt64)
				}
				ln.mu.Unlock()
				c.mu.Unlock()
				return c.refuse(ctx, core.NoSpaceError{Limit: core.LimitJournal, Missing: missing, Unit: core.UnitBytes})
			}
		}
	}

	// The version is drawn here, inside the section and after every refusal,
	// so its check above and the draw are one step: a plain write cannot pass
	// Take's version check and have a reservation's own draw or another plain
	// write's draw take the version it was admitted on. A fill draws no
	// version — its content lands under the version the caller read at — so it
	// skips the draw and leaves the zero version, as before.
	//
	// decision: a take the spare pool refuses after this spends the version it
	// drew, for the hold runs outside the section and cannot be ordered before
	// the draw without holding the section across the pool's lock. A spent
	// version is a gap in the counters, which every reader tolerates: a version
	// is issued once and never reused, and the floor and limit arithmetic work
	// on it. Withdrawn if a caller needs the counter gapless.
	var v core.Version
	if !r.Fill {
		var err error
		if v, err = c.cfg.DrawVersion(); err != nil {
			ln.mu.Unlock()
			c.mu.Unlock()
			if ns := asNoSpace(err); ns != nil {
				// Counted and spanned for the caller; the error returned is
				// this same refusal.
				return c.refuse(ctx, *ns)
			}
			return err
		}
	}

	// The reservation moves, all after the last refusal point in the
	// section: the room, the bytes, the tag, the seats and the entries this
	// write will publish. The hook is the test seam between the counters'
	// read and this move — the parking spot that shows a second caller cannot
	// pass a read the first caller has not yet reserved under.
	if h := c.hook; h != nil {
		h()
	}
	if covered {
		dst.c = c
		dst.tag = r.Tag
		dst.stream = r.Stream
		dst.lane = ln
		dst.limited = r.ShareLimit > 0
		dst.bytes = bytes
		dst.left = bytes
		dst.roomPart = roomPart
		dst.version = v
		dst.heldEntries = adds
		if c.cfg.HandleInto != nil && c.cfg.TransferSlack != nil {
			c.registerCovered(dst, ln)
			selfProtect = ln.spareHolders.Load() > 0
		}
	}
	if spareHolder {
		// The take can displace every covered claim open on the lane, so
		// it names them now and protects them once its own hold is served.
		ln.spareHolders.Add(1)
		for victim := range ln.covered {
			victim.pins++
			victims = append(victims, victim)
		}
	}
	ln.room.Add(roomPart)
	c.reserved.Add(bytes)
	c.reservedTagged.Add(r.Tag, bytes)
	c.pendingSeats += seats
	// The entries this write's pieces will publish are held from now: a
	// reservation taken before this write publishes sees them spent, so its own
	// write can never be refused LimitIndex by a plain write's late publish. A
	// write that adds nothing holds nothing.
	if adds > 0 {
		c.pendingEntries.Add(adds)
	}
	// The lane's credit is refilled while the section is held, so the
	// stream's next writes are admitted on the lane.
	c.topUp(ln, r.Tag)
	ln.mu.Unlock()
	c.mu.Unlock()

	if spareHolder {
		victims = unprotected(victims)
		// decision: the victims' spares ride the hold all or nothing. A
		// pool that cannot serve the whole hold refuses the displacer at
		// admission, before it lands a byte, rather than let it spend a
		// covered claim it cannot protect. A hold that loses a race is
		// retried whole and then refuses the take the same way.
	}

	// The spares the bytes need, held after the section released. A granted
	// hold carries real spares in the grant: the footprint already counts
	// them, so the seats this take reserved are the hold's now — cleared
	// here, whether the hold answers by serving or by refusing, which both
	// settle the reservation. A refused hold gives the reservation back
	// first, and its answer is the fail-at-once refusal the caller needs:
	// the pool's own spare refusal counts and spans like every other — it
	// is Take's refusal too, by the pool — while an error that is not a
	// limit's own, the filesystem's ENOSPC among them, passes through as
	// itself and neither counts nor spans.
	if sparesN > 0 {
		hold, err := c.cfg.Hold(sparesN+len(victims), slack+len(victims))
		if err != nil && len(victims) > 0 {
			// The protection's hold can lose a race to another hold. Retry
			// it whole: a displacer that cannot protect the covered claims
			// it would spend must not proceed without their spares.
			hold, err = c.cfg.Hold(sparesN+len(victims), slack+len(victims))
		}
		c.clearSeats(seats)
		if err != nil {
			if spareHolder {
				ln.spareHolders.Add(-1)
			}
			unpinVictims(victims)
			c.releaseReservation(ln, r.Tag, roomPart, bytes, r.ShareLimit > 0)
			// The entries this take admitted are refused with it: they never
			// reach a grant, so this is the only place to give them back.
			if adds > 0 {
				c.mu.Lock()
				c.pendingEntries.Store(max(c.pendingEntries.Load()-adds, 0))
				c.mu.Unlock()
			}
			if ns := asNoSpace(err); ns != nil {
				// Counted and spanned for the caller; the error it returns
				// is this same refusal, which the line below answers with.
				_ = c.refuse(ctx, *ns)
			}
			return err
		}
		c.protect(hold, victims)
		dst.c = c
		dst.tag = r.Tag
		dst.stream = r.Stream
		dst.lane = ln
		dst.limited = r.ShareLimit > 0
		dst.bytes = bytes
		dst.left = bytes
		dst.roomPart = roomPart
		dst.spares = sparesN
		dst.version = v
		dst.heldEntries = adds
		dst.spareHolder = spareHolder
		dst.hold = hold
		return nil
	}

	if covered {
		if selfProtect {
			if err := c.selfProtect(dst); err != nil {
				c.abortCovered(ctx, dst, adds, err)
				return err
			}
		}
		return nil
	}
	dst.c = c
	dst.tag = r.Tag
	dst.stream = r.Stream
	dst.lane = ln
	dst.limited = r.ShareLimit > 0
	dst.bytes = bytes
	dst.left = bytes
	dst.roomPart = roomPart
	dst.version = v
	dst.heldEntries = adds
	dst.spareHolder = spareHolder
	return nil
}

// selfProtect holds one borrowed spare for a covered grant.
//
// decision: a covered take that finds a spare-holder open must hold its
// own spare; a pool that cannot serve it refuses the take at admission,
// before a byte lands, rather than leave it an unreserved roll. The
// protection is what makes the covered case's guarantee hold in the tight
// regime too.
func (c *Capacity) selfProtect(g *Grant) error {
	s := &g.slot.state
	h, err := c.cfg.Hold(1, 1)
	if err != nil {
		// A hold that lost a race is retried whole; a second failure
		// refuses the covered take rather than leave it an unreserved
		// roll behind an open spare-holder.
		h, err = c.cfg.Hold(1, 1)
		if err != nil {
			// A thief that opened after this grant's registration may have
			// protected it already, or hold the claim to do so with a spare
			// this grant's own hold would duplicate.
			if st := s.life.Load(); st&(grantProtected|grantProtecting) != 0 {
				return nil
			}
			return err
		}
	}
	for {
		st := s.life.Load()
		if st&(grantReleased|grantProtected|grantProtecting) != 0 {
			h.Close()
			return nil
		}
		if s.life.CompareAndSwap(st, st|grantProtecting) {
			break
		}
	}
	old := s.hold.Swap(h)
	s.life.Or(grantProtected)
	s.life.And(^grantProtecting)
	if old != nil {
		old.Close()
	}
	return nil
}

// protect transfers one borrowed spare from hold into each victim still
// open and unprotected. The transfer runs outside the victim's state
// atomics because the pool's lock is of the capacity domain (RFC 1 §8.3);
// the claim bit keeps two protectors from filling one hold, and Release's
// bit makes the loser of the race close the handle.
func (c *Capacity) protect(hold *segment.Hold, victims []*claimSlot) {
	if c.cfg.TransferSlack == nil {
		unpinVictims(victims)
		return
	}
	for _, v := range victims {
		to, ok := v.state.claimProtection()
		if ok {
			if to == nil {
				v.state.finishProtection(nil, false)
			} else {
				v.state.finishProtection(to, c.cfg.TransferSlack(hold, to))
			}
		}
		v.unpin()
	}
}

func unpinVictims(victims []*claimSlot) {
	for _, v := range victims {
		v.unpin()
	}
}

// unprotected returns the slots a spare-holding take can still protect; the
// slots dropped are unpinned, and the rest stay pinned for the caller.
func unprotected(victims []*claimSlot) []*claimSlot {
	open := victims[:0]
	for _, v := range victims {
		if v.state.life.Load()&(grantReleased|grantProtected|grantProtecting) == 0 && v.state.hold.Load() != nil {
			open = append(open, v)
			continue
		}
		v.unpin()
	}
	return open
}

// abortCovered undoes a covered take whose protection could not be
// installed: no byte was appended, so the room, the reservation and the
// entries go back, and the handle is closed against a protector that may
// have filled it.
func (c *Capacity) abortCovered(ctx context.Context, g *Grant, adds int64, err error) {
	s := &g.slot.state
	s.life.Or(grantReleased)
	h := s.hold.Swap(nil)
	if h != nil {
		h.Close()
	}
	ln := g.lane
	slot := g.slot
	ln.mu.Lock()
	delete(ln.covered, slot)
	slot.done = true
	if slot.pins == 0 {
		ln.freeSlotLocked(slot)
	}
	ln.mu.Unlock()
	c.releaseReservation(ln, g.tag, g.roomPart, g.bytes, g.limited)
	if adds > 0 {
		c.mu.Lock()
		c.pendingEntries.Store(max(c.pendingEntries.Load()-adds, 0))
		c.mu.Unlock()
	}
	if ns := asNoSpace(err); ns != nil {
		_ = c.refuse(ctx, *ns)
	}
}

// Cover makes g, a grant drawn from a reservation, a spare-holder on its
// stream's lane: it protects the covered grants open there, and counts as
// a spare-holder until its Release, so a covered take that arrives while
// it is in flight protects itself.
//
// decision: a pool whose snapshot cannot serve the protection hold, or
// whose hold loses its race to another hold, lends each protection spare
// against the reservation's open hold instead, leaving the reservation's
// count whole while the pool owes one more spare for the loan, so the draw
// is never refused and the covered claims it would spend are protected in
// the tight pool too. The loan only adds the replacement to the pool's
// debt; on a pool that cannot refill, a roll that finds no ready content
// spare still meets the spare refusal, the same ceiling RFC 1 §6 states
// for a reserved roll. A missing hold or lending callback leaves the
// unprotected window as before, since the reservation's draw cannot be
// refused.
func (c *Capacity) Cover(g *Grant, stream int) {
	c.mu.Lock()
	ln := c.ensureLane(stream)
	c.mu.Unlock()
	ln.mu.Lock()
	if !g.spareHolder {
		g.spareHolder = true
		ln.spareHolders.Add(1)
	}
	var victims []*claimSlot
	if len(ln.covered) > 0 {
		victims = make([]*claimSlot, 0, len(ln.covered))
		for v := range ln.covered {
			v.pins++
			victims = append(victims, v)
		}
	}
	ln.mu.Unlock()
	g.lane = ln
	g.stream = stream
	if c.cfg.TransferSlack == nil {
		unpinVictims(victims)
		return
	}
	victims = unprotected(victims)
	if len(victims) == 0 {
		return
	}
	if c.cfg.ReadySpares() < len(victims) {
		c.lendProtection(g, victims)
		return
	}
	h, err := c.cfg.Hold(len(victims), len(victims))
	if err != nil {
		h, err = c.cfg.Hold(len(victims), len(victims))
		if err != nil {
			// The hold lost its race or the pool went tight after the
			// snapshot; lend against the reservation's hold rather than
			// refuse a reservation's write (RFC 1 §6).
			c.lendProtection(g, victims)
			return
		}
	}
	c.protect(h, victims)
	h.Close()
}

// lendProtection lends one spare against g's reservation hold into each
// victim still open and unprotected, through LendSpare. A draw with no
// reservation hold or no lending callback leaves them unprotected; a
// reservation's write is never refused for its protection.
func (c *Capacity) lendProtection(g *Grant, victims []*claimSlot) {
	from := g.Hold()
	if from == nil || c.cfg.LendSpare == nil {
		unpinVictims(victims)
		return
	}
	for _, v := range victims {
		to, ok := v.state.claimProtection()
		if ok {
			if to == nil {
				v.state.finishProtection(nil, false)
			} else {
				v.state.finishProtection(to, c.cfg.LendSpare(from, to))
			}
		}
		v.unpin()
	}
}

// seedFor seeds tag's own record-byte figure from the set's pair once per
// tag, and takes a racing Retired call's already-reported bytes into account
// on the way in. It is called with mu held and holds it across the set's
// read by releasing it for that read and retaking it: the set's lock is of
// this same domain, and no two locks of one domain are held at once.
//
// decision: a tag is seeded once per process, from the set's settled bytes
// less the held repack copies, and nothing clears seeded[tag] afterwards. A
// record the set counted before the read is in the seed; if its own Landed
// call or copy transfer runs after the seed stored, it is counted again, and
// if it runs between the read and the store it is added from seedPending,
// counted twice when the read held it and once when it did not, never zero
// times. The held repack copies subtracted are the snapshot taken when the
// seed began, not what is held at the store: a copy counted during the read
// may not be in the figure read, and is then counted once by its transfer, or
// twice when the read held it, never zero times. The snapshot is a local of
// the seed that took it. Concurrent seeds of one tag share seeding and
// seedPending, only the one that stores clears them, and the others return at
// the seeded check without using their own snapshot, so a pending byte is
// added once. Landed, CopiesTransfer
// and Retired point here for this argument. The overcount is one-time per tag
// per process and bounded to the records in flight at the seed's read: later
// records are counted once and refunded once at their retirement, so it does
// not grow with churn, and it errs high, so it fails closed. Re-seeding while
// writes are in flight would add a race to the data path to remove that
// bounded excess. Overturned by a share refusing writes it has room for
// because of a stood-high figure; the upgrade is a seed that can be redone
// safely, after a retirement or on an explicit request.
func (c *Capacity) seedFor(tag core.ShareTag) {
	if c.seeded[tag] {
		return
	}
	c.seeding[tag] = true
	// The copies counted before this read were appended before it, so the
	// stale figure holds them; one counted during the read may not be in it.
	held := c.copyHeld[tag]
	c.mu.Unlock()
	settled, retired := c.cfg.ShareFigures(tag)
	c.mu.Lock()
	if c.seeded[tag] {
		return
	}
	c.seeded[tag] = true
	// The retirements a racing Retired call already reported — whose
	// set-decrements landed after this read, so the settled figure still
	// holds their bytes — are the part of retiredSeen that the pair's own
	// retired figure has not caught up with: subtracting them here accounts
	// each once, and the baseline moves to the larger of the two figures so
	// every later call's delta starts from what this seed already took in.
	if over := c.retiredSeen[tag] - retired; over > 0 {
		settled -= over
	}
	// The copies a pass has landed and not yet handed over are in the set's
	// settled figure but are not the share's until their source goes.
	settled -= held
	// What Landed and CopiesTransfer took while the read ran: the figure read
	// may predate it, so it is added in, counting a record the read already
	// held twice, never zero times.
	settled += c.seedPending[tag]
	delete(c.seeding, tag)
	delete(c.seedPending, tag)
	c.shareTally.Set(tag, settled)
	if c.retiredSeen[tag] < retired {
		c.retiredSeen[tag] = retired
	}
}

// Retired lowers the share's figure by the retirements the tag's
// cumulative retired bytes say have run since the figure last took them
// into account. The datapath's retirement executor calls it once per
// retirement, after the set's own counters have moved, so a retry after a
// retirement finds the room it freed. The call reads the tag's figures —
// the pair the seed reads — outside the capacity mutex, and applies under
// it only the positive delta over the baseline the seed or an earlier call
// already holds: a retirement whose set-decrement the baseline predates is
// subtracted here, one the baseline already includes is not subtracted
// again, whichever side of the seed or of an earlier call its decrement
// landed on.
//
// decision: the order in which the set's own retirement steps land against
// the seed of the tag's figure is exactly the pair this function and the
// seed read — and the retired figure is read beside the settled one under
// the reporting layer's one lock, so the two answers to "is this
// retirement in the figure yet?" can never disagree. Before the pair,
// a retirement whose set-decrement preceded the seed's read was already
// out of the settled figure, and the call's late arrival subtracted its
// bytes a second time — the tally undercounted by the retired bytes, the
// share's limit failed open, admitting writes past it by up to one
// retirement per tag race. The pairing closes the window in both
// directions: a call whose decrement the baseline already saw computes a
// delta of zero, and the seed seeds against a figure already free of the
// retirement, so the only error the tally can still carry is an overcount
// of a record the seed already read, which fails closed and stays until the
// journal reopens; seedFor holds the whole argument. Overturned by a reporting
// layer that names retired bytes non-monotonically, whose arithmetic this
// baseline could then roll back, or by a seed that can be redone while the
// journal runs, which would heal the excess.
func (c *Capacity) Retired(tag core.ShareTag) {
	_, retired := c.cfg.ShareFigures(tag)
	c.mu.Lock()
	if c.seeded[tag] {
		if delta := retired - c.retiredSeen[tag]; delta > 0 {
			c.shareTally.SubFloor(tag, delta)
		}
	}
	if c.retiredSeen[tag] < retired {
		c.retiredSeen[tag] = retired
	}
	c.mu.Unlock()
}

// RetiredEverySeeded tells Retired to every tag this admission holds a
// figure for, whether or not a share of it is registered at the moment: the
// retirement executor's hook runs per segment, with no tag of its own, and
// a share closed while its segment was waiting on the retirer would
// otherwise keep a stale-high figure until some unrelated retirement fired
// while a share of it was registered again — for the seed runs once per
// tag, and the reattached share's figure is the one the hook lowers, not
// the pair a fresh seed would read. A tag whose segment was not this one
// computes a delta of zero, exactly as Retired does, so the call costs one
// figure read per seeded tag and changes nothing it should not. A tag
// seeded for the first time after this call reads the pair, whose figures
// the retirement already moved, so no tag is missed by the snapshot the
// iteration takes.
func (c *Capacity) RetiredEverySeeded() {
	c.mu.Lock()
	tags := make([]core.ShareTag, 0, len(c.seeded))
	for tag := range c.seeded {
		tags = append(tags, tag)
	}
	c.mu.Unlock()
	for _, tag := range tags {
		c.Retired(tag)
	}
}

// Wrote moves n record bytes from reserved to used, after a piece's record
// is written and counted in its share's bytes: the record is the share's
// once written, so the tally takes its bytes here — the move that makes the
// share's figure whole for a record landing beside a concurrent take — and
// the reservation gives them up, which keeps ReservedBytes never covering
// a record the share already counts. What leaves the reservation and the
// gauge is clamped to what the grant still holds, so a caller that reports
// more than it asked for cannot drive a figure negative; the share's tally
// always takes the whole n, because that is what the segment counted and
// what a retirement later lowers.
//
// Wrote is WrotePiece for a piece that leaves nothing to append.
//
// decision: the tally takes the true n, past the grant's own charge, so the
// share's figure matches the record bytes the set holds and Retired
// reconciles it to nothing. A reserved write that straddles a partly filled
// segment on a reservation sized by the writes' own record bytes appends at
// most one record header beyond what the reservation holds, so the share may
// exceed its limit by at most that header per such write, transiently: the
// next plain write is refused against the true figure, and the over-run
// closes when a retirement frees the segment. Counting the clamped part
// alone would instead leave the tally permanently low by that header, the
// share's limit failing open by the sum. Overturned by a Reserve sized to
// hold each write's n plus RecordBytes(0), when the clamp never fires, or by
// an exact-size signal the write can pass.
func (g *Grant) Wrote(n int64) { g.WrotePiece(n, 0) }

// WrotePiece is Wrote for one piece of a write, with rest the payload bytes
// the write still has to append after this piece (zero when this was its
// last). A piece that leaves payload behind extends the grant's room claim
// to cover the room the remaining payload's next piece may consume: a
// displacement can shorten a cut and leave the remainder to land in a
// later segment, whose room a grant that claimed only one record never
// held. The extended claim and this piece's consumption move the lane's
// room in one add, so a take racing the landing sees either the claim
// before this piece or the claim with its tail, never a half-applied
// state.
func (g *Grant) WrotePiece(n, rest int64) {
	if g.isReleased() || n <= 0 {
		return
	}
	left := min(n, g.left)
	// Wrote hands the landed record bytes to the share's figure and
	// takes them from the reservation: the tally owns them now, and the
	// share's ledger holds only what the pieces have not landed yet,
	// which Release returns whole. The tally takes the whole n — the bytes
	// the segment counted — while the reservation and the gauge give up only
	// what the grant held.
	//
	// A share with a limit, or a reservation's grant, moves the two under
	// mu, where the limit's check reads them as one. Any other grant moves
	// them with no lock, the tally first: a check of the tag's limit — which
	// only a limit set while this write was in flight can make — sees the
	// share's figure at or above the truth, never below it.
	locked := g.limited || g.reservation != nil
	if locked {
		g.c.mu.Lock()
	}
	g.left -= left
	g.c.shareTally.Add(g.tag, n)
	g.c.reserved.Add(-left)
	g.c.reservedTagged.Add(g.tag, -left)
	// The room the landing consumed — the record's bytes and the footer
	// entry it also takes from Room, the two the claim covers — leaves the
	// stream's grant, so a take beside this landing sees the room the stream
	// has; what Release returns of it is only what the write never appended.
	// A piece that leaves payload behind first takes a claim for the room
	// the remaining payload can consume, in the same move as this piece's
	// consumption.
	if g.lane != nil {
		g.lane.mu.Lock()
		eat := int64(0)
		if g.roomPart > 0 {
			eat = min64(n+format.CatalogEntrySize, g.roomPart)
		}
		roomPart := g.roomPart - eat
		if tail := tailRoomChargeFor(g.c.formatVersion(), rest, g.c.cfg.SegmentCap); tail > roomPart {
			roomPart = tail
		}
		if delta := roomPart - g.roomPart; delta != 0 {
			g.lane.room.Add(delta)
			g.roomPart = roomPart
		}
		g.lane.mu.Unlock()
	}
	if h := g.c.wroteHook; h != nil {
		h(g.stream, n, g.c.reserved.Load())
	}
	if locked {
		g.c.mu.Unlock()
	}
}

// Prepare claims the room a write's remaining payload may consume before
// its next append, keeping the claim visible to a take that could claim the
// segment room the append is about to lower. A grant already holding at
// least that claim changes nothing.
//
// decision: the extension is capped at the next piece's record room, one
// empty-segment record plus its footer entry, not the whole remaining split.
// While a split write is in flight, a concurrent same-stream covered take can
// therefore see the room claimed and, behind an open spare-holder, need a
// protection spare or be refused at admission: the fail-closed cost of
// holding a displaced tail's room. Overturned by a stream that reserves the
// tail's room without charging the lane for it, or by spare_refusals showing
// same-stream takes starved behind one large write's claim.
func (g *Grant) Prepare(rest int64) {
	if g.isReleased() || g.lane == nil || rest <= 0 {
		return
	}
	g.lane.mu.Lock()
	defer g.lane.mu.Unlock()
	if want := tailRoomChargeFor(g.c.formatVersion(), rest, g.c.cfg.SegmentCap); want > g.roomPart {
		g.lane.room.Add(want - g.roomPart)
		g.roomPart = want
	}
}

// Landed takes into the share's figure n record bytes of a record that
// landed under tag outside any grant: a re-append of a failed window's record,
// a loss record, a removal or forget record. The set counts such a record in
// the tag's bytes the moment it lands and, when its segment retires, in the
// tag's retired figure, which Retired subtracts from the tally, so the tally
// has to hold the bytes for that subtraction to be exact. Like Wrote it takes
// them whole; unlike a grant it asks nothing first: no admission, no
// refusal, no reservation, for such a record must always land.
//
// A tag whose figure is not seeded and whose seed has not begun takes
// nothing: its seed reads the set's settled figure, which already holds the
// record. A tag whose seed is between its set read and its store takes the
// bytes into a pending figure the seed adds in, for that read may predate the
// record; a tag already seeded takes them whole. Either can count a record
// twice, never zero times; see seedFor.
//
// decision: durability's re-appends and loss records, and the removal
// and forget records, bypass the admission because they must always land, but
// their bytes are the share's, so they enter the tally without a check. That
// is safe because a re-append is a second copy of a record the tally already
// holds until its source retires, so the tally overcounts by at most the
// copies in flight, and a loss, removal or forget record is a few bytes: the
// share's figure stands higher by those bytes and refuses later admissions
// until retirements refund them, failing closed. The tally counts the records
// the headroom accounts for as well, since their bytes sit in the set under
// the share's tag and refund when their segment retires. Overturned by an
// admission that reserves room for these appends.
func (c *Capacity) Landed(tag core.ShareTag, n int64) {
	if n <= 0 {
		return
	}
	c.mu.Lock()
	if c.seeded[tag] {
		c.shareTally.Add(tag, n)
	} else if c.seeding[tag] {
		c.seedPending[tag] += n
	}
	c.mu.Unlock()
}

// Release returns what the grant still holds: the record bytes its pieces
// never wrote, the room its stream never appended and the spares the write
// never took. The share's ledger of the grant's real bytes returns with
// them. A grant drawn from a reservation returns its unlanded bytes to the
// reservation instead, and leaves the reservation's hold open: the spares are
// the reservation's, and its later writes draw on them. It is idempotent — a
// second Release does nothing.
func (g *Grant) Release() {
	if g.released {
		return
	}
	g.released = true
	counted, registered := g.spareHolder, g.coveredReg
	if g.reservation != nil {
		if g.lane != nil && g.roomPart > 0 {
			g.lane.room.Add(-g.roomPart)
			g.roomPart = 0
		}
		g.releaseLane(counted, registered)
		g.releaseDrawn()
		return
	}
	g.c.releaseReservation(g.lane, g.tag, g.roomPart, g.left, g.limited)
	var h *segment.Hold
	if g.slot != nil {
		s := &g.slot.state
		s.life.Or(grantReleased)
		h = s.hold.Swap(nil)
		if h != nil && (counted || s.life.Load()&grantProtected != 0) {
			h.Close()
		}
	} else {
		h = g.hold
		g.hold = nil
		if h != nil && counted {
			h.Close()
		}
	}
	// The entries this write's pieces never published go back to the pending
	// figure: they are free again for a reservation or another plain write.
	g.releaseEntries()
	g.releaseLane(counted, registered)
}

// releaseLane deregisters a counted or covered grant and recycles its slot
// once its owner and every protector are done with it.
func (g *Grant) releaseLane(counted, registered bool) {
	if g.lane == nil || (!counted && !registered) {
		return
	}
	g.lane.mu.Lock()
	if registered {
		slot := g.slot
		delete(g.lane.covered, slot)
		slot.done = true
		if slot.pins == 0 {
			g.lane.freeSlotLocked(slot)
		}
		g.slot = nil
	}
	if counted {
		g.lane.spareHolders.Add(-1)
	}
	g.lane.mu.Unlock()
}

// releaseDrawn gives a drawn grant's unlanded bytes back to its reservation, so
// a later write of the reservation may draw them; the entries are handed back
// by releaseEntries beside it. They stay in the share's reserved figure
// throughout — a byte the write never wrote is still a byte the reservation
// holds — and the reservation's Release returns them. The journal's maximum
// keeps the reservation's whole ask until then, which fails closed: the room is
// in the spares the reservation holds, and no limit is consulted again while it
// holds.
func (g *Grant) releaseDrawn() {
	if g.reservation == nil {
		return
	}
	g.c.mu.Lock()
	// The bytes go back to the reservation's figure while it is open — its
	// Release returns them — or straight to the counters once it has released,
	// which returned only what its writes had not drawn and takes no more: a
	// grant released after its reservation must not leak its own charge.
	if back := g.left; back > 0 {
		g.left = 0
		if g.reservation.released {
			g.c.reserved.Add(-back)
			g.c.reservedTagged.Add(g.tag, -back)
		} else {
			g.reservation.leftBytes += back
		}
	}
	g.c.mu.Unlock()
	// The entries the write never published go back after the bytes: a write
	// that failed part-way handed over the entries it did publish through
	// Claimed, so what is left here is the pieces it never appended.
	g.releaseEntries()
}

// Version returns the version the write carries: the one Take drew in its own
// section for an admitted write, or the one a reservation drew for its write.
// It is never zero for a write that appends.
func (g *Grant) Version() core.Version { return g.version }

// Claimed hands over the index entries one piece of the write's split has just
// reserved in the index. For a drawn grant it releases them from the
// reservation's held figure, so a plain write beside it sees them spent once the
// bound holds the piece; for an admitted grant it releases them from
// pendingEntries, the same figure holding what the write's own pieces reserved
// and have not yet published.
//
// It reads and moves the grant's own heldEntries with no lock of the grant's,
// so one goroutine at a time must call it — the write that holds the grant,
// which the append loop does one piece per call.
func (g *Grant) Claimed(entries int64) {
	if entries <= 0 || g.heldEntries <= 0 {
		return
	}
	if entries > g.heldEntries {
		entries = g.heldEntries
	}
	g.heldEntries -= entries
	// The entry leaves the figure that holds it: a drawn grant's from the
	// reservation's held entries, an admitted grant's from the pending ones.
	// They are different counters, and a plain write must never lower a
	// reservation's. An admitted grant's leaves at its lane's next fold: the
	// pending figure stands above the truth until then, which fails closed,
	// and a refusal folds first.
	if g.reservation == nil {
		g.lane.claimed.Add(entries)
		return
	}
	g.c.mu.Lock()
	g.c.heldEntries.Add(-entries)
	g.c.mu.Unlock()
}

// releaseEntries hands a grant's unclaimed entries back: to its reservation for
// a drawn grant, so a later write of the reservation may draw them — a write
// that never published its pieces never reserved them in the index either — or
// straight to pendingEntries for an admitted grant, whose pieces' entries it no
// longer holds. A write that failed part-way calls Claimed for the pieces it did
// publish, so what it hands back here is only what it never published.
func (g *Grant) releaseEntries() {
	if g.heldEntries <= 0 {
		return
	}
	back := g.heldEntries
	g.heldEntries = 0
	if g.reservation == nil {
		// An admitted grant's entries stay in the pending figure as its
		// lane's credit, which the lane's next write spends or a refusal
		// recalls for a reservation or another plain write.
		g.lane.entries.Add(back)
		return
	}
	g.c.mu.Lock()
	// The held figure counts what the reservation may still spend — its own
	// leftEntries beside every drawn grant's unclaimed heldEntries — so an
	// entry handed back to an open reservation stays held and only moves to
	// leftEntries; the reservation's Release returns it. A reservation already
	// released returned what its writes had not drawn and took no more, so the
	// entry goes straight back to the bound here.
	if g.reservation.released {
		g.c.heldEntries.Add(-back)
	} else {
		g.reservation.leftEntries += back
	}
	g.c.mu.Unlock()
}

// Hold returns the pool's hold the grant carries: an empty handle for a
// covered grant, which a spare-holding take may fill; the reservation's
// hold for a drawn grant; and nil for a rig that wires no pool.
func (g *Grant) Hold() *segment.Hold {
	if g.slot != nil {
		return g.slot.state.hold.Load()
	}
	return g.hold
}

// Drawn reports whether the grant was drawn from a reservation rather than
// taken by the admission: a drawn grant's write appends against a hold that
// carries the spares its rolls take, and no limit of the journal refuses it.
func (g *Grant) Drawn() bool { return g.reservation != nil }

// NeedsSpares returns the spares the grant's reservation still needs for the
// bytes its writes have not drawn — the figure a reserved roll's replacement is
// measured against — and zero for an admitted write's grant, which holds no
// reservation's spares.
func (g *Grant) NeedsSpares() int {
	if g.reservation == nil {
		return 0
	}
	return g.reservation.NeedsSpares()
}

// releaseReservation returns to the counters what a grant — a failed take,
// or a released one — still holds: bytes of the share's reservation, and
// room of the stream's grant. The caller has already decided the figures;
// this runs under the mutex, and is the one place a reservation is given
// back.
//
// Each figure moves in one atomic step, which a take reading it orders before
// or after as a whole, so only a share with a limit takes the mutex, as its
// landing does.
func (c *Capacity) releaseReservation(ln *lane, tag core.ShareTag, room, bytes int64, limited bool) {
	if room < 0 {
		room = 0
	}
	if bytes < 0 {
		bytes = 0
	}
	// A grant whose write landed whole gives nothing back: its release moves
	// no figure, so it skips the mutex rather than cross it for nothing.
	if room == 0 && bytes == 0 {
		return
	}
	if limited {
		c.mu.Lock()
		defer c.mu.Unlock()
	}
	ln.room.Add(-room)
	c.reserved.Add(-bytes)
	c.reservedTagged.Add(tag, -bytes)
}

// clearSeats returns the segments an admitted take reserved against the
// journal's maximum once its hold has settled, served or refused: a served
// hold's spares are real segments the footprint already counts, and a
// refused one's seats go back with the rest of its reservation. The seats
// were added under the same mutex, exactly once per admission, so they
// clear the same way and never below zero.
func (c *Capacity) clearSeats(seats int) {
	if seats <= 0 {
		return
	}
	c.mu.Lock()
	c.pendingSeats -= seats
	if c.pendingSeats < 0 {
		c.pendingSeats = 0
	}
	c.mu.Unlock()
}

// ReservedBytes returns what open reservations hold and their records have
// not yet filled — the gauge a caller reads to see the writes in flight.
func (c *Capacity) ReservedBytes() int64 {
	return c.reserved.Load()
}

// DrawVersion issues the version a caller outside a reservation carries — a
// change stored elsewhere, a truncate's own record — and refuses with a
// NoSpaceError naming the version limit when nothing is left beside the
// versions open reservations hold: those are not the caller's to spend, as
// Take's own version check leaves them. The check and the draw are one
// section, so a reservation's draw racing it cannot pass between them.
//
// A refusal here counts reservation_refused (and opens a reserve_refused span)
// like Take's own, so that metric is every refusal Take or this call returned
// by a limit, not Take's alone.
func (c *Capacity) DrawVersion(ctx context.Context) (core.Version, error) {
	c.mu.Lock()
	if c.versionsShort(1) {
		c.mu.Unlock()
		return core.Version{}, c.refuse(ctx, core.NoSpaceError{Limit: core.LimitVersion, Missing: 1, Unit: core.UnitVersions})
	}
	v, err := c.cfg.DrawVersion()
	c.mu.Unlock()
	return v, err
}

// HeldEntries returns the placement index entries open reservations hold and no
// publish has claimed yet: the figure Take leaves unspent for them.
func (c *Capacity) HeldEntries() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heldEntries.Load()
}

// PendingEntries returns the index entries admitted plain grants hold and have
// not yet handed to the index: the figure a test reads to check nothing leaks.
// It folds every lane first and leaves out the credit the lanes hold, which no
// grant does.
func (c *Capacity) PendingEntries() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var credit int64
	if ls := c.lanes.Load(); ls != nil {
		for _, ln := range *ls {
			ln.mu.Lock()
			c.fold(ln)
			credit += ln.entries.Load()
			ln.mu.Unlock()
		}
	}
	return c.pendingEntries.Load() - credit
}

// ReservedByTag returns a copy of what open reservations hold per share tag,
// read from atomics without the capacity's lock — no walk.
//
// decision: tests alone call ReservedByTag; production reads a share's figure
// through ReservedOf, so no interface holds this signature up.
func (c *Capacity) ReservedByTag() map[core.ShareTag]int64 {
	return c.reservedTagged.Snapshot()
}

// ReservedOf returns what open reservations hold under tag, one atomic read
// with no lock and allocation.
func (c *Capacity) ReservedOf(tag core.ShareTag) int64 {
	return c.reservedTagged.Get(tag)
}

// RefusedCount returns the reservation_refused counter: how many
// reservations Take refused, by every limit it names, since the Capacity
// was built.
func (c *Capacity) RefusedCount() uint64 {
	return c.refused.Load()
}

// staleFigure returns how far a share's tally, read with its held repack
// copies under mu, stands above the set's settled bytes for the tag less those
// copies, or zero when it does not. The set is read here with no lock held, as
// every ShareFigures read is, so a record landing between the two reads can
// move the answer by its bytes either way: the figure only tells a refusal
// for a stale tally from a full share, and a refusal is a rare path.
func (c *Capacity) staleFigure(tag core.ShareTag, tally, copies int64) int64 {
	settled, _ := c.cfg.ShareFigures(tag)
	return max(0, tally-(settled-copies))
}

// formatVersion returns the format version the admission charges record
// sizes under.
func (c *Capacity) formatVersion() uint16 {
	if c.cfg.FormatVersion == 0 {
		return format.FormatVersion
	}
	return c.cfg.FormatVersion
}

// refuse counts one refusal — the reservation_refused counter and one
// reserve_refused span, ended with the refusal's own error — and returns
// that error for the caller to answer with. Called with mu released: the
// count and the span are of the reservation the caller refused, not of
// any state another take is moving.
func (c *Capacity) refuse(ctx context.Context, ns core.NoSpaceError) *core.NoSpaceError {
	c.refused.Add(1)
	e := &ns
	if c.cfg.Tracer != nil {
		_, end := c.cfg.Tracer(ctx, core.SpanReserveRefused)
		end(e)
	}
	return e
}

// sparesBeyondRoom returns how many whole segments a write of payload bytes
// appends past the room its stream grants it: the pieces the stream's own
// split draws beyond the first — full empty-segment records and the tail's —
// each landing in a segment no roll of the write already holds. A write the
// room covers whole needs none. The pieces, not the bytes over the cap, are
// the figure: an empty segment takes segment.EmptyRoom(cap) payload bytes — the cap
// less the segment header, the seal's reserve and the record's own overhead —
// so a payload of two full segments and a tail sits in three pieces where its
// bytes over the cap name two, and a hold sized by bytes admits a write whose
// next-to-last roll is refused.
func sparesBeyondRoom(payload, room, cap int64) int {
	return sparesBeyondRoomFor(format.MinFormatVersion, payload, room, cap)
}

func sparesBeyondRoomFor(version uint16, payload, room, cap int64) int {
	if payload <= 0 || payload <= room {
		return 0
	}
	empty := segment.EmptyRoomFor(version, cap)
	if empty <= 0 {
		// A segment that cannot hold the first record at all leaves the
		// pieces undefined — the stream will refuse the append itself —
		// so the best figure the bytes can name is the payload over the
		// cap, one segment per cap and a whole one for any tail.
		return int((payload-1)/max(cap, 1) + 1)
	}
	// The pieces of the rest: full empty-segment records and the tail's,
	// each in a segment of its own — the first piece, the one the room
	// holds, is not among them, and a roomless stream rolls even its
	// first record onto a spare.
	rest := payload - max(room, 0)
	return int((rest-1)/empty + 1)
}

// recordSplit sums the record bytes a write of payload bytes against a
// stream of cap-byte segments holding room payload bytes of its active
// segment will append: the first record takes at most the room, every
// later one at most what an empty segment holds, each carrying its own
// header, the write kind's fixed body bytes and padding — the same closed
// forms the stream's own fit and Room draw, so the admission and the
// stream can never disagree about the figure.
func recordSplit(payload, room, cap int64) int64 {
	return recordSplitFor(format.MinFormatVersion, payload, room, cap)
}

func recordSplitFor(version uint16, payload, room, cap int64) int64 {
	if payload <= 0 {
		return 0
	}
	// A payload itself near the top of the range needs no sum: the pieces
	// it rolls into cost more bytes than an int64 can name, so the figure
	// is the largest one and the take's own overflow-safe refusals answer
	// with it. Inside the range below, every product the split forms has
	// headroom of half the range.
	if payload > math.MaxInt64/2 {
		return math.MaxInt64
	}
	rest := payload
	if room >= payload {
		// The whole write sits in the active segment: one record.
		return segment.RecordBytesFor(version, payload)
	}
	empty := segment.EmptyRoomFor(version, cap)
	if empty <= 0 {
		// A segment that cannot hold the first record at all leaves the
		// sum undefined; the caller's appends cannot place even the
		// first byte, so the ask is the payload alone and the very next
		// limit in the order answers the write.
		return segment.RecordBytesFor(version, payload)
	}
	if room > 0 {
		rest -= room
	}
	// The closed form of the pieces: full empty-segment records, and one
	// last record for whatever tail remains. Overhead-safe: the count is
	// taken before the bytes it multiplies, so a payload near MaxInt64
	// cannot wrap the piece count before the sum names its refusal.
	pieces := (rest-1)/empty + 1
	full := pieces - 1
	tail := rest - full*empty
	each := segment.RecordBytesFor(version, empty)
	// The sum is taken only when the product cannot wrap: a piece count
	// near MaxInt64 over its record size names a write no limit could hold,
	// so the figure returns the largest an int64 names and the take's own
	// overflow-safe refusals answer with it, never a wrapped negative an
	// admission could mistake for a fit.
	if full > 0 && full > (math.MaxInt64-2*each-2*segment.RecordBytesFor(version, payload))/each {
		return math.MaxInt64
	}
	var total int64
	if room > 0 {
		// The first record takes the room the segment still has; the
		// pieces past it are empty segments' whole records but the
		// tail's.
		total = segment.RecordBytesFor(version, min64(payload, room)) + full*each
		if tail > 0 {
			total += segment.RecordBytesFor(version, tail)
		}
	} else {
		// No room at all: every piece is an empty segment's whole
		// record but the tail's.
		total = full * each
		if tail > 0 {
			total += segment.RecordBytesFor(version, tail)
		}
	}
	return total
}

// tailRoomChargeFor bounds the room bytes one remaining piece of a split
// write can consume under journal format version version: the roomless cap of
// a segment's payload, or the remaining payload when it is smaller, as one
// write record with its footer entry.
func tailRoomChargeFor(version uint16, payload, cap int64) int64 {
	if payload <= 0 {
		return 0
	}
	empty := segment.EmptyRoomFor(version, cap)
	take := payload
	if empty > 0 && take > empty {
		take = empty
	}
	return segment.RecordBytesFor(version, take) + format.CatalogEntrySize
}

// readySpares caps what ready spares can cover at the need: a pool readier
// than the write needs covers it whole, never more than it needs.
func readySpares(ready, need int) int {
	if ready > need {
		return need
	}
	return ready
}

// asNoSpace returns err as a *core.NoSpaceError, or nil when it is not
// one: the shape of a limit's own refusal, forwarded and counted as the
// refusal it is — errors.As, so a refusal a layer wrapped still counts
// and still spans.
func asNoSpace(err error) *core.NoSpaceError {
	var ns *core.NoSpaceError
	if errors.As(err, &ns) {
		return ns
	}
	return nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
