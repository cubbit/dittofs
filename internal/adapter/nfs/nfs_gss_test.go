package nfs

import (
	"context"
	"encoding/binary"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jcmturner/gokrb5/v8/iana/etypeID"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The test realm, the NFS service name its keytab holds, and RPCSEC_GSS's
// numbers, written here from RFC 2203 and RFC 5531 section 9.
const (
	gssRealm   = "TEST.REALM"
	gssService = "nfs/nas.test"

	authRejectedCred = 2  // AUTH_REJECTEDCRED
	authCredProblem  = 13 // RPCSEC_GSS_CREDPROBLEM
	authCtxProblem   = 14 // RPCSEC_GSS_CTXPROBLEM
	gssMaxSeq        = 0x80000000
	gssWindow        = 128
	gssIdle          = 8 * time.Hour
	connCharge       = 64 << 10 // what core charges each connection to the connection-state budget
	procGetattr      = 1
	procCreate       = 8
)

// ticketEnd is every test ticket's end: past the host's clock, which core's
// per-request expiry reads, so only the table's test clock ends a context.
var ticketEnd = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// gssClock is the context table's clock, which a test moves.
type gssClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *gssClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *gssClock) set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *gssClock) advance(d time.Duration) { c.set(c.Now().Add(d)) }

// gssRows is a test table's two NFSv3 rows: GETATTR records the call its
// handler receives, CREATE records it too and makes one Create, the name its
// arguments' bytes, in the share's root, and answers how many CREATEs ran.
type gssRows struct {
	svc  vfs.Service
	root vfs.Handle

	mu   sync.Mutex
	seen []vfs.Call
	runs atomic.Uint32
}

func (g *gssRows) record(c vfs.Call) {
	g.mu.Lock()
	g.seen = append(g.seen, c)
	g.mu.Unlock()
}

// take is the calls the rows received since the last take.
func (g *gssRows) take() []vfs.Call {
	g.mu.Lock()
	defer g.mu.Unlock()
	got := g.seen
	g.seen = nil
	return got
}

func (g *gssRows) table(old *core.OpTable) *core.OpTable {
	getattr := core.Row[void, void](procGetattr, "getattr", core.NeedsNothing,
		func(_ context.Context, r *core.Request, _ void) (void, error) {
			g.record(r.Call)
			return void{}, nil
		})
	create := core.Row[rawName, runCount](procCreate, "create", core.NeedsNothing,
		func(ctx context.Context, r *core.Request, a rawName) (runCount, error) {
			g.record(r.Call)
			if _, err := g.svc.Create(ctx, r.Call, g.root, a.name, vfs.CreateArgs{Kind: vfs.CreateRegular}); err != nil {
				return runCount{}, err
			}
			return runCount{n: g.runs.Add(1)}, nil
		})
	create.Cacheable = true
	for _, op := range []*core.Op{getattr, create} {
		op.Versions = core.Range{First: 3, Last: 3}
	}
	tab := core.NewOpTable(old.Errors, false, getattr, create)
	tab.Protocol = "nfs3"
	return tab
}

// rawName is a CREATE's arguments here: the name, every byte of them.
type rawName struct{ name []byte }

func (a *rawName) DecodeWire(b []byte, _ core.Version) (int, error) {
	a.name = append([]byte(nil), b...)
	return len(b), nil
}

// runCount is a CREATE's result here: how many CREATEs had run with it.
type runCount struct{ n uint32 }

func (x *runCount) EncodeWire(_ core.Version, out *resources.Buf) error {
	if x == nil {
		return nil
	}
	out.B = binary.BigEndian.AppendUint32(out.B, x.n)
	return nil
}
func (*runCount) MaxWire(core.Version) int { return 4 }
func (x *runCount) IsZero() bool           { return x.n == 0 }

// gssFixture is memory's service holding the test realm's keytab for nfs/,
// behind a fault wrapper, the budgets every adapter over it shares, leak
// checked, and the context table's clock, an hour before every ticket ends.
type gssFixture struct {
	svc    *memory.Service
	faults *vfstest.FaultService
	realm  *identitytest.Realm
	b      *resources.Budgets
	clock  *gssClock
	cusec  int
}

