package openstate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate/sequence"
)

// Table is the open state of every file this node is the primary of. Each
// file's state lives in its own entry, created with the file's first piece of
// state and freed with its last, so a file with none costs nothing.
type Table struct {
	d Deps

	// period is the client lease, as SetLease last set it: DefaultLease
	// until then.
	period atomic.Int64

	// perSource is the most proposals one source may hold pending, as
	// SetProposalsPerSource last set it: DefaultProposalsPerSource until
	// then.
	perSource atomic.Int64

	// settleFrom is when, by the Clock, the store may be asked again what
	// became of a rename, after an ask that failed.
	settleFrom atomic.Int64

	// files is split 256 ways by a FileID's first byte, which is random, so
	// steps on different files rarely share a stripe's mutex. A stripe's mutex
	// is held only to find, add or free an entry, never while a step runs.
	files [256]fileStripe

	// refs is the state references, split by their tokens, and byID the
	// opens' IDs. An I/O through an open looks it up here under no mutex
	// the whole node shares. A reference is added and removed under idx
	// too, so a walk of refs under idx misses none, and its sequence
	// changes under its file's step.
	refs striped[refKey, holder]
	byID striped[entity.OpenID, refKey]

	// idx guards the counts per Via, the files holding a poll waiter, the
	// revoked set and what the grants count. It is taken after a file's
	// step, never before one, and only to add, remove or look up one of
	// them.
	idx       sync.Mutex
	creates   map[createKey]refKey            // the open each client's create ID names
	via       map[entity.FileID]int           // the opens made through each directory
	polls     map[entity.FileID]struct{}      // the files holding a poll waiter, which the timer lapses
	revoked   map[refKey]revokedRef           // every client's revoked set, until each reference is freed
	granted   map[entity.ClientID]int         // the grants each client holds
	keys      map[clientKey]keyUse            // each lease key held by an open, from its first open to its last close
	recalling map[entity.FileID]struct{}      // the files holding a recall handed to the Sink, which the timer lapses
	recalled  map[entity.FileID]time.Duration // the Elapsed reading until which a file is offered no grant, after a recall ended
	unsent    int                             // recalls started and not yet handed to the Sink
	parked    map[entity.FileID]struct{}      // the files holding a disconnected open or an unsaved record, which the timer visits
	watched   map[entity.FileID]struct{}      // the directories holding a watch that handed changes since the timer last looked, which the timer visits
	ended     map[sessionKey]time.Duration    // the sessions each client ended here, from the Elapsed reading of their end, for a lease period
	unparked  map[entity.ClientID]struct{}    // the clients a disconnected open of ended, until the timer looks at their records
	held      map[heldKey]int                 // what each client holds here of each capped kind
	owners    map[ownerKey]int                // the lock states of each lock owner, which holds one per open or file it locks under
	caps      [len(perClient)]int             // the most of each capped kind one client holds here
	noticeCap int                             // the most opens a notice client holds here, below caps' opens

	// smu guards the owner sequences. It is taken under a file's step or
	// under nothing, and nothing is taken under it.
	smu      sync.Mutex
	seqs     sequence.Book
	inflight map[sequence.Owner]struct{} // owners with a numbered request between its check and its answer

	// cstep is the client step: every change to a client record, and every
	// lease armed from one, runs under it, so a confirm, an expiry and a
	// renewal that reads the record never interleave. It is never taken
	// under a file's step.
	//
	// ponytail: one step for every client, held across its record write, so
	// confirms, expiries, name lookups and RENEW (which reads the record by
	// name on every call) of all clients serialise on the store. Stripe it by
	// client name and ID when mounts, expiries or renewals queue on it.
	cstep sync.Mutex

	// checked, set only by tests, runs while a numbered request is between
	// its owner's check and its answer, marked in flight.
	checked func()

	// nameRead, set only by tests, runs after byName reads a record and
	// before its caller reads the lease.
	nameRead func()

	// leaving, set only by tests, runs in leaveReach between its Reach
	// write and its delete, where a listing outside the client step can land.
	leaving func()

	// cmu guards the client area: the clients this node serves, the
	// proposals it answered, the shards it serves and the lifecycle. It is
	// held only to read or change those maps, never across a store call or
	// a Sink call, and may be taken under idx, never the other way.
	cmu      sync.Mutex
	leases   map[entity.ClientID]time.Duration // the Elapsed reading each client's lease ends at; zero: no lease
	known    map[entity.ClientID]known         // what the table reads of each client's record, with its lease
	pending  map[nameKey]pending
	telling  map[entity.ClientID]chan struct{} // the clients releaseLapsed released whose callbacks are still being told, each closed once they were
	sources  map[netip.Prefix]int              // pending proposals per source
	fenced   map[entity.ClientID]time.Duration // the Elapsed reading until which each client is offered no grant
	adopted  map[entity.ClientID]struct{}      // the clients install made known here, until they come back or hold nothing
	shards   map[ShardID]*served
	shardUp  chan struct{}        // closed, then cleared, as ServeShard installs a shard; nil while no Served waits
	sink     atomic.Pointer[Sink] // nil before Start and after Stop; set under cmu
	epoch    uint64               // the node epoch Start raised: a Reach.Sessions entry under an earlier one counts as absent
	stopped  bool
	starting bool // set by Start before it raises the epoch, so a second Start changes nothing
	stop     func()

	order Order          // set by Start, before the timer runs
	timer sync.WaitGroup // the timer and the steps it starts
	later sync.WaitGroup // the serving each CloneClose leaves to run after its clone is answered
	left  leftBehind
}

