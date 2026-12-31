package smb_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

const (
	cmdWrite = 0x0009

	pipeTransceive = 0x0011C017
	pipePeek       = 0x0011400C
	peekHead       = 16 // the bytes of a peek's answer before the pipe's (MS-FSCC 2.3.46)

	statusPipeBroken = 0xC000014B

	mostPending = 511  // RFC 22 §3.3
	mostPipes   = 1024 // RFC 22 §5.2

	fragment = 4280 // the bytes the captured client reads and takes an answer in
)

// piping is a client on a tree of IPC$, over budgets that hold every pipe a
// connection may open, and in one address's quarter every READ it may have pending.
func piping(t *testing.T) (*signedIn, *memory.Service, *resources.Budgets) {
	t.Helper()
	b := newBudgets()
	b.Connection = resources.NewBudget("connection", 64<<20)
	b.Reply = resources.NewWaitBudget("reply", 32<<20)
	adaptertest.CheckLeaks(t, b)
	mem := memory.New(t)
	c := signIn(t, mem, b)
	c.connect("IPC$")
	return c, mem, b
}

// signOff ends the client's session as a LOGOFF does.
func (c *signedIn) signOff() {
	c.t.Helper()
	if err := c.sessions.End(c.t.Context(), c.held.Load().Session.ID, true); err != nil {
		c.t.Fatal(err)
	}
}

// opensEvery checks that no pipe of the connection is open, by opening as many
// as it may have and one more.
func (c *signedIn) opensEvery() {
	c.t.Helper()
	c.connect("IPC$")
	for i := range mostPipes + 1 {
		want := uint32(statusOK)
		if i == mostPipes {
			want = statusInsufficientResources
		}
		if r := c.ask(create("srvsvc", readWrite)); r.status != want {
			c.t.Fatalf("with no pipe left open, pipe %d is answered %#x, want %#x", i+1, r.status, want)
		}
	}
}

// arrives waits for what is closed or sent to once it has.
func arrives(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not come", what)
	}
}

// pipe opens srvsvc.
func (c *signedIn) pipe() fileID {
	c.t.Helper()
	const idAt = 64 // of a CREATE's reply (MS-SMB2 2.2.14)
	r := c.ask(create("srvsvc", readWrite))
	if r.status != statusOK {
		c.t.Fatalf("a CREATE of srvsvc is answered %#x", r.status)
	}
	return fileID(r.body[idAt:])
}

// reading is a READ of n bytes of id, written from MS-SMB2 2.2.19.
func reading(id fileID, n uint32) message {
	const structureSize, lengthAt, fileIDAt = 49, 4, 16
	b := make([]byte, structureSize)
	binary.LittleEndian.PutUint16(b, structureSize)
	binary.LittleEndian.PutUint32(b[lengthAt:], n)
	copy(b[fileIDAt:], id[:])
	return message{cmdRead, b}
}

// writing is a WRITE of data to id, written from MS-SMB2 2.2.21.
func writing(id fileID, data []byte) message {
	const structureSize, dataOffsetAt, lengthAt, fileIDAt, fixed = 49, 2, 4, 16, 48
	b := make([]byte, fixed)
	binary.LittleEndian.PutUint16(b, structureSize)
	binary.LittleEndian.PutUint16(b[dataOffsetAt:], headerLen+fixed)
	binary.LittleEndian.PutUint32(b[lengthAt:], uint32(len(data)))
	copy(b[fileIDAt:], id[:])
	return message{cmdWrite, append(b, data...)}
}

// data is the bytes a READ is answered (MS-SMB2 2.2.20).
func data(r reply) []byte {
	const lengthAt, fixed = 4, 16
	if len(r.body) < fixed {
		return nil
	}
	return r.body[fixed:][:min(int(binary.LittleEndian.Uint32(r.body[lengthAt:])), len(r.body)-fixed)]
}

