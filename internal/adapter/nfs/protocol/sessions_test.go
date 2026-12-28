package protocol

import (
	"bytes"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// fakeClock is the pending table's clock as a test input: the test advances
// now instead of time passing.
type fakeClock struct {
	now  time.Time
	mono time.Duration
}

func (c *fakeClock) Now() time.Time {
	return c.now
}

// Elapsed is the monotonic time advance has moved, which the lease limiter
// counts.
func (c *fakeClock) Elapsed() time.Duration {
	return c.mono
}

func (c *fakeClock) advance(d time.Duration) {
	c.now = c.now.Add(d)
	c.mono += d
}

// propose holds p to s under name, refusing nothing: a test's own shorthand.
func propose(t *testing.T, s *Sessions, name string, p Pending) {
	t.Helper()

	if err := s.Propose([]byte(name), p); err != nil {
		t.Fatalf("Propose of %s refused: %v", name, err)
	}
}

func TestPendingExpires(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-expire", pendingCost*4)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	before := b.Connection.Reserved()
	name := []byte("client-a")
	p := Pending{
		Proposal: vfs.Proposal{Client: 7, Confirm: [8]byte{7}},
		Minor:    1,
		Confirm:  [8]byte{9},
		Info:     vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: name, Boot: [8]byte{1}},
	}
	propose(t, s, "client-a", p)
	clk.advance(89 * time.Second)

	if _, ok := s.Confirm(7); !ok {
		t.Fatalf(
			"one lease less a second: the pending proposal is held, " +
				"Confirm answered false, want true",
		)
	}

	clk.advance(2 * time.Second)

	if _, ok := s.Confirm(7); ok {
		t.Fatalf("past one lease the pending proposal expired, Confirm answered true, want false")
	}

	if got, want := b.Connection.Reserved(), pendingCost; got != want {
		t.Fatalf(
			"the expired entry's charge is kept until the sweep: Reserved() = %d, want %d",
			got,
			want,
		)
	}

	s.Sweep()

	if got := b.Connection.Reserved(); got != before {
		t.Fatalf(
			"the sweep released the expired entry's charge: Reserved() = %d, want %d",
			got,
			before,
		)
	}
}

func TestPendingReplaceAndBounds(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-replace", pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	name := []byte("client-b")
	propose(t, s, "client-b", Pending{
		Proposal: vfs.Proposal{Client: 1, Confirm: [8]byte{1}},
		Minor:    1,
		Confirm:  [8]byte{11},
		Info:     vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: name, Boot: [8]byte{1}},
	})
	propose(t, s, "client-b", Pending{
		Proposal: vfs.Proposal{Client: 2, Confirm: [8]byte{2}},
		Minor:    1,
		Confirm:  [8]byte{22},
		Info:     vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: name, Boot: [8]byte{2}},
	})

	if _, ok := s.Confirm(1); ok {
		t.Fatalf(
			"a name holds one proposal: the later replaced the first, " +
				"Confirm(1) answered true, want false",
		)
	}

	held, ok := s.Confirm(2)
	if !ok {
		t.Fatalf("the name's later proposal is held, Confirm(2) answered false, want true")
	}

	if held.Confirm != [8]byte{22} {
		t.Fatalf(
			"Confirm answered another entry's confirm: got %x, want %x",
			held.Confirm,
			[8]byte{22},
		)
	}

	if got, want := b.Connection.Reserved(), pendingCost; got != want {
		t.Fatalf("the replaced proposal's charge was released: Reserved() = %d, want %d", got, want)
	}

	// The pool is now full, one entry's cost held by the proposal above.
	err := s.Propose(
		[]byte("client-c"),
		Pending{Proposal: vfs.Proposal{Client: 3, Confirm: [8]byte{3}}, Minor: 1},
	)

	var delay *vfs.Delay
	if !errors.As(err, &delay) || delay.Cause != vfs.DelayResources {
		t.Fatalf(
			"a full connection-state pool: Propose answered %v, want ErrDelay of DelayResources",
			err,
		)
	}

	if _, ok := s.Confirm(3); ok {
		t.Fatalf("the refused proposal left no entry: Confirm(3) answered true, want false")
	}

	if _, ok := s.Confirm(2); !ok {
		t.Fatalf(
			"the full pool left the held proposal unchanged: Confirm(2) answered false, want true",
		)
	}
}

// Drop forgets a proposal and returns its charge, whether the entry was held
// at once or took over a name's earlier one: the confirm's writer calls it
// once its write has succeeded, and a charge or a name index it left would
// grow the table for ever.
func TestPendingDropReleasesItsCharge(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-drop", 2*pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	name := []byte("client-d")
	pending := func(id vfs.ClientID) Pending {
		return Pending{
			Proposal: vfs.Proposal{Client: id},
			Minor:    1,
			Info:     vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: name},
		}
	}
	empty := func(what string) {
		t.Helper()

		if got := b.Connection.Reserved(); got != 0 {
			t.Errorf("%s left Reserved() = %d, want 0", what, got)
		}

		if got := len(s.table); got != 0 {
			t.Errorf("%s left %d entries in the table, want 0", what, got)
		}

		if got := len(s.byName); got != 0 {
			t.Errorf("%s left %d names in the name index, want 0", what, got)
		}
	}

	propose(t, s, "client-d", pending(1))
	s.Drop(1, [8]byte{})

	if _, ok := s.Confirm(1); ok {
		t.Errorf("Confirm(1) answered true after Drop, want false")
	}

	empty("Drop")

	propose(t, s, "client-d", pending(2))
	propose(t, s, "client-d", pending(3))
	s.Drop(3, [8]byte{})
	empty("Drop of a replacing proposal")
}