// capped is a kind of state each client holds a bounded count of here.
type capped uint8

const (
	cappedOpens capped = iota
	cappedRanges
	cappedOwners
	cappedWaiters
	cappedWatches
)

// perClient is the most of each capped kind one client holds here.
//
// decision: 16,384 opens, 65,536 lock ranges, 4,096 lock owners, 1,024
// waiters and 1,024 watches per client. BenchmarkHeapPerState measures about
// 865 B an open, 25 B a lock range and 166 B a client, so a client at its caps
// holds about 14 MB of opens and 1.6 MB of ranges. A request past one is
// refused ErrDelay before it changes anything, so one client cannot spend
// what the node holds for every client: an open and a lock take their places
// at the check, before a break or a recall that can close another client's
// disconnected durable open, and a request of the client racing them past
// the check is refused instead. The caps bound memory, not time: one
// owner's lock on one file costs O(ranges it holds) under the file's step, as
// adding's ponytail says. SMB names one lock owner per open,
// so an SMB client locking through every open it holds is refused at 4,096
// such opens, by the owner cap, before the open cap's 16,384 binds. Each
// table starts from these in its caps field, which a case lowers. Make them
// settings if a measured client is refused below them.
var perClient = [...]int{cappedOpens: 16384, cappedRanges: 65536, cappedOwners: 4096, cappedWaiters: 1024, cappedWatches: 1024}

// noticeOpens is the most opens a client whose Recovery is notice, an NLM
// host, holds here. Such an open has no lease: it lasts until its client
// closes it or a restart notice ends the record, so a host's opens are
// bounded well below perClient's, about 220 KB of them a host.
//
// ponytail: 256, the most files an MS-DOS machine opens at once (FILES=255), as
// the hosts that send share reservations are PC clients opening files on
// behalf of MS-DOS and Windows programs. Raise it, or make it a setting, if a
// host is seen refused below it.
const noticeOpens = 256

type heldKey struct {
	client entity.ClientID
	kind   capped
}

type ownerKey struct {
	client entity.ClientID
	name   string
}

// chargeLocked adds n of kind k to what client c holds; with refuse set, a
// count past the cap is ErrDelay and changes nothing. The caller holds idx.
// State of no client is counted against none.
func (t *Table) chargeLocked(c entity.ClientID, k capped, n int, refuse bool) error {
	if c == 0 || n == 0 {
		return nil
	}
	if refuse && t.overLocked(c, k, n) {
		return &DelayError{DelayResources}
	}
	key := heldKey{c, k}
	if t.held[key] += n; t.held[key] <= 0 {
		delete(t.held, key)
	}
	return nil
}

// overLocked reports whether n more of kind k would take client c past its
// cap, a notice client's opens past noticeCap; the caller holds idx.
func (t *Table) overLocked(c entity.ClientID, k capped, n int) bool {
	if c == 0 || n <= 0 {
		return false
	}
	limit := t.caps[k]
	if k == cappedOpens {
		t.cmu.Lock()
		if t.known[c].recovery == entity.RecoverNotice {
			limit = min(limit, t.noticeCap)
		}
		t.cmu.Unlock()
	}
	return t.held[heldKey{c, k}]+n > limit
}

