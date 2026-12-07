package v4

import (
	"context"
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// bindConnToSessionArgs is BIND_CONN_TO_SESSION4args (RFC 8881 section
// 18.34.1).
type bindConnToSessionArgs struct {
	SessionID [16]byte
	Dir       uint32 // bctsa_dir: the channels the client asks to bind the connection to
	UseRDMA   bool   // bctsa_use_conn_in_rdma_mode
}

// bindConnToSessionRes is BIND_CONN_TO_SESSION4res past its status.
type bindConnToSessionRes struct {
	Ok *bindConnToSessionResOk `xdr:"arm"`
}

// bindConnToSessionResOk is BIND_CONN_TO_SESSION4resok (RFC 8881 section
// 18.34.2).
type bindConnToSessionResOk struct {
	SessionID [16]byte
	Dir       uint32 // bctsr_dir: the channels the connection is bound to
	UseRDMA   bool   // bctsr_use_conn_in_rdma_mode
}

// The directions BIND_CONN_TO_SESSION asks for, and the ones it answers (RFC
// 8881 section 18.34.1 and section 18.34.2).
const (
	bindFore       = 1 // CDFC4_FORE, and CDFS4_FORE
	bindBack       = 2 // CDFC4_BACK, and CDFS4_BACK
	bindBoth       = 3 // CDFC4_FORE_OR_BOTH, and CDFS4_BOTH as an answer
	bindBackOrBoth = 7 // CDFC4_BACK_OR_BOTH
)

// BindConnToSession binds the connection the call came on to the channels of a
// session (RFC 8881 section 18.34; RFC 21 section 3.4) and answers the ones it
// is bound to. It is the only operation of its COMPOUND. Under SP4_MACH_CRED
// only the machine that made the client binds, and another caller is
// NFS4ERR_WRONG_CRED.
//
// A connection already bound to the session keeps its channels and answers
// them where the request asks for no change; a FORE or BACK that differs from
// what it holds, or a FORE_OR_BOTH or BACK_OR_BOTH that would add the channel it
// lacks, is NFS4ERR_INVAL and nothing changes (section 18.34.3).
//
// decision: a bind refused for the SP4_MACH_CRED owner check is NFS4ERR_WRONG_CRED,
// as DESTROY_SESSION and DESTROY_CLIENTID of the same enforce set answer it.
// RFC 8881 section 18.34.3 requires the owner's principal and names no status,
// and section 15.2's BIND row lists none for it; section 15.1.6.4 defines
// WRONG_CRED as a principal not allowed to modify that piece of state, which a
// binder that is not the owner is. Overturned by a status RFC 8881 names for it.
//
// decision: NFS4ERR_DELAY for a back bind to a session without a back channel,
// since the client may make one with a new session and no status RFC 8881 names
// for it says so better. Overturned by a status RFC 8881 names for it.
//
// A back bind lists the connection on the back channel before its Connect, as
// CREATE_SESSION does, so a close meanwhile does not take the channel's last
// connection from the callbacks the Connect registers. Where that registration
// fails, the connection is taken off again, so the client's retry binds and
// registers instead of being answered as already bound.
func (h *Handlers) BindConnToSession(
	ctx context.Context,
	r *core.Request,
	a bindConnToSessionArgs,
) (bindConnToSessionRes, error) {
	st := r.State.(*protocol.State)
	if st.SeqFirst || !st.Sole {
		return bindConnToSessionRes{}, errNotOnlyOp
	}

	sess, ok := h.Sessions.Get(a.SessionID)
	if !ok {
		return bindConnToSessionRes{}, errBadSession
	}

	if sess.Protect {
		if err := h.ownsClient(ctx, r.Call, sess.Client); err != nil {
			return bindConnToSessionRes{}, err
		}
	}

	fore := st.Bound != nil && st.Bound.Has(sess.ID)
	back := sess.Back != nil && r.Conn != nil && sess.Back.Has(r.Conn)

	var wantFore, wantBack, demand bool

	switch a.Dir {
	case bindFore:
		wantFore, demand = true, true
	case bindBack:
		wantBack, demand = true, true
	case bindBoth:
		wantFore = true
	case bindBackOrBoth:
		wantBack = true
	default:
		return bindConnToSessionRes{}, errBadBack
	}

	if fore || back {
		held := (wantFore && fore) || (wantBack && back)
		if demand {
			held = fore == wantFore && back == wantBack
		}

		if !held {
			return bindConnToSessionRes{}, errBadBack
		}

		return bindConnToSessionRes{Ok: &bindConnToSessionResOk{
			SessionID: sess.ID,
			Dir:       boundDir(fore, back),
		}}, nil
	}

	if wantBack && sess.Back == nil {
		return bindConnToSessionRes{}, &vfs.Delay{Cause: vfs.DelayResources}
	}

	if wantFore {
		if st.Bound == nil || !h.Sessions.Bind(sess, st.Bound) {
			return bindConnToSessionRes{}, errBadSession
		}
	}

	if wantBack {
		// A connection with no state of its own carries no allocator for a
		// callback's XIDs, so it binds no back channel: the session is
		// answered the same as one it does not hold.
		if st.Bound == nil {
			return bindConnToSessionRes{}, errBadSession
		}

		err := sess.Back.Bind(r.Conn, st.Bound)
		if errors.Is(err, protocol.ErrBindClosed) {
			return bindConnToSessionRes{}, errBadSession
		}

		// A silent channel stays silent, so no Connect clears the client's
		// path down for it: the bind is answered done, and SEQUENCE answers
		// SEQ4_STATUS_BACKCHANNEL_FAULT, on which the client must destroy
		// the session, with the path down flag kept until a back channel is
		// available (RFC 8881 section 18.46.3).
		if err == nil {
			err = h.register(ctx, r.Call, sess)
			if err != nil {
				h.Sessions.UnbindFailed(sess.Back, r.Conn)

				return bindConnToSessionRes{}, err
			}
		}
	}

	return bindConnToSessionRes{Ok: &bindConnToSessionResOk{
		SessionID: sess.ID,
		Dir:       boundDir(wantFore, wantBack),
	}}, nil
}

// boundDir is the direction the reply names for a connection bound to the fore
// channel, the back channel, or both.
func boundDir(fore, back bool) uint32 {
	switch {
	case fore && back:
		return bindBoth
	case back:
		return bindBack
	}

	return bindFore
}
