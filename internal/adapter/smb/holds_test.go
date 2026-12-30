package smb_test

import (
	"context"
	"encoding/binary"
	"net"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdWrite = 0x0009

	statusFileLockConflict = 0xC0000054
	statusDiskFull         = 0xC000007F
	statusFileNotAvailable = 0xC0000467
)

// ages is longer than any request here is held, on a clock that only runs while
// every goroutine waits.
const ages = 24 * time.Hour

// refusing is the service, whose Open, Read and Write answer cause's error while it
// is set.
type refusing struct {
	vfs.Service

	mu    sync.Mutex
	cause error
	holds []time.Duration // what each of those calls carried
}

// refuse has the calls from now on answered cause, or served where it is nil.
func (r *refusing) refuse(cause error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cause, r.holds = cause, nil
}

// carried is what each call since the last refuse was told it may wait.
func (r *refusing) carried() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.holds)
}

func (r *refusing) asked(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	hold, _ := vfs.Hold(ctx)
	r.holds = append(r.holds, hold)
	return r.cause
}

func (r *refusing) Open(ctx context.Context, c vfs.Call, q vfs.OpenRequest) (vfs.OpenResult, error) {
	if err := r.asked(ctx); err != nil {
		return vfs.OpenResult{}, err
	}
	return r.Service.Open(ctx, c, q)
}

func (r *refusing) Read(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, dst []byte) (vfs.ReadResult, error) {
	if err := r.asked(ctx); err != nil {
		return vfs.ReadResult{}, err
	}
	return r.Service.Read(ctx, c, ref, off, dst)
}

func (r *refusing) Write(ctx context.Context, c vfs.Call, ref vfs.OpenRef, off int64, src []byte, s vfs.Stability) (vfs.WriteResult, error) {
	if err := r.asked(ctx); err != nil {
		return vfs.WriteResult{}, err
	}
	return r.Service.Write(ctx, c, ref, off, src, s)
}

// piped is a listener in memory, so a server is served inside a bubble, whose clock
// a socket would stop.
type piped struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (p *piped) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.done:
		return nil, net.ErrClosed
	}
}

func (p *piped) Close() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

var here = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 445}

func (*piped) Addr() net.Addr { return here }

// pipe is a pipe's end that names the addresses a socket on this host would.
type pipe struct{ net.Conn }

func (pipe) LocalAddr() net.Addr  { return here }
func (pipe) RemoteAddr() net.Addr { return here }

// waiting is a server that New built, on the bubble's clock, over a service a test
// refuses.
type waiting struct {
	srv    *core.Server
	svc    *memory.Service
	faults *vfstest.FaultService
	*refusing
	at *piped
}

// held runs test in a bubble over a waiting server whose hold pool has pool bytes.
func held(t *testing.T, pool int64, test func(t *testing.T, w *waiting)) {
	synctest.Test(t, func(t *testing.T) {
		d, svc := withPassword(t)
		d.Budgets.Hold = resources.NewBudget("hold", pool)
		w := &waiting{svc: svc, faults: vfstest.Faults(svc), at: &piped{conns: make(chan net.Conn), done: make(chan struct{})}}
		w.refusing = &refusing{Service: w.faults}
		d.VFS = w.refusing
		d.Listen = func(context.Context, string, string) (net.Listener, error) { return w.at, nil }
		srv, err := smb.New(d, loopback())
		if err != nil {
			t.Fatal(err)
		}
		w.srv = srv
		start(t, srv)
		test(t, w)
	})
}

// connected is a client that is signed in, on a tree of the share.
func (w *waiting) connected(t *testing.T) *onTree { return w.machine(t, 1) }

// machine is connected for the machine whose ClientGuid starts with id.
func (w *waiting) machine(t *testing.T, id byte) *onTree {
	t.Helper()
	const clientGUID = 64 + 12 // in a NEGOTIATE (MS-SMB2 2.2.3)
	near, far := net.Pipe()
	w.at.conns <- pipe{far}
	conn := smbclient.New(near)
	t.Cleanup(func() { _ = conn.Close() })
	hello := captured(t, "samba-session-negotiate311-request")
	hello[clientGUID] = id
	c := negotiatesOn(t, conn, hello)
	if r := c.signsIn(t, wrapped(bare())); r.Status != 0 {
		t.Fatalf("the sign-in was answered %+v, want a success", r)
	}
	return &onTree{client: c, tree: c.connects(t, w.svc.Store.Share.Name)}
}

