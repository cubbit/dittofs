package ops

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// machine is a client's GUID.
var machine = [16]byte{1, 2, 3}

// node16 is the test's node, whose epoch starts at 7.
var node16 = [16]byte{0xaa, 15: 0xbb}

// records is Clients over the filesystem, whose calls a test can fail or hold.
type records struct {
	*Clients
	svc     *memory.Service
	users   [2]vfs.Principal
	faults  *vfstest.FaultService
	handed  []func(context.Context) error // what was handed to the node's retrier
	epoch   uint64
	stopped bool
	told    atomic.Uint64 // the client the callbacks were last told they are of
}

func newRecords(t *testing.T) *records {
	t.Helper()
	svc := memory.New(t)
	r := &records{svc: svc, epoch: 7, users: [2]vfs.Principal{svc.Store.Admin.Principal, adaptertest.OtherUser(t, svc).Identity.Evidence.Principal}}
	r.faults = vfstest.Faults(r.svc)
	r.Clients = &Clients{
		VFS: r.faults, Node: node16, Epoch: func() uint64 { return r.epoch },
		Callbacks: func() (vfs.Callbacks, func(vfs.ClientID)) {
			return &vfstest.Callbacks{}, func(id vfs.ClientID) { r.told.Store(uint64(id)) }
		},
		Retry:   func(call func(context.Context) error) { r.handed = append(r.handed, call) },
		Stopped: func() bool { return r.stopped },
		Room:    resources.NewBudget("connection", 4*recordCost),
		Log:     slog.New(slog.DiscardHandler),
	}
	return r
}

// session is session id of a guest, or of the user who.
func session(id uint64, kind protocol.SessionKind, who vfs.Principal) *protocol.Session {
	c := &gss.Context{}
	if kind == protocol.SessionAuthenticated {
		c.Proof, c.Evidence.Principal = vfs.ProofSecret, who
	}
	return &protocol.Session{ID: id, Epoch: 7, Kind: kind, Proof: c}
}

// user is session id, of one user where id is odd and of the other where it is even.
func (r *records) user(id uint64) *protocol.Session {
	return session(id, protocol.SessionAuthenticated, r.users[id%2])
}

func (r *records) join(ctx context.Context, s *protocol.Session, guid [16]byte) (vfs.ClientID, error) {
	call := vfs.Call{Caps: vfs.SMBCaps, Session: s.Ref(), Identity: vfs.Identity{Proof: s.Proof.Proof, Evidence: s.Proof.Evidence}}
	return r.Join(ctx, call, s, guid)
}

func (r *records) joined(t *testing.T, s *protocol.Session, guid [16]byte) vfs.ClientID {
	t.Helper()
	id, err := r.join(t.Context(), s, guid)
	if err != nil || id == 0 {
		t.Fatalf("session %d joined client %d, %v; want one", s.ID, id, err)
	}
	return id
}

// record is the record named name, and whether there is one.
func (r *records) record(t *testing.T, name []byte) (vfs.ClientRecord, bool) {
	t.Helper()
	rec, found, _, err := r.svc.ClientByName(t.Context(), r.svc.Admin(), vfs.ProtocolSMB, name)
	if err != nil {
		t.Fatal(err)
	}
	return rec, found
}

// listed checks that name's record is there with the node listed in it, or gone.
func (r *records) listed(t *testing.T, when string, name []byte, want bool) {
	t.Helper()
	if rec, ok := r.record(t, name); ok != want || want && len(rec.Reach.Sessions) != 1 {
		t.Errorf("%s: the record is there: %v, listing %v; want it there and the node listed: %v", when, ok, rec.Reach.Sessions, want)
	}
}

// ends is the ends the service was sent since the last Reset.
func (r *records) ends() (ends []vfs.SessionEnd, of []uint64) {
	for _, m := range r.svc.Calls() {
		if m.Op == vfs.OpDisconnect {
			ends, of = append(ends, m.End), append(of, m.Session.ID)
		}
	}
	return ends, of
}

// connects is how many Connects reached the service since the last Reset.
func (r *records) connects() (n int) {
	for _, op := range r.svc.Ops() {
		if op == vfs.OpConnect {
			n++
		}
	}
	return n
}