// A confirm that read proposal one and then dropped it must not remove the
// proposal a later SETCLIENTID of the same owner put in its place under the
// same client ID: Drop names the confirm of the proposal it read, and keeps
// the entry whose confirm differs, with its charge.
func TestPendingDropKeepsALaterProposal(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-dropkeep", 2*pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	one := Pending{
		Proposal: vfs.Proposal{Client: 1},
		Minor:    1,
		Confirm:  [8]byte{1},
		Info:     vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("client-e")},
	}
	two := one
	two.Confirm = [8]byte{2}

	propose(t, s, "client-e", one)

	if _, ok := s.Confirm(1); !ok {
		t.Fatal("Confirm(1) answered false after the first Propose, want true")
	}

	propose(t, s, "client-e", two)
	s.Drop(1, one.Confirm)

	held, ok := s.Confirm(1)
	if !ok {
		t.Fatal("Drop of the first proposal's confirm removed the second proposal")
	}

	if held.Confirm != two.Confirm {
		t.Errorf(
			"the held proposal's confirm is %x, want the second's %x",
			held.Confirm,
			two.Confirm,
		)
	}

	if got := b.Connection.Reserved(); got != pendingCost {
		t.Errorf("Reserved() = %d after Drop of a replaced proposal, want %d", got, pendingCost)
	}

	if got := len(s.table); got != 1 {
		t.Errorf("the table holds %d entries, want 1", got)
	}
}

// Drop of the confirm the held proposal carries removes it, with its name and
// its charge.
func TestPendingDropOfTheHeldProposal(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-dropheld", 2*pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	p := Pending{
		Proposal: vfs.Proposal{Client: 1},
		Minor:    1,
		Confirm:  [8]byte{2},
		Info:     vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("client-f")},
	}

	propose(t, s, "client-f", p)
	s.Drop(1, p.Confirm)

	if _, ok := s.Confirm(1); ok {
		t.Error("Confirm(1) answered true after Drop of its own confirm, want false")
	}

	if got := len(s.table); got != 0 {
		t.Errorf("the table holds %d entries, want 0", got)
	}

	if got := len(s.byName); got != 0 {
		t.Errorf("the name index holds %d names, want 0", got)
	}

	if got := b.Connection.Reserved(); got != 0 {
		t.Errorf("Reserved() = %d, want 0", got)
	}
}

// Drop sweeps first, as Propose does: an entry past its lease goes when any
// other proposal is dropped, so an idle node's expired entries do not wait
// for the next Propose.
func TestPendingDropSweepsExpired(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-dropsweep", 2*pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	propose(t, s, "old", Pending{Proposal: vfs.Proposal{Client: 1}, Minor: 1})
	clk.advance(vfs.DefaultLease + time.Second)
	s.Drop(2, [8]byte{})

	if got := b.Connection.Reserved(); got != 0 {
		t.Errorf("Drop left an expired entry's charge: Reserved() = %d, want 0", got)
	}
}