// onTree is a client on one tree.
type onTree struct {
	*client
	tree uint32
}

// sends sends a request of cmd and returns its message ID.
func (c *onTree) sends(t *testing.T, cmd uint16, body []byte) uint64 {
	t.Helper()
	ask := c.Request(cmd, body...)
	ask.Tree = c.tree
	send(t, c.Client, c.Encode(ask))
	return ask.ID
}

// put sends a request that is put off, and returns its message ID once its interim
// reply is in.
func (c *onTree) put(t *testing.T, cmd uint16, body []byte) uint64 {
	t.Helper()
	id := c.sends(t, cmd, body)
	if rs := recv(t, c.Client); len(rs) != 1 || rs[0].ID != id || rs[0].Status != statusPending {
		t.Fatalf("command %#x was answered %+v, want STATUS_PENDING", cmd, rs)
	}
	return id
}

// ends is the final reply to the request under id, the next message the server
// sends however late it is, and how long after from it came.
func (c *onTree) ends(t *testing.T, id uint64, from time.Time) (reply, time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), ages)
	defer cancel()
	rs, err := c.Read(ctx)
	if err != nil || len(rs) != 1 || rs[0].ID != id || rs[0].Status == statusPending {
		t.Fatalf("message %d was answered %+v, %v; want its one final reply", id, rs, err)
	}
	return rs[0], time.Since(from)
}

// opens is the FileId of the file name, opened for access at the oplock level asked.
func (c *onTree) opens(t *testing.T, name string, access uint32, level byte) wire.FileID {
	t.Helper()
	r := c.asks(t, cmdCreate, c.tree, plain(name, access, level))
	if r.Status != 0 || r.Body[2] != level {
		t.Fatalf("a CREATE at the oplock level %#x was answered %+v, want a success with it", level, r)
	}
	return idOf(r)
}

// idOf is the FileId a CREATE's reply names (MS-SMB2 2.2.14).
func idOf(r reply) wire.FileID {
	return wire.FileID{Persistent: binary.LittleEndian.Uint64(r.Body[64:]), Volatile: binary.LittleEndian.Uint64(r.Body[72:])}
}

// plain is creates with no context, at an oplock level.
func plain(name string, access uint32, level byte) []byte {
	b := creates(name, access, nil)
	b = b[:binary.LittleEndian.Uint32(b[48:])-64]
	b[3] = level
	clear(b[48:56])
	return b
}

// reads is the body of a READ of one byte at 0 (MS-SMB2 2.2.19), and writes one of a
// WRITE there (MS-SMB2 2.2.21).
func reads(id wire.FileID) []byte {
	b := make([]byte, 49)
	b[0], b[4] = 49, 1
	binary.LittleEndian.PutUint64(b[16:], id.Persistent)
	binary.LittleEndian.PutUint64(b[24:], id.Volatile)
	return b
}

func writes(id wire.FileID) []byte {
	b := reads(id)
	b[2] = 64 + 48 // DataOffset
	b[48] = 'x'
	return b
}

// closes is the body of a CLOSE (MS-SMB2 2.2.15).
func closes(id wire.FileID) []byte {
	b := make([]byte, 24)
	b[0] = 24
	binary.LittleEndian.PutUint64(b[8:], id.Persistent)
	binary.LittleEndian.PutUint64(b[16:], id.Volatile)
	return b
}