// Two users of one machine share its record, which names no user: the first
// session lists the node and the second sends nothing, the first to end closes its
// own opens alone, and the last takes the node off, which releases the record.
// Catches a record for each user or for each session, a node unlisted under a
// session, and one listed for ever.
func TestAMachinesSessionsShareItsRecord(t *testing.T) {
	r := newRecords(t)
	a, b := r.user(1), r.user(2)
	id := r.joined(t, a, machine)
	if other := r.joined(t, b, machine); other != id || r.connects() != 1 {
		t.Fatalf("a second user of the machine joined client %d by Connect %d, want client %d and one Connect", other, r.connects(), id)
	}
	if told := vfs.ClientID(r.told.Load()); told != id {
		t.Errorf("the machine's callbacks were told they are client %d's, want %d", told, id)
	}
	rec, _ := r.record(t, machine[:])
	if rec.ID != id || rec.Recovery != vfs.RecoverReconnect || rec.Owner != (vfs.Principal{}) || rec.Boot != [8]byte{} || len(rec.Adapter) != 0 {
		t.Errorf("the machine's record is %+v, want client %d, which reconnects, with no owner, boot or adapter bytes", rec, id)
	}
	r.End(t.Context(), a, true)
	r.listed(t, "with one of two ended", machine[:], true)
	r.End(t.Context(), b, false)
	r.listed(t, "with both ended", machine[:], false)
	want := []vfs.SessionEnd{{Logoff: true}, {Last: true, Gen: rec.Reach.Gen}}
	if ends, of := r.ends(); !slices.Equal(ends, want) || !slices.Equal(of, []uint64{1, 2}) {
		t.Errorf("the service was sent the ends %+v of sessions %v, want %+v of 1 and 2", ends, of, want)
	}
	r.End(t.Context(), b, true)
	if ends, _ := r.ends(); len(ends) != 2 || r.Room.Reserved() != 0 {
		t.Errorf("with one ended again, the service was sent %d ends and %d bytes are charged, want 2 and none", len(ends), r.Room.Reserved())
	}
}

// A session's client is charged for the session's address, so one address joins
// no more of them than its quarter of the budget holds while another still joins.
// Catches a charge for no address, which one client could fill the budget with.
func TestARecordIsChargedForItsSessionsAddress(t *testing.T) {
	r := newRecords(t)
	r.Room = resources.NewBudget("connection", 4*recordCost) // one for each address
	first, second, other := r.user(1), r.user(2), r.user(3)
	first.Addr, second.Addr, other.Addr = netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	r.joined(t, first, machine)
	if _, err := r.join(t.Context(), second, machine); !errors.Is(err, resources.ErrAddrQuarter) {
		t.Errorf("the address's second session joined with %v, want ErrAddrQuarter", err)
	}
	r.joined(t, other, machine)
	r.End(t.Context(), first, true)
	r.joined(t, second, machine)
}

// A guest's session, whatever machine it says it is, and a user's on a machine
// that sends no GUID, each have a record of their own, named by the node, its epoch
// and the session, and only their own end releases it. Catches two of them in one
// record, a guest in a machine's, and a name a machine could send.
func TestASessionWithARecordOfItsOwn(t *testing.T) {
	for name, c := range map[string]struct {
		kind     protocol.SessionKind
		guid     [16]byte
		recovery vfs.RecoveryKind
	}{
		"a guest on a machine":       {protocol.SessionGuest, machine, vfs.RecoverNever},
		"a guest on no machine":      {protocol.SessionGuest, [16]byte{}, vfs.RecoverNever},
		"a user on no known machine": {protocol.SessionAuthenticated, [16]byte{}, vfs.RecoverReconnect},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRecords(t)
			r.joined(t, r.user(9), machine)
			a, b := session(1, c.kind, r.users[0]), session(2, c.kind, r.users[1])
			ids := []vfs.ClientID{r.joined(t, a, c.guid), r.joined(t, b, c.guid)}
			names := [][]byte{
				append(slices.Clone(node16[:]), 0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 0, 0, 0, 0, 0, 1),
				append(slices.Clone(node16[:]), 0, 0, 0, 0, 0, 0, 0, 7, 0, 0, 0, 0, 0, 0, 0, 2),
			}
			for i, n := range names {
				if rec, ok := r.record(t, n); !ok || rec.ID != ids[i] || rec.Recovery != c.recovery {
					t.Fatalf("session %d joined client %d and the record named % x is %+v, want that client's, recovering %v", i+1, ids[i], n, rec, c.recovery)
				}
			}
			r.End(t.Context(), a, true)
			r.listed(t, "its own, once it ended", names[0], false)
			r.listed(t, "the other session's", names[1], true)
			r.End(t.Context(), b, false)
			r.listed(t, "the other session's, once that ended", names[1], false)
			r.listed(t, "the machine's", machine[:], true)
		})
	}
}