// A proposal is held for the lease it carries, the service's, not the
// default: under a 10 s lease its confirm is found within it and not once it
// has passed.
func TestPendingLivesItsLease(t *testing.T) {
	clk := &fakeClock{}
	const lease = 10 * time.Second
	b := &resources.Budgets{Connection: resources.NewBudget("pending-lease", pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	propose(t, s, "short", Pending{Proposal: vfs.Proposal{Client: 1}, Minor: 1, Lease: lease})
	clk.advance(lease - time.Second)
	if _, ok := s.Confirm(1); !ok {
		t.Errorf("Confirm %v into a %v lease: not found, want the proposal", lease-time.Second, lease)
	}
	clk.advance(time.Second)
	if _, ok := s.Confirm(1); ok {
		t.Errorf("Confirm once a %v lease has passed: found, want the proposal gone", lease)
	}
}

// A proposal whose name and client ID each name a different held entry
// leaves one entry, charged once: the client ID's stale entry returns its
// charge.
func TestPendingNameAndIDOnTwoEntries(t *testing.T) {
	clk := &fakeClock{}
	b := &resources.Budgets{Connection: resources.NewBudget("t8.3-two", 2*pendingCost)}
	s := NewSessions(b, clk, bytes.NewReader(nil))
	propose(t, s, "a", Pending{Proposal: vfs.Proposal{Client: 1}, Minor: 1})
	propose(t, s, "b", Pending{Proposal: vfs.Proposal{Client: 2}, Minor: 1})
	propose(t, s, "a", Pending{Proposal: vfs.Proposal{Client: 2}, Minor: 1})

	if got := b.Connection.Reserved(); got != pendingCost {
		t.Errorf("two entries for one proposal: Reserved() = %d, want %d", got, pendingCost)
	}

	if got := len(s.table); got != 1 {
		t.Errorf("table holds %d entries, want 1", got)
	}

	if got := len(s.byName); got != 1 {
		t.Errorf("name index holds %d names, want 1", got)
	}
}

// ramp is a source of random bytes the test can foresee: 1, 2, 3 and on,
// wrapping past 255.
type ramp struct {
	next byte
}

func (r *ramp) Read(p []byte) (int, error) {
	for i := range p {
		r.next++
		p[i] = r.next
	}

	return len(p), nil
}

// The costs the tests count by, written out as RFC 24 section 4.5 gives them
// so no test reads them back from the code: the session's, a slot's, and
// one slot of a channel caching 8 KiB.
const (
	wantSessionCost = 4 << 10
	wantSlotCost    = 256
	wantSlot8K      = wantSlotCost + 8<<10
	maxSize         = 1<<20 + 4<<10
)

// registry is a registry over a budget of ceiling bytes and a ramp.
func registry(t *testing.T, ceiling int64) (*Sessions, *resources.Budget) {
	t.Helper()

	b := &resources.Budgets{Connection: resources.NewBudget("t8.4-"+t.Name(), ceiling)}

	return NewSessions(b, &fakeClock{}, &ramp{}), b.Connection
}

// ask is a channel asked for with the values of the table.
func ask(slots, size, cached, ops uint32) Channel {
	return Channel{
		Slots:       slots,
		MaxRequest:  size,
		MaxResponse: size,
		MaxCached:   cached,
		MaxOps:      ops,
	}
}

func sysCallback() *Callback {
	return &Callback{Program: 0x40000000, Flavour: 1, Cred: []byte{1}}
}

func mustCreate(t *testing.T, s *Sessions, cl vfs.ClientID, sp Spec) *Session {
	t.Helper()

	sess, err := s.Create(cl, sp)
	if err != nil {
		t.Fatalf("Create for client %d refused: %v", cl, err)
	}

	return sess
}

// Decisions on one client exclude each other: many callers creating sessions
// for one client at once leave every session in the registry and on the
// client's list, none lost to a decision that ran beside another.
func TestCreateExcludesDecisionsOnOneClient(t *testing.T) {
	const (
		callers = 32
		each    = 8
	)

	// ramp wraps after sixteen IDs, so the IDs are drawn from the system.
	b := &resources.Budgets{Connection: resources.NewBudget("t8.4-exclude", 64<<20)}
	s := NewSessions(b, &fakeClock{}, rand.Reader)

	var wg sync.WaitGroup

	for range callers {
		wg.Go(func() {
			for range each {
				if _, err := s.Create(7, Spec{Fore: ask(1, 4<<10, 0, 1)}); err != nil {
					t.Errorf("Create refused: %v", err)
				}
			}
		})
	}

	// A second client is created and ended at the same time: the ends must
	// exclude the creates of the registry's one lock too.
	for range callers {
		wg.Go(func() {
			for range each {
				if _, err := s.Create(8, Spec{Fore: ask(1, 4<<10, 0, 1)}); err != nil {
					t.Errorf("Create refused: %v", err)
				}

				s.EndClient(8)
			}
		})
	}

	wg.Wait()

	s.EndClient(8)

	s.mu.Lock()

	defer s.mu.Unlock()

	if got := len(s.byClient[8]); got != 0 {
		t.Errorf("the ended client lists %d sessions, want 0", got)
	}

	if got := len(s.byClient[7]); got != callers*each {
		t.Errorf("the client lists %d sessions, want %d", got, callers*each)
	}

	if got := len(s.sessions); got != callers*each {
		t.Errorf("the registry holds %d sessions, want %d", got, callers*each)
	}
}

// A session asking far past every cap is granted the caps: 64 fore slots, 8
// KiB cached, 128 operations and 1 MiB and 4 KiB for each size, and charged
// the session's cost with every slot and its cache (RFC 21 section 3.1, RFC
// 24 section 4.5). The back channel's slots and operations are answered as
// offered, past both caps, and its callbacks in flight are 16 all the same.
func TestCreateGrantsTheCaps(t *testing.T) {
	s, pool := registry(t, 8<<20)

	sess := mustCreate(t, s, 1, Spec{
		Fore:     ask(128, 1<<30, 64<<10, 1000),
		Back:     ask(128, 1<<30, 64<<10, 1000),
		Callback: sysCallback(),
	})

	want := Channel{
		Slots:       64,
		MaxRequest:  maxSize,
		MaxResponse: maxSize,
		MaxCached:   8 << 10,
		MaxOps:      128,
	}
	if sess.Fore != want {
		t.Errorf("Fore = %+v, want %+v", sess.Fore, want)
	}

	want.Slots, want.MaxOps = 128, 1000
	if sess.BackAttrs != want {
		t.Errorf("BackAttrs = %+v, want %+v: slots and operations as offered", sess.BackAttrs, want)
	}

	if sess.Back == nil {
		t.Fatal("Back = nil, want the back channel")
	}

	if sess.Back.Slots != 16 {
		t.Errorf("Back.Slots = %d, want 16 callbacks in flight out of the 128 offered", sess.Back.Slots)
	}

	charged := int64(wantSessionCost + (64+16)*wantSlot8K)
	if got := pool.Reserved(); got != charged {
		t.Errorf(
			"Reserved() = %d, want %d: the session, 80 slots and their 8 KiB caches",
			got,
			charged,
		)
	}
}

// A session asking for less is granted what it asked for, and a channel asking
// for no slot is granted one.
func TestCreateGrantsTheLesser(t *testing.T) {
	s, _ := registry(t, 8<<20)

	sess := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 100, 1)})

	if want := ask(1, 4096, 100, 1); sess.Fore != want {
		t.Errorf("Fore = %+v, want what was asked, %+v", sess.Fore, want)
	}

	none := mustCreate(t, s, 2, Spec{Fore: ask(0, 4096, 0, 1)})
	if none.Fore.Slots != 1 {
		t.Errorf("a fore channel asking 0 slots is granted %d, want 1", none.Fore.Slots)
	}

	// A back channel is not called past the slots its client offered: with
	// none offered, there is none to call.
	noBack := mustCreate(t, s, 3, Spec{
		Fore:     ask(1, 4096, 0, 1),
		Back:     ask(0, 4096, 0, 1),
		Callback: sysCallback(),
	})
	if noBack.Back != nil {
		t.Errorf("a back channel offering 0 slots is called with %d, want none", noBack.Back.Slots)
	}
}

// A pool with room for the session and three slots grants three slots out of
// the 64 asked, and every byte of the three is charged; with a back channel
// asked too, the back channel gives way first.
func TestCreateGrantsWhatThePoolCharges(t *testing.T) {
	s, pool := registry(t, wantSessionCost+3*wantSlot8K)

	sess := mustCreate(t, s, 1, Spec{Fore: ask(64, 4096, 8<<10, 8)})
	if sess.Fore.Slots != 3 {
		t.Errorf("Fore.Slots = %d, want 3, all the pool holds", sess.Fore.Slots)
	}

	if got, want := pool.Reserved(), int64(wantSessionCost+3*wantSlot8K); got != want {
		t.Errorf("Reserved() = %d, want %d", got, want)
	}

	s, _ = registry(t, wantSessionCost+5*wantSlot8K)

	both := mustCreate(t, s, 1, Spec{
		Fore:     ask(4, 4096, 8<<10, 8),
		Back:     ask(4, 4096, 8<<10, 8),
		Callback: sysCallback(),
	})
	if both.Fore.Slots != 4 || both.Back == nil || both.Back.Slots != 1 {
		t.Fatalf("fore %d slots, back %v, want 4 and a back channel of 1 slot in flight",
			both.Fore.Slots, both.Back)
	}

	if both.BackAttrs.Slots != 4 {
		t.Errorf("BackAttrs.Slots = %d, want the 4 offered, whatever the pool charged",
			both.BackAttrs.Slots)
	}
}