// Each cause that passes holds its request from its arrival to the cause's bound, on
// the first try and on every later one, and is then answered the status of RFC 22
// §16.5; one that doesn't is answered at once. Catches a cause bound by another's
// setting, a freeze or a grace whose end is not waited out, a bound that starts anew
// at each re-run, and a change run again while the store may have taken it.
func TestEachCauseIsHeldToItsBound(t *testing.T) {
	held(t, 1<<20, func(t *testing.T, w *waiting) {
		const recall, pending = 60 * time.Second, 10 * time.Minute // the settings' defaults
		file(t, w.svc)
		c := w.connected(t)
		id := c.opens(t, "f", readData|writeData, oplockNone)
		create, read, write := plain("f", readData, oplockNone), reads(id), writes(id)
		in := func(d time.Duration) time.Time { return time.Now().Add(d) }
		for _, s := range []struct {
			name   string
			cause  error
			cmd    uint16
			body   []byte
			held   time.Duration
			status uint32
		}{
			{"a break", &vfs.Delay{Cause: vfs.DelayRecall}, cmdCreate, create, recall, statusFileNotAvailable},
			{"a clone", &vfs.Delay{Cause: vfs.DelayClone}, cmdWrite, write, recall, statusFileLockConflict},
			{"a store conflict", &vfs.Delay{Cause: vfs.DelayConflict}, cmdCreate, create, pending, statusFileNotAvailable},
			{"a freeze", &vfs.Delay{Cause: vfs.DelayFrozen, Until: in(ages)}, cmdWrite, write, pending, statusFileNotAvailable},
			{"a quiesced share", &vfs.Delay{Cause: vfs.DelayFrozen}, cmdRead, read, pending, statusFileNotAvailable},
			{"a full journal", &vfs.Delay{Cause: vfs.DelayCapacity}, cmdWrite, write, pending, statusDiskFull},
			{"a stalled store", &vfs.Delay{Cause: vfs.DelayCommit}, cmdWrite, write, pending, statusIODeviceError},
			{"a journal that takes no write", &vfs.Delay{Cause: vfs.DelayJournal}, cmdWrite, write, pending, statusIODeviceError},
			{"a remote that is away, on a READ", vfs.ErrUnavailable, cmdRead, read, pending, statusIODeviceError},
			{"a remote that is away, on a WRITE", vfs.ErrUnavailable, cmdWrite, write, 0, statusIODeviceError},
			{"a store that is away, on a CREATE", vfs.ErrUnavailable, cmdCreate, create, 0, statusIODeviceError},
			{"a node short of memory", &vfs.Delay{Cause: vfs.DelayResources}, cmdCreate, create, 0, statusInsufficientResources},
			{"a share that moved", &vfs.Delay{Cause: vfs.DelayFrozen, Moved: true}, cmdRead, read, 0, statusNetworkNameDeleted},
			{"a full disk", vfs.ErrNoSpace, cmdWrite, write, 0, statusDiskFull},
		} {
			c.holds(t, w, s.name, s.cause, s.cmd, s.body, s.held, s.status)
		}
		// These say when they end, so each is made as its request is.
		c.holds(t, w, "a freeze of two minutes", &vfs.Delay{Cause: vfs.DelayFrozen, Until: in(2 * time.Minute)}, cmdWrite, write, 2*time.Minute+35*time.Second, statusFileNotAvailable)
		c.holds(t, w, "a grace", &vfs.Grace{Until: in(90 * time.Second)}, cmdCreate, create, 125*time.Second, statusFileNotAvailable)
		c.holds(t, w, "a grace past pending_timeout", &vfs.Grace{Until: in(20 * time.Minute)}, cmdCreate, create, 20*time.Minute+35*time.Second, statusFileNotAvailable)
	})
}

// holds sends a request the service refuses for cause, and checks it is answered
// status after held, and that each call says how much of a clone's hold is left.
func (c *onTree) holds(t *testing.T, w *waiting, name string, cause error, cmd uint16, body []byte, held time.Duration, status uint32) {
	t.Helper()
	w.refuse(cause)
	defer w.refuse(nil)
	from := time.Now()
	var id uint64
	if held > 0 {
		id = c.put(t, cmd, body)
	} else {
		id = c.sends(t, cmd, body)
	}
	if r, after := c.ends(t, id, from); r.Status != status || after != held {
		t.Errorf("%s: answered %#x after %v, want %#x after %v", name, r.Status, after, status, held)
	}
	if tries := len(w.carried()); (tries > 1) != (held > 0) {
		t.Errorf("%s: the service was asked %d times", name, tries)
	}
}