// newGSSFixture is a fixture whose connection-state budget holds conn bytes.
func newGSSFixture(t *testing.T, conn int64) *gssFixture {
	t.Helper()
	b := &resources.Budgets{
		Receive:    resources.NewWaitBudget("receive", 8<<20),
		Reply:      resources.NewWaitBudget("reply", 8<<20),
		Connection: resources.NewBudget("connection", conn),
		Hold:       resources.NewBudget("hold", 1<<20),
		Conns:      resources.NewConnLimit(1024),
	}
	adaptertest.CheckLeaks(t, b)
	realm := identitytest.NewRealm(gssRealm, gssService, "cifs/nas.test")
	svc := memory.WithKeytab(t, realm.Keytab())
	return &gssFixture{svc: svc, faults: vfstest.Faults(svc), realm: realm, b: b, clock: &gssClock{now: ticketEnd.Add(-time.Hour)}}
}

// gssServer is one adapter over the fixture's service, its rows and the
// address it serves.
type gssServer struct {
	rows *gssRows
	b    *resources.Budgets
	addr netip.AddrPort
}

// serve starts an adapter over f's service and budgets whose NFSv3 table is
// the test rows. When the test ends, before the adapter stops, the clock
// moves past the idle time and calls on unknown handles evict every context
// left, so the budget comes back to zero.
func (f *gssFixture) serve(t *testing.T, opts ...protocol.Option) *gssServer {
	t.Helper()
	b := f.b
	d := adapter.Deps{VFS: f.faults, Budgets: b, Metrics: metrics.New("test", "test")}
	rows := &gssRows{svc: f.faults, root: f.svc.Store.Root}
	ts := tables(d)
	ts.V3 = rows.table(ts.V3)
	srv, err := core.NewServer(d, nfsSettings(allVersions), core.Listener{
		Services: []string{"nfs", "mount", "nlm", "nsm"}, Network: "tcp",
		Protocol: protocol.New(ts, b, f.clock, append([]protocol.Option{protocol.SignIn(f.faults)}, opts...)...),
	})
	if err != nil {
		t.Fatal(err)
	}
	start(t, srv)
	s := &gssServer{rows: rows, b: b, addr: srv.Addrs()[adapter.Socket{Service: "nfs", Network: "tcp"}][0]}
	t.Cleanup(func() { f.sweep(t, s) })
	return s
}

// sweep evicts every context s holds: past the idle time, each call on an
// unknown handle evicts up to sixteen idle contexts, and is answered
// CREDPROBLEM. No test holds more than 128.
func (f *gssFixture) sweep(t *testing.T, s *gssServer) {
	f.clock.advance(gssIdle + time.Hour)
	c, err := nfsclient.Dial(context.Background(), s.addr)
	if err != nil {
		t.Errorf("sweep: %v", err)
		return
	}
	defer c.Close()
	g := &nfsclient.GSS{Handle: make([]byte, 16), Context: anyContext(t)}
	for range 8 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := c.DoGSS(ctx, g, nfsclient.GSSSvcNone, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procGetattr})
		cancel()
		if err != nil {
			t.Errorf("sweep: %v", err)
			return
		}
	}
}