// Sessions of one address get fewer slots as it nears its quarter of the pool:
// each stays within a 64th of what the address had left, with as many slots as
// that takes and at least one, and its back channel whole. So 480 Linux clients
// behind one address have a session each, the first 181 with every slot, where
// the 246th had none (RFC 24 section 4.5). Another address is granted them all.
func TestCreateGrantsFewerSlotsNearTheQuarter(t *testing.T) {
	const (
		quarter = 128 << 20
		back    = 16 * wantSlotCost
		clients = 480
	)

	// Not registry's: its random source repeats a session's ID after 16.
	pool := resources.NewBudget("connection", 4*quarter)
	s := NewSessions(&resources.Budgets{Connection: pool}, &fakeClock{}, rand.Reader)

	spec := Spec{
		Addr:     netip.MustParseAddr("192.0.2.1"),
		Fore:     ask(64, maxSize, 8<<10, 8),
		Back:     ask(16, 4096, 0, 2),
		Callback: sysCallback(),
	}

	whole := 0

	for i := range clients {
		held := pool.Reserved()
		sess := mustCreate(t, s, vfs.ClientID(i+1), spec)
		slots, share := int64(sess.Fore.Slots), (quarter-held)/64

		if want := max(1, min(64, (share-wantSessionCost-back)/wantSlot8K)); slots != want {
			t.Fatalf("session %d is granted %d slots with %d bytes left, want %d", i+1, slots, quarter-held, want)
		}

		if sess.Back == nil || sess.Back.Slots != 16 {
			t.Fatalf("session %d has the back channel %+v, want its 16 slots", i+1, sess.Back)
		}

		if slots == 64 {
			whole++
		}
	}

	if whole != 181 {
		t.Errorf("%d sessions have every slot, want 181", whole)
	}

	spec.Addr = netip.MustParseAddr("192.0.2.2")
	if sess := mustCreate(t, s, clients+1, spec); sess.Fore.Slots != 64 {
		t.Errorf("another address's session is granted %d slots, want 64", sess.Fore.Slots)
	}
}

// A pool that cannot charge the session and one slot refuses with a delay of
// resources and keeps nothing; a pool that holds the session and one slot
// leaves the back channel out and grants the fore one slot.
func TestCreateRefusesWhenNoSlotFits(t *testing.T) {
	s, pool := registry(t, wantSessionCost+wantSlot8K-1)

	_, err := s.Create(1, Spec{Fore: ask(8, 4096, 8<<10, 8)})

	var d *vfs.Delay
	if !errors.As(err, &d) || d.Cause != vfs.DelayResources {
		t.Fatalf("Create = %v, want a delay of resources", err)
	}

	if got := pool.Reserved(); got != 0 {
		t.Errorf("Reserved() = %d after a refusal, want 0", got)
	}

	if s.Holds(1) {
		t.Error("Holds(1) after a refusal, want false")
	}

	s, _ = registry(t, wantSessionCost+wantSlot8K)

	sess := mustCreate(t, s, 1, Spec{
		Fore:     ask(8, 4096, 8<<10, 8),
		Back:     ask(8, 4096, 8<<10, 8),
		Callback: sysCallback(),
	})
	if sess.Fore.Slots != 1 || sess.Back != nil {
		t.Errorf(
			"fore %d slots, back %v, want 1 slot and no back channel",
			sess.Fore.Slots,
			sess.Back,
		)
	}
}

// A session granted with fewer back slots than it asked for is no refusal: only
// a CREATE_SESSION turned away is counted and logged, and once, however many
// slots it offered to give up.
func TestCreateLogsOnlyTheSessionsItRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer

		old := slog.Default()

		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		t.Cleanup(func() { slog.SetDefault(old) })

		// An address's quarter holds one session of one slot and three back slots.
		s, _ := registry(t, 4*(wantSessionCost+wantSlot8K+3*wantSlotCost))
		spec := Spec{
			Addr:     netip.MustParseAddr("192.0.2.1"),
			Fore:     ask(8, 4096, 8<<10, 8),
			Back:     ask(16, 4096, 0, 2),
			Callback: sysCallback(),
		}

		if sess := mustCreate(t, s, 1, spec); sess.Fore.Slots != 1 || sess.Back == nil || sess.Back.Slots != 3 {
			t.Fatalf("fore %d slots, back %+v, want 1 and 3", sess.Fore.Slots, sess.Back)
		}

		if log.Len() != 0 {
			t.Errorf("a session granted fewer slots logged %q", log.String())
		}

		refuse := func() {
			var d *vfs.Delay
			if _, err := s.Create(2, spec); !errors.As(err, &d) {
				t.Errorf("a second session = %v, want a delay", err)
			}
		}

		refuse()
		refuse()
		time.Sleep(time.Minute)
		refuse()

		if n := strings.Count(log.String(), "level=WARN"); n != 2 || !strings.HasSuffix(log.String(), " suppressed=1\n") {
			t.Errorf("three refusals logged %q, want one line at once and one a minute later with suppressed=1", log.String())
		}
	})
}

// Create sweeps first, as Propose and Drop do: the charge of a proposal past
// its lease does not make a CREATE_SESSION wait for the next EXCHANGE_ID. A
// proposal inside its lease keeps its charge, and the same call is a delay.
func TestCreateSweepsExpiredProposals(t *testing.T) {
	clk := &fakeClock{}
	room := pendingCost + wantSessionCost + wantSlot8K - 1
	b := &resources.Budgets{Connection: resources.NewBudget("t8.4-createsweep", room)}
	s := NewSessions(b, clk, &ramp{})
	propose(t, s, "old", Pending{Proposal: vfs.Proposal{Client: 1}, Minor: 1})

	spec := Spec{Fore: ask(1, 4096, 8<<10, 8)}

	_, err := s.Create(2, spec)

	var d *vfs.Delay
	if !errors.As(err, &d) || d.Cause != vfs.DelayResources {
		t.Fatalf("Create inside the proposal's lease = %v, want a delay of resources", err)
	}

	clk.advance(vfs.DefaultLease + time.Second)

	if _, err := s.Create(2, spec); err != nil {
		t.Fatalf("Create past the proposal's lease = %v, want the session built", err)
	}

	if _, ok := s.Confirm(1); ok {
		t.Error("the expired proposal is still held after Create")
	}
}