// rpc is the input of the captured client's IOCTL of that name.
func rpc(t *testing.T, name string) []byte {
	return captured(t, name)[headerLen+ioctlLen:]
}
func bind(t *testing.T) []byte       { return rpc(t, "samba-tree-pipetransceive-request") }
func listShares(t *testing.T) []byte { return rpc(t, "samba-tree-enumshares-request") }

// parks sends a READ of n bytes of id, which must be put off, and returns its
// message ID.
func (c *signedIn) parks(id fileID, n uint32) uint64 {
	c.t.Helper()
	r := c.first(reading(id, n))
	if r.status != statusPending || r.flags&flagAsyncCommand == 0 {
		c.t.Fatalf("a READ of an empty pipe is answered %#x with flags %#x, want STATUS_PENDING in the async form", r.status, r.flags)
	}
	return r.id
}

// answers reads n final replies, and returns them by message ID, which no two may
// share. It reads past an interim one a slow host may send first.
func (c *signedIn) answers(n int) map[uint64]reply {
	c.t.Helper()
	got := map[uint64]reply{}
	for len(got) < n {
		for _, r := range recv(c.t, c.conn) {
			if r.status == statusPending {
				continue
			}
			if _, twice := got[r.id]; twice {
				c.t.Fatalf("message ID %d is answered twice", r.id)
			}
			got[r.id] = r
		}
	}
	return got
}

// bound opens a pipe, binds it and reads the answer.
func (c *signedIn) bound() fileID {
	c.t.Helper()
	id := c.pipe()
	if r := c.ask(control(pipeTransceive, id, fragment, bind(c.t))); r.status != statusOK {
		c.t.Fatalf("a bind is answered %#x", r.status)
	}
	return id
}

// The parked READ is answered a success with a part of the reply that lands,
// however much it asked, and the READs after it the rest (RFC 22 §16.6).
func TestAParkedReadIsAnsweredAPart(t *testing.T) {
	const small, large = 4 << 10, 64 << 10
	c, mem, _ := piping(t)
	for i := range 200 {
		mem.AddShare(t, fmt.Sprintf("share-%d", i), fmt.Sprintf("/share-%d", i))
	}
	whole := output(c.ask(control(pipeTransceive, c.bound(), large, listShares(t))))
	if len(whole) <= 2*small {
		t.Fatalf("NetShareEnumAll is answered %d bytes, want more than %d", len(whole), 2*small)
	}

	id := c.bound()
	parked := c.parks(id, large)
	write := c.chain(writing(id, listShares(t)))
	rs := c.answers(2)
	got := data(rs[parked])
	if r := rs[parked]; r.status != statusOK || r.flags&flagAsyncCommand == 0 || len(got) < small/2 || len(got) >= small {
		t.Fatalf("the parked READ is answered %#x with flags %#x and %d bytes, want a success that fills most of %d", r.status, r.flags, len(got), small)
	}
	if rs[write].status != statusOK {
		t.Errorf("the WRITE is answered %#x", rs[write].status)
	}
	for len(got) < len(whole) {
		r := c.ask(reading(id, 5000))
		if r.status != statusOK || len(data(r)) == 0 {
			t.Fatalf("a READ after %d of %d bytes is answered %#x with %d", len(got), len(whole), r.status, len(data(r)))
		}
		got = append(got, data(r)...)
	}
	if !bytes.Equal(got, whole) {
		t.Error("the READs of a reply differ from the reply")
	}
}

