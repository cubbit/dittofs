package smb_test

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
)

const (
	statusPending               = 0x00000103
	statusInsufficientResources = 0xC000009A
	statusCancelled             = 0xC0000120
)

// serveParking serves SMB's own table over d with one row added, an ECHO that
// parks until its cancel is called and then until end is closed. cancelled is
// sent to at each cancel.
func serveParking(t *testing.T, d adapter.Deps, end <-chan struct{}) (srv *core.Server, c net.Conn, cancelled <-chan struct{}) {
	t.Helper()
	cancels := make(chan struct{}, 512)
	tb := ops.Table(&ops.Handlers{VFS: d.VFS, Now: time.Now})
	tb.Ops[cmdEcho] = core.Row(cmdEcho, "ECHO", core.NeedsNothing, func(_ context.Context, r *core.Request, _ echoRequest) (echoResponse, error) {
		over := make(chan struct{})
		done, err := r.Park(func() { close(over) })
		if err != nil {
			return echoResponse{}, err
		}
		go func() {
			<-over
			cancels <- struct{}{}
			<-end
			done(context.Canceled)
		}()
		return echoResponse{}, core.ErrParked
	})
	srv, err := core.NewServer(d, loopback(), core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: protocol.New(tb)})
	if err != nil {
		t.Fatal(err)
	}
	return srv, dial(t, start(t, srv)), cancels
}

// asking is an ECHO under message ID id that asks for ask credits.
func asking(id uint64, ask uint16) []byte {
	b := request(cmdEcho, 0, 0, id, 4, 0, 0, 0)
	binary.LittleEndian.PutUint16(b[14:], ask)
	return b
}

// A connection puts off 511 requests, each answered STATUS_PENDING under an
// AsyncId of its own with the credits it asks, and the next is refused
// STATUS_INSUFFICIENT_RESOURCES at once, in the sync form. A CANCEL that names
// one by its AsyncId, or by its message ID, ends it STATUS_CANCELLED under that
// AsyncId with no credits, and is not answered itself (RFC 22 §3.3, MS-SMB2
// 3.3.4.2, 3.3.5.16). Catches no ceiling, one that is off by one, and a CANCEL
// that ends nothing.
func TestAConnectionPutsOff511Requests(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	end := make(chan struct{})
	close(end)
	_, c, _ := serveParking(t, d, end)

	send(t, c, asking(0, 512))
	pending := map[uint64]uint64{} // the AsyncId of each message ID
	interim := func(credits uint16) {
		t.Helper()
		rs := recv(t, c)
		if len(rs) != 1 || rs[0].status != statusPending || rs[0].flags&flagAsyncCommand == 0 || rs[0].async == 0 || rs[0].credits != credits || string(rs[0].body) != string(errorBody) {
			t.Fatalf("a request that waits was answered %+v, want STATUS_PENDING in the async form with %d credits", rs, credits)
		}
		pending[rs[0].id] = rs[0].async
	}
	interim(512)
	var rest [][]byte
	for id := uint64(1); id <= 510; id++ {
		rest = append(rest, asking(id, 1))
	}
	send(t, c, rest...)
	for range rest {
		interim(1)
	}
	seen := map[uint64]bool{}
	for _, async := range pending {
		seen[async] = true
	}
	if len(pending) != 511 || len(seen) != 511 {
		t.Fatalf("%d requests wait under %d AsyncIds, want 511 of each", len(pending), len(seen))
	}

	send(t, c, asking(511, 1))
	if rs := recv(t, c); len(rs) != 1 || rs[0].status != statusInsufficientResources || rs[0].id != 511 || rs[0].flags&flagAsyncCommand != 0 {
		t.Fatalf("the 512th request to wait was answered %+v, want STATUS_INSUFFICIENT_RESOURCES in the sync form", rs)
	}

	async := request(cmdCancel, flagAsyncCommand, 0, 0, 4, 0, 0, 0)
	binary.LittleEndian.PutUint64(async[32:], pending[0])
	for _, cancel := range []struct {
		msg []byte
		id  uint64
	}{{async, 0}, {request(cmdCancel, 0, 0, 5, 4, 0, 0, 0), 5}} {
		send(t, c, cancel.msg)
		if rs := recv(t, c); len(rs) != 1 || rs[0].status != statusCancelled || rs[0].id != cancel.id || rs[0].flags&flagAsyncCommand == 0 || rs[0].async != pending[cancel.id] || rs[0].credits != 0 {
			t.Errorf("after its CANCEL, message ID %d was answered %+v; want STATUS_CANCELLED under AsyncId %d with no credits", cancel.id, rs, pending[cancel.id])
		}
	}
}

// While the server drains, a chain's first command is answered STATUS_PENDING
// with its own credits and those of the member after it, which does not run,
// and nothing more is sent: neither has a final reply, nor has the request
// parked when the drain began (RFC 22 §16.5). Catches a refusal that costs the
// client its credits, and one with a final reply.
func TestADrainPutsOffWhatItRefusesForGood(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	end := make(chan struct{})
	srv, c, cancelled := serveParking(t, d, end)
	send(t, c, asking(0, 8))
	if rs := recv(t, c); len(rs) != 1 || rs[0].status != statusPending {
		t.Fatalf("the request that parks was answered %+v, want STATUS_PENDING", rs)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Stop(context.Background()) }()
	<-cancelled // the drain has begun, and lasts until the park ends
	first := request(cmdUnserved, 0, 72, 2, make([]byte, 8)...)
	chain := asking(1, 3)
	binary.LittleEndian.PutUint32(chain[20:], 72) // NextCommand
	chain = append(append(chain, 0, 0, 0, 0), first[:64]...)
	binary.LittleEndian.PutUint32(chain[72+20:], 0)
	send(t, c, chain)
	if rs := recv(t, c); len(rs) != 1 || rs[0].status != statusPending || rs[0].id != 1 || rs[0].flags&flagAsyncCommand == 0 || rs[0].credits != 3+8 {
		t.Errorf("a chain sent while the server drains was answered %+v, want one STATUS_PENDING under message ID 1 with 11 credits", rs)
	}
	send(t, c, withID(captured(t, "samba-session-negotiate311-request"), 3))
	if rs := recv(t, c); len(rs) != 1 || rs[0].status != statusPending || rs[0].id != 3 {
		t.Errorf("a NEGOTIATE sent while the server drains was answered %+v, want STATUS_PENDING", rs)
	}
	close(end)
	if err := <-stopped; err != nil {
		t.Error(err)
	}
	if err := closed(c); err != nil {
		t.Errorf("after the drain: %v", err)
	}
}

// A CANCEL inside a chain is answered nothing and ends nothing but its target:
// the members around it are answered (MS-SMB2 3.3.5.16). Catches a CANCEL that
// ends its chain.
func TestTheMembersAroundACancelAreAnswered(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	c := dial(t, a)
	send(t, c, request(cmdUnserved, 0, 0, 0))
	recv(t, c)
	chain := request(cmdUnserved, 0, 64, 1)
	chain = append(chain, request(cmdCancel, 0, 72, 9, make([]byte, 8)...)...)
	chain = append(chain, request(cmdUnserved, 0, 0, 2)...)
	send(t, c, chain)
	var rs []reply
	for len(rs) < 2 {
		rs = append(rs, recv(t, c)...)
	}
	if len(rs) != 2 || rs[0].id != 1 || rs[1].id != 2 || rs[0].status != statusNotSupported || rs[1].status != statusNotSupported {
		t.Errorf("the chain was answered %+v, want STATUS_NOT_SUPPORTED under message IDs 1 and 2", rs)
	}
}
