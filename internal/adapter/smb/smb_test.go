package smb_test

//go:generate go run ./wire/gen -o codec_gen_test.go smb_test.go

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb"
	"github.com/cubbit/dittofs/internal/adapter/smb/ops"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// Command codes (MS-SMB2 2.2.1.2), flags (MS-SMB2 2.2.1.1) and statuses
// (MS-ERREF 2.3.1), written from the specifications, not taken from wire, so
// a value read wrong there fails here.
const (
	cmdNegotiate           = 0x0000
	cmdTreeConnect         = 0x0003
	cmdTreeDisconnect      = 0x0004
	cmdCancel              = 0x000C
	cmdEcho                = 0x000D
	cmdUnserved            = 0x0011 // SET_INFO, a command the table has no row for yet
	flagServerToRedir      = 0x00000001
	flagAsyncCommand       = 0x00000002
	flagRelated            = 0x00000004
	statusInvalidParameter = 0xC000000D
	statusNotSupported     = 0xC00000BB
	statusInternalError    = 0xC00000E5
	statusSessionDeleted   = 0xC0000203 // STATUS_USER_SESSION_DELETED
)

// errorBody is the ERROR response's body a status alone carries: its
// StructureSize of 9, ErrorContextCount, Reserved, a ByteCount of 0 and one
// byte of ErrorData (MS-SMB2 2.2.2).
var errorBody = []byte{9, 0, 0, 0, 0, 0, 0, 0, 0}

// connectionRoom is newDeps's connection-state budget.
const connectionRoom = 4 << 20

// newDeps is the adapter's dependencies: the filesystem over memory and real
// budgets, the receive budget wide enough for a record past the cap, so the
// framer alone refuses one.
func newDeps(t *testing.T) adapter.Deps {
	return adapter.Deps{VFS: memory.New(t), Budgets: newBudgets()}
}

func newBudgets() *resources.Budgets {
	return &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 16<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", connectionRoom),
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(1024),
	}
}

// loopback is SMB's default settings on 127.0.0.1, at a port the system
// picks.
func loopback() settings.SMB {
	s := settings.DefaultSMB()
	s.Addrs = []netip.Addr{netip.MustParseAddr("127.0.0.1")}
	s.Port = 0
	return s
}

// serve builds the adapter with smb.New over d, on loopback's settings, and
// starts it; it returns the server and its one address.
func serve(t *testing.T, d adapter.Deps) (*core.Server, netip.AddrPort) {
	t.Helper()
	srv, err := smb.New(d, loopback())
	if err != nil {
		t.Fatal(err)
	}
	return srv, start(t, srv)
}

// start starts srv and returns its one smb address over TCP. srv stops at
// the test's end, before the leak check reads what is still open.
func start(t *testing.T, srv *core.Server) netip.AddrPort {
	t.Helper()
	if err := srv.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	as := srv.Addrs()[adapter.Socket{Service: "smb", Network: "tcp"}]
	if len(as) != 1 {
		t.Fatalf("Addrs reports smb over tcp at %v, want one address", as)
	}
	return as[0]
}