// A pipe answers a null or guest session what the small reply buffer holds, however
// much it asks: a transceive, then a peek and the READs of the rest (RFC 22 §5.2).
// The reply pool has no room for a larger buffer, so one that reserves more is not
// answered.
func TestAKeylessPipeIsAnsweredInParts(t *testing.T) {
	const small, large = 4 << 10, 64 << 10
	c, mem, b := piping(t)
	for i := range 200 {
		mem.AddShare(t, fmt.Sprintf("share-%d", i), fmt.Sprintf("/share-%d", i))
	}
	whole := output(c.ask(control(pipeTransceive, c.bound(), large, listShares(t))))
	if len(whole) <= 2*small {
		t.Fatalf("a signed-in session is answered %d bytes, want more than %d", len(whole), 2*small)
	}
	ids := map[protocol.SessionKind]fileID{protocol.SessionGuest: c.pipe(), protocol.SessionNull: c.pipe()}
	pool := resources.NewBufPool(b.Reply).Ceiling()
	rest, err := b.Reply.Reserve(t.Context(), netip.Addr{}, pool-large) // a CREATE too needs more than is left
	if err != nil {
		t.Fatal(err)
	}
	defer rest.Release()
	for kind, id := range ids {
		h := *c.held.Load()
		s := *h.Session // the server may be reading the one before
		s.Kind, h.Session = kind, &s
		c.held.Store(&h)
		if r := c.ask(control(pipeTransceive, id, large, bind(t))); r.status != statusOK {
			t.Fatalf("kind %d: a bind is answered %#x", kind, r.status)
		}
		r := c.ask(control(pipeTransceive, id, large, listShares(t)))
		got := output(r)
		if r.status != statusOverflow || len(got) < small/2 || len(got) >= small {
			t.Fatalf("kind %d: the transceive is answered %#x with %d bytes, want STATUS_BUFFER_OVERFLOW and most of %d", kind, r.status, len(got), small)
		}
		r = c.ask(control(pipePeek, id, large, nil))
		if seen := output(r); r.status != statusOverflow || len(seen) < small/2 || len(seen) >= small || !bytes.HasPrefix(whole[len(got):], seen[peekHead:]) {
			t.Errorf("kind %d: the peek is answered %#x with %d bytes, want STATUS_BUFFER_OVERFLOW and most of %d, the next of the pipe", kind, r.status, len(seen), small)
		}
		for len(got) < len(whole) {
			r := c.ask(reading(id, large))
			if r.status != statusOK || len(data(r)) == 0 || len(data(r)) >= small {
				t.Fatalf("kind %d: a READ after %d of %d bytes is answered %#x with %d", kind, len(got), len(whole), r.status, len(data(r)))
			}
			got = append(got, data(r)...)
		}
		if !bytes.Equal(got, whole) {
			t.Errorf("kind %d: the parts differ from what a signed-in session is answered at once", kind)
		}
	}
}

// 511 READs of empty pipes wait on a connection and each one after is refused at
// once. Every one that waits is answered once when the session ends.
func TestReadsOfEmptyPipesWaitToTheCeiling(t *testing.T) {
	c, _, b := piping(t)
	var pipes []fileID
	for range mostPending + 3 {
		pipes = append(pipes, c.pipe())
	}
	for i, id := range pipes {
		if i < mostPending {
			c.parks(id, uint32(i%2)*fragment) // a READ of no byte waits as any other
		} else if r := c.ask(reading(id, fragment)); r.status != statusInsufficientResources || r.flags&flagAsyncCommand != 0 {
			t.Errorf("READ %d of an empty pipe is answered %#x with flags %#x, want STATUS_INSUFFICIENT_RESOURCES in the sync form", i+1, r.status, r.flags)
		}
	}
	c.signOff()
	if got := b.Connection.Reserved(); got != c.bare {
		t.Errorf("the ended session leaves %d bytes charged, want none", got-c.bare)
	}
	for id, r := range c.answers(mostPending) {
		if r.status != statusCancelled {
			t.Errorf("the READ under message ID %d of an ended session is answered %#x, want STATUS_CANCELLED", id, r.status)
		}
	}
}