// counted waits for the machine to have n sessions counted: Join lets go of the
// table only to wait or to call the service.
func (r *records) counted(t *testing.T, n int) {
	t.Helper()
	for began := time.Now(); time.Since(began) < 10*time.Second; {
		r.mu.Lock()
		cl := r.byName[string(machine[:])]
		ok := cl != nil && cl.sessions == n
		r.mu.Unlock()
		if ok {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("the machine never has %d sessions counted", n)
}

type joining struct {
	id  vfs.ClientID
	err error
}

func (r *records) joinLater(ctx context.Context, s *protocol.Session) <-chan joining {
	done := make(chan joining, 1)
	go func() {
		id, err := r.join(ctx, s, machine)
		done <- joining{id, err}
	}()
	return done
}

// A session that finds another's Connect in flight is set up only once a Connect
// has listed the node: that one, or its own where that one failed, whose session is
// counted no more. Catches a session served with the node unlisted, one that fails
// for another's failure, and a failed one that keeps the node listed for good.
func TestASecondSetupWaitsForTheFirstsConnect(t *testing.T) {
	for name, fails := range map[string]error{"which succeeds": nil, "which fails": vfs.ErrUnavailable} {
		t.Run(name, func(t *testing.T) {
			r := newRecords(t)
			a, b := r.user(1), r.user(2)
			held := r.faults.Hold(vfs.OpConnect)
			first := r.joinLater(t.Context(), a)
			<-held.Reached()
			second := r.joinLater(t.Context(), b)
			r.counted(t, 2)
			r.listed(t, "with the Connect in flight", machine[:], false)
			if fails != nil {
				held.Fail(fails)
			}
			held.Release()
			if j := <-first; !errors.Is(j.err, fails) || (j.id == 0) != (fails != nil) {
				t.Errorf("the first session joined client %d, %v; want %v", j.id, j.err, fails)
			}
			if j := <-second; j.err != nil || j.id == 0 {
				t.Fatalf("the second session joined client %d, %v; want one", j.id, j.err)
			}
			r.listed(t, "with the second session set up", machine[:], true)
			if n := r.connects(); n != 1 {
				t.Errorf("%d Connects reached the service, want 1", n)
			}
			r.End(t.Context(), a, false)
			r.listed(t, "with the second session alone", machine[:], true)
			r.End(t.Context(), b, false)
			r.listed(t, "with both ended", machine[:], false)
			if len(r.byName) != 0 || len(r.of) != 0 {
				t.Errorf("%d clients and %d sessions are counted after the last, want none", len(r.byName), len(r.of))
			}
		})
	}
}

// A connection that closes under a setup, while its Connect is in flight or while
// it waits for another's, leaves nothing counted. Catches a count that never ends,
// which keeps the node listed for ever, and a setup that waits for ever.
func TestASetupThatIsCutIsCountedNoMore(t *testing.T) {
	r := newRecords(t)
	ctx, cut := context.WithCancel(t.Context())
	held := r.faults.Hold(vfs.OpConnect)
	first := r.joinLater(t.Context(), r.user(1))
	<-held.Reached()
	waits := r.joinLater(ctx, r.user(2))
	r.counted(t, 2)
	cut()
	if j := <-waits; !errors.Is(j.err, context.Canceled) {
		t.Errorf("a setup cut as it waited joined client %d, %v; want context.Canceled", j.id, j.err)
	}
	r.counted(t, 1)
	held.Release()
	if j := <-first; j.err != nil {
		t.Fatal(j.err)
	}
	r.End(t.Context(), r.user(1), false)
	r.listed(t, "with the first ended", machine[:], false)

	ctx, cut = context.WithCancel(t.Context())
	held = r.faults.Hold(vfs.OpConnect)
	held.Fail(vfs.ErrUnavailable) // what a Connect cut in flight answers
	first = r.joinLater(ctx, r.user(3))
	<-held.Reached()
	cut()
	if j := <-first; j.err == nil {
		t.Error("a setup whose Connect was cut joined a client")
	}
	if len(r.byName) != 0 || len(r.of) != 0 || r.Room.Reserved() != 0 {
		t.Errorf("%d clients and %d sessions are counted after it, and %d bytes charged, want none", len(r.byName), len(r.of), r.Room.Reserved())
	}
}

// The end of a last session that meets a later listing of the node keeps it where a
// session is behind that listing, and otherwise ends it at its own Gen, but once the
// adapter has stopped, when the listing may be its successor's. Catches a node
// unlisted under a session, one listed with none behind it, and an end that a
// stopped adapter repeats against the next one's sessions.
func TestAnEndThatMeetsALaterListing(t *testing.T) {
	for _, c := range []struct {
		name     string
		of       string // what lists the node meanwhile
		stopped  bool
		sent     int
		released bool
	}{
		{"of a session", "a session", false, 1, false},
		{"of no session", "no session", false, 2, true},
		{"of no session, with the adapter stopped", "no session", true, 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRecords(t)
			a, b := r.user(1), r.user(2)
			r.joined(t, a, machine)
			held := r.faults.Hold(vfs.OpDisconnect)
			ended := make(chan struct{})
			go func() { r.End(t.Context(), a, true); close(ended) }()
			<-held.Reached()
			if c.of == "a session" {
				r.joined(t, b, machine)
			} else {
				r.listsElsewhere(t, b)
			}
			r.stopped = c.stopped
			held.Release()
			<-ended
			if ends, _ := r.ends(); len(ends) != c.sent {
				t.Errorf("the service was sent the ends %+v, want %d", ends, c.sent)
			}
			r.listed(t, "after the end", machine[:], !c.released)
			if c.of == "a session" {
				r.End(t.Context(), b, false)
				r.listed(t, "after the later session's", machine[:], false)
			}
		})
	}
}

// unkept is a service over a store that keeps no change, as a crashed node's: the entry a
// Disconnect takes off is there still, at the Gen it was sent.
type unkept struct {
	vfs.Service
	sent int
}

func (u *unkept) Disconnect(_ context.Context, _ vfs.Call, _ vfs.ClientID, _ vfs.SessionRef, end vfs.SessionEnd) (uint64, error) {
	if u.sent++; u.sent > 1 {
		return 0, nil // so that an end sent again returns and is told
	}
	return end.Gen, nil
}

// A last session's end that is answered the Gen it was sent is done. Catches one sent
// again for ever, which keeps an adapter from stopping.
func TestAnEndAnsweredItsOwnGenIsDone(t *testing.T) {
	r := newRecords(t)
	s := r.user(1)
	r.joined(t, s, machine)
	u := &unkept{Service: r.svc}
	r.VFS = u
	r.End(t.Context(), s, false)
	if u.sent != 1 {
		t.Errorf("the end was sent %d times, want once", u.sent)
	}
}

// A listing the service made and never answered, as of a Connect that was cut, is ended
// by the client's last session all the same, where another session's end was answered
// its Gen. Catches a node listed for good with no session behind it.
func TestAListingThatWasNeverAnswered(t *testing.T) {
	r := newRecords(t)
	a, b := r.user(1), r.user(2)
	r.joined(t, a, machine)
	end, connect := r.faults.Hold(vfs.OpDisconnect), r.faults.Hold(vfs.OpConnect)
	ended := make(chan struct{})
	go func() { r.End(t.Context(), a, true); close(ended) }()
	<-end.Reached()
	cut := r.joinLater(t.Context(), b)
	<-connect.Reached()
	r.listsElsewhere(t, b)
	end.Release()
	<-ended
	r.listed(t, "with a session being set up", machine[:], true)
	connect.Fail(vfs.ErrUnavailable)
	connect.Release()
	if j := <-cut; !errors.Is(j.err, vfs.ErrUnavailable) {
		t.Errorf("a session whose Connect failed joined client %d, %v", j.id, j.err)
	}
	r.listed(t, "with no session left", machine[:], false)
}

// listsElsewhere lists the node in the machine's record as s's user, at a Gen r is not
// told.
func (r *records) listsElsewhere(t *testing.T, s *protocol.Session) {
	t.Helper()
	info := vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: machine[:], Recovery: vfs.RecoverReconnect}
	call := vfs.Call{Caps: vfs.SMBCaps, Identity: vfs.Identity{Proof: s.Proof.Proof, Evidence: s.Proof.Evidence}}
	if _, _, err := r.svc.Connect(t.Context(), call, info, &vfstest.Callbacks{}); err != nil {
		t.Fatal(err)
	}
}

