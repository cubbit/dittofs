package smb_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The states of a lease (MS-SMB2 2.2.13.2.8), the levels of an oplock (2.2.14) and
// the statuses an acknowledgement is refused with (3.3.5.22), written from there.
const (
	cmdOplockBreak = 0x0012

	leaseRead   = 0x1
	leaseHandle = 0x2
	leaseWrite  = 0x4

	oplockNone      = 0x00
	oplockII        = 0x01
	oplockExclusive = 0x08
	oplockLease     = 0xFF

	statusUnsuccessful          = 0xC0000001
	statusRequestNotAccepted    = 0xC00000D0
	statusInvalidOplockProtocol = 0xC00000E3
	statusNetworkNameDeleted    = 0xC00000C9
	statusInvalidDeviceState    = 0xC0000184
)

const allCaching = vfs.GrantRead | vfs.GrantWrite | vfs.GrantHandle

// key is the lease of every test.
var key = vfs.LeaseKey{0: 1, 15: 2}

// leaseBreak is Samba's break of a v2 lease (MS-SMB2 2.2.23.2) but for the lease,
// its epoch and its states, which a test sets.
func leaseBreak(t *testing.T, epoch uint16, from, to byte) []byte {
	b := captured(t, "samba-lease-leasebreak-v2-notification")
	body := b[64:]
	binary.LittleEndian.PutUint16(body[2:], epoch)
	copy(body[8:], key[:])
	body[24], body[28] = from, to
	return b
}

// oplockBreak is Samba's break of an oplock (MS-SMB2 2.2.23.1) but for the session,
// the open and the level.
func oplockBreak(t *testing.T, session uint64, id wire.FileID, level byte) []byte {
	b := captured(t, "samba-lease-oplockbreak-notification")
	binary.LittleEndian.PutUint64(b[40:], session)
	copy(b[64:], oplockAck(id, level))
	return b
}

// leaseAck is the body of a lease's acknowledgement and of its answer (MS-SMB2
// 2.2.24.2, 2.2.25.2).
func leaseAck(state byte) []byte {
	b := make([]byte, 36)
	b[0] = 36
	copy(b[8:], key[:])
	b[24] = state
	return b
}

// oplockAck is leaseAck for an oplock (MS-SMB2 2.2.24.1, 2.2.25.1).
func oplockAck(id wire.FileID, level byte) []byte {
	b := binary.LittleEndian.AppendUint64([]byte{24, 0, level, 0, 0, 0, 0, 0}, id.Persistent)
	return binary.LittleEndian.AppendUint64(b, id.Volatile)
}

// holder is a client that holds a tree of the share.
type holder struct {
	*client
	svc   *memory.Service
	tree  uint32
	call  vfs.Call       // as its session's requests are made
	state protocol.State // its session's
}

// notified is the next message the server sends c, one no request asked for.
func (c *client) notified(t *testing.T) reply {
	t.Helper()
	rs := recv(t, c.Client)
	if len(rs) != 1 || rs[0].ID != ^uint64(0) {
		t.Fatalf("the client was sent %+v, want one notification", rs)
	}
	return rs[0]
}

// lending is a server over d whose callbacks are SMB's own, and what its ECHO is
// given: its session's call and state.
type lending struct {
	svc      *memory.Service
	srv      *core.Server
	handlers *ops.Handlers
	sessions *protocol.Registry
	at       netip.AddrPort
	echoed   chan holder
}

func lend(t *testing.T) *lending {
	t.Helper()
	d, svc := withPassword(t)
	return lendOver(t, d, svc)
}

// lendOver is lend over d, whose service is svc or passes its calls to it.
func lendOver(t *testing.T, d adapter.Deps, svc *memory.Service) *lending {
	t.Helper()
	l := &lending{svc: svc, echoed: make(chan holder, 1)}
	srv, h, sessions := echoServer(t, d, func(_ context.Context, r *core.Request, _ echoRequest) (echoResponse, error) {
		l.echoed <- holder{svc: svc, call: r.Call, state: *r.State.(*protocol.State)}
		return echoResponse{}, nil
	})
	l.srv, l.handlers, l.sessions, l.at = srv, h, sessions, start(t, srv)
	return l
}