// A parked READ of no byte is answered a success with none once a reply lands, and
// holds up no READ behind it (RFC 22 §3.3).
func TestAParkedReadOfNoByteIsAnswered(t *testing.T) {
	const bodyLen = 17 // of a READ's response with no data (MS-SMB2 2.2.20)
	c, _, _ := piping(t)
	id := c.pipe()
	none, some := c.parks(id, 0), c.parks(id, fragment)
	write := c.chain(writing(id, bind(t)))
	got := c.answers(3)
	if r := got[none]; r.status != statusOK || len(r.body) != bodyLen || len(data(r)) != 0 {
		t.Errorf("the READ of no byte is answered %#x and % x, want a success of %d bytes with no data", r.status, r.body, bodyLen)
	}
	if r := got[some]; got[write].status != statusOK || r.status != statusOK || len(data(r)) == 0 {
		t.Errorf("the WRITE and the READ behind are answered %#x and %#x with %d bytes, want the bind's answer", got[write].status, r.status, len(data(r)))
	}
}

// A pipe, and what it holds unread, count for its client's address, as its trees
// and opens do (RFC 24 §4.5). Catches a pipe opened for no address.
func TestAPipesBytesCountForItsAddress(t *testing.T) {
	const pipeCharge = 1 << 10 // RFC 24 §4.5
	c, _, b := piping(t)
	from := c.conn.LocalAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
	reserved, left := b.Connection.Reserved(), b.Connection.Left(from)
	id := c.pipe()
	if got, of := b.Connection.Reserved()-reserved, left-b.Connection.Left(from); got != pipeCharge || of != pipeCharge {
		t.Errorf("an open pipe is charged %d bytes and takes %d of its address's share, want %d of each", got, of, pipeCharge)
	}
	reserved, left = b.Connection.Reserved(), b.Connection.Left(from)
	if r := c.ask(writing(id, bind(t))); r.status != statusOK {
		t.Fatalf("a WRITE of a bind is answered %#x", r.status)
	}
	held := b.Connection.Reserved() - reserved
	if got := left - b.Connection.Left(from); held == 0 || got != held {
		t.Errorf("a pipe that holds %d bytes takes %d of its address's share, want as many", held, got)
	}
}

// A reply that lands while a READ is being put off, its interim not out yet,
// answers it after the interim. No reply can come between the READ's look at the
// pipe and its joining those that wait, which are one step under the pipe's lock.
func TestAReplyLandsAsAReadParks(t *testing.T) {
	c, _, _ := piping(t)
	id := c.pipe()
	g := &gate{make(chan struct{}, 1), make(chan struct{})}
	open := sync.OnceFunc(func() { close(g.open) })
	t.Cleanup(open)
	c.putOff.Store(g)
	read := c.chain(reading(id, fragment))
	arrives(t, "the READ's interim", g.reached)
	c.putOff.Store(nil)
	write := c.chain(writing(id, bind(t)))
	if rs := recv(t, c.conn); len(rs) != 1 || rs[0].id != write || rs[0].status != statusOK {
		t.Errorf("beside a READ that parks, a WRITE is answered %+v, want success", rs)
	}
	open()
	if rs := recv(t, c.conn); len(rs) != 1 || rs[0].id != read || rs[0].status != statusPending {
		t.Fatalf("the READ is answered %+v, want STATUS_PENDING", rs)
	}
	if rs := recv(t, c.conn); len(rs) != 1 || rs[0].id != read || rs[0].status != statusOK || len(data(rs[0])) == 0 {
		t.Errorf("the READ is then answered %+v, want the bind's answer", rs)
	}
}