// A session set up under a later epoch of the node lists it again, also where the
// epoch passed during the Connect, and the last to end takes that entry off. Catches an
// entry of an older epoch, which counts as absent, taken for the node's.
func TestALaterEpochListsTheNodeAgain(t *testing.T) {
	r := newRecords(t)
	a, b, c := r.user(1), r.user(2), r.user(3)
	r.joined(t, a, machine)
	first, _ := r.record(t, machine[:])
	r.epoch = 8
	r.joined(t, b, machine)
	r.joined(t, c, machine)
	again, _ := r.record(t, machine[:])
	if n := r.connects(); n != 2 || again.Reach.Gen <= first.Reach.Gen {
		t.Errorf("%d Connects reached the service and the entry's Gen went from %d to %d, want 2 and a later one", n, first.Reach.Gen, again.Reach.Gen)
	}
	for _, s := range []*protocol.Session{a, b, c} {
		r.End(t.Context(), s, false)
	}
	r.listed(t, "with every session ended", machine[:], false)
	if ends, _ := r.ends(); len(ends) != 3 {
		t.Errorf("the service was sent the ends %+v, want one for each session", ends)
	}

	r.svc.Reset()
	held := r.faults.Hold(vfs.OpConnect)
	d := r.joinLater(t.Context(), r.user(4))
	<-held.Reached()
	r.mu.Lock() // which Epoch is called with
	r.epoch = 9
	r.mu.Unlock()
	held.Release()
	if j := <-d; j.err != nil || r.connects() != 2 {
		t.Errorf("with the epoch passed during its Connect, a session joined client %d, %v, by %d Connects; want 2", j.id, j.err, r.connects())
	}
}

