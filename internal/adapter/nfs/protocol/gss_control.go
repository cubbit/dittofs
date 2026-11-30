package protocol

import (
	"context"
	"errors"
	"net/netip"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/gss"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/resources"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errGSSRejected is an INIT the connection-state budget had no room to
// charge: AUTH_REJECTEDCRED, which sends the client to a new attempt
// (RFC 5531 section 9).
var errGSSRejected = errors.New("nfs: RPCSEC_GSS: no room to charge a context")

// gssControl is the control procedures' handlers (RFC 2203 section 5.2):
// INIT sets up a context through the service's SignIn and adds it to the
// table, CONTINUE_INIT continues no exchange, DESTROY ends the context its
// checksum proved once its reply is signed.
type gssControl struct {
	table *gssTable
	ex    *gss.Exchanges
	svc   vfs.Service // nil: every INIT is refused CREDPROBLEM
}

// newControl is the control table, keyed by the credential's control
// procedure, served at version 0 whatever the program (RFC 2203 section 5.2).
//
// decision: an INIT or CONTINUE_INIT that fails is refused CREDPROBLEM, as
// RFC 20 section 4.4 has it, not answered rpc_gss_init_res with a GSS major
// status as knfsd answers, which is a divergence a capture diff shows. RFC
// 2203 section 5.2.3.2 forbids CREDPROBLEM in a reply to context creation,
// and two refusals follow it already: an oversize token, answered
// GSS_S_DEFECTIVE_TOKEN, and a budget with no room, answered
// AUTH_REJECTEDCRED. No supported client retries a failed INIT either way:
// libtirpc gives an RPCSEC_GSS client no refresh and rpc.gssd sends a fresh
// AP-REQ at its next upcall. Overturned if a supported client is shown to
// retry a CREDPROBLEM where it would give up on the major status.
func newControl(t *gssTable, svc vfs.Service) *core.OpTable {
	c := &gssControl{table: t, ex: gss.NewExchanges(), svc: svc}
	tab := core.NewOpTable(ErrorTable(core.Status(wire.StatusAccept|wire.AcceptSystemErr),
		core.ErrorRow{Err: errGSSCredProblem, Status: core.Status(wire.StatusAuth | wire.AuthCredProblem)},
		core.ErrorRow{Err: errGSSRejected, Status: core.Status(wire.StatusAuth | wire.AuthRejectedCred)},
	), false,
		core.Row[gssInitArg, gssInitRes](wire.GSSProcInit, "rpcsec_gss_init", core.NeedsNothing, c.init),
		core.Row[gssInitArg, gssInitRes](wire.GSSProcContinueInit, "rpcsec_gss_continue_init", core.NeedsNothing, c.continueInit),
		core.Row[gssVoid, gssVoid](wire.GSSProcDestroy, "rpcsec_gss_destroy", core.NeedsNothing, c.destroy),
	)
	tab.Protocol = "nfs3"
	return tab
}

// init sets up a context from the client's token: an oversize token is
// answered GSS_S_DEFECTIVE_TOKEN before anything is reserved; the context's
// charge is reserved before SignIn sees the token, AUTH_REJECTEDCRED where
// the budget has no room; the token goes through Exchanges to the Kerberos
// mechanism, whose SignIn names the NFS service, the NFS transport and the
// connection's address; a context SignIn made joins the table, and the reply
// carries its handle, the window and the AP-REP, signed as the MIC of the
// window.
func (c *gssControl) init(ctx context.Context, r *core.Request, a gssInitArg) (gssInitRes, error) {
	if len(a.token) > gssMaxInitToken {
		return gssInitRes{major: wire.GSSDefectiveToken}, nil
	}
	res, err := c.table.reserve(len(a.token))
	if err != nil {
		return gssInitRes{}, errGSSRejected
	}
	if c.svc == nil {
		res.release()
		return gssInitRes{}, errGSSCredProblem
	}
	var addr netip.Addr
	if r.Conn != nil {
		addr = r.Conn.Remote()
	}
	step := vfs.SignInStep{Service: vfs.ServiceNFS, Transport: vfs.TransportNFS, Client: addr}
	// decision: an exchange runs the Kerberos mechanism alone, so a token
	// naming SPNEGO's or NTLM's mechanism is refused CREDPROBLEM: every NFS
	// client sets up a krb5 context directly. Overturned if a client is
	// shown to need another mechanism over NFS.
	out, g, err := c.ex.Step(ctx, "", func() gss.Mechanism { return gss.Kerberos(c.svc, step) }, a.token)
	if err != nil {
		res.release()
		return gssInitRes{}, errGSSCredProblem
	}
	handle := c.table.insert(res, g)
	if gh, ok := r.State.(*gssHeader); ok {
		gh.g, gh.seq = g, gssWindow
	}
	return gssInitRes{handle: handle[:], window: gssWindow, token: out}, nil
}

// continueInit continues the exchange the credential's handle names. The
// Kerberos mechanism completes in one leg, so none is ever in progress and
// every CONTINUE_INIT is refused CREDPROBLEM, a context the handle names
// left as it was.
func (c *gssControl) continueInit(ctx context.Context, r *core.Request, a gssInitArg) (gssInitRes, error) {
	var key gss.Key
	if gh, ok := r.State.(*gssHeader); ok {
		key = gss.Key(gh.cred.Handle)
	}
	if _, _, err := c.ex.Step(ctx, key, nil, a.token); err != nil {
		return gssInitRes{}, errGSSCredProblem
	}
	return gssInitRes{}, errGSSCredProblem
}

// destroy answers a DESTROY whose checksum the stage verified; the stage
// deletes its context once the reply is signed.
func (c *gssControl) destroy(context.Context, *core.Request, gssVoid) (gssVoid, error) {
	return gssVoid{}, nil
}

// gssInitArg is rpc_gss_init_arg, the context token, a slice of the record.
type gssInitArg struct{ token []byte }

func (a *gssInitArg) DecodeWire(b []byte, _ core.Version) (int, error) {
	tok, err := wire.DecodeGSSInitArg(b)
	if err != nil {
		return 0, err
	}
	a.token = tok
	return len(b), nil
}

// gssInitRes is rpc_gss_init_res (RFC 2203 section 5.2.3.1), its minor
// status always 0.
type gssInitRes struct {
	handle []byte
	major  uint32
	window uint32
	token  []byte
}

// gssMaxReplyToken bounds the reply token an INIT answers: the AP-REP, which
// the context's charge allows 512 bytes, in its initial context token.
const gssMaxReplyToken = 2 << 10

// EncodeWire writes x, and nothing for the nil result of a refusal, whose
// reply is its status alone.
func (x *gssInitRes) EncodeWire(_ core.Version, out *resources.Buf) error {
	if x == nil {
		return nil
	}
	out.B = wire.AppendGSSInitRes(out.B, x.handle, x.major, 0, x.window, x.token)
	return nil
}

func (*gssInitRes) MaxWire(core.Version) int { return 4 + gssHandleLen + 12 + 4 + gssMaxReplyToken }

func (x *gssInitRes) IsZero() bool {
	return x.handle == nil && x.major == 0 && x.window == 0 && x.token == nil
}

// gssVoid is DESTROY's arguments and result: no bytes.
type gssVoid struct{}

func (*gssVoid) DecodeWire([]byte, core.Version) (int, error)  { return 0, nil }
func (*gssVoid) EncodeWire(core.Version, *resources.Buf) error { return nil }
func (*gssVoid) MaxWire(core.Version) int                      { return 0 }
func (*gssVoid) IsZero() bool                                  { return true }