// A CANCEL and the reply that race for a parked READ answer it once, and where
// the CANCEL wins the next READ has every byte.
func TestACancelRacesAPipesReply(t *testing.T) {
	c, _, _ := piping(t)
	id := c.bound()
	whole := output(c.ask(control(pipeTransceive, id, fragment, listShares(t))))
	const rounds = 100
	cancelled := 0
	for i := range rounds {
		read := c.parks(id, fragment)
		c.last++
		cancel := request(cmdCancel, flagAsyncCommand, 0, 0, 4, 0, 0, 0)
		binary.LittleEndian.PutUint64(cancel[asyncIDAt:], read)
		w := writing(id, listShares(t))
		write := request(w.cmd, 0, 0, c.last, w.body...)
		if i%2 == 0 {
			send(t, c.conn, cancel, write)
		} else { // the reply is about to land as the CANCEL comes
			hold := c.Faults.Hold(vfs.OpListShares)
			t.Cleanup(hold.Release)
			send(t, c.conn, write)
			arrives(t, "the call for the shares", hold.Reached())
			hold.Release()
			send(t, c.conn, cancel)
		}
		r := c.answers(2)[read]
		switch r.status {
		case statusCancelled:
			cancelled++
			r = c.ask(reading(id, fragment))
			fallthrough
		case statusOK:
			if r.status != statusOK || !bytes.Equal(data(r), whole) {
				t.Fatalf("round %d: the reply is read with %#x as % x, want % x", i, r.status, data(r), whole)
			}
		default:
			t.Fatalf("round %d: the READ is answered %#x", i, r.status)
		}
	}
	t.Logf("%d of %d READs were cancelled", cancelled, rounds)
}

// The READs that wait on one pipe are answered in the order they came.
func TestParkedReadsAreAnsweredInOrder(t *testing.T) {
	const part = 10
	c, _, _ := piping(t)
	id := c.bound()
	whole := output(c.ask(control(pipeTransceive, id, fragment, listShares(t))))
	reads := []uint64{c.parks(id, part), c.parks(id, part), c.parks(id, part)}
	c.chain(writing(id, listShares(t)))
	rs := c.answers(len(reads) + 1)
	for i, read := range reads {
		if r, want := rs[read], whole[i*part:][:part]; r.status != statusOK || !bytes.Equal(data(r), want) {
			t.Errorf("READ %d is answered %#x with % x, want % x", i+1, r.status, data(r), want)
		}
	}
}

// Whatever ends a pipe ends its parked READ once, as cancelled, and gives its
// place back.
func TestAnEndedPipeEndsItsParkedRead(t *testing.T) {
	for _, e := range []struct {
		name string
		by   func(c *signedIn, id fileID) (requests int)
	}{
		{"a CLOSE", func(c *signedIn, id fileID) int { c.chain(closing(id)); return 1 }},
		{"a TREE_DISCONNECT", func(c *signedIn, _ fileID) int { c.chain(message{cmdTreeDisconnect, []byte{4, 0, 0, 0}}); return 1 }},
		{"the end of its session", func(c *signedIn, _ fileID) int { c.signOff(); c.setUp(<-c.on); return 0 }},
	} {
		t.Run(e.name, func(t *testing.T) {
			c, _, _ := piping(t)
			id := c.pipe()
			read := c.parks(id, fragment)
			for answered, r := range c.answers(1 + e.by(c, id)) {
				want := uint32(statusOK)
				if answered == read {
					want = statusCancelled
				}
				if r.status != want {
					t.Errorf("message ID %d, where the READ's is %d, is answered %#x, want %#x", answered, read, r.status, want)
				}
			}
			if r := c.ask(message{cmdEcho, []byte{4, 0, 0, 0}}); r.status != statusOK { // so nothing more came before it
				t.Errorf("an ECHO after is answered %#x", r.status)
			}
			c.opensEvery()
		})
	}
}