// Sessions that begin as others end leave the node listed exactly while one is
// left. Catches a last end that unlists the node under a session set up beside it.
func TestTheNodeIsListedWhileItHoldsASession(t *testing.T) {
	r := newRecords(t)
	at := r.user(1)
	r.joined(t, at, machine)
	for i := range 200 {
		next, last := r.user(uint64(i+2)), at
		var wg sync.WaitGroup
		wg.Go(func() { r.End(t.Context(), last, i%2 == 0) })
		wg.Go(func() {
			if _, err := r.join(t.Context(), next, machine); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		r.listed(t, "with a session set up beside the last one's end", machine[:], true)
		if t.Failed() {
			return
		}
		at = next
	}
	r.End(t.Context(), at, false)
	r.listed(t, "with every session ended", machine[:], false)
}

// An end the service refuses is sent again after 1 s, 2 s and so on, and handed to
// the node's retrier once it has failed for 30 s, or at once where the connection's
// own time is over. Catches a client whose opens stay for one failed call, and a
// closed connection, or a Stop, held for as long as the service fails.
func TestAFailedEndIsSentAgain(t *testing.T) {
	for _, c := range []struct {
		name   string
		fails  int
		within time.Duration // the caller's own bound, 0 for none
		alone  bool          // the node has no retrier
		takes  time.Duration
		handed int
	}{
		{"twice", 2, 0, false, 3 * time.Second, 0},
		{"for 30 s", 5, 0, false, 30 * time.Second, 1},
		{"past the caller's time", 3, 5 * time.Second, false, 5 * time.Second, 1},
		{"for 30 s, with no retrier", 5, 0, true, 30 * time.Second, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				faults := vfstest.Faults(vfstest.Null{})
				var handed int
				r := &Clients{VFS: faults, Retry: func(func(context.Context) error) { handed++ }, Room: resources.NewBudget("connection", recordCost), Log: slog.New(slog.DiscardHandler)}
				if c.alone {
					r.Retry = nil
				}
				charge, err := r.Room.Reserve(recordCost)
				if err != nil {
					t.Fatal(err)
				}
				s, cl := session(1, protocol.SessionAuthenticated, vfs.Principal{}), &client{name: "pc", sessions: 1, id: 5, gen: 1, listed: true}
				r.byName, r.of = map[string]*client{"pc": cl}, map[uint64]counted{1: {cl, charge}}
				for range c.fails {
					faults.Fail(vfs.OpDisconnect, &vfs.Delay{Cause: vfs.DelayFrozen})
				}
				ctx := t.Context()
				if c.within != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, c.within)
					defer cancel()
				}
				began := time.Now()
				r.End(ctx, s, false)
				if took := time.Since(began); took != c.takes || handed != c.handed || len(faults.Disarm()) != 0 {
					t.Errorf("an end that fails %d times took %v and was handed over %d times, want %v and %d", c.fails, took, handed, c.takes, c.handed)
				}
				if n := r.Room.Reserved(); n != int64(c.handed)*recordCost {
					t.Errorf("an end that fails %d times leaves %d bytes charged, want %d for each one handed over", c.fails, n, recordCost)
				}
			})
		})
	}
}