// anyContext is an initiator's context under a key no server holds, to
// sign a call with.
func anyContext(t *testing.T) *gss.Context {
	t.Helper()
	c, err := gss.KerberosContext(vfs.Evidence{}, vfs.Keys{Session: make([]byte, 32)}, true)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// initiator is gsstest's initiator of a fresh AP-REQ under o, for nfs/ by
// default, its authenticator's microseconds new to the replay cache, and its
// first token.
func (f *gssFixture) initiator(t *testing.T, o identitytest.TicketOpts) (*gsstest.KerberosInitiator, []byte) {
	t.Helper()
	f.cusec++
	if o.Service == "" {
		o.Service = gssService
	}
	o.Now, o.Cusec = time.Unix(0, 0), f.cusec
	if o.End.IsZero() {
		o.End = ticketEnd
	}
	o.Session = identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96)
	init, err := gsstest.Kerberos(f.realm.Ticket(o), o.Session)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := init.Step(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return init, tok
}

// setUp sets up a context on c as the client name client, the initiator
// taking the AP-REP and the INIT reply's verifier checked.
func (f *gssFixture) setUp(t *testing.T, c *nfsclient.Client, client string) *nfsclient.GSS {
	t.Helper()
	init, tok := f.initiator(t, identitytest.TicketOpts{Client: client})
	return establish(t, c, init, tok)
}

// establish sends an INIT of tok and completes init with its answer.
func establish(t *testing.T, c *nfsclient.Client, init *gsstest.KerberosInitiator, tok []byte) *nfsclient.GSS {
	t.Helper()
	g, rep, err := c.InitGSS(within(t), tok)
	if err != nil || g == nil {
		t.Fatalf("INIT = %+v, %v; want an accepted rpc_gss_init_res", rep, err)
	}
	if g.Major != 0 || g.Window != gssWindow || len(g.Handle) != 16 {
		t.Fatalf("INIT answered major %#x, window %d, a %d-byte handle; want 0, %d and 16", g.Major, g.Window, len(g.Handle), gssWindow)
	}
	if _, done, err := init.Step(context.Background(), g.Token); err != nil || !done {
		t.Fatalf("the initiator's check of the AP-REP = %v, done %v", err, done)
	}
	g.Context = init.Context()
	if err := g.CheckInit(rep); err != nil {
		t.Fatalf("the INIT reply's verifier: %v", err)
	}
	return g
}

// getattr is a GETATTR to the test rows, NFSv3's procedure 1.
var getattr = nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procGetattr}

// create is a CREATE to the test rows of the file name.
func create(name string) nfsclient.Call {
	return nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procCreate, Args: []byte(name)}
}

// served fails t unless rep is an accepted success.
func served(t *testing.T, what string, rep nfsclient.Reply, err error) {
	t.Helper()
	if err != nil || rep.Denied || rep.Stat != 0 {
		t.Fatalf("%s = %+v, %v; want an accepted success", what, rep, err)
	}
}

// ran fails t unless rep is a CREATE's success, NFS3_OK and the count of
// CREATEs run, which it answers.
func ran(t *testing.T, what string, rep nfsclient.Reply, err error) uint32 {
	t.Helper()
	served(t, what, rep, err)
	if len(rep.Body) != 8 || binary.BigEndian.Uint32(rep.Body) != 0 {
		t.Fatalf("%s answered %x, want NFS3_OK and a count", what, rep.Body)
	}
	return binary.BigEndian.Uint32(rep.Body[4:])
}

// deniedGSS fails t unless rep is MSG_DENIED AUTH_ERROR with stat, which
// carries no verifier and nothing after it (RFC 5531 section 9): the client
// decodes a denied reply only when nothing follows its auth_stat.
func deniedGSS(t *testing.T, what string, rep nfsclient.Reply, err error, stat uint32) {
	t.Helper()
	if err != nil || !rep.Denied || rep.Stat != stat {
		t.Fatalf("%s = %+v, %v; want MSG_DENIED AUTH_ERROR %d", what, rep, err, stat)
	}
}

// An INIT with a ticket of the test realm for nfs/ sets up a context, and a
// GETATTR at krb5 reaches its handler with the Identity the context gives:
// a ticket's proof, no protection, the principal SignIn bound, no claims and
// the connection's address; its reply verifies at the client. An AUTH_SYS
// call on the same connection is served as before, as its own claim.
// Catches a principal or protection dropped between the stage and the
// handler, an Identity built from anything but the context, and an AUTH_SYS
// call refused or answered under GSS on a connection that carries both.
func TestAGSSCallReachesItsHandlerAsItsPrincipal(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	g := f.setUp(t, c, "admin")

	rep, err := c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	served(t, "a GETATTR at krb5", rep, err)
	want := vfs.Identity{
		Proof: vfs.ProofTicket, Protection: vfs.ProtectionNone,
		Client: netip.MustParseAddr("127.0.0.1"),
	}
	got := s.rows.take()
	if len(got) != 1 {
		t.Fatalf("the handler received %d calls, want 1", len(got))
	}
	id := got[0].Identity
	if id.Proof != want.Proof || id.Protection != want.Protection || id.Client != want.Client ||
		id.Evidence.Principal != f.svc.Store.Admin.Principal || id.Evidence.Name != "admin@"+gssRealm ||
		!id.Evidence.Expires.Equal(ticketEnd) || id.Claims.UID != 0 || id.Claims.GIDs != nil {
		t.Errorf("the handler's Identity = %+v, want a ticket's proof at no protection from 127.0.0.1, the principal %v as admin@%s ending %v, no claims",
			id, f.svc.Store.Admin.Principal, gssRealm, ticketEnd)
	}

	sys := getattr
	sys.Cred = nfsclient.AuthSys(1000, 1000)
	rep, err = c.Do(within(t), sys)
	served(t, "an AUTH_SYS GETATTR on the same connection", rep, err)
	if rep.Verf.Flavour != authNone {
		t.Errorf("the AUTH_SYS reply's verifier flavour = %d, want AUTH_NONE", rep.Verf.Flavour)
	}
	if got := s.rows.take(); len(got) != 1 || got[0].Identity.Proof != vfs.ProofClaimed || got[0].Identity.Claims.UID != 1000 {
		t.Errorf("the AUTH_SYS GETATTR reached its handler as %+v, want the claim of uid 1000", got)
	}
	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	served(t, "a GETATTR at krb5 after it", rep, err)
}