// A connection that ends, by its client or by a drain, answers a parked READ
// nothing, and ends its session, which leaves no byte charged: not of the parked
// READ's pipe, nor of an unread reply on another tree's.
func TestAnEndedConnectionLeavesNoPipe(t *testing.T) {
	for _, e := range []struct {
		name string
		by   func(t *testing.T, c *signedIn)
	}{
		{"by its client", func(t *testing.T, c *signedIn) {
			if err := c.conn.(*net.TCPConn).CloseWrite(); err != nil { // it can still read an answer
				t.Fatal(err)
			}
		}},
		{"by a drain", func(t *testing.T, c *signedIn) {
			if err := c.srv.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(e.name, func(t *testing.T) {
			c, _, b := piping(t)
			c.parks(c.pipe(), fragment)
			c.connect("IPC$")
			if r := c.ask(writing(c.pipe(), bind(t))); r.status != statusOK {
				t.Fatalf("a WRITE of a bind is answered %#x", r.status)
			}
			e.by(t, c)
			if err := closed(c.conn); err != nil {
				t.Errorf("the parked READ of an ended connection: %v", err)
			}
			if err := c.srv.Stop(t.Context()); err != nil { // which waits for the connection's end
				t.Fatal(err)
			}
			if got := b.Connection.Reserved(); got != 0 {
				t.Errorf("the ended connection leaves %d bytes charged, want none", got)
			}
		})
	}
}

// A transceive whose reply is cut is no failure in a chain: the member after it
// reads the rest, and the one after that closes the pipe.
func TestACutTransceiveLeavesItsChain(t *testing.T) {
	const part = 24
	c, _, _ := piping(t)
	id := c.bound()
	whole := output(c.ask(control(pipeTransceive, id, fragment, listShares(t))))
	c.chain(control(pipeTransceive, id, part, listShares(t)), reading(chained, fragment), closing(chained))
	rs := recv(t, c.conn)
	if len(rs) != 3 || rs[0].status != statusOverflow || rs[1].status != statusOK || rs[2].status != statusOK {
		t.Fatalf("a cut transceive, a READ and a CLOSE are answered %+v, want STATUS_BUFFER_OVERFLOW and two successes", rs)
	}
	if got := append(bytes.Clone(output(rs[0])), data(rs[1])...); len(output(rs[0])) != part || !bytes.Equal(got, whole) {
		t.Errorf("they answer % x and % x, want the first %d bytes and the rest of % x", output(rs[0]), data(rs[1]), part, whole)
	}
}

// A READ that is not its chain's last cannot wait, and takes no byte of a reply
// that comes later.
func TestAReadWithinAChainDoesNotWait(t *testing.T) {
	c, _, _ := piping(t)
	id := c.pipe()
	c.chain(reading(id, fragment), message{cmdEcho, []byte{4, 0, 0, 0}})
	rs := recv(t, c.conn)
	if len(rs) != 2 || rs[0].status != statusInternalError {
		t.Fatalf("a READ of an empty pipe before another member is answered %+v, want STATUS_INTERNAL_ERROR at once", rs)
	}
	if r := c.ask(control(pipeTransceive, id, fragment, bind(t))); r.status != statusOK || len(output(r)) == 0 {
		t.Errorf("a transceive after is answered %#x with % x, want the bind's answer", r.status, output(r))
	}
}

// Bytes that are no RPC are answered a fault, and no more comes after it: the
// READs that wait past the fault, and every one after, are answered so at once.
func TestABrokenPipeEndsItsParkedReads(t *testing.T) {
	c, _, _ := piping(t)
	id := c.pipe()
	reads := []uint64{c.parks(id, fragment), c.parks(id, fragment), c.parks(id, fragment)}
	c.chain(writing(id, bytes.Repeat([]byte("no RPC"), 4)))
	rs := c.answers(len(reads) + 1)
	if r := rs[reads[0]]; r.status != statusOK || len(data(r)) == 0 {
		t.Errorf("the oldest READ is answered %#x with % x, want the fault", r.status, data(r))
	}
	for i, read := range reads[1:] {
		if r := rs[read]; r.status != statusPipeBroken {
			t.Errorf("READ %d is answered %#x, want %#x", i+2, r.status, statusPipeBroken)
		}
	}
	if r := c.ask(reading(id, fragment)); r.status != statusPipeBroken || r.flags&flagAsyncCommand != 0 {
		t.Errorf("a READ after is answered %#x with flags %#x, want %#x in the sync form", r.status, r.flags, statusPipeBroken)
	}
}