// charge is chargeLocked, taking idx.
func (t *Table) charge(c entity.ClientID, k capped, n int, refuse bool) error {
	t.idx.Lock()
	defer t.idx.Unlock()
	return t.chargeLocked(c, k, n, refuse)
}

type fileStripe struct {
	mu      sync.Mutex
	entries map[entity.FileID]*entry
}

// entry is one file's state. Its mutex is the file's open-state step: every
// call that reads or changes the file's state runs under it.
type entry struct {
	file   entity.FileID
	mu     sync.Mutex
	users  int // steps running or waiting on this entry, guarded by its file stripe's mutex
	states int // pieces of state held, guarded by mu

	opens   map[uint64]*open      // by reference token
	lstates map[uint64]*lockState // by reference token
	waiters []*LockWaiter         // in arrival order, which serves them
	grants  map[uint64]*grant     // by reference token
	watches map[uint64]*watch     // by reference token: the watches of the directory e is
	pending *entity.DeleteRecord  // the file is delete pending; nil: not
	// pendingUnsaved is set while pending differs from what is written for
	// a persistent open, which the timer writes again.
	pendingUnsaved bool
	// renaming is a rename whose transaction answered an error and may have
	// committed; nil: none. The opens keep the old name until it is known.
	renaming  *renaming
	unlinked  bool // an unlink made the opens durable: the file has no entry, and every new open is written durable
	releasing bool // the service is releasing the file: every new open is refused
}

// known is what the table holds of a client's record while it is current
// here.
type known struct {
	recovery entity.RecoveryKind
	owner    entity.Principal   // the owner that may act on all its state; zero unless it protects it
	down     bool               // its back channel is lost: it is offered no grant until it rebinds
	shards   []entity.ShardMark // its record's marks, as last read or written here
	source   netip.Prefix       // the source a notice client's record is counted against
	released bool               // its lease ended while its confirm is awaited, and ClientEnded was raised for that
}