// Every call of a request held behind a break tells the service how much of its hold
// is left, the first included, so a wait inside the service ends with it (RFC 20
// §4.6). Catches one that starts the hold again at each re-run.
func TestEachReRunCarriesWhatIsLeftOfTheHold(t *testing.T) {
	held(t, 1<<20, func(t *testing.T, w *waiting) {
		file(t, w.svc)
		c := w.connected(t)
		w.refuse(&vfs.Delay{Cause: vfs.DelayRecall})
		id := c.put(t, cmdCreate, plain("f", readData, oplockNone))
		time.Sleep(200 * time.Millisecond)
		want := []time.Duration{60 * time.Second}
		for i, wait := 0, 10*time.Millisecond; i < 4; i, wait = i+1, 2*wait {
			want = append(want, want[i]-wait)
		}
		if got := w.carried(); !slices.Equal(got, want) {
			t.Errorf("the calls were told they may wait %v, want %v", got, want)
		}
		w.refuse(nil)
		if r, _ := c.ends(t, id, time.Now()); r.Status != 0 {
			t.Errorf("once the break is over the CREATE is answered %#x, want a success", r.Status)
		}
	})
}

// A changed timeout reaches the request held already and the next one. Catches a
// bound read once, as the adapter was built or as its connection was accepted.
func TestAChangedTimeoutMovesTheHold(t *testing.T) {
	held(t, 1<<20, func(t *testing.T, w *waiting) {
		file(t, w.svc)
		c := w.connected(t)
		body := plain("f", readData, oplockNone)
		next := loopback()
		next.PendingTimeout, next.RecallTimeout = 2*time.Minute, 40*time.Second
		w.refuse(&vfs.Delay{Cause: vfs.DelayConflict})
		from := time.Now()
		id := c.put(t, cmdCreate, body)
		time.Sleep(time.Minute)
		if err := w.srv.Reconfigure(t.Context(), next); err != nil {
			t.Fatal(err)
		}
		if r, after := c.ends(t, id, from); r.Status != statusFileNotAvailable || after != next.PendingTimeout {
			t.Errorf("the request held as the timeout changed is answered %#x after %v, want %#x after %v", r.Status, after, statusFileNotAvailable, next.PendingTimeout)
		}
		c.holds(t, w, "the next", &vfs.Delay{Cause: vfs.DelayConflict}, cmdCreate, body, next.PendingTimeout, statusFileNotAvailable)
		c.holds(t, w, "one behind a break", &vfs.Delay{Cause: vfs.DelayRecall}, cmdCreate, body, next.RecallTimeout, statusFileNotAvailable)
	})
}

// A connection holds 256 requests on its own floor with no goroutine for any of
// them, and one more, which the node's full pool refuses, is answered at once (RFC 22
// §16.5, §17). Catches a worker that waits on a client, and a request held in memory
// nobody counts.
func TestHeldRequestsKeepNoGoroutine(t *testing.T) {
	held(t, 0, func(t *testing.T, w *waiting) {
		const floor = 256 // RFC 24 §4.3
		file(t, w.svc)
		c := w.connected(t)
		w.refuse(&vfs.Delay{Cause: vfs.DelayConflict})
		synctest.Wait()
		before := runtime.NumGoroutine()
		for range floor {
			c.put(t, cmdCreate, plain("f", readData, oplockNone))
		}
		synctest.Wait()
		if n := runtime.NumGoroutine(); n != before {
			t.Errorf("%d goroutines run while %d requests are held, want the %d of none", n, floor, before)
		}
		from := time.Now()
		id := c.sends(t, cmdCreate, plain("f", readData, oplockNone))
		if r, after := c.ends(t, id, from); r.Status != statusInsufficientResources || after != 0 || r.Flags&flagAsyncCommand != 0 {
			t.Errorf("a request past the floor is answered %+v after %v, want STATUS_INSUFFICIENT_RESOURCES at once", r, after)
		}
	})
}

