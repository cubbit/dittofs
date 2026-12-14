package node_test

import (
	"context"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jcmturner/gokrb5/v8/iana/etypeID"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfsclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// The test realm, the NFS service name its keytab holds, and the numbers
// these rows read off the wire, written here from RFC 1813 and RFC 2203.
const (
	gssRealmName    = "TEST.REALM"
	nfsService      = "nfs/nas.test"
	progNFS         = 100003
	procGetattr     = 1
	nfs3OK          = 0
	nfs3ErrPerm     = 1
	nfs3ErrAcces    = 13
	authCredProblem = 13 // RPCSEC_GSS_CREDPROBLEM
	authCtxProblem  = 14 // RPCSEC_GSS_CTXPROBLEM
)

// gssNode is a node serving NFS on loopback with the test realm's keytab as
// identity.keytab, a share bound and bob, granted on it, whom a ticket of the
// realm names.
type gssNode struct {
	h     *nodetest.Harness
	realm *identitytest.Realm
	bob   entity.User
	root  []byte // the share root's handle, as GETATTR sends it
	addr  netip.AddrPort
}

// newGSSNode starts the node. adaptertest.CheckLeaks runs first, so its
// check follows the node's stop, which fails the test itself on a budget not
// at zero.
func newGSSNode(t *testing.T) *gssNode {
	t.Helper()
	realm := identitytest.NewRealm(gssRealmName, nfsService)
	g := newGSSNodeWith(t, realm.Keytab())
	g.realm = realm
	return g
}

// newGSSNodeWith is newGSSNode holding keytab, a keytab in MIT's format, as
// identity.keytab, its harness built with opts too.
func newGSSNodeWith(t *testing.T, keytab []byte, opts ...nodetest.Option) *gssNode {
	t.Helper()
	adaptertest.CheckLeaks(t, nil)
	h := nodetest.New(t, append([]nodetest.Option{nodetest.InMemory()}, opts...)...)
	ref := entity.SecretRef(uuid.New())
	owner := entity.SecretOwner{Scope: installationScope, Key: "identity.keytab"}
	seal(t, h, sealer(t, h), secrets.Protocol, entity.SecretKeytab, owner, ref, keytab)
	rows := adapterRows("adapters.nfs", true, 0)
	rows["identity.keytab"] = refJSON(ref)
	putSettings(t, h, rows)
	configure(t, h, storeA)
	sh := createShare(t, h, "krb", storeA)
	bob := entity.User{Principal: entity.NewUser(), Name: "bob", IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "60012"}}}
	cp := h.Store().ControlPlane()
	if _, err := cp.PutUser(t.Context(), bob, 0, entity.Alloc{RID: true}); err != nil {
		t.Fatalf("write bob: %v", err)
	}
	if _, err := cp.SetGrant(t.Context(), entity.ShareGrant{Share: sh.ID, Principal: bob.Principal, Access: entity.AccessReadWrite}, 0); err != nil {
		t.Fatalf("grant bob the share: %v", err)
	}
	started(t, h)
	return &gssNode{h: h, bob: bob, root: entity.NewHandle(sh.ID, sh.Root),
		addr: nfsAt(t, h)}
}