// End returns the session's whole charge and says whether it was the client's
// last on the node; a second End of the same session changes nothing.
func TestEndReturnsTheChargeAndSaysLast(t *testing.T) {
	s, pool := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	other := mustCreate(t, s, 2, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	if s.End(a.ID) {
		t.Error("End of one of two sessions of a client said last")
	}

	if _, ok := s.Get(a.ID); ok {
		t.Error("Get finds a session after its End")
	}

	if !s.End(b.ID) {
		t.Error("End of the client's last session did not say last")
	}

	if s.Holds(1) || !s.Holds(2) {
		t.Errorf("Holds(1) = %v, Holds(2) = %v, want false and true", s.Holds(1), s.Holds(2))
	}

	if s.End(b.ID) {
		t.Error("a second End said last")
	}

	if !s.End(other.ID) {
		t.Error("End of another client's only session did not say last")
	}

	if got := pool.Reserved(); got != 0 {
		t.Errorf("Reserved() = %d after every End, want 0", got)
	}
}

// EndClient ends every session of the client, returns every charge, and takes
// each ID off the lists of the connections bound, and touches no other
// client's session.
func TestEndClientEndsEverySessionOfTheClient(t *testing.T) {
	s, pool := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	c := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	other := mustCreate(t, s, 2, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	conn := new(Bound)
	for _, x := range []*Session{a, b, c, other} {
		if !s.Bind(x, conn) {
			t.Fatalf("Bind of session %x refused", x.ID)
		}
	}

	s.EndClient(1)

	if s.Holds(1) {
		t.Error("Holds(1) after EndClient(1)")
	}

	for _, x := range []*Session{a, b, c} {
		if _, ok := s.Get(x.ID); ok {
			t.Errorf("session %x of client 1 is held after EndClient(1), want it ended", x.ID)
		}
	}

	if _, ok := s.Get(other.ID); !ok {
		t.Error("EndClient(1) ended client 2's session")
	}

	if got := conn.IDs(); len(got) != 1 || got[0] != other.ID {
		t.Errorf("the connection's list is %x, want only %x", got, other.ID)
	}

	if got, want := pool.Reserved(), int64(wantSessionCost+2*wantSlot8K); got != want {
		t.Errorf("Reserved() = %d, want %d: client 2's session alone", got, want)
	}
}

// Every session has an ID of its own, drawn from the registry's random
// source, and a reference numbered from 1 with no node.
func TestSessionIDsAreDrawnAndUnique(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 0, 1)})
	b := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 0, 1)})

	wantA := SessionID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	if a.ID != wantA || a.ID == b.ID {
		t.Errorf(
			"IDs %x and %x, want the first 16 bytes of the source and a different second",
			a.ID,
			b.ID,
		)
	}

	if a.Ref != (vfs.SessionRef{ID: 1}) || b.Ref != (vfs.SessionRef{ID: 2}) {
		t.Errorf("Refs %+v and %+v, want IDs 1 and 2 with no node", a.Ref, b.Ref)
	}

	if got, ok := s.Get(b.ID); !ok || got != b {
		t.Error("Get does not find the session by its ID")
	}

	same := NewSessions(
		&resources.Budgets{Connection: resources.NewBudget("t8.4-same", 8<<20)},
		&fakeClock{},
		bytes.NewReader(bytes.Repeat([]byte{7}, 32)),
	)
	mustCreate(t, same, 1, Spec{Fore: ask(1, 4096, 0, 1)})

	if _, err := same.Create(1, Spec{Fore: ask(1, 4096, 0, 1)}); err == nil {
		t.Error("a second session drawn the same ID was granted, want an error")
	}
}

// A session keeps the client's protection and bitmaps it was created with.
func TestSessionKeepsTheRecordsProtection(t *testing.T) {
	s, _ := registry(t, 8<<20)
	sess := mustCreate(t, s, 1, Spec{
		Fore:        ask(1, 4096, 0, 1),
		Protect:     true,
		MustEnforce: []uint32{0x10},
		MustAllow:   []uint32{0x20, 0x40},
	})

	if !sess.Protect || len(sess.MustEnforce) != 1 || len(sess.MustAllow) != 2 {
		t.Errorf("Protect %v, enforce %x, allow %x, want true, [10], [20 40]",
			sess.Protect, sess.MustEnforce, sess.MustAllow)
	}
}

// A connection bound twice to a session, as two SEQUENCEs of a fresh connection
// in flight together do, is listed once: the list holds the session's ID once
// and the fore channel counts the connection once, so the client's connection
// count and each connection's session are right (RFC 8881 section 2.10.3.1).
func TestBindIsIdempotent(t *testing.T) {
	s, _ := registry(t, 8<<20)
	sess := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 0, 1)})

	b := new(Bound)
	for range 2 {
		if !s.Bind(sess, b) {
			t.Fatal("Bind of an open list was refused")
		}
	}

	if got := b.IDs(); len(got) != 1 {
		t.Errorf("the list holds %x, want the session once", got)
	}

	if got := s.Conns(sess); got != 1 {
		t.Errorf("the fore channel holds %d connections, want 1", got)
	}
}

// A connection's list takes the session's ID when it binds and not once it is
// closed; a bind to an ended session binds nothing.
func TestBindHonoursTheListsClose(t *testing.T) {
	s, _ := registry(t, 8<<20)
	sess := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 0, 1)})

	open := new(Bound)
	if !s.Bind(sess, open) || len(open.IDs()) != 1 {
		t.Fatalf("an open list: Bind refused or IDs %x, want the session's ID", open.IDs())
	}

	closed := new(Bound)
	s.Unbound(closed)

	if s.Bind(sess, closed) || len(closed.IDs()) != 0 {
		t.Errorf("a closed list: Bind accepted or IDs %x, want nothing bound", closed.IDs())
	}

	s.End(sess.ID)

	if s.Bind(sess, new(Bound)) {
		t.Error("Bind to an ended session was accepted")
	}

	if got := open.IDs(); len(got) != 0 {
		t.Errorf("the open list holds %x after the session's End, want none", got)
	}
}