// New builds an empty table. It starts nothing: Start does.
func New(d Deps) (*Table, error) {
	if d.Records == nil || d.Clients == nil || d.Opens == nil || d.Entries == nil || d.Clock == nil || d.Rand == nil {
		return nil, errors.New("openstate: a table needs a store, a clock and a source of random bits")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	t := &Table{
		d:       d,
		refs:    striped[refKey, holder]{part: func(k refKey) uint8 { return uint8(k.token) }},           //nolint:gosec // the low byte, on purpose
		byID:    striped[entity.OpenID, refKey]{part: func(id entity.OpenID) uint8 { return uint8(id) }}, //nolint:gosec // the low byte, on purpose
		creates: map[createKey]refKey{}, via: map[entity.FileID]int{}, polls: map[entity.FileID]struct{}{},
		revoked: map[refKey]revokedRef{}, granted: map[entity.ClientID]int{}, keys: map[clientKey]keyUse{}, recalling: map[entity.FileID]struct{}{}, recalled: map[entity.FileID]time.Duration{}, parked: map[entity.FileID]struct{}{}, watched: map[entity.FileID]struct{}{}, ended: map[sessionKey]time.Duration{}, unparked: map[entity.ClientID]struct{}{},
		adopted: map[entity.ClientID]struct{}{}, held: map[heldKey]int{}, owners: map[ownerKey]int{},
		seqs: sequence.Book{}, inflight: map[sequence.Owner]struct{}{},
		leases: map[entity.ClientID]time.Duration{}, known: map[entity.ClientID]known{}, pending: map[nameKey]pending{}, telling: map[entity.ClientID]chan struct{}{}, sources: map[netip.Prefix]int{}, fenced: map[entity.ClientID]time.Duration{},
		shards: map[ShardID]*served{}, caps: perClient, noticeCap: noticeOpens,
	}
	for i := range t.files {
		t.files[i].entries = map[entity.FileID]*entry{}
	}
	t.period.Store(int64(DefaultLease))
	t.perSource.Store(DefaultProposalsPerSource)
	return t, nil
}

// CheckLease refuses a lease outside [MinLease, MaxLease] or not a whole
// number of seconds, which NFSv4's lease_time cannot report.
func CheckLease(d time.Duration) error {
	if d < MinLease || d > MaxLease || d%time.Second != 0 {
		return fmt.Errorf("a client lease is whole seconds from %s to %s, got %s", MinLease, MaxLease, d)
	}
	return nil
}

// Lease is the client lease the table arms now, and every period derived
// from it: grace, the grant fence, a delegation's recall deadline, a poll
// waiter's reservation, a proposal's life and an ended session's memory.
func (t *Table) Lease() time.Duration { return time.Duration(t.period.Load()) }

// SetLease sets the client lease to d, refused as CheckLease refuses it.
// The node calls it once, before Start, from its restart-class
// open_state.lease: a client reads lease_time only at mount, so the lease
// does not change under a running table.
func (t *Table) SetLease(d time.Duration) error {
	if err := CheckLease(d); err != nil {
		return err
	}
	t.period.Store(int64(d))
	return nil
}

// CheckProposalsPerSource refuses a per-source proposal cap below 1, which
// would refuse every mount, or above MaxProposalsPerSource, the node's own.
func CheckProposalsPerSource(n int) error {
	if n < 1 || n > MaxProposalsPerSource {
		return fmt.Errorf("proposals per source must be from 1 to %d, got %d", MaxProposalsPerSource, n)
	}
	return nil
}

// ProposalsPerSource is the most proposals one source may hold pending
// here: one more is answered ErrDelay (DelayResources).
func (t *Table) ProposalsPerSource() int { return int(t.perSource.Load()) }

// SetProposalsPerSource sets the per-source proposal cap to n, refused as
// CheckProposalsPerSource refuses it. The node calls it once, before Start,
// from its restart-class open_state.proposals_per_source.
func (t *Table) SetProposalsPerSource(n int) error {
	if err := CheckProposalsPerSource(n); err != nil {
		return err
	}
	t.perSource.Store(int64(n))
	return nil
}

// step runs fn under file f's step, creating the file's entry if it has none
// and freeing it afterwards if fn left it holding no state. Where the entry
// waits on a rename, it first asks what became of it.
func (t *Table) step(f entity.FileID, fn func(e *entry) error) error { return t.stepOf(f, true, fn) }

// stepOf is step, which asks what became of a rename the entry waits on only
// where ask is set: not for a removed share's state, whose records go with it
// whatever the answer is, so the step would wait for the store for nothing.
func (t *Table) stepOf(f entity.FileID, ask bool, fn func(e *entry) error) error {
	fs := &t.files[f[0]]
	fs.mu.Lock()
	e := fs.entries[f]
	if e == nil {
		e = &entry{file: f}
		fs.entries[f] = e
	}
	e.users++
	fs.mu.Unlock()

	e.mu.Lock()
	waited := e.renaming != nil
	if ask {
		t.settle(e)
	}
	err := fn(e)
	var unlink *entity.DeleteRecord
	if waited {
		unlink = e.unlinkDue()
	}
	e.mu.Unlock()
	if unlink != nil {
		t.closedLater(f, unlink)
	}

	fs.mu.Lock()
	defer fs.mu.Unlock()
	if e.users--; e.users > 0 {
		return err
	}
	// No step holds or waits on the entry, so its mutex is free and nothing
	// can change its state while it is read here.
	e.mu.Lock()
	if e.states == 0 {
		delete(fs.entries, f)
	}
	e.mu.Unlock()
	return err
}

// Clients is the view of client records and leases.
func (t *Table) Clients() Clients { return clients{t} }

// Grants is the view of caching grants.
func (t *Table) Grants() Grants { return grants{t} }

// Recovery is the view of recovery: the shards served and their grace, and
// references tested and freed.
func (t *Table) Recovery() Recovery { return recovery{t} }

// SweepEvery is the longest wait between two sweeps for lapsed leases,
// proposals and poll waiters, on the Clock of Deps: the wait a test driving
// that clock releases to run a sweep. The timer waits less when a lease ends
// sooner (nextSweep).
//
// ponytail: each sweep scans every lease and proposal, O(clients), and every
// file holding a poll waiter or a recall handed to the Sink, and a poll
// waiter or a recall is expired up to one interval after its deadline: a
// 35 s recall up to 45 s, still within the 60 s an SMB adapter holds the
// request it delays. A lease alone is waited for, expired up to expiryGrain
// plus the running sweep's time late, since until its expiry the client's
// opens refuse conflicting ones; under leases ending a moment apart the timer
// then sweeps once per expiryGrain, each sweep and each wait scanning every
// lease, and a client whose expiry keeps failing is retried at each of those
// sweeps. Replace it with the deadline heap, one (kind, ref, generation) entry
// per deadline, which drops both scans, when a profile shows the sweep or a
// deadline must fire on the instant.
const SweepEvery = 10 * time.Second

// expiryGrain is the shortest wait between two sweeps, so leases ending a
// moment apart are expired by one sweep rather than one sweep each.
const expiryGrain = time.Second

// nextSweep is the wait before the timer's next sweep: until the first lease
// to end after since, the Elapsed reading the last sweep judged leases at, at
// least expiryGrain and at most SweepEvery. A lease that ended during that
// sweep is waited for expiryGrain; one that sweep found lapsed and failed to
// expire is left to the sweep SweepEvery on. Every lease is armed a lease
// period long, longer than SweepEvery, so none armed during the wait ends
// before it.
func (t *Table) nextSweep(since time.Duration) time.Duration {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	now, wait := t.d.Clock.Elapsed(), SweepEvery
	for _, end := range t.leases {
		if end > since {
			wait = min(wait, end-now)
		}
	}
	return max(wait, expiryGrain)
}

// Start raises the node epoch, starts the timer and takes the service's Sink
// and admission lock.
// Before Start and after Stop every mutating call is ErrStopped, and a table
// starts once. The timer outlives ctx: only Stop ends it.
//
// ponytail: Start arms no lease: ServeShard leases each NFSv4 client a
// shard's records name, and a proposal or connect naming a client leases it
// there, so its name lapses a lease period after another principal asks for
// it. One whose record holds no shard mark holds no state, so no serve lists
// it, and after a restart it keeps its record until it renews or its name is
// asked for, which may be never: a record leaked, never state or a name. Arm
// a lease here for every NFSv4 record this node owns, which needs a store
// call listing a node's client records, if such records are seen to pile up.
func (t *Table) Start(ctx context.Context, sink Sink, order Order) error {
	if sink == nil || order == nil {
		return errors.New("openstate: Start needs a Sink and an Order")
	}
	started := func() bool { return t.sink.Load() != nil || t.stopped || t.starting }
	t.cmu.Lock()
	if started() {
		t.cmu.Unlock()
		return errors.New("openstate: table already started")
	}
	t.starting = true // a second Start is refused before it changes the store
	t.cmu.Unlock()
	epoch, err := t.d.Records.RaiseNodeEpoch(ctx, t.d.Node)
	t.cmu.Lock()
	defer t.cmu.Unlock()
	if err != nil {
		t.starting = false
		return err
	}
	// ponytail: the epoch rises only here, at a start, when this node holds
	// no session: each client's next session lists the node again through
	// Connect or AddSession, replacing its older-epoch entry. A node epoch
	// rising under live sessions, at a lease a takeover renewed, is a
	// cluster's; then list the node again for each client it holds a session
	// of, Connect for SMB and AddSession with the current Adapter as both
	// prev and next for NFSv4.1.
	t.epoch = epoch
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	t.order = order
	t.timer.Go(func() {
		since := t.d.Clock.Elapsed()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.d.Clock.After(t.nextSweep(since)):
				since = t.sweep(ctx)
			}
		}
	})
	t.sink.Store(&sink)
	t.stop = func() { cancel(); t.timer.Wait(); t.later.Wait() }
	return nil
}