// holds is c with a tree of the share, once it is signed in.
func (l *lending) holds(t *testing.T, c *client) *holder {
	t.Helper()
	if r := c.echoes(t, c.Signer); r.Status != 0 {
		t.Fatalf("an ECHO was answered %+v, want a success", r)
	}
	h := <-l.echoed
	h.client, h.tree = c, c.connects(t, l.svc.Store.Share.Name)
	return &h
}

// on is a request on the client's tree.
func (h *holder) on(cmd uint16, body ...byte) smbclient.Request {
	r := h.Request(cmd, body...)
	r.Tree = h.tree
	return r
}

// cancel is the CANCEL of r, which takes no message ID of its own.
func (h *holder) cancel(r smbclient.Request) []byte {
	return h.Encode(smbclient.Request{Command: cmdCancel, ID: r.ID, Session: r.Session, Tree: r.Tree, Body: empty})
}

// sends sends rs, each in a record of its own.
func (h *holder) sends(t *testing.T, rs ...smbclient.Request) {
	t.Helper()
	var msgs [][]byte
	for _, r := range rs {
		msgs = append(msgs, h.Encode(r))
	}
	send(t, h.Client, msgs...)
}

// file makes a file in the share and returns its handle.
func file(t *testing.T, svc *memory.Service) vfs.Handle {
	t.Helper()
	f, err := svc.Create(t.Context(), svc.Admin(), svc.Store.Root, []byte("f"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o644)})
	if err != nil {
		t.Fatal(err)
	}
	return f.Handle
}

// opens opens f as call for access, with the caching want under lease, and returns
// what it was granted.
func opens(t *testing.T, svc *memory.Service, call vfs.Call, f vfs.Handle, lease vfs.LeaseKey, epoch *uint16, want vfs.GrantKind) vfs.OpenResult {
	t.Helper()
	res, err := svc.Open(t.Context(), call, vfs.OpenRequest{
		H: f, Disposition: vfs.OpenExisting, Access: vfs.ReadData | vfs.WriteData, Want: want, Lease: lease, Epoch: epoch,
	})
	if err != nil || res.Grant == nil || res.Grant.Kind != want {
		t.Fatalf("the open was granted %+v, %v; want caching %v", res.Grant, err, want)
	}
	return res
}

// oplocked is f open in the holder's session, under an oplock of kind, and the
// FileId its client was told.
func (h *holder) oplocked(t *testing.T, f vfs.Handle, kind vfs.GrantKind) (vfs.CachingGrant, wire.FileID) {
	t.Helper()
	res := opens(t, h.svc, h.call, f, vfs.LeaseKey{}, nil, kind)
	return *res.Grant, h.told(t, res)
}

// leased is f open in the holder's session under the lease key, granted kind.
func (h *holder) leased(t *testing.T, f vfs.Handle, kind vfs.GrantKind) {
	t.Helper()
	epoch := uint16(1)
	h.told(t, opens(t, h.svc, h.call, f, key, &epoch, kind))
}