// calledOn is the connection a back channel calls on: the one bound last, nil
// with none.
func calledOn(b *BackChannel) *core.Conn {
	if len(b.conns) == 0 {
		return nil
	}

	return b.conns[len(b.conns)-1].c
}

// A back channel calls on the connection bound last, and says it is the last
// when no connection is left.
func TestBackChannelBindUnbind(t *testing.T) {
	b := NewBackChannel(SessionID{1}, 1, 0x40000000, 1, []byte{1}, 4, &fakeClock{})
	one, two := &core.Conn{}, &core.Conn{}
	_ = b.Bind(one, new(Bound))
	_ = b.Bind(two, new(Bound))

	if got := calledOn(b); got != two {
		t.Errorf("the connection called on is %p, want the one bound last, %p", got, two)
	}

	if b.Unbind(two) {
		t.Error("Unbind of one of two connections said last")
	}

	if got := calledOn(b); got != one {
		t.Errorf("after the Unbind the connection called on is %p, want %p", got, one)
	}

	if !b.Unbind(one) {
		t.Error("Unbind of the last connection did not say last")
	}
}

// A connection's close takes it off every session it was bound to, and the
// list it leaves binds nothing after (RFC 21 section 3.4): a closed connection
// held on a session would be kept, and counted, until the client's lease ends.
func TestUnboundTakesTheConnectionOffItsSessions(t *testing.T) {
	s, _ := registry(t, 8<<20)
	one := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 0, 1)})
	two := mustCreate(t, s, 1, Spec{Fore: ask(1, 4096, 0, 1)})

	gone, kept := new(Bound), new(Bound)

	for _, sess := range []*Session{one, two} {
		if !s.Bind(sess, gone) || !s.Bind(sess, kept) {
			t.Fatal("Bind refused an open list")
		}
	}

	s.Unbound(gone)

	for _, sess := range []*Session{one, two} {
		if got := s.Conns(sess); got != 1 {
			t.Errorf("session %x holds %d connections after the close, want the one left open",
				sess.ID, got)
		}
	}

	if got := gone.IDs(); len(got) != 0 {
		t.Errorf("the closed list holds %x, want none", got)
	}

	if s.Bind(one, gone) {
		t.Error("Bind on the closed list was accepted")
	}

	if got := kept.IDs(); len(got) != 2 {
		t.Errorf("the other connection holds %x, want both sessions", got)
	}
}

// A client's limiter outlives its last session, since RECLAIM_COMPLETE is the
// client's, not the session's: a session the client makes anew is answered a
// second completion NFS4ERR_COMPLETE_ALREADY with no call, and its first claim
// serves the status kept. Only the end of the client's lease drops the
// limiter, and the next session of that client owes a renewal and runs its
// first completion again.
func TestLimiterOutlivesTheLastSessionAndEndsWithTheClient(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owed, at, _ := s.Claim(a)
	if !owed {
		t.Fatal("the first claim of a new client owes no renewal, want one")
	}

	s.Settled(a, at, &vfs.ClientStatus{})

	if already, err := s.Complete(a, 0, func([]vfs.GraceRef) error { return nil }); already ||
		err != nil {
		t.Fatalf("the first completion answered already %v, %v, want accepted", already, err)
	}

	if !s.End(a.ID) {
		t.Fatal("End of the client's only session did not say last")
	}

	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	ran := false

	do := func([]vfs.GraceRef) error { ran = true; return nil }
	if already, err := s.Complete(b, 0, do); !already || err != nil || ran {
		t.Errorf("the new session's completion answered already %v, %v, ran %v, "+
			"want already and no call", already, err, ran)
	}

	s.EndClient(1)

	c := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	if owed, _, kept := s.Claim(c); !owed || kept != nil {
		t.Errorf("the session after the lease's end answered owed %v, kept %v, "+
			"want owed and none kept", owed, kept)
	}

	if already, err := s.Complete(c, 0, do); already || err != nil || !ran {
		t.Errorf("the session after the lease's end answered already %v, %v, ran %v, "+
			"want it run and accepted", already, err, ran)
	}
}

// A renewal whose claim a newer one took over shows nothing of its own: the
// mount's completion is accepted, claim A is taken and goes slow, claim B past
// the interval settles empty, and A then settles a status that shows a new
// grace instance. A is answered the status kept (B's, empty), the session is
// shown no instance and the client's next RECLAIM_COMPLETE is answered
// already complete with nothing owed, not with an instance it can never end.
func TestSettledOfASupersededClaimShowsNoInstance(t *testing.T) {
	s, _ := registry(t, 8<<20)
	clk := s.clk.(*fakeClock)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	_, first, _ := s.Claim(a)
	s.Settled(a, first, &vfs.ClientStatus{})

	if already, err := s.Complete(a, 0, func([]vfs.GraceRef) error { return nil }); already ||
		err != nil {
		t.Fatalf("the mount's completion answered already %v, %v, want accepted", already, err)
	}

	clk.advance(renewalInterval)

	owedA, atA, _ := s.Claim(a)

	clk.advance(renewalInterval)

	owedB, atB, _ := s.Claim(a)
	if !owedA || !owedB {
		t.Fatalf("the claims past the interval owed %v and %v, want both", owedA, owedB)
	}

	if got := s.Settled(a, atB, &vfs.ClientStatus{}); got == nil || got.ReclaimNeeded {
		t.Fatalf("the newer claim answered %+v, want its empty status", got)
	}

	shown := &vfs.ClientStatus{ReclaimNeeded: true, Reclaim: []vfs.GraceRef{{Instance: 7}}}

	got := s.Settled(a, atA, shown)
	if got == nil || got.ReclaimNeeded || len(got.Reclaim) != 0 {
		t.Fatalf("the superseded claim answered %+v, want the status kept, with no reclaim", got)
	}

	a.Shown(got)

	ran := false

	do := func([]vfs.GraceRef) error { ran = true; return nil }
	if already, err := s.Complete(a, 0, do); !already || err != nil || ran {
		t.Errorf("the next completion answered already %v, %v, ran %v, want already and no call",
			already, err, ran)
	}

	if len(a.grace) != 0 {
		t.Errorf("the session is shown %v, want no instance", a.grace)
	}
}