// frameToken is inner as RFC 2743 section 3.1's initial context token under
// the mechanism OID oid, its tag and length included.
func frameToken(oid, inner []byte) []byte {
	body := append(append([]byte{}, oid...), inner...)
	return append([]byte{0x60, 0x82, byte(len(body) >> 8), byte(len(body))}, body...)
}

// The DER encodings of NTLM's and SPNEGO's mechanism OIDs,
// 1.3.6.1.4.1.311.2.2.10 and 1.3.6.1.5.5.2.
var (
	ntlmOID   = []byte{0x06, 0x0a, 0x2b, 0x06, 0x01, 0x04, 0x01, 0x82, 0x37, 0x02, 0x02, 0x0a}
	spnegoOID = []byte{0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02}
)

// Every INIT the server refuses is CREDPROBLEM, MSG_DENIED with no verifier,
// with no context added and no call served: a ticket for cifs/ rather than
// nfs/, an AP-REQ sent a second time, a ticket under a key the service lacks,
// a principal with no record, a token naming NTLM's or SPNEGO's mechanism,
// and SignIn failing ErrInvalid or ErrUnavailable. A token refused by its
// mechanism never reaches SignIn. Catches an error answered as a guest or
// an anonymous context, a ticket for another service accepted, and a
// mechanism other than Kerberos accepted over NFS.
func TestEveryRefusedINITIsCredProblem(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	_, replayed := f.initiator(t, identitytest.TicketOpts{Client: "admin"})
	g, _, err := c.InitGSS(within(t), replayed)
	if err != nil || g == nil {
		t.Fatalf("the first INIT of the AP-REQ = %v; want a context", err)
	}
	built := s.b.Connection.Reserved()
	token := func(o identitytest.TicketOpts) func() []byte {
		return func() []byte {
			_, tok := f.initiator(t, o)
			return tok
		}
	}
	admin := token(identitytest.TicketOpts{Client: "admin"})
	for _, tc := range []struct {
		name     string
		signIn   error // SignIn's answer through the fault wrapper; nil: memory's own
		token    func() []byte
		reaching bool // the token reaches SignIn
	}{
		{name: "a ticket for cifs/", token: token(identitytest.TicketOpts{Client: "admin", Service: "cifs/nas.test"}), reaching: true},
		{name: "an AP-REQ sent again", token: func() []byte { return replayed }, reaching: true},
		{name: "a ticket under a key the service lacks", token: token(identitytest.TicketOpts{Client: "admin", Etype: etypeID.RC4_HMAC}), reaching: true},
		{name: "a principal with no record", token: token(identitytest.TicketOpts{Client: "bob"}), reaching: true},
		{name: "SignIn's ErrInvalid", signIn: vfs.ErrInvalid, token: admin},
		{name: "SignIn's ErrUnavailable", signIn: vfs.ErrUnavailable, token: admin},
		{name: "NTLM's mechanism", token: func() []byte { return frameToken(ntlmOID, []byte("NTLMSSP\x00\x01\x00\x00\x00")) }},
		{name: "SPNEGO's mechanism", token: func() []byte { return frameToken(spnegoOID, []byte{0xa0, 0x00}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := tc.token()
			if tc.signIn != nil {
				f.faults.Fail(vfs.OpSignIn, tc.signIn)
			}
			f.svc.Reset()
			g, rep, err := c.InitGSS(within(t), tok)
			if g != nil {
				t.Fatalf("INIT set up a context %x; want it refused", g.Handle)
			}
			deniedGSS(t, "INIT", rep, err, authCredProblem)
			if left := f.faults.Disarm(); len(left) != 0 {
				t.Errorf("SignIn's armed answer never fired: %v", left)
			}
			if ops := f.svc.Ops(); tc.reaching != (len(ops) == 1) || len(ops) > 1 {
				t.Errorf("the INIT reached the service with %v, want SignIn reached %v", ops, tc.reaching)
			}
			if got := s.b.Connection.Reserved(); got != built {
				t.Errorf("the connection-state budget holds %d bytes after the refusal, want %d: a context added or a charge kept", got, built)
			}
			if got := s.rows.take(); len(got) != 0 {
				t.Errorf("the refusal served %+v", got)
			}
		})
	}
}

// A call whose XID, program, version, procedure, credential service,
// sequence number, control procedure (DATA rewritten to DESTROY) or handle
// is changed under the header checksum the client computed is CREDPROBLEM,
// runs nothing, and leaves the window as it was: the unchanged call at the
// same sequence number then runs. Catches a checksum over less than RFC 2203
// section 5.3.1's span, from the XID through the credential, and a window
// moved by a forgery.
func TestAChangedHeaderIsCredProblem(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	g := f.setUp(t, c, "admin")
	// The credential's body begins at 32: the XID, the message type, the RPC
	// version, the program, version and procedure, the flavour and the
	// length; then its version, procedure, sequence number, service and
	// handle (RFC 2203 section 5).
	for _, tc := range []struct {
		name string
		at   int
		set  func(b []byte)
	}{
		{"the XID", 0, nil},
		{"the program", 12, nil},
		{"the version", 16, nil},
		{"the procedure", 20, func(b []byte) { binary.BigEndian.PutUint32(b[20:], procGetattr) }},
		{"the control procedure", 36, func(b []byte) { binary.BigEndian.PutUint32(b[36:], nfsclient.GSSDestroy) }},
		{"the sequence number", 40, nil},
		{"the service", 44, func(b []byte) { binary.BigEndian.PutUint32(b[44:], 2) }},
		{"the handle", 52, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xid := uint32(0x5000 + tc.at)
			call := create("f" + tc.name)
			call.XID = &xid
			seq := g.NextSeq()
			valid := g.Encode(call, nfsclient.GSSData, nfsclient.GSSSvcNone, seq)
			forged := append([]byte{}, valid...)
			if tc.set != nil {
				tc.set(forged)
			} else {
				forged[tc.at+3] ^= 1
			}
			f.svc.Reset()
			if err := c.Send(forged); err != nil {
				t.Fatal(err)
			}
			rec, err := c.Read(within(t))
			if err != nil {
				t.Fatal(err)
			}
			rep, err := nfsclient.Decode(rec)
			deniedGSS(t, "the forged call", rep, err, authCredProblem)
			if ops := f.svc.Ops(); len(ops) != 0 {
				t.Errorf("the forged call reached the service with %v, want nothing", ops)
			}
			if err := c.Send(valid); err != nil {
				t.Fatal(err)
			}
			if rec, err = c.Read(within(t)); err != nil {
				t.Fatal(err)
			}
			rep, err = nfsclient.Decode(rec)
			ran(t, "the unchanged call at the forged one's sequence number", rep, err)
			if ops := f.svc.Ops(); len(ops) != 1 || ops[0] != vfs.OpCreate {
				t.Errorf("the unchanged call reached the service with %v, want one Create", ops)
			}
		})
	}
	s.rows.take()
}