// A CANCEL ends a request held between two tries. One that comes while a try runs
// lets it finish, and its result is the answer (RFC 22 §6.3). Catches a file opened
// for a client that was told its CREATE was cancelled.
func TestACancelEndsAHoldBetweenTries(t *testing.T) {
	held(t, 1<<20, func(t *testing.T, w *waiting) {
		file(t, w.svc)
		c := w.connected(t)
		body := plain("f", readData, oplockNone)
		cancels := func(id uint64) {
			send(t, c.Client, c.Encode(smbclient.Request{Command: cmdCancel, ID: id, Session: c.ID, Tree: c.tree, Body: empty}))
		}

		w.refuse(&vfs.Delay{Cause: vfs.DelayConflict})
		from := time.Now()
		id := c.put(t, cmdCreate, body)
		cancels(id)
		if r, after := c.ends(t, id, from); r.Status != statusCancelled || after != 0 {
			t.Errorf("a CREATE cancelled as it waits is answered %#x after %v, want STATUS_CANCELLED at once", r.Status, after)
		}

		id = c.put(t, cmdCreate, body)
		running := w.faults.Hold(vfs.OpOpen)
		t.Cleanup(running.Release)
		w.refuse(nil)
		<-running.Reached()
		cancels(id)
		synctest.Wait()
		running.Release()
		if r, _ := c.ends(t, id, from); r.Status != 0 {
			t.Errorf("a CREATE cancelled as it runs is answered %#x, want its own success", r.Status)
		}
	})
}

// A request that is held as its share is removed is answered as any other on the share's
// tree is, though the tree and its opens are gone by the time it runs again (RFC 22 §16.5).
// Catches one told that its file alone is closed, whose client goes on with the tree.
func TestAHeldRequestMeetsItsSharesEnd(t *testing.T) {
	held(t, 1<<20, func(t *testing.T, w *waiting) {
		file(t, w.svc)
		c := w.connected(t)
		id := c.opens(t, "f", readData|writeData, oplockNone)
		share := w.svc.Store.Share.ID
		w.svc.Quiesce(t, share)
		q := c.put(t, cmdWrite, writes(id))
		w.svc.RemoveShare(t, share)
		from := time.Now()
		if r, after := c.ends(t, q, from); r.Status != statusNetworkNameDeleted || after > time.Second {
			t.Errorf("a WRITE held as its share is removed was answered %#x after %v, want %#x at its next try", r.Status, after, uint32(statusNetworkNameDeleted))
		}
	})
}

// Before a chain's last command only a CREATE behind a break waits; any other cause
// there is a failure at once, with none of its own status (MS-SMB2 3.3.4.2, RFC 22
// §16.5). Catches a chain that stops for minutes, and a client told a disk is full
// that is only being drained.
func TestOnlyACreateBehindABreakWaitsInsideAChain(t *testing.T) {
	held(t, 1<<20, func(t *testing.T, w *waiting) {
		file(t, w.svc)
		c := w.connected(t)
		chain := func() (create, read uint64) {
			first, last := c.Request(cmdCreate, plain("f", readData, oplockNone)...), c.Request(cmdRead, reads(wire.FileID{})...)
			first.Tree, last.Tree = c.tree, c.tree
			last.Flags |= flagRelated
			send(t, c.Client, c.Encode(first, last))
			return first.ID, last.ID
		}

		w.refuse(&vfs.Delay{Cause: vfs.DelayRecall})
		create, read := chain()
		if rs := recv(t, c.Client); len(rs) != 1 || rs[0].ID != create || rs[0].Status != statusPending {
			t.Fatalf("a chain whose CREATE waits for a break was answered %+v, want the CREATE's STATUS_PENDING", rs)
		}
		w.refuse(nil)
		var ended []reply
		for len(ended) < 2 {
			ended = append(ended, recv(t, c.Client)...)
		}
		if len(ended) != 2 || ended[0].ID != create || ended[0].Status != 0 || ended[1].ID != read || ended[1].Status == statusPending {
			t.Errorf("once the break is over the chain is answered %+v, want the CREATE's success and the READ's answer", ended)
		}

		w.refuse(&vfs.Delay{Cause: vfs.DelayCapacity})
		create, _ = chain()
		if rs := recv(t, c.Client); len(rs) != 2 || rs[0].ID != create || rs[0].Status != statusInternalError {
			t.Errorf("a chain whose CREATE meets a full journal was answered %+v, want STATUS_INTERNAL_ERROR first", rs)
		}
	})
}