// A failed renewal claimed before a drop hands back nothing: on a clock that
// has not moved, claim A, the drop and claim B take the same reading, and A's
// Unclaim leaves B's claim standing, so a third SEQUENCE owes no renewal while
// B's is in flight.
func TestUnclaimBeforeADropLeavesTheNewerClaim(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owedA, atA, _ := s.Claim(a)
	s.ForgetStatus(a)

	owedB, atB, _ := s.Claim(a)
	if !owedA || !owedB || atA.at != atB.at {
		t.Fatalf("the claims around the drop owed %v and %v at %v and %v, "+
			"want both at one reading", owedA, owedB, atA.at, atB.at)
	}

	s.Unclaim(a, atA)

	if owed, _, _ := s.Claim(a); owed {
		t.Error("a claim after the older Unclaim owes a renewal, want the newer claim standing")
	}
}

// A revocation reported for a client with no limiter on this node changes
// nothing: no limiter is made for it, and another client's kept status stays.
// Catches ForgetClient dereferencing a missing limiter.
func TestForgetClientWithNoLimiterChangesNothing(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owed, at, _ := s.Claim(a)
	if !owed {
		t.Fatal("the first claim owes no renewal, want one")
	}

	s.Settled(a, at, &vfs.ClientStatus{})
	s.ForgetClient(2)

	if _, made := s.limits[2]; made {
		t.Error("ForgetClient of a client with no limiter made one")
	}

	if owed, _, _ := s.Claim(a); owed {
		t.Error("client 1 owes a renewal after client 2's revocation, want its kept status")
	}
}

// A FREE_STATEID while a renewal is in flight with no status kept yet, as
// after a revocation dropped it, drops again, so the status that renewal
// settles, read before the free, is not served: the next SEQUENCE renews.
// Catches ForgetRevoked passing over a kept status still nil.
func TestForgetRevokedDuringARenewalInFlight(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owed, at, _ := s.Claim(a)
	if !owed {
		t.Fatal("the first claim owes no renewal, want one")
	}

	s.ForgetRevoked(a.Client)
	s.Settled(a, at, &vfs.ClientStatus{RecallableRevoked: true})

	if owed, _, kept := s.Claim(a); !owed {
		t.Errorf("the next claim owes no renewal and serves %+v, "+
			"want a renewal after the free", kept)
	}
}

// A FREE_STATEID with no revoked flag to clear costs no renewal: the kept
// status stays, and so does the interval's reading. A status showing either
// revoked flag is dropped.
// Catches ForgetRevoked dropping whatever status is kept.
func TestForgetRevokedKeepsAStatusWithNoRevokedFlag(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   vfs.ClientStatus
		drop bool
	}{
		{"no flag", vfs.ClientStatus{}, false},
		{"a recallable state revoked", vfs.ClientStatus{RecallableRevoked: true}, true},
		{"an administrator's revoke", vfs.ClientStatus{AdminRevoked: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := registry(t, 8<<20)
			a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

			owed, at, _ := s.Claim(a)
			if !owed {
				t.Fatal("the first claim owes no renewal, want one")
			}

			st := tc.st
			s.Settled(a, at, &st)
			s.ForgetRevoked(a.Client)

			owed, _, kept := s.Claim(a)
			if owed != tc.drop {
				t.Errorf("the next claim owes a renewal: %v, want %v (kept %+v)", owed, tc.drop, kept)
			}

			if !tc.drop && kept != &st {
				t.Errorf("the next claim serves %+v, want the status kept, %+v", kept, st)
			}
		})
	}
}

// A FREE_STATEID whose session ended before the client's limiter was reached
// still drops the kept status: the limiter is the client's and outlives the
// session, so the client's next session would serve the revoked flag for an
// interval.
// Catches ForgetRevoked reached only through a live session.
func TestForgetRevokedAfterItsSessionEnded(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owed, at, _ := s.Claim(a)
	if !owed {
		t.Fatal("the first claim owes no renewal, want one")
	}

	s.Settled(a, at, &vfs.ClientStatus{RecallableRevoked: true})
	s.End(a.ID)
	s.ForgetRevoked(a.Client)

	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	if owed, _, kept := s.Claim(b); !owed {
		t.Errorf("the client's next session serves %+v, want a renewal after the free", kept)
	}
}

// A revocation not yet reported to the callbacks leaves the kept status with
// no flag while a renewal reads the revoked state, and a FREE_STATEID of it in
// that window drops nothing; the report that follows drops the kept status
// and the generation it raises keeps that renewal from storing what it read
// before the free.
// Catches a renewal claimed before the report settling after it.
func TestRevokedAfterAFreeDiscardsARenewalInFlight(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owed, at, _ := s.Claim(a)
	if !owed {
		t.Fatal("the first claim owes no renewal, want one")
	}

	s.Settled(a, at, &vfs.ClientStatus{})
	s.clk.(*fakeClock).advance(renewalInterval)

	// the claim's renewal reads the revoked state, the revocation not yet
	// reported, and the free finds a clean status kept.
	owed, at, _ = s.Claim(a)
	if !owed {
		t.Fatal("the claim past the interval owes no renewal, want one")
	}

	s.ForgetRevoked(a.Client)
	s.ForgetClient(1)
	s.Settled(a, at, &vfs.ClientStatus{RecallableRevoked: true})

	if owed, _, kept := s.Claim(a); !owed {
		t.Errorf("the next claim serves %+v, want a renewal after the report", kept)
	}
}