// A CONTINUE_INIT naming an established context is CREDPROBLEM, and the
// context still serves the next call: Kerberos completes in one leg, so no
// exchange is ever in progress. Catches a continuation that resets or
// replaces a context.
func TestAContinueInitLeavesTheContext(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	g := f.setUp(t, c, "admin")
	_, tok := f.initiator(t, identitytest.TicketOpts{Client: "admin"})
	cred := append(binary.BigEndian.AppendUint32(nil, 1), 0, 0, 0, nfsclient.GSSContinueInit, 0, 0, 0, 0, 0, 0, 0, nfsclient.GSSSvcNone)
	cred = append(binary.BigEndian.AppendUint32(cred, uint32(len(g.Handle))), g.Handle...)
	args := append(binary.BigEndian.AppendUint32(nil, uint32(len(tok))), tok...)
	args = append(args, make([]byte, (4-len(tok)%4)%4)...)
	rep, err := c.Do(within(t), nfsclient.Call{Prog: progNFS, Vers: 3, Proc: 0, Cred: nfsclient.Auth{Flavour: nfsclient.AuthGSS, Body: cred}, Args: args})
	deniedGSS(t, "a CONTINUE_INIT naming the context", rep, err, authCredProblem)
	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	served(t, "a call on the context after it", rep, err)
	s.rows.take()
}