// told enters an open in the holder's table, as the reply that names it does.
func (h *holder) told(t *testing.T, res vfs.OpenResult) wire.FileID {
	t.Helper()
	open := protocol.Open{Tree: h.tree, Ref: res.Ref, Lease: res.Grant.Key}
	if open.Lease == (vfs.LeaseKey{}) {
		open.Oplock = res.Grant.ID
	}
	id, err := h.state.Files.Add(open)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// elsewhere is another machine's call, which opens files of its own.
func elsewhere(t *testing.T, svc *memory.Service) vfs.Call {
	t.Helper()
	c := svc.Admin()
	id, _, err := svc.Connect(t.Context(), c, vfs.ClientInfo{Protocol: vfs.ProtocolSMB, Name: []byte("another machine"), Recovery: vfs.RecoverReconnect}, &vfstest.Callbacks{})
	if err != nil {
		t.Fatal(err)
	}
	c.Caps, c.Client, c.Session = vfs.SMBCaps, id, vfs.SessionRef{ID: 1 << 40}
	return c
}

// wants opens f as c for access: nil where it is granted, and a delay while a break
// is in flight that it waits for.
func wants(t *testing.T, svc *memory.Service, c vfs.Call, f vfs.Handle, access vfs.Access) error {
	t.Helper()
	res, err := svc.Open(t.Context(), c, vfs.OpenRequest{H: f, Disposition: vfs.OpenExisting, Access: access})
	if err == nil {
		_, err = svc.Close(t.Context(), c, res.Ref, vfs.Seqs{})
	}
	return err
}

// delayed is wants, which must wait for a break.
func delayed(t *testing.T, svc *memory.Service, c vfs.Call, f vfs.Handle, access vfs.Access) {
	t.Helper()
	var d *vfs.Delay
	if err := wants(t, svc, c, f, access); !errors.As(err, &d) || d.Cause != vfs.DelayRecall {
		t.Fatalf("another machine's open was answered %v, want a wait for a break", err)
	}
}

// A lease another machine's open conflicts with is broken on the wire, in the bytes
// Samba sends: under no session, message or tree, neither signed nor encrypted,
// also where the session encrypts everything. Its acknowledgement is answered what
// it says and lets the open through. Catches a break nobody sends, which costs the
// other machine 35 seconds, one a client drops, or drops its connection for, and an
// epoch a v2 lease's client takes for an old one.
func TestALeaseIsBroken(t *testing.T) {
	for name, tc := range map[string]struct {
		seal bool
		v2   bool
		sent uint16
	}{
		"a v2 lease on a session that signs":    {false, true, 7}, // asked with 5, granted with 6
		"a v1 lease on a session that encrypts": {true, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			d, svc := withPassword(t)
			_, a := serve(t, d)
			f, other := file(t, svc), elsewhere(t, svc)
			c := adminOn(t, a)
			c.Seal = tc.seal
			tree := c.connects(t, svc.Store.Share.Name)
			const all = leaseRead | leaseHandle | leaseWrite
			if state := c.leases(t, tree, readData|writeData, all, tc.v2); state != all {
				t.Fatalf("the lease was granted %#x, want all it asked", state)
			}

			delayed(t, svc, other, f, vfs.ReadData)
			if r, want := c.notified(t), leaseBreak(t, tc.sent, leaseRead|leaseHandle|leaseWrite, leaseRead|leaseHandle); r.Sealed || !bytes.Equal(r.Raw, want) {
				t.Fatalf("the break is, encrypted %t,\n% x, want it in the clear,\n% x", r.Sealed, r.Raw, want)
			}
			ack := leaseAck(leaseRead | leaseHandle)
			if r := c.asks(t, cmdOplockBreak, tree, ack); r.Status != 0 || !bytes.Equal(r.Body, ack) || r.Sealed != tc.seal || !tc.seal && !c.Signed(r) {
				t.Errorf("the acknowledgement was answered %+v, want a success of its own bytes, protected as it was", r)
			}
			if err := wants(t, svc, other, f, vfs.ReadData); err != nil {
				t.Errorf("the other machine's open after it: %v", err)
			}
		})
	}
}

// An oplock's break names the open's FileId and session, and the level the oplock
// falls to. Catches a break under no session, which its client drops, and one level
// for every conflict.
func TestAnOplockIsBroken(t *testing.T) {
	for name, tc := range map[string]struct {
		kind   vfs.GrantKind
		access vfs.Access
		level  byte
	}{
		"exclusive, by a reader": {vfs.GrantRead | vfs.GrantWrite, vfs.ReadData, oplockII},
		"exclusive, by a writer": {vfs.GrantRead | vfs.GrantWrite, vfs.WriteData, oplockNone},
		"batch, by a reader":     {allCaching, vfs.ReadData, oplockII},
	} {
		t.Run(name, func(t *testing.T) {
			l := lend(t)
			f, other := file(t, l.svc), elsewhere(t, l.svc)
			h := l.holds(t, adminOn(t, l.at))
			_, id := h.oplocked(t, f, tc.kind)
			delayed(t, l.svc, other, f, tc.access)
			if r, want := h.notified(t), oplockBreak(t, h.ID, id, tc.level); !bytes.Equal(r.Raw, want) {
				t.Fatalf("the break is\n% x, want\n% x", r.Raw, want)
			}
			ack := oplockAck(id, tc.level)
			if r := h.asks(t, cmdOplockBreak, h.tree, ack); r.Status != 0 || !bytes.Equal(r.Body, ack) || !h.Signed(r) {
				t.Errorf("the acknowledgement was answered %+v, want a signed success of its own bytes", r)
			}
			if err := wants(t, l.svc, other, f, tc.access); err != nil {
				t.Errorf("the other machine's open after it: %v", err)
			}
		})
	}
}

