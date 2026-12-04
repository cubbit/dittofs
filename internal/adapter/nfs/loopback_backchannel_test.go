package nfs

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

const (
	flagConnBackChan = 0x2 // CREATE_SESSION4_FLAG_CONN_BACK_CHAN
	flavourNone      = 0   // AUTH_NONE
	flavourSys       = 1   // AUTH_SYS
)

// backNode serves the node's own tables over a memory service wrapped in
// faults, as endingNode does, on the clock clk where it is set and with the
// idle timeout idle where it is set, and answers the faults, the node's
// sessions and the address to dial.
func backNode(
	t *testing.T, clk protocol.Clock, idle time.Duration,
) (*vfstest.FaultService, *protocol.Sessions, netip.AddrPort) {
	t.Helper()

	d := leakChecked(t)
	faults := vfstest.Faults(d.VFS)
	d.VFS = faults

	h := handlers(d)

	if clk == nil {
		clk = hostClock{}
	} else {
		h.Sessions = protocol.NewSessions(d.Budgets, clk, rand.Reader)
		h.Callbacks = newCallbacks(h.Sessions, h.Owners)
	}

	s := nfsSettings(only4)
	if idle > 0 {
		s.IdleTimeout = idle
	}

	srv, err := core.NewServer(d, s, core.Listener{
		Services: []string{"nfs"},
		Network:  "tcp",
		Protocol: protocol.New(tables(d, h), d.Budgets, h.Sessions, clk),
	})
	if err != nil {
		t.Fatal(err)
	}

	start(t, srv)

	return faults, h.Sessions, serving(t, srv)
}

// backSessionCall is createSessionCall asking the connection it comes on to
// be bound to the back channel too, with slots back slots and one callback
// under flavour, whose body is cred.
func backSessionCall(
	uid uint32, cl uint64, seq, slots, flavour uint32, cred []byte,
) nfsclient.Call {
	args := binary.BigEndian.AppendUint64(nil, cl)
	args = append(args, words(seq, flagConnBackChan)...)
	args = append(args, words(0, 1<<20, 1<<20, 4096, 8, 1, 0)...) // the fore channel
	args = append(args, words(0, 4096, 4096, 0, 2, slots, 0)...)  // the back channel
	args = append(args, words(cbProgram, 1, flavour)...)          // one callback
	args = append(args, cred...)

	return nfsclient.Call{
		Prog: progNFS,
		Vers: 4,
		Proc: 1,
		Cred: nfsclient.AuthSys(uid, uid),
		Args: append(words(0, 1, 1, opCreateSession), args...),
	}
}

// backSession makes the client of uid and its session over c, the session's
// back channel bound to c with slots slots and one callback under flavour and
// cred, and answers the session as the node holds it, ended with the test.
func backSession(
	t *testing.T, c *nfsclient.Client, reg *protocol.Sessions,
	uid, slots, flavour uint32, cred []byte,
) *protocol.Session {
	t.Helper()

	rep, err := c.Do(within(t), exchangeIDCall(t, uid))
	if err != nil {
		t.Fatal(err)
	}

	cl := binary.BigEndian.Uint64(rep.Body[replyClientID:])
	seq := binary.BigEndian.Uint32(rep.Body[replySeqID:])

	rep, err = c.Do(within(t), backSessionCall(uid, cl, seq, slots, flavour, cred))
	if err != nil {
		t.Fatal(err)
	}

	if len(rep.Body) != createReplyLen {
		t.Fatalf("CREATE_SESSION answered %x, want %d bytes", rep.Body, createReplyLen)
	}

	sess, ok := reg.Get(protocol.SessionID(rep.Body[replySession : replySession+16]))
	if !ok {
		t.Fatal("the node holds no session of the CREATE_SESSION answered")
	}

	t.Cleanup(func() {
		reg.EndClient(sess.Client)
	})

	return sess
}

// A session's end releases the hold its back channel kept on its connection,
// so the connection closes at its idle deadline as any other: ended by
// DESTROY_SESSION, and by the end of the client's lease. core's clock is set
// only from core's own tests, so the idle deadline passes in real time: the
// connection's close is the event the test waits on, its read's deadline the
// bound (RFC 20 section 4.7).
func TestASessionsEndReleasesItsBackChannelsConnection(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, c *nfsclient.Client, reg *protocol.Sessions, sess *protocol.Session)
	}{
		{
			"DESTROY_SESSION",
			func(t *testing.T, c *nfsclient.Client, _ *protocol.Sessions, sess *protocol.Session) {
				wantCompound(t, "DESTROY_SESSION", c, loneCall(opDestroySession, sess.ID[:]), 0, 1)
			},
		},
		{
			"lease end",
			func(
				t *testing.T, _ *nfsclient.Client, reg *protocol.Sessions, sess *protocol.Session,
			) {
				reg.EndClient(sess.Client)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, reg, addr := backNode(t, nil, time.Second)
			a := client(t, addr)
			sess := backSession(t, a, reg, plainUID, 1, flavourNone, nil)

			tc.end(t, a, reg, sess)

			if _, err := a.Read(within(t)); !errors.Is(err, io.EOF) {
				t.Errorf("after the session's end the read answered %v, want the close", err)
			}
		})
	}
}