// A context ends at its ticket's end and at MAXSEQ: the call at or past
// either is CTXPROBLEM and deletes the context, so the next call on its
// handle is CREDPROBLEM. Catches a context served past its ticket or past
// MAXSEQ, and an ended context kept.
func TestAContextEndsAtItsTicketsEndAndAtMAXSEQ(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)

	g := f.setUp(t, c, "admin")
	now := f.clock.Now()
	f.clock.set(ticketEnd)
	rep, err := c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	deniedGSS(t, "a call at the ticket's end", rep, err, authCtxProblem)
	f.clock.set(now)
	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	deniedGSS(t, "the next call on the ended context", rep, err, authCredProblem)

	g = f.setUp(t, c, "admin")
	if err := c.Send(g.Encode(getattr, nfsclient.GSSData, nfsclient.GSSSvcNone, gssMaxSeq)); err != nil {
		t.Fatal(err)
	}
	rec, err := c.Read(within(t))
	if err != nil {
		t.Fatal(err)
	}
	rep, err = nfsclient.Decode(rec)
	deniedGSS(t, "a call at MAXSEQ", rep, err, authCtxProblem)
	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	deniedGSS(t, "the next call on the ended context", rep, err, authCredProblem)
	if got := s.rows.take(); len(got) != 0 {
		t.Errorf("an ended context served %+v", got)
	}
}

// A context lives in the adapter that made it alone: a second adapter over
// the same service answers its handle CREDPROBLEM. An INIT adds no call to
// the service's record but its one SignIn. Catches a context stored where
// another adapter, or a restarted one, finds it, and an INIT that changes
// state beside signing in.
func TestAContextLivesInItsAdapterAlone(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	other := f.serve(t)
	c := client(t, s.addr)
	f.svc.Reset()
	g := f.setUp(t, c, "admin")
	if ops := f.svc.Ops(); len(ops) != 1 || ops[0] != vfs.OpSignIn {
		t.Errorf("the INIT reached the service with %v, want one SignIn", ops)
	}
	rep, err := client(t, other.addr).DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	deniedGSS(t, "the context's handle at another adapter", rep, err, authCredProblem)
	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	served(t, "the context's call at its own adapter", rep, err)
	s.rows.take()
}