// A break that takes read caching alone asks for no acknowledgement, and none is
// taken (MS-SMB2 3.3.4.7). Catches a client made to answer what nobody waits for.
func TestABreakOfReadCachingWaitsForNothing(t *testing.T) {
	l := lend(t)
	f, other := file(t, l.svc), elsewhere(t, l.svc)
	h := l.holds(t, adminOn(t, l.at))
	h.leased(t, f, vfs.GrantRead)
	if err := wants(t, l.svc, other, f, vfs.WriteData); err != nil {
		t.Fatalf("an open against read caching: %v", err)
	}
	want := leaseBreak(t, 3, leaseRead, 0)        // the grant raised the epoch, and the break does again
	binary.LittleEndian.PutUint32(want[64+4:], 0) // Flags: no acknowledgement
	if r := h.notified(t); !bytes.Equal(r.Raw, want) {
		t.Fatalf("the break is\n% x, want\n% x", r.Raw, want)
	}
	if r := h.asks(t, cmdOplockBreak, h.tree, leaseAck(0)); r.Status != statusUnsuccessful {
		t.Errorf("its acknowledgement was answered %#x, want %#x", r.Status, uint32(statusUnsuccessful))
	}
}

// The break of an oplock or a lease whose CREATE is not answered is not sent, with no
// error, so the service asks again. Catches a break under a FileId or a key the client
// does not know, which it drops and goes on caching, and an error, after which the
// service asks that session no more.
func TestABreakWaitsForItsCreate(t *testing.T) {
	for name, key := range map[string]vfs.LeaseKey{"an oplock's": {}, "a lease's": key} {
		t.Run(name, func(t *testing.T) {
			l := lend(t)
			h := l.holds(t, adminOn(t, l.at))
			var epoch *uint16
			if key != (vfs.LeaseKey{}) {
				epoch = new(uint16)
			}
			res := opens(t, l.svc, h.call, file(t, l.svc), key, epoch, vfs.GrantRead|vfs.GrantWrite)
			if sent, err := l.sessions.Break(h.call.Session, nil, *res.Grant, vfs.GrantRead); sent || err != nil {
				t.Fatalf("the break of an open the client was told nothing of: sent %t, %v; want neither", sent, err)
			}
			id := h.told(t, res)
			if sent, err := l.sessions.Break(h.call.Session, nil, *res.Grant, vfs.GrantRead); !sent || err != nil {
				t.Fatalf("the break once the client was told: sent %t, %v", sent, err)
			}
			want := oplockBreak(t, h.ID, id, oplockII)
			if key != (vfs.LeaseKey{}) {
				want = leaseBreak(t, 1, leaseRead|leaseWrite, leaseRead)
			}
			if r := h.notified(t); !bytes.Equal(r.Raw, want) {
				t.Errorf("the break is\n% x, want\n% x", r.Raw, want)
			}
		})
	}
}