// A CREATE_SESSION that fails takes its session back with Abort, which drops
// the limiter where the session was the client's last and no session has used
// it, so a client whose first session never came to be leaves nothing behind.
// A limiter the client had before, or another session's, stays with its
// accepted mark.
func TestAbortDropsOnlyALimiterNoSessionUsed(t *testing.T) {
	s, _ := registry(t, 8<<20)

	// the client's first session fails: nothing is kept.
	first := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	s.Abort(first.ID)

	if _, kept := s.limits[1]; kept {
		t.Error("Abort of the client's only session left its limiter")
	}

	// a client with a session and its accepted mark: a second Create fails,
	// the limiter and the mark stay.
	a := mustCreate(t, s, 2, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	_, at, _ := s.Claim(a)
	s.Settled(a, at, &vfs.ClientStatus{})

	if already, err := s.Complete(a, 0, func([]vfs.GraceRef) error { return nil }); already ||
		err != nil {
		t.Fatalf("the completion answered already %v, %v, want accepted", already, err)
	}

	b := mustCreate(t, s, 2, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	s.Abort(b.ID)

	if s.limits[2] != a.lim {
		t.Error("Abort of a second session dropped the client's limiter")
	}

	// the same after the client's last session ended by End: its limiter and
	// mark outlive it, and an Abort of a session that found them keeps them.
	s.End(a.ID)

	c := mustCreate(t, s, 2, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	s.Abort(c.ID)

	ran := false

	d := mustCreate(t, s, 2, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	if already, err := s.Complete(d, 0, func([]vfs.GraceRef) error { ran = true; return nil }); !already ||
		err != nil || ran {
		t.Errorf("the completion after the aborts answered already %v, %v, ran %v, "+
			"want already and no call", already, err, ran)
	}

	// a session that made the limiter, while another of the client's holds
	// it, does not take it away.
	e := mustCreate(t, s, 3, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	f := mustCreate(t, s, 3, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	s.Abort(e.ID)

	if s.limits[3] != f.lim {
		t.Error("Abort of the limiter's maker dropped it from under the client's other session")
	}
}

// A session of the client completed its RECLAIM_COMPLETE and ended, and the
// session whose CREATE_SESSION fails is the client's last: the limiter was used
// by the other, so it stays, and a session made anew is answered already
// complete with no call to the service, whichever of the two made the limiter.
func TestAbortKeepsALimiterAnotherSessionUsed(t *testing.T) {
	s, _ := registry(t, 8<<20)

	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	_, at, _ := s.Claim(b)
	s.Settled(b, at, &vfs.ClientStatus{})

	if already, err := s.Complete(b, 0, func([]vfs.GraceRef) error { return nil }); already ||
		err != nil {
		t.Fatalf("the completion answered already %v, %v, want accepted", already, err)
	}

	s.End(b.ID)
	s.Abort(a.ID)

	ran := false

	c := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	if already, err := s.Complete(c, 0, func([]vfs.GraceRef) error { ran = true; return nil }); !already ||
		err != nil || ran {
		t.Errorf("the completion after the abort answered already %v, %v, ran %v, "+
			"want already and no call", already, err, ran)
	}
}

// Two sessions of a new client share the limiter its first made, and both fail:
// the second is the client's last and found a limiter nothing used, which it
// drops although it did not make it.
func TestAbortOfTheLastSessionDropsALimiterItDidNotMake(t *testing.T) {
	s, _ := registry(t, 8<<20)

	a := mustCreate(t, s, 4, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	b := mustCreate(t, s, 4, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	s.Abort(a.ID)

	if s.limits[4] != b.lim {
		t.Fatal("Abort of the first session dropped the limiter from under the second")
	}

	s.Abort(b.ID)

	if _, kept := s.limits[4]; kept {
		t.Error("Abort of the client's last session left a limiter no session used")
	}
}

// A limiter only a renewal used, its reading, stays when the client's last
// session is aborted: a session made anew does not owe a second renewal inside
// the interval. It fails if Abort looks only at the accepted mark.
func TestAbortKeepsALimiterOnlyARenewalUsed(t *testing.T) {
	s, _ := registry(t, 8<<20)

	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	owed, at, _ := s.Claim(b)
	if !owed {
		t.Fatal("the client's first claim owes no renewal")
	}

	s.Settled(b, at, &vfs.ClientStatus{})

	s.End(b.ID)
	s.Abort(a.ID)

	c := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	if owed, _, _ := s.Claim(c); owed {
		t.Error("a session made after the abort owes a renewal inside the interval, " +
			"want the reading the client's renewal left")
	}
}

// An accepted RECLAIM_COMPLETE mark stays when the client's last session is
// aborted, though a later renewal that failed gave its reading back: the next
// completion is answered already complete with no call to the service. It
// fails if Abort looks only at the reading.
func TestAbortKeepsTheAcceptedMarkWhenTheReadingIsGivenBack(t *testing.T) {
	s, _ := registry(t, 8<<20)

	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	b := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	_, at, _ := s.Claim(b)
	s.Settled(b, at, &vfs.ClientStatus{})

	if already, err := s.Complete(b, 0, func([]vfs.GraceRef) error { return nil }); already ||
		err != nil {
		t.Fatalf("the completion answered already %v, %v, want accepted", already, err)
	}

	// A renewal past the interval fails and hands its claim back: the reading
	// is none again, the mark is not.
	s.clk.(*fakeClock).advance(renewalInterval + time.Second)

	owed, at, _ := s.Claim(b)
	if !owed {
		t.Fatal("a claim past the interval owes no renewal")
	}

	s.Unclaim(b, at)

	s.End(b.ID)
	s.Abort(a.ID)

	ran := false

	c := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})
	if already, err := s.Complete(c, 0, func([]vfs.GraceRef) error { ran = true; return nil }); !already ||
		err != nil || ran {
		t.Errorf("the completion after the abort answered already %v, %v, ran %v, "+
			"want already and no call", already, err, ran)
	}
}

// A status read before a completion ended its instance, shown after it, does
// not put the instance back on the session: the completion records the
// instance as ended under the limiter's lock, and Shown checks that record
// under the same lock, so a client's next completion carries no stale ref.
func TestShownDoesNotTakeBackAnEndedInstance(t *testing.T) {
	s, _ := registry(t, 8<<20)
	a := mustCreate(t, s, 1, Spec{Fore: ask(2, 4096, 8<<10, 8)})

	old := &vfs.ClientStatus{ReclaimNeeded: true, Reclaim: []vfs.GraceRef{{Instance: 7}}}
	a.Shown(old)

	if already, err := s.Complete(a, 0, func([]vfs.GraceRef) error { return nil }); already || err != nil {
		t.Fatalf("the completion answered already %v, %v, want it run", already, err)
	}

	a.Shown(old)

	if len(a.grace) != 0 {
		t.Errorf("the session is shown %v after the completion ended it, want no instance", a.grace)
	}
}
