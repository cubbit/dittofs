package v4

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// withSessionGate is ctx with the session's wait gate beside the hold core
// put on it, the call's remaining deadline: in a session, a wait behind a
// clone takes one of the session's places, and past them is answered
// NFS4ERR_DELAY at once (RFC 21 section 9.3). Outside a session, NFSv4.0's,
// it is ctx unchanged, and the call waits within its deadline alone.
//
// The gate finds the session only when the service asks it, as a wait
// begins, so a call that never waits takes no lock of the registry. A session
// the registry no longer holds by then admits no wait.
func (h *Handlers) withSessionGate(ctx context.Context, r *core.Request) context.Context {
	if r.Call.Session == (vfs.SessionRef{}) || h.Sessions == nil {
		return ctx
	}

	cl, ref := r.Call.Client, r.Call.Session

	return vfs.WithWaitGate(ctx, func() (func(), bool) {
		sess := h.Sessions.ByRef(cl, ref)
		if sess == nil {
			return nil, false
		}

		return sess.AdmitWait()
	})
}

// wrapGates puts the session's wait gate on the context of every row of the
// members' table, once, so each operation the service may hold behind a clone
// is counted and no handler carries a call of its own. A row added to the
// table after this call is wrapped with wrapGate.
func (h *Handlers) wrapGates(members *core.OpTable) {
	for _, row := range members.Ops {
		h.wrapGate(row)
	}
}

// wrapGate is row with the session's wait gate on its call's context.
//
// ponytail: the wrap costs a closure per decoded member, and one more with its
// context per member in a session, like wrapBound's. Put the gate on the
// COMPOUND's context once, where core builds it, if the pipeline benchmark
// shows them.
func (h *Handlers) wrapGate(row *core.Op) *core.Op {
	decode := row.Decode
	row.Decode = func(b []byte, v core.Version) (core.Invocation, int, error) {
		inv, n, err := decode(b, v)
		if err != nil {
			return inv, n, err
		}

		call := inv.Call
		inv.Call = func(ctx context.Context, r *core.Request) error {
			return call(h.withSessionGate(ctx, r), r)
		}

		return inv, n, nil
	}

	return row
}