// A break goes on the session the service names, and is an error where that one has
// ended or is of an earlier epoch. Where it names none, one session of the machine
// signed in now as an opener gets it, and with none nobody does, which is no error.
// Catches a break sent to another user or another machine, and one lost with a session
// that has ended taken for sent.
func TestABreakGoesToAnOpener(t *testing.T) {
	l := lend(t)
	user := adminOn(t, l.at)
	h := l.holds(t, user)
	h.leased(t, file(t, l.svc), allCaching)
	admin, other := l.svc.Store.Admin.Principal, adaptertest.OtherUser(t, l.svc).Identity.Evidence.Principal
	g := vfs.CachingGrant{Client: h.call.Client, Kind: allCaching, Key: key}
	foreign := g
	foreign.Client++
	earlier := h.call.Session
	earlier.NodeEpoch--
	for _, tc := range []struct {
		name    string
		at      vfs.SessionRef
		openers []vfs.Principal
		g       vfs.CachingGrant
		sent    bool
		err     bool
	}{
		{"an opener's session", vfs.SessionRef{}, []vfs.Principal{other, admin}, g, true, false},
		{"no session of the opener's", vfs.SessionRef{}, []vfs.Principal{other}, g, false, false},
		{"another machine", vfs.SessionRef{}, []vfs.Principal{admin}, foreign, false, false},
		{"the session named", h.call.Session, nil, g, true, false},
		{"one of an earlier epoch", earlier, nil, g, false, true},
		{"one that never was", vfs.SessionRef{NodeEpoch: nodeEpoch, ID: 1 << 40}, nil, g, false, true},
	} {
		if sent, err := l.sessions.Break(tc.at, tc.openers, tc.g, vfs.GrantRead); sent != tc.sent || (err != nil) != tc.err {
			t.Errorf("%s: sent %t, %v; want %t, an error %t", tc.name, sent, err, tc.sent, tc.err)
		}
		if tc.sent {
			h.notified(t)
		}
	}
	if r := user.sends(t, cmdLogoff, user.Signer); r.Status != 0 { // which nothing came before
		t.Fatalf("a LOGOFF was answered %+v", r)
	}
	if sent, err := l.sessions.Break(h.call.Session, nil, g, vfs.GrantRead); sent || err == nil {
		t.Errorf("the break of a session that has ended: sent %t, %v; want an error", sent, err)
	}
}

// What a lease's acknowledgement is refused, and that a refused one leaves the break
// to be acknowledged again (MS-SMB2 3.3.5.22.2). Catches write caching kept past a
// break, a break ended by whoever sends its key, and one that a refusal ends, so that
// its client is cut off.
func TestALeasesAcknowledgement(t *testing.T) {
	l := lend(t)
	f, other := file(t, l.svc), elsewhere(t, l.svc)
	h := l.holds(t, adminOn(t, l.at))
	acks := func(name string, c *client, tree uint32, state byte, want uint32) {
		t.Helper()
		if r := c.asks(t, cmdOplockBreak, tree, leaseAck(state)); r.Status != want {
			t.Errorf("%s is answered %#x, want %#x", name, r.Status, want)
		}
	}
	h.leased(t, f, allCaching)
	acks("an acknowledgement of no break", h.client, h.tree, leaseRead, statusUnsuccessful)

	stranger := adminOn(t, l.at)
	hers := stranger.connects(t, l.svc.Store.Share.Name)
	alice := adaptertest.OtherUser(t, l.svc).Identity.Evidence.Principal
	stranger.proves(t, l.sessions, func(e *vfs.Evidence) { e.Principal = alice })

	delayed(t, l.svc, other, f, vfs.ReadData)
	h.notified(t)
	acks("another user's, on a connection of its own", stranger, hers, leaseRead|leaseHandle, statusFileClosed)
	acks("one that keeps write caching", h.client, h.tree, leaseRead|leaseHandle|leaseWrite, statusRequestNotAccepted)
	acks("one with a state MS-SMB2 does not define", h.client, h.tree, leaseRead|0x8, statusRequestNotAccepted)
	if err := wants(t, l.svc, other, f, vfs.ReadData); err == nil {
		t.Error("a refused acknowledgement let the other machine's open through")
	}
	acks("one that keeps less than it may", h.client, h.tree, leaseRead, 0)
	if h.state.LeaseBreak(key) != nil {
		t.Error("the break is kept once it is acknowledged")
	}
	acks("a second one", h.client, h.tree, leaseRead, statusUnsuccessful)
	if err := wants(t, l.svc, other, f, vfs.ReadData); err != nil {
		t.Errorf("the other machine's open after the break: %v", err)
	}
}