// dial connects to a.
func dial(t *testing.T, a netip.AddrPort) *smbclient.Client {
	t.Helper()
	c, err := smbclient.Dial(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// patience bounds each read, well short of the settings' handshake and read
// timeouts, 30 s each: a read that meets it is of a server that kept the connection
// and sent nothing, never of one that either timeout closed.
const patience = 10 * time.Second

// ready is a new connection to a that has negotiated 3.1.1 under message ID 0,
// which every other command needs: the client holds credits credits, the message
// IDs from 1 on.
func ready(t *testing.T, a netip.AddrPort, credits uint16) *smbclient.Client {
	t.Helper()
	msg := captured(t, "samba-session-negotiate311-request")
	binary.LittleEndian.PutUint16(msg[14:], credits)
	c := dial(t, a)
	negotiated(t, c, msg)
	return c
}

// request is an SMB2 request in the sync form, then body, whose NextCommand is next.
// It asks for 8 credits, so a reply that echoes the ask is told from one that
// grants 1.
func request(cmd uint16, flags, next uint32, id uint64, body ...byte) []byte {
	b := smbclient.Encode(smbclient.Request{Command: cmd, Flags: flags, Charge: 1, Credits: 8, ID: id, Body: body})
	binary.LittleEndian.PutUint32(b[20:], next)
	return b
}

// send writes each of msgs to c in a record of its own.
func send(t *testing.T, c *smbclient.Client, msgs ...[]byte) {
	t.Helper()
	if err := c.Send(msgs...); err != nil {
		t.Fatal(err)
	}
}

// reply is one message a test reads from the server.
type reply = smbclient.Message

// recv reads one record from c and returns the replies in it.
func recv(t *testing.T, c *smbclient.Client) []reply {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	rs, err := c.Read(ctx)
	if err != nil {
		t.Fatalf("%v; a message ID not granted, or taken before, closes the connection, and a CANCEL takes none", err)
	}
	return rs
}

// closed is nil when c's server closed it with nothing sent: a read meets the
// stream's end before a byte.
func closed(c *smbclient.Client) error {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	if rs, err := c.Read(ctx); !errors.Is(err, io.EOF) {
		return fmt.Errorf("read %+v, %v; want the end of the stream", rs, err)
	}
	return nil
}

// With Port 0, Start binds smb over TCP alone, at 127.0.0.1 on a port the
// system picked, neither the well-known 445 nor the default 12445.
func TestPortZeroBindsAPortTheSystemPicks(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	srv, a := serve(t, d)
	if got := srv.Addrs(); len(got) != 1 || a.Addr() != netip.MustParseAddr("127.0.0.1") || a.Port() == 0 || a.Port() == 445 || a.Port() == 12445 {
		t.Errorf("Addrs after Start = %v; want smb over tcp alone, at 127.0.0.1 on a port the system picked", got)
	}
}

// A command the table lacks is answered STATUS_NOT_SUPPORTED
// under its own message ID, in a record whose Direct TCP header states its
// length: the reply's header, granting the credits it asks and flagged a
// response, then the ERROR response's body. The credits are the next message
// IDs, which the client may use in any order.
func TestAnUnservedCommandIsNotSupported(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	c := ready(t, a, 8)
	for _, id := range []uint64{1, 8, 2} {
		send(t, c, request(cmdUnserved, 0, 0, id))
		rs := recv(t, c)
		if len(rs) != 1 {
			t.Fatalf("message ID %d was answered %d replies, want 1", id, len(rs))
		}
		r := rs[0]
		if r.Status != statusNotSupported || r.ID != id || r.Credits != 8 || r.Flags&flagServerToRedir == 0 || string(r.Body) != string(errorBody) {
			t.Errorf("the reply: status %#x, message ID %d, %d credits, flags %#x, body % x; want %#x, %d, 8, SERVER_TO_REDIR set, % x",
				r.Status, r.ID, r.Credits, r.Flags, r.Body, statusNotSupported, id, errorBody)
		}
	}
}

// A TREE_CONNECT or a TREE_DISCONNECT on a connection with no session is
// STATUS_USER_SESSION_DELETED (MS-SMB2 3.3.5.2.9), at the lowest dialect and
// the highest, and reaches no handler.
func TestATreeNeedsASession(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	path := []byte("\\\x00\\\x00s\x00\\\x00x\x00")
	connect := append([]byte{9, 0, 0, 0, 72, 0, byte(len(path)), 0}, path...)
	for _, negotiate := range []string{"samba-session-negotiate210-request", "samba-session-negotiate311-request"} {
		c := dial(t, a)
		negotiated(t, c, captured(t, negotiate))
		for i, msg := range [][]byte{
			request(cmdTreeConnect, 0, 0, 1, connect...),
			request(cmdTreeDisconnect, 0, 0, 2, 4, 0, 0, 0),
		} {
			send(t, c, msg)
			if rs := recv(t, c); len(rs) != 1 || rs[0].ID != uint64(i+1) || rs[0].Status != statusSessionDeleted {
				t.Errorf("after %s, command %d is answered %+v; want %#x", negotiate, i+1, rs, statusSessionDeleted)
			}
		}
	}
}

// A header whose StructureSize is 65 is answered STATUS_INVALID_PARAMETER,
// and the connection stays: a command after it is answered.
func TestAMalformedHeaderIsAnsweredAndTheConnectionKept(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	c := ready(t, a, 1)
	bad := request(cmdUnserved, 0, 0, 1)
	binary.LittleEndian.PutUint16(bad[4:], 65) // StructureSize
	send(t, c, bad)
	if rs := recv(t, c); len(rs) != 1 || rs[0].Status != statusInvalidParameter || rs[0].ID != 1 {
		t.Fatalf("a header whose StructureSize is 65 was answered %+v, want STATUS_INVALID_PARAMETER under message ID 1", rs)
	}
	send(t, c, request(cmdUnserved, 0, 0, 2))
	if rs := recv(t, c); len(rs) != 1 || rs[0].Status != statusNotSupported || rs[0].ID != 2 {
		t.Errorf("a command after the malformed header was answered %+v, want STATUS_NOT_SUPPORTED under message ID 2", rs)
	}
}

// A CANCEL, sync and then async, is answered nothing, whatever message ID it
// carries, and the connection stays: the next record read is the reply to a command sent after them,
// and nothing follows it (MS-SMB2 3.3.5.16). The check after Stop, that the
// connection closes with nothing after that reply, is what catches an
// answered CANCEL: replies need not come back in their requests' order, and
// a CANCEL's mostly comes after the other's, so the first record's check
// alone passes such a server in most runs.
func TestACancelIsAnsweredNothing(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	srv, a := serve(t, d)
	c := ready(t, a, 1)
	async := request(cmdCancel, flagAsyncCommand, 0, 600)
	binary.LittleEndian.PutUint64(async[32:], 9) // AsyncId, in the async form's place of Reserved and TreeId
	send(t, c, request(cmdCancel, 0, 0, 5), async, request(cmdUnserved, 0, 0, 1))
	if rs := recv(t, c); len(rs) != 1 || rs[0].Status != statusNotSupported || rs[0].ID != 1 {
		t.Fatalf("the first record read after two CANCELs and a command holds %+v, want the command's STATUS_NOT_SUPPORTED under message ID 1 alone", rs)
	}
	// Stop drains: it returns once the CANCELs, read before the command,
	// have ended and whatever they were answered is written, then closes.
	if err := srv.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := closed(c); err != nil {
		t.Errorf("after the command's reply: %v", err)
	}
}

// In a chain of a command and a member whose NextCommand is 68, not a
// multiple of 8, both are answered, STATUS_NOT_SUPPORTED then
// STATUS_INVALID_PARAMETER, and the connection then closes: the refused step
// ends the chain, so the header 68 bytes past the member's is never read
// (RFC 22 §16.5).
func TestARefusedNextCommandEndsTheChainAndTheConnection(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	c := ready(t, a, 3)
	// The second member, at offset 64, carries 4 bytes and then a
	// header at 132, its offset plus 68, which a walk past the refused step
	// would answer.
	second := request(cmdUnserved, 0, 68, 2, append(make([]byte, 4), request(cmdUnserved, 0, 0, 3)...)...)
	send(t, c, append(request(cmdUnserved, 0, 64, 1), second...))
	var rs []reply
	for len(rs) < 2 {
		rs = append(rs, recv(t, c)...)
	}
	if len(rs) != 2 || rs[0].Status != statusNotSupported || rs[0].ID != 1 || rs[1].Status != statusInvalidParameter || rs[1].ID != 2 {
		t.Fatalf("the chain was answered %+v; want STATUS_NOT_SUPPORTED under message ID 1, then STATUS_INVALID_PARAMETER under 2", rs)
	}
	if err := closed(c); err != nil {
		t.Errorf("after the refused step: %v", err)
	}
}

// A record no reply can be addressed to closes its connection, nothing
// answered: a message of 63 bytes, a command code of 0x0013, a protocol ID of
// 0xFC 'SMB' (MS-SMB2 3.3.5.2.6, RFC 22 §16.5), a Direct TCP header whose
// first byte is not zero (MS-SMB2 2.1), and one whose length is past the
// 8 MiB and 4 KiB cap (RFC 22 §3.3).
func TestUnaddressableRecordsCloseTheConnection(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	foreign := request(cmdNegotiate, 0, 0, 0)
	foreign[0] = 0xFC
	// framed is msg behind a Direct TCP header whose first byte is first.
	framed := func(first byte, msg []byte) []byte { return append([]byte{first, 0, 0, byte(len(msg))}, msg...) }
	for _, cs := range []struct {
		name string
		b    []byte
	}{
		{"a message of 63 bytes", framed(0, request(cmdNegotiate, 0, 0, 0)[:63])},
		{"a command code of 0x0013", framed(0, request(0x0013, 0, 0, 0))},
		{"a protocol ID of 0xFC 'SMB'", framed(0, foreign)},
		{"a Direct TCP header whose first byte is not zero", framed(1, request(cmdNegotiate, 0, 0, 0))},
		{"a Direct TCP header past the cap", []byte{0, 0x80, 0x10, 0x01}},
	} {
		c := dial(t, a)
		if err := c.Write(cs.b); err != nil {
			t.Fatal(err)
		}
		if err := closed(c); err != nil {
			t.Errorf("%s: %v", cs.name, err)
		}
	}
}

// echoRequest is MS-SMB2 2.2.28's ECHO request.
type echoRequest struct {
	_ uint16 `smb2:"size=4"`
	_ uint16 // Reserved
}

// echoResponse is MS-SMB2 2.2.29's ECHO response.
type echoResponse struct {
	_ uint16 `smb2:"size=4"`
	_ uint16 // Reserved
}

// serveEcho serves SMB's own table over d but for its ECHO, answered by call,
// and returns the server and a connection to it that is ready with credits
// credits.
func serveEcho(t *testing.T, d adapter.Deps, credits uint16, call func(context.Context, *core.Request, echoRequest) (echoResponse, error)) (*core.Server, *smbclient.Client) {
	t.Helper()
	srv, _, _ := echoServer(t, d, call)
	return srv, ready(t, start(t, srv), credits)
}

// echoServer is serveEcho's server before it starts, its handlers and its sessions.
func echoServer(t *testing.T, d adapter.Deps, call func(context.Context, *core.Request, echoRequest) (echoResponse, error)) (*core.Server, *ops.Handlers, *protocol.Registry) {
	t.Helper()
	h, sessions := handled(d)
	tb := ops.Table(h)
	row := core.Row(cmdEcho, "ECHO", core.NeedsNegotiated, call)
	row.Versions = tb.Ops[cmdEcho].Versions
	tb.Ops[cmdEcho] = row
	srv, err := core.NewServer(d, loopback(), core.Listener{Services: []string{"smb"}, Network: "tcp", Protocol: protocol.New(tb, sessions)})
	if err != nil {
		t.Fatal(err)
	}
	return srv, h, sessions
}

// nodeEpoch is the node's epoch where a test names a session.
const nodeEpoch = 7

// handled is the handlers and the sessions of a server over d.
func handled(d adapter.Deps) (*ops.Handlers, *protocol.Registry) {
	epoch := func() uint64 { return nodeEpoch }
	clients := &ops.Clients{
		VFS: d.VFS, Node: d.Server.Node, Epoch: epoch, Retry: d.Retry,
		Stopped: func() bool { return false },
		Room:    d.Budgets.Connection,
		Log:     slog.New(slog.DiscardHandler),
	}
	sessions := protocol.NewRegistry(new(atomic.Uint64), epoch, d.Budgets.Connection, clients.End)
	h := &ops.Handlers{VFS: d.VFS, Clients: clients, Now: time.Now, Reads: protocol.NewReadPool(), Settings: loopback, Replies: d.Budgets.Reply, Changes: resources.NewBudget("notify", 1<<20)}
	clients.Callbacks = smb.NewCallbacks(sessions, h)
	return h, sessions
}

func failedEcho(context.Context, *core.Request, echoRequest) (echoResponse, error) {
	return echoResponse{}, errors.New("failed")
}

// A row whose handler fails with no reply is answered its status and the
// ERROR response's body alone, its encoder handed no reply writing nothing
// (RFC 22 section 16.5), and the connection stays: a second one is answered.
func TestAFailedRowIsAnsweredTheErrorBodyAlone(t *testing.T) {
	d := newDeps(t)
	adaptertest.CheckLeaks(t, d.Budgets)
	_, c := serveEcho(t, d, 1, failedEcho)
	for id := uint64(1); id <= 2; id++ {
		send(t, c, request(cmdEcho, 0, 0, id, 4, 0, 0, 0))
		if rs := recv(t, c); len(rs) != 1 || rs[0].Status != statusInternalError || rs[0].ID != id || string(rs[0].Body) != string(errorBody) {
			t.Errorf("a failed ECHO was answered %+v; want STATUS_INTERNAL_ERROR under message ID %d with the ERROR body alone, % x", rs, id, errorBody)
		}
	}
}

// refusals is each adapter_refusals_total series of m that counted a
// refusal, keyed by its protocol and stage labels as protocol/stage.
func refusals(t *testing.T, m *metrics.Registry) map[string]float64 {
	t.Helper()
	mfs, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_adapter_refusals_total" {
			continue
		}
		for _, mt := range mf.GetMetric() {
			var protocol, stage string
			for _, lp := range mt.GetLabel() {
				switch lp.GetName() {
				case "protocol":
					protocol = lp.GetValue()
				case "stage":
					stage = lp.GetValue()
				}
			}
			if v := mt.GetCounter().GetValue(); v != 0 {
				got[protocol+"/"+stage] = v
			}
		}
	}
	return got
}

// Every answer counts under protocol="smb": a malformed header's, refused
// at Unwrap under the stages' label, and an unserved command's, refused at Route
// under the table's (RFC 20 §10.1).
func TestAnswersCountUnderSMB(t *testing.T) {
	d := newDeps(t)
	d.Metrics = metrics.New("v", "c")
	adaptertest.CheckLeaks(t, d.Budgets)
	_, a := serve(t, d)
	c := ready(t, a, 1)
	bad := request(cmdUnserved, 0, 0, 1)
	binary.LittleEndian.PutUint16(bad[4:], 65) // StructureSize
	send(t, c, bad)
	recv(t, c)
	send(t, c, request(cmdUnserved, 0, 0, 2))
	recv(t, c)
	want := map[string]float64{"smb/unwrap": 1, "smb/route": 1}
	if got := refusals(t, d.Metrics); !maps.Equal(got, want) {
		t.Errorf("adapter_refusals_total by protocol/stage = %v, want %v", got, want)
	}
}
