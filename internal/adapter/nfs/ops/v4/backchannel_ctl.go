package v4

import (
	"context"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// backchannelCtlArgs is BACKCHANNEL_CTL4args (RFC 8881 section 18.33.1).
type backchannelCtlArgs struct {
	Program  uint32             // bca_cb_program
	SecParms []callbackSecParms `xdr:"max=16"` // bca_sec_parms
}

// backchannelCtlRes is BACKCHANNEL_CTL4res past its status: nothing (RFC 8881
// section 18.33.2).
type backchannelCtlRes struct{}

// BackchannelCtl replaces how the client is called on the session its SEQUENCE
// named: the program and the first callback security the node can call under,
// registered again with one Connect when the back channel is not silent and
// has a connection bound (RFC 8881 section 18.33; RFC 21 section 3.4). The
// connections bound to the back channel are left as they were.
//
// decision: a list with an RPCSEC_GSS entry in it is NFS4ERR_NOENT, whatever
// else it holds, since the node keeps no handle of one to find and RFC 8881
// section 18.33.3 has the server answer a handle it does not hold NOENT, as
// RFC 21 section 3.4 offers no Kerberos on the back channel; an empty list is
// NFS4ERR_INVAL, and so is a session that has no back channel. No owner check is
// made under SP4_MACH_CRED: RFC 8881 section 18.33.3 names none. Overturned by
// a reading of the section that does.
func (h *Handlers) BackchannelCtl(
	ctx context.Context,
	r *core.Request,
	a backchannelCtlArgs,
) (backchannelCtlRes, error) {
	sess := h.Sessions.ByRef(r.Call.Client, r.Call.Session)
	if sess == nil {
		return backchannelCtlRes{}, errBadSession
	}

	if sess.Back == nil {
		return backchannelCtlRes{}, errBadBack
	}

	if slices.ContainsFunc(a.SecParms, func(sp callbackSecParms) bool {
		return sp.Flavour == flavourGSS
	}) {
		return backchannelCtlRes{}, errNoCallback
	}

	cb := callbackOf(a.Program, a.SecParms)
	if cb == nil {
		return backchannelCtlRes{}, errBadBack
	}

	sess.Back.Reset(cb.Program, cb.Flavour, cb.Cred)

	// A silent channel stays silent, and one with no connection bound has
	// none to call on: no Connect clears the client's path down for either,
	// which stays down until a back channel is available (RFC 8881 section
	// 18.46.3), and SEQUENCE has the client destroy the silent session.
	if sess.Back.Silent() || sess.Back.Conns() == 0 {
		return backchannelCtlRes{}, nil
	}

	return backchannelCtlRes{}, h.register(ctx, r.Call, sess)
}

// register registers the callbacks of sess's client with Connect, as the record
// holds the client, under the minor version of sess's back channel, which
// every caller has, and, where the node holds no session of it by the time
// the service answers, its last having ended meanwhile, sends the Disconnect
// that says so.
func (h *Handlers) register(ctx context.Context, call vfs.Call, sess *protocol.Session) error {
	rec, err := h.VFS.Record(ctx, call, sess.Client)
	if err != nil {
		return err
	}

	info := vfs.ClientInfo{
		Protocol: rec.Protocol,
		Name:     rec.Name,
		Boot:     rec.Boot,
		Protect:  rec.Protect,
		Recovery: rec.Recovery,
		HeldID:   sess.Client,
		// Every caller has bound a connection to the back channel.
		BackChannel: true,
	}

	_, gen, err := h.VFS.Connect(ctx, call, info, h.Callbacks(sess.Client, vfs.ProtocolNFSv4, sess.Back.Minor))
	if err != nil {
		return err
	}

	// The registration cleared the client's back channel lost, which the
	// status its last renewal kept may still show.
	h.Sessions.Rebound(sess)

	return h.settle(ctx, call, sess.Client, sess.Ref, gen)
}