// Any session of the connection the break was sent on acknowledges it, since the
// users of a machine share the connection and nothing says whose cache let go, and so
// does one whose sign-in has expired. Catches a client that is cut off for answering
// as its other user.
func TestABreakIsAcknowledgedByTheConnection(t *testing.T) {
	for name, tc := range map[string]func(t *testing.T, l *lending, h *holder){
		"by its other user": func(t *testing.T, l *lending, h *holder) {
			alice := adaptertest.OtherUser(t, l.svc).Identity.Evidence.Principal
			h.again()
			if r := h.signsIn(t, wrapped(bare())); r.Status != 0 {
				t.Fatalf("the second sign-in was answered %+v", r)
			}
			h.proves(t, l.sessions, func(e *vfs.Evidence) { e.Principal = alice })
			h.tree = h.connects(t, l.svc.Store.Share.Name)
		},
		"by its user, whose sign-in expired": func(t *testing.T, l *lending, h *holder) {
			h.proves(t, l.sessions, until(time.Now().Add(-time.Minute)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := lend(t)
			l.svc.OpenToEveryone(t)
			f, other := file(t, l.svc), elsewhere(t, l.svc)
			h := l.holds(t, adminOn(t, l.at))
			h.leased(t, f, allCaching)
			delayed(t, l.svc, other, f, vfs.ReadData)
			h.notified(t)
			tc(t, l, h)
			if r := h.asks(t, cmdOplockBreak, h.tree, leaseAck(leaseRead)); r.Status != 0 {
				t.Fatalf("the acknowledgement was answered %#x, want a success", r.Status)
			}
			if err := wants(t, l.svc, other, f, vfs.ReadData); err != nil {
				t.Errorf("the other machine's open after it: %v", err)
			}
		})
	}
}

// An acknowledgement finds no break in flight once the service has ended it, here with
// the client's record. Catches a client told that it keeps caching it has lost.
func TestALateAcknowledgement(t *testing.T) {
	l := lend(t)
	f, other := file(t, l.svc), elsewhere(t, l.svc)
	h := l.holds(t, adminOn(t, l.at))
	h.leased(t, f, allCaching)
	delayed(t, l.svc, other, f, vfs.ReadData)
	h.notified(t)
	l.svc.Revoke(t, h.call.Client)
	for range 2 {
		if r := h.asks(t, cmdOplockBreak, h.tree, leaseAck(leaseRead)); r.Status != statusUnsuccessful {
			t.Errorf("the acknowledgement was answered %#x, want %#x", r.Status, uint32(statusUnsuccessful))
		}
	}
}

// What an oplock's acknowledgement is refused (MS-SMB2 3.3.5.22.1): a level the break
// did not offer ends the oplock at none, and a FileId of no open ends nothing. Catches
// an oplock left in its break by a client that answers once, and a lease's status
// answered for an oplock.
func TestAnOplocksAcknowledgement(t *testing.T) {
	for name, tc := range map[string]struct {
		level byte
		want  uint32
	}{
		"Level II, all the break left":    {oplockII, 0},
		"none, less than it left":         {oplockNone, 0},
		"exclusive, which the break took": {oplockExclusive, statusInvalidOplockProtocol},
		"a level MS-SMB2 does not define": {0x40, statusInvalidOplockProtocol},
		"a lease's, which is no oplock's": {oplockLease, statusInvalidParameter},
	} {
		t.Run(name, func(t *testing.T) {
			l := lend(t)
			f, other := file(t, l.svc), elsewhere(t, l.svc)
			h := l.holds(t, adminOn(t, l.at))
			_, id := h.oplocked(t, f, vfs.GrantRead|vfs.GrantWrite)
			acks := func(name string, id wire.FileID, level byte, want uint32) {
				t.Helper()
				if r := h.asks(t, cmdOplockBreak, h.tree, oplockAck(id, level)); r.Status != want {
					t.Errorf("%s is answered %#x, want %#x", name, r.Status, want)
				}
			}
			acks("an acknowledgement of no break", id, oplockII, statusInvalidDeviceState)
			delayed(t, l.svc, other, f, vfs.ReadData)
			h.notified(t)
			acks("one of no open", wire.FileID{Persistent: id.Persistent, Volatile: id.Volatile + 1}, oplockII, statusFileClosed)
			acks("one of the volatile half alone", wire.FileID{Persistent: id.Persistent + 1, Volatile: id.Volatile}, oplockII, statusFileClosed)
			acks(name, id, tc.level, tc.want)
			if h.state.OplockBreak(id) != nil {
				t.Error("the break is kept once its oplock has ended or is acknowledged")
			}
			acks("a second one", id, oplockII, statusInvalidDeviceState)
			if err := wants(t, l.svc, other, f, vfs.ReadData); err != nil {
				t.Errorf("the other machine's open after the break: %v", err)
			}
		})
	}
}

// The end of a client's state on a share ends the share's trees in each of its
// sessions, with the FileIds of their opens, and nothing else: no other share's, no
// other machine's, and none for state that ends another way. Where a continuously
// available share moved, the connections that hold a tree of it are closed instead.
// Catches a client left with a drive that answers nothing, one whose other drives go
// too, and one that never looks for where its share went.
func TestAShareThatIsGoneEndsItsTrees(t *testing.T) {
	revoked := func(l *lending, of vfs.ClientID, why vfs.RevokeReason, moved bool) {
		smb.NewCallbacks(l.sessions, l.handlers).Revoked(t.Context(), vfs.Revocation{
			Client: of, Share: l.svc.Store.Share.ID, Reason: why, Moved: moved,
		})
	}
	for name, tc := range map[string]struct {
		available, moved bool
		reason           vfs.RevokeReason
		other            bool // another client's
		ended, closed    bool
	}{
		"removed":                           {reason: vfs.RevokedShare, ended: true},
		"removed, continuously available":   {available: true, reason: vfs.RevokedShare, ended: true},
		"moved":                             {moved: true, reason: vfs.RevokedShare, ended: true},
		"moved, continuously available":     {available: true, moved: true, reason: vfs.RevokedShare, closed: true},
		"another machine's":                 {reason: vfs.RevokedShare, other: true},
		"a client an administrator revoked": {reason: vfs.RevokedByAdmin},
	} {
		t.Run(name, func(t *testing.T) {
			l := lend(t)
			if tc.available {
				l.svc.SMBFlags(t, l.svc.Store.Share.ID, vfs.SMBContinuouslyAvailable)
			}
			l.svc.AddShare(t, "kept", "/kept")
			f := file(t, l.svc)
			first, second := l.holds(t, adminOn(t, l.at)), l.holds(t, adminOn(t, l.at))
			kept := first.connects(t, "kept")
			_, id := first.oplocked(t, f, vfs.GrantRead|vfs.GrantWrite)
			client := first.call.Client
			if tc.other {
				client++
			}
			revoked(l, client, tc.reason, tc.moved)
			if tc.closed {
				for _, h := range []*holder{first, second} {
					if err := closed(h.Client); err != nil {
						t.Errorf("a connection with a tree of the share: %v", err)
					}
				}
				return
			}
			if _, open := first.state.Files.Get(first.tree, id); open == tc.ended {
				t.Errorf("the open of the share still has its FileId: %t, want %t", open, !tc.ended)
			}
			want := uint32(0)
			if tc.ended {
				want = statusNetworkNameDeleted
			}
			for _, h := range []*holder{first, second} {
				if r := h.asks(t, cmdTreeDisconnect, h.tree, empty); r.Status != want {
					t.Errorf("a request on a tree of the share is answered %#x, want %#x", r.Status, want)
				}
			}
			if r := first.asks(t, cmdTreeDisconnect, kept, empty); r.Status != 0 {
				t.Errorf("a request on another share's tree is answered %#x, want a success", r.Status)
			}
		})
	}
}
