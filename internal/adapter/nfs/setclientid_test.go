package nfs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The operations of NFSv4.0's client life, and the statuses their minor versions
// are answered (RFC 7530 section 13.1), written out by hand.
const (
	opRenew          = 30
	opSetClientID    = 35
	opSetClientIDCnf = 36
	statusNotSupp    = 10004
	statusInUse      = 10017
	statusStale      = 10022
)

// setClientIDArgs is SETCLIENTID4args (RFC 7530 section 16.33.2) for the owner
// "wire-client", a boot verifier of eight 7s and a callback at addr over tcp.
func setClientIDArgs(addr string) []byte {
	return setClientIDArgsOf("wire-client", addr)
}

// setClientIDArgsOf is setClientIDArgs for the owner owner.
func setClientIDArgsOf(owner, addr string) []byte {
	b := bytes.Repeat([]byte{7}, 8)
	b = append(b, opaque([]byte(owner))...)
	b = append(b, words(0x40000000)...)
	b = append(b, opaque([]byte("tcp"))...)
	b = append(b, opaque([]byte(addr))...)

	return append(b, words(5)...)
}

// v40Call is a COMPOUND of minor version minor holding the one operation op
// with args, under AUTH_SYS uid 100.
func v40Call(minor, op uint32, args []byte) nfsclient.Call {
	return nfsclient.Call{
		Prog: progNFS,
		Vers: 4,
		Proc: 1,
		Cred: nfsclient.AuthSys(100, 100),
		Args: append(words(0, minor, 1, op), args...),
	}
}

// uaddr is the universal address of a TCP listener (RFC 5665 section 5.2.3.3):
// the host, then the port as its high and low bytes.
func uaddr(a net.Addr) string {
	p := a.(*net.TCPAddr).Port

	return fmt.Sprintf("127.0.0.1.%d.%d", p>>8, p&255)
}

// NFSv4.0's client operations work through a socket: SETCLIENTID, its confirm
// and RENEW of a client are each answered NFS4_OK in order, a client that
// never asks for a callback connection is never dialled, and the same three
// operations in a COMPOUND of minor version 1 or 2 are NFS4ERR_NOTSUPP, not
// NFS4ERR_OP_ILLEGAL, since NFSv4.2 keeps their codes as must-not-implement.
func TestNFSv40ClientOperationsOverTheWire(t *testing.T) {
	d := leakChecked(t)
	adaptertest.OtherUser(t, d.VFS.(*memory.Service))

	// A listener at the callback address: any connection to it is a dial.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	dials := make(chan struct{}, 1)

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			dials <- struct{}{}

			_ = c.Close()
		}
	}()

	t.Cleanup(func() { _ = l.Close() })

	h := handlers(d)
	ts := tables(d, h)

	srv, err := core.NewServer(d, nfsSettings(only4), core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(ts, d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	c := client(t, srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0])

	do := func(minor, op uint32, args []byte) []byte {
		t.Helper()

		rep, err := c.Do(within(t), v40Call(minor, op, args))
		if err != nil {
			t.Fatal(err)
		}

		return rep.Body
	}

	got := do(0, opSetClientID, setClientIDArgs(uaddr(l.Addr())))
	if len(got) < replyClientID+16 || binary.BigEndian.Uint32(got[replyOpStatus:]) != 0 {
		t.Fatalf("SETCLIENTID answered %x, want NFS4_OK with a client ID and a confirm", got)
	}

	id := got[replyClientID : replyClientID+8]
	confirm := got[replyClientID+8 : replyClientID+16]

	t.Cleanup(func() { dropHeld(h.Sessions, vfs.ClientID(binary.BigEndian.Uint64(id))) })

	if got := do(0, opSetClientIDCnf, append(bytes.Clone(id), confirm...)); len(
		got,
	) < replyOpStatus+4 ||
		binary.BigEndian.Uint32(got[replyStatus:]) != 0 ||
		binary.BigEndian.Uint32(got[replyOp:]) != opSetClientIDCnf {
		t.Fatalf("SETCLIENTID_CONFIRM answered %x, want NFS4_OK", got)
	}

	if got := do(0, opRenew, id); binary.BigEndian.Uint32(got[replyStatus:]) != 0 ||
		binary.BigEndian.Uint32(got[replyOp:]) != opRenew {
		t.Fatalf("RENEW answered %x, want NFS4_OK", got)
	}

	// The same three operations after a SEQUENCE are NFS4ERR_NOTSUPP, not
	// NFS4ERR_OP_ILLEGAL: NFSv4.2 keeps their codes as must-not-implement
	// (RFC 8881 section 8.8; RFC 21 section 11.5).
	sc := client(t, srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0])
	rep, err := sc.Do(within(t), exchangeIDCall(t, plainUID))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	if rep, err = sc.Do(within(t), createSessionCall(plainUID, cl, seq)); err != nil {
		t.Fatal(err)
	}

	sess, ok := h.Sessions.Get(protocol.SessionID(rep.Body[replySession : replySession+sessionIDLen]))
	if !ok {
		t.Fatal("the node holds no session of the CREATE_SESSION answered")
	}

	t.Cleanup(func() { h.Sessions.EndClient(sess.Client) })

	for _, c := range []struct {
		op   uint32
		args []byte
	}{
		{opSetClientID, setClientIDArgs("127.0.0.1.0.1")},
		{opSetClientIDCnf, append(bytes.Clone(id), confirm...)},
		{opRenew, id},
	} {
		for _, minor := range []uint32{1, 2} {
			call := sessionCall(sess, seq, 0, false, c.op)
			call.Cred = nfsclient.AuthSys(plainUID, plainUID)
			call.Args = append(call.Args, c.args...)

			rep, err := sc.Do(within(t), call)
			if err != nil {
				t.Fatal(err)
			}

			seq++

			// The COMPOUND's head, SEQUENCE's result, then the member's own.
			const memberStatus = 3*wire.XDRUnit + 2*wire.XDRUnit + sessionIDLen + 5*wire.XDRUnit + wire.XDRUnit
			if st := binary.BigEndian.Uint32(rep.Body[memberStatus:]); st != statusNotSupp {
				t.Errorf("operation %d at minor version %d answered %d, want NOTSUPP", c.op, minor, st)
			}
		}
	}

	// No event says a dial that never comes did not: a bounded wait is the
	// assertion, long past the round trips above that a dial would follow.
	select {
	case <-dials:
		t.Error("the callback address was dialled, want no connection from SETCLIENTID's client")
	case <-time.After(300 * time.Millisecond):
	}
}