// dial is the scripted client on the node's NFS port, closed when the test
// ends.
func (g *gssNode) dial(t *testing.T) *nfsclient.Client {
	t.Helper()
	c, err := nfsclient.Dial(gssWithin(t), g.addr)
	if err != nil {
		t.Fatalf("dial the node's NFS port: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// setUp sets up bob's context on c over a ticket of the realm for nfs/ ending
// at end, issued at the node's time, the INIT reply's verifier checked.
func (g *gssNode) setUp(t *testing.T, c *nfsclient.Client, end time.Time) *nfsclient.GSS {
	t.Helper()
	return gssSetUp(t, g.h, g.realm, c, "bob", end)
}

// gssSetUp sets up client's context on c over a ticket of realm for nfs/
// ending at end, issued at h's time, the INIT reply's verifier checked.
func gssSetUp(t *testing.T, h *nodetest.Harness, realm *identitytest.Realm, c *nfsclient.Client, client string, end time.Time) *nfsclient.GSS {
	t.Helper()
	return gssSetUpPAC(t, h, realm, c, client, end, nil)
}

// gssSetUpPAC is gssSetUp over a ticket carrying a PAC, signed with realm's
// key for nfs/, whose one logon-information buffer is logon; no PAC for nil.
func gssSetUpPAC(t *testing.T, h *nodetest.Harness, realm *identitytest.Realm, c *nfsclient.Client, client string, end time.Time, logon *identitytest.LogonInfo) *nfsclient.GSS {
	t.Helper()
	session := identitytest.NewKey(etypeID.AES256_CTS_HMAC_SHA1_96)
	o := identitytest.TicketOpts{Client: client, Service: nfsService, Now: h.Clock().Now(), End: end, Session: session}
	if logon != nil {
		o.PAC = realm.PAC(identitytest.PACOpts{Service: nfsService, Client: client, AuthTime: o.Now, Logon: []identitytest.LogonInfo{*logon}})
	}
	apReq := realm.Ticket(o)
	init, err := gsstest.Kerberos(apReq, session)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := init.Step(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, rep, err := c.InitGSS(gssWithin(t), tok)
	if err != nil || ctx == nil || ctx.Major != 0 {
		t.Fatalf("%s's INIT = %+v, %+v, %v; want an accepted rpc_gss_init_res, major 0", client, ctx, rep, err)
	}
	if _, done, err := init.Step(context.Background(), ctx.Token); err != nil || !done {
		t.Fatalf("the initiator's check of the AP-REP = %v, done %v", err, done)
	}
	ctx.Context = init.Context()
	if err := ctx.CheckInit(rep); err != nil {
		t.Fatalf("the INIT reply's verifier: %v", err)
	}
	return ctx
}

// getattr sends a GETATTR of the share's root on ctx and answers its reply.
func (g *gssNode) getattr(t *testing.T, c *nfsclient.Client, ctx *nfsclient.GSS) (nfsclient.Reply, error) {
	t.Helper()
	args := binary.BigEndian.AppendUint32(nil, uint32(len(g.root)))
	args = append(args, g.root...)
	args = append(args, make([]byte, (4-len(g.root)%4)%4)...)
	return c.DoGSS(gssWithin(t), ctx, nfsclient.GSSSvcNone, nfsclient.Call{Prog: progNFS, Vers: 3, Proc: procGetattr, Args: args})
}

// destroy ends ctx with a DESTROY, so the context gives its charge back to
// the node's budget before the node stops.
func destroy(t *testing.T, c *nfsclient.Client, ctx *nfsclient.GSS) {
	t.Helper()
	destroyIn(t, t.Context(), c, ctx)
}

// destroyIn is destroy within parent, which a cleanup passes as the test's
// own context is done by then.
func destroyIn(t *testing.T, parent context.Context, c *nfsclient.Client, ctx *nfsclient.GSS) {
	t.Helper()
	if err := c.Send(ctx.Encode(nfsclient.Call{Prog: progNFS, Vers: 3}, nfsclient.GSSDestroy, nfsclient.GSSSvcNone, ctx.NextSeq())); err != nil {
		t.Fatal(err)
	}
	within, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	rec, err := c.Read(within)
	if err != nil {
		t.Fatal(err)
	}
	if rep, err := nfsclient.Decode(rec); err != nil || rep.Denied || rep.Stat != 0 {
		t.Fatalf("DESTROY = %+v, %v; want an accepted success", rep, err)
	}
}

// status sends a GETATTR of the share's root on ctx and answers the NFSv3
// status its accepted reply carries.
func (g *gssNode) status(t *testing.T, c *nfsclient.Client, ctx *nfsclient.GSS, what string) uint32 {
	t.Helper()
	rep, err := g.getattr(t, c, ctx)
	if err != nil || rep.Denied || rep.Stat != 0 || len(rep.Body) < 4 {
		t.Fatalf("%s = %+v, %v; want an accepted GETATTR reply", what, rep, err)
	}
	return binary.BigEndian.Uint32(rep.Body)
}

// gssWithin is a hang guard for one call: a node that stops answering fails
// the test with the call's own message.
func gssWithin(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// RFC 18 section 10's "expiry" over sec=krb5, on the composed node: bob's
// context, set up over a ticket ending 30 s on by the node's clock, serves a
// GETATTR; with the node's clock moved to the ticket's Expires, its next
// request is CTXPROBLEM, the expired-credential answer, and the context is
// gone, so the one after is CREDPROBLEM. Catches a context served past its
// ticket, and one judged on any clock but the node's.
func TestANodesGSSContextEndsAtItsTicketsExpires(t *testing.T) {
	g := newGSSNode(t)
	c := g.dial(t)
	// Kerberos times are whole seconds.
	end := g.h.Clock().Now().Add(30 * time.Second).Truncate(time.Second)
	ctx := g.setUp(t, c, end)
	if got := g.status(t, c, ctx, "bob's GETATTR before his ticket's end"); got != nfs3OK {
		t.Fatalf("bob's GETATTR before his ticket's end: status %d, want NFS3_OK", got)
	}

	g.h.Clock().Advance(end.Sub(g.h.Clock().Now()))
	for _, row := range []struct {
		what string
		stat uint32
		name string
	}{
		{"bob's GETATTR past his ticket's end", authCtxProblem, "RPCSEC_GSS_CTXPROBLEM"},
		{"the call after it, on the ended context's handle", authCredProblem, "RPCSEC_GSS_CREDPROBLEM"},
	} {
		rep, err := g.getattr(t, c, ctx)
		if err != nil || !rep.Denied || rep.Stat != row.stat {
			t.Fatalf("%s = %+v, %v; want MSG_DENIED AUTH_ERROR %s", row.what, rep, err, row.name)
		}
	}
}

// RFC 18 section 10's "disable takes effect", its NFS GSS half, on the
// composed node: bob's context serves two GETATTRs, the second a cache hit
// in admission. Bob is disabled; before the identity State that follows is
// applied, his next call is still served; once the node has reconciled
// through the change, every call is refused NFS3ERR_ACCES. Catches a cached
// caller outliving a disable.
func TestADisabledPrincipalsGSSContextIsRefusedOnceTheStateApplies(t *testing.T) {
	g := newGSSNode(t)
	c := g.dial(t)
	ctx := g.setUp(t, c, g.h.Clock().Now().Add(time.Hour))
	defer destroy(t, c, ctx)
	for _, what := range []string{"bob's first GETATTR", "bob's second GETATTR, a cache hit"} {
		if got := g.status(t, c, ctx, what); got != nfs3OK {
			t.Fatalf("%s: status %d, want NFS3_OK", what, got)
		}
	}

	cp := g.h.Store().ControlPlane()
	stored, err := g.h.Store().Principals().User(t.Context(), g.bob.Principal)
	if err != nil {
		t.Fatalf("read bob: %v", err)
	}
	stored.Disabled = true
	if _, err := cp.PutUser(t.Context(), stored, stored.Generation, entity.Alloc{}); err != nil {
		t.Fatalf("disable bob: %v", err)
	}
	if got := g.status(t, c, ctx, "bob's GETATTR before the State is applied"); got != nfs3OK {
		t.Fatalf("bob's GETATTR after the disable, before the State is applied: status %d, want NFS3_OK", got)
	}

	caughtUp(t, g.h)
	for _, what := range []string{"bob's GETATTR once the State is applied", "the call after it"} {
		if got := g.status(t, c, ctx, what); got != nfs3ErrAcces {
			t.Errorf("%s: status %d, want NFS3ERR_ACCES", what, got)
		}
	}
}