// The ends the retrier holds for a machine are one call of its, which sends each in
// the order the sessions ended, and goes on from the one that failed. Each keeps its
// session's charge until it is sent. Catches an end a later one takes the place of,
// whose session's opens then stay, two calls that send one twice, a machine locked out
// until its ends are sent, ends with no bound to them, a node they unlist under its new
// session, and a machine whose next failed end is never repeated.
func TestTheRetrierSendsEveryEnd(t *testing.T) {
	r := newRecords(t)
	over, cancel := context.WithCancel(t.Context())
	cancel()
	sessions := []*protocol.Session{r.user(1), r.user(2), r.user(3)}
	for _, s := range sessions {
		r.joined(t, s, machine)
	}
	for _, s := range sessions {
		r.faults.Fail(vfs.OpDisconnect, vfs.ErrUnavailable)
		r.End(over, s, false)
	}
	if len(r.handed) != 1 {
		t.Fatalf("three ends of one machine are %d calls of the retrier's, want 1", len(r.handed))
	}
	back := r.user(4)
	r.joined(t, back, machine) // which waits for none of them
	if id, err := r.join(t.Context(), r.user(6), machine); err == nil || len(r.of) != 1 {
		t.Errorf("with its room taken by three ends and a session, a fifth joined client %d, %v, and %d are counted; want it refused", id, err, len(r.of))
	}
	sent := func(want ...uint64) {
		t.Helper()
		if _, of := r.ends(); !slices.Equal(of, want) {
			t.Errorf("the service was sent the ends of sessions %v, want %v", of, want)
		}
	}
	r.faults.Fail(vfs.OpDisconnect, vfs.ErrUnavailable)
	if err := r.handed[0](t.Context()); !errors.Is(err, vfs.ErrUnavailable) {
		t.Errorf("a repeat that failed answers %v, want its error, for the next", err)
	}
	sent()
	if err := r.handed[0](t.Context()); err != nil {
		t.Error(err)
	}
	sent(1, 2, 3)
	r.listed(t, "with a session set up before the ends were sent", machine[:], true)
	r.End(t.Context(), back, false)
	r.listed(t, "with that one ended", machine[:], false)

	r.joined(t, r.user(5), machine)
	r.faults.Fail(vfs.OpDisconnect, vfs.ErrUnavailable)
	r.End(over, r.user(5), false)
	if len(r.handed) != 2 {
		t.Fatalf("a later failed end is not handed to the retrier")
	}
	if err := r.handed[1](t.Context()); err != nil || len(r.owed) != 0 || r.Room.Reserved() != 0 {
		t.Errorf("a repeat answers %v with the ends of %d clients left and %d bytes charged, want none", err, len(r.owed), r.Room.Reserved())
	}
	sent(1, 2, 3, 4, 5)
}

// An end that finds the record released has nothing left to end. Catches one
// repeated for ever.
func TestAnEndOfAReleasedRecordIsDone(t *testing.T) {
	r := newRecords(t)
	s := r.user(1)
	r.joined(t, s, machine)
	r.faults.Fail(vfs.OpDisconnect, &vfs.StateError{Kind: vfs.StateStaleClient})
	r.End(t.Context(), s, false)
	if n := r.faults.Disarm(); len(r.handed) != 0 || len(n) != 0 || r.Room.Reserved() != 0 {
		t.Errorf("it was handed to the retrier %d times, with %d faults left and %d bytes charged, want none", len(r.handed), len(n), r.Room.Reserved())
	}
	if ends, _ := r.ends(); len(ends) != 0 {
		t.Errorf("it was sent again: %+v", ends)
	}
}