// Two principals share one name through a socket, as RFC 21 section 13 asks of
// SETCLIENTID: a confirm from another principal is NFS4ERR_CLID_INUSE and the
// owner's confirm still succeeds; once the owner is confirmed, holding no
// state, the other principal's proposal of the name is answered a new client
// ID; the owner asking again with its own verifier and a new callback is confirmed
// under the same client ID, the callback taken; and before any confirm the
// second principal's proposal of a name replaces the first's.
func TestNFSv40TwoPrincipalsOverTheWire(t *testing.T) {
	d := leakChecked(t)
	mem := d.VFS.(*memory.Service)
	adaptertest.OtherUser(t, mem)

	h := handlers(d)

	srv, err := core.NewServer(d, nfsSettings(only4), core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, hostClock{}),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	c := client(t, srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0])

	// do sends op as AUTH_SYS uid, 100 the owner and 101 the other principal.
	do := func(uid, op uint32, args []byte) []byte {
		t.Helper()

		call := v40Call(0, op, args)
		call.Cred = nfsclient.AuthSys(uid, uid)

		rep, err := c.Do(within(t), call)
		if err != nil {
			t.Fatal(err)
		}

		return rep.Body
	}

	status := func(b []byte) uint32 { return binary.BigEndian.Uint32(b[replyStatus:]) }

	propose := func(uid uint32, owner, addr string) (id, confirm []byte) {
		t.Helper()

		got := do(uid, opSetClientID, setClientIDArgsOf(owner, addr))
		if status(got) != 0 || len(got) < replyClientID+16 {
			t.Fatalf("SETCLIENTID of %q by uid %d answered %x, want NFS4_OK", owner, uid, got)
		}

		id = bytes.Clone(got[replyClientID : replyClientID+8])
		t.Cleanup(func() { dropHeld(h.Sessions, vfs.ClientID(binary.BigEndian.Uint64(id))) })

		return id, bytes.Clone(got[replyClientID+8 : replyClientID+16])
	}

	confirm := func(uid uint32, id, confirm []byte) uint32 {
		t.Helper()

		return status(do(uid, opSetClientIDCnf, append(bytes.Clone(id), confirm...)))
	}

	id, cnf := propose(100, "wire-client", "127.0.0.1.0.1")

	if st := confirm(101, id, cnf); st != statusInUse {
		t.Fatalf("the confirm from another principal answered %d, want CLID_INUSE", st)
	}

	if st := confirm(100, id, cnf); st != 0 {
		t.Fatalf("the owner's confirm answered %d after another principal's, want NFS4_OK", st)
	}

	// The owner holds no state, so the other principal may take the name
	// (RFC 7530 section 9.1.2); TestNFSv40OtherPrincipalTakesAStatelessNameOverLoopback
	// shows it refused while the owner holds some.
	if taken, _ := propose(101, "wire-client", "127.0.0.1.0.9"); bytes.Equal(taken, id) {
		t.Errorf("another principal's SETCLIENTID of a stateless name was answered the owner's client %x, want a new one", id)
	}

	again, cnf2 := propose(100, "wire-client", "127.0.0.1.0.2")
	if !bytes.Equal(again, id) {
		t.Errorf("the owner asking again was answered client %x, want its own %x", again, id)
	}

	if bytes.Equal(cnf2, cnf) {
		t.Error("the owner's second SETCLIENTID repeated its first confirm, want a new one")
	}

	if st := confirm(100, again, cnf2); st != 0 {
		t.Fatalf("the confirm of the new callback answered %d, want NFS4_OK", st)
	}

	rec, err := mem.Record(t.Context(), mem.Admin(), vfs.ClientID(binary.BigEndian.Uint64(id)))
	if err != nil {
		t.Fatal(err)
	}

	body, err := wire.DecodeClientRec(rec.Adapter)
	if err != nil {
		t.Fatal(err)
	}

	if cb := body.NFS4.Callback; cb == nil || cb.Addr != "127.0.0.1.0.2" {
		t.Errorf("the record's callback is %+v, want the new address 127.0.0.1.0.2", cb)
	}

	idA, cnfA := propose(100, "new-name", "127.0.0.1.0.3")
	idB, cnfB := propose(101, "new-name", "127.0.0.1.0.4")

	if bytes.Equal(idA, idB) {
		t.Errorf("two principals were both answered client %x, want their own", idA)
	}

	if st := confirm(100, idA, cnfA); st != statusStale {
		t.Errorf("the replaced proposal's confirm answered %d, want STALE_CLIENTID", st)
	}

	if st := confirm(101, idB, cnfB); st != 0 {
		t.Errorf("the second principal's confirm answered %d, want NFS4_OK", st)
	}
}