// The principal SignIn bound is the context's for its life: once the
// Kerberos name moves to another record and a new INIT binds the second,
// the next call on the first context still acts as the first. Catches a name
// mapped again on a call.
func TestAContextKeepsThePrincipalItSignedInAs(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	ctx := t.Context()
	cp := f.svc.Store.Store.ControlPlane()
	krb := entity.ProtocolID{Scheme: entity.SchemeKerberos, Value: "carol@" + gssRealm}
	carol := entity.User{Principal: entity.NewUser(), Name: "carol", IDs: entity.ProtocolIDs{krb}}
	gen, err := cp.PutUser(ctx, carol, 0, entity.Alloc{})
	if err != nil {
		t.Fatal(err)
	}
	g := f.setUp(t, c, "carol")

	carol.IDs = nil
	if _, err := cp.PutUser(ctx, carol, gen, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	dave := entity.User{Principal: entity.NewUser(), Name: "dave", IDs: entity.ProtocolIDs{krb}}
	if _, err := cp.PutUser(ctx, dave, 0, entity.Alloc{}); err != nil {
		t.Fatal(err)
	}
	moved := f.setUp(t, c, "carol")
	rep, err := c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	served(t, "a call on carol's context", rep, err)
	rep, err = c.DoGSS(within(t), moved, nfsclient.GSSSvcNone, getattr)
	served(t, "a call on the new context", rep, err)
	got := s.rows.take()
	if len(got) != 2 || got[0].Identity.Evidence.Principal != carol.Principal {
		t.Fatalf("the calls acted as %+v, want the first as carol %v", got, carol.Principal)
	}
	if got[1].Identity.Evidence.Principal != dave.Principal {
		t.Errorf("a new INIT after the move acted as %v, want dave %v: the move did not take", got[1].Identity.Evidence.Principal, dave.Principal)
	}
}

// A machine principal with no record, host/ of a client, sets up a context
// as any principal does: its calls carry the principal SignIn minted, and a
// file it creates is owned by the share's anonymous principal, through
// resolution, the adapter adding nothing. Catches a machine name refused or
// mapped in the adapter.
func TestAMachinePrincipalActsAsTheSharesAnonymous(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	cp := f.svc.Store.Store.ControlPlane()
	policy, err := cp.ExportPolicy(t.Context(), f.svc.Store.Share.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The share grants everyone writes and its root is writable by all, so
	// a file a machine creates shows whom it acted as.
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: f.svc.Store.Share.ID, Principal: entity.Everyone, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetAttr(t.Context(), f.svc.Admin(), vfs.Target{H: f.svc.Store.Root}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o777)}); err != nil {
		t.Fatal(err)
	}
	g := f.setUp(t, c, "host/client.test")
	rep, err := c.DoGSS(within(t), g, nfsclient.GSSSvcNone, getattr)
	served(t, "a machine's GETATTR", rep, err)
	rep, err = c.DoGSS(within(t), g, nfsclient.GSSSvcNone, create("machine-file"))
	ran(t, "a machine's CREATE", rep, err)
	got := s.rows.take()
	if len(got) != 2 || got[0].Identity.Evidence.Principal.Kind != entity.PrincipalMachine ||
		got[0].Identity.Evidence.Name != "host/client.test@"+gssRealm || got[0].Identity.Evidence.Principal != got[1].Identity.Evidence.Principal {
		t.Fatalf("the machine's calls carried %+v, want its minted machine principal as host/client.test@%s", got, gssRealm)
	}
	_, file, err := f.svc.Lookup(t.Context(), f.svc.Admin(), f.svc.Store.Root, []byte("machine-file"))
	if err != nil {
		t.Fatalf("the machine's file: %v", err)
	}
	if file.Owner != policy.Anonymous {
		t.Errorf("the machine's file is owned by %v, want the share's anonymous %v", file.Owner, policy.Anonymous)
	}
}

// An INIT token past 64 KiB is answered before anything is reserved or
// SignIn sees it: an accepted rpc_gss_init_res of GSS_S_DEFECTIVE_TOKEN, its
// handle and token empty, under an empty AUTH_NONE verifier (RFC 2203
// section 5.2.3.1). Catches an oversize token charged, signed in, or
// refused CREDPROBLEM, which RFC 2203 forbids in reply to an INIT.
func TestAnOversizeINITIsADefectiveToken(t *testing.T) {
	f := newGSSFixture(t, 1<<20)
	s := f.serve(t)
	c := client(t, s.addr)
	f.svc.Reset()
	g, rep, err := c.InitGSS(within(t), make([]byte, 64<<10+1))
	if err != nil || g == nil {
		t.Fatalf("an oversize INIT = %+v, %v; want an accepted rpc_gss_init_res", rep, err)
	}
	if g.Major != 9<<16 || len(g.Handle) != 0 || len(g.Token) != 0 || g.Window != 0 {
		t.Errorf("an oversize INIT answered major %#x, handle %x, token %x, window %d; want GSS_S_DEFECTIVE_TOKEN and nothing else", g.Major, g.Handle, g.Token, g.Window)
	}
	if rep.Verf.Flavour != authNone || len(rep.Verf.Body) != 0 {
		t.Errorf("its verifier = %+v, want an empty AUTH_NONE", rep.Verf)
	}
	if ops := f.svc.Ops(); len(ops) != 0 {
		t.Errorf("the oversize INIT reached the service with %v, want nothing", ops)
	}
	if got := s.b.Connection.Reserved(); got != connCharge {
		t.Errorf("the connection-state budget holds %d bytes, want the connection's %d alone", got, connCharge)
	}
}