// A CREATE of another machine waits for the break of a lease, and is served once the
// holder has answered it, or once the holder's time to is over (RFC 22 §6.3). Catches a
// CREATE refused while the break it asked for is on its way.
func TestACreateWaitsForABreak(t *testing.T) {
	for name, answers := range map[string]bool{"answered": true, "left unanswered": false} {
		t.Run(name, func(t *testing.T) {
			held(t, 1<<20, func(t *testing.T, w *waiting) {
				const rw = leaseRead | leaseWrite
				file(t, w.svc)
				holder, other := w.connected(t), w.machine(t, 2)
				if got := holder.leases(t, holder.tree, readData|writeData, rw, true); got != rw {
					t.Fatalf("the holder is granted %#x, want %#x", got, rw)
				}
				id := other.put(t, cmdCreate, plain("f", readData, oplockNone))
				holder.notified(t)
				from := time.Now()
				if !answers {
					w.svc.Clock.Advance(35*time.Second + memory.SweepEvery) // the service's clock, which stands still here
				} else if r := holder.asks(t, cmdOplockBreak, holder.tree, leaseAck(leaseRead)); r.Status != 0 {
					t.Fatalf("the acknowledgement was answered %+v, want a success", r)
				}
				if r, after := other.ends(t, id, from); r.Status != 0 || after > time.Second {
					t.Errorf("once the break was over the CREATE was answered %#x after %v, want a success at the next try, at most a second later", r.Status, after)
				}
			})
		})
	}
}

// While the server drains it serves the WRITE of a client that has a lease or an oplock
// to give up, since the break waits for what the client cached, then the CLOSE that gives
// it up and the CREATE that waited for that, and puts off for good a WRITE through any
// other open (RFC 22 §16.5). Catches cached data that is lost to a restart, and a drain
// that takes new work.
func TestADrainServesTheWriteABreakWaitsFor(t *testing.T) {
	for name, caches := range map[string]func(t *testing.T, c *onTree) wire.FileID{
		"an oplock": func(t *testing.T, c *onTree) wire.FileID {
			return c.opens(t, "f", readData|writeData, oplockExclusive)
		},
		"a lease": func(t *testing.T, c *onTree) wire.FileID {
			r := c.asks(t, cmdCreate, c.tree, creates("f", readData|writeData, append(key[:], leaseRead|leaseWrite, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)))
			if r.Status != 0 || r.Body[2] != oplockLease {
				t.Fatalf("a CREATE that asks a lease was answered %+v, want a success with one", r)
			}
			return idOf(r)
		},
	} {
		t.Run(name, func(t *testing.T) {
			held(t, 1<<20, func(t *testing.T, w *waiting) {
				file(t, w.svc)
				if _, err := w.svc.Create(t.Context(), w.svc.Admin(), w.svc.Store.Root, []byte("g"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)}); err != nil {
					t.Fatal(err)
				}
				holder, other, last := w.connected(t), w.machine(t, 2), w.machine(t, 3)
				cached, plainly := caches(t, holder), holder.opens(t, "g", readData|writeData, oplockNone)
				waits := other.put(t, cmdCreate, plain("f", readData, oplockNone))
				holder.notified(t)

				id := last.opens(t, "g", readData, oplockNone)
				running := w.faults.Hold(vfs.OpRead) // what the drain waits for
				t.Cleanup(running.Release)
				read := last.sends(t, cmdRead, reads(id))
				<-running.Reached()
				stopped := make(chan error, 1)
				go func() { stopped <- w.srv.Stop(context.Background()) }()
				synctest.Wait()

				if r := holder.asks(t, cmdWrite, holder.tree, writes(cached)); r.Status != 0 {
					t.Errorf("the WRITE a break waits for is answered %#x in a drain, want a success", r.Status)
				}
				holder.put(t, cmdWrite, writes(plainly))
				if r := holder.asks(t, cmdClose, holder.tree, closes(cached)); r.Status != 0 {
					t.Errorf("the CLOSE that ends a break is answered %#x in a drain, want a success", r.Status)
				}
				if r, _ := other.ends(t, waits, time.Now()); r.Status != 0 {
					t.Errorf("the CREATE that waited for the break is answered %#x, want a success", r.Status)
				}
				running.Release()
				last.ends(t, read, time.Now())
				if err := closed(holder.Client); err != nil {
					t.Errorf("after the drain: %v", err)
				}
				if err := <-stopped; err != nil {
					t.Error(err)
				}
			})
		})
	}
}