// Stop stops the timer, and waits for the steps it started and for the
// serving each CloneClose left to run after its clone is answered. Open state
// is left as it is, for the next start's grace.
//
// decision: Stop waits for the timer, not for calls already past running():
// such a call still finishes and may raise ClientEnded after Stop returns.
// It holds because the node stops the service, the table's only caller,
// first. Count in-flight calls and wait for them if a caller is found that
// outlives the service.
func (t *Table) Stop() {
	t.cmu.Lock()
	stop := t.stop
	t.sink.Store(nil)
	t.stop, t.stopped = nil, true
	t.cmu.Unlock()
	if stop != nil {
		stop()
	}
}

// Epoch is the node epoch Start raised, which names this node's sessions apart
// from an earlier process's (RFC 22 §4.3); 0 before it has.
func (t *Table) Epoch() uint64 {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	return t.epoch
}

// current reports whether client c is current here: known, and its lease, if
// it holds one, not ended. The caller holds idx or nothing.
func (t *Table) current(c entity.ClientID) bool {
	t.cmu.Lock()
	defer t.cmu.Unlock()
	_, ok := t.known[c]
	end := t.leases[c]
	return ok && (end == 0 || t.d.Clock.Elapsed() < end)
}

// running is the Sink, or ErrStopped before Start and after Stop.
func (t *Table) running() (Sink, error) {
	if s := t.sink.Load(); s != nil {
		return *s, nil
	}
	return nil, ErrStopped
}
