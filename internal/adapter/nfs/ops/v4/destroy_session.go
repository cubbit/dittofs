package v4

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// destroySessionArgs is DESTROY_SESSION4args (RFC 8881 section 18.37.1).
type destroySessionArgs struct {
	SessionID [16]byte
}

// destroySessionRes is DESTROY_SESSION4res past its status: nothing (RFC 8881
// section 18.37.2).
type destroySessionRes struct{}

// DestroySession ends the session its argument names (RFC 8881 section 18.37;
// RFC 21 section 5.1): the registry drops it and its connections, and, where it
// was the client's last on this node, the service is told with one Disconnect
// that the node no longer lists the client, so the client can be destroyed.
//
// A DESTROY_SESSION that a SEQUENCE named the same session of must be the
// COMPOUND's last operation, its reply having nowhere to be cached once the
// session is gone; without a SEQUENCE it must be the only one, on a connection
// bound to the session. Either way the connection must be bound to the session
// ended, which a SEQUENCE naming another one does not change (section 18.37.3).
// Under SP4_MACH_CRED only the machine that made the client ends its session.
//
// decision: the machine check is the client's Protect, whether or not the
// client named DESTROY_SESSION in must_enforce, since a session ended by
// another principal is the harm the protection is for, and RFC 8881 section
// 18.37.3 leaves the other credentials of such a client undefined. Overturned
// by a client that must allow another principal to end its session.
//
// decision: the reply is NFS4_OK once the session ended, whatever the Disconnect
// answers: the end is done and a refusal of the service would tell the client
// nothing it can act on. A Disconnect that failed is repeated by the node's
// retrier, which reads the record again at each try for the entry's Gen, so a
// later listing is ended too while the adapter serves, and, once it has
// stopped, ends at a newer Gen. Overturned by a client that waits for the node's
// entry to be gone.
func (h *Handlers) DestroySession(
	ctx context.Context,
	r *core.Request,
	a destroySessionArgs,
) (destroySessionRes, error) {
	st := r.State.(*protocol.State)

	sess, ok := h.Sessions.Get(a.SessionID)
	if !ok {
		return destroySessionRes{}, errBadSession
	}

	named := st.SeqFirst && r.Level&^core.NeedsFH >= core.NeedsSession &&
		r.Call.Session == sess.Ref && r.Call.Client == sess.Client

	switch {
	case named && !st.Last:
		return destroySessionRes{}, errNotOnlyOp
	case !st.SeqFirst && !st.Sole:
		return destroySessionRes{}, errNotOnlyOp
	case st.Bound == nil || !st.Bound.Has(sess.ID):
		return destroySessionRes{}, errConnNotBound
	}

	if sess.Protect {
		if err := h.ownsClient(ctx, r.Call, sess.Client); err != nil {
			return destroySessionRes{}, err
		}
	}

	if !h.Sessions.Destroy(ctx, sess.ID) {
		return destroySessionRes{}, nil
	}

	h.release(ctx, r.Call, sess.Client, sess.Ref)

	return destroySessionRes{}, nil
}

// ownsClient is nil where the call proves the machine and is the principal that
// made cl, else StateNotYours, or the error of Owns.
func (h *Handlers) ownsClient(ctx context.Context, call vfs.Call, cl vfs.ClientID) error {
	if !provesMachine(call.Identity) {
		return &vfs.StateError{Kind: vfs.StateNotYours}
	}

	owns, err := h.VFS.Owns(ctx, call, cl)
	if err != nil {
		return err
	}

	if !owns {
		return &vfs.StateError{Kind: vfs.StateNotYours}
	}

	return nil
}

// release tells the service that the node holds no session of cl, its last
// having ended: once inline and, where that fails with an answer a later try
// may change (transient), by the node's retrier, which repeats until it is done.
// Any other refusal is logged at Error and not repeated.
func (h *Handlers) release(
	ctx context.Context,
	call vfs.Call,
	cl vfs.ClientID,
	ref vfs.SessionRef,
) {
	var end entry

	log := h.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	err := h.ended(ctx, call, cl, ref, &end)
	if err == nil {
		return
	}

	// decision: only a transient answer (a Delay or ErrUnavailable) is
	// repeated. An inline Disconnect cut by the request's context, as when
	// its connection closes, is logged as a failed ending and not repeated:
	// a Delay and ErrUnavailable are the only answers a later try can change,
	// and a cut context says nothing about the service. Revisit if a client
	// is seen left listed.
	if !transient(err) {
		log.Error("the end of a session failed and is not repeated", "error", err)

		return
	}

	if h.Retry == nil {
		return
	}

	tok := h.ends.begin(cl)
	call.Identity.Claims.GIDs = slices.Clone(call.Identity.Claims.GIDs)

	h.Retry(func(ctx context.Context) error {
		if !h.ends.current(cl, tok) {
			return nil
		}

		err := h.ended(ctx, call, cl, ref, &end)

		// A call the retrier's Stop cut is not a refusal: it returns the
		// error, and the retrier, whose context is over, drops it.
		if transient(err) || (err != nil && ctx.Err() != nil) {
			return err
		}

		h.ends.end(cl, tok)

		if err != nil {
			log.Error("the end of a session failed and is not repeated", "error", err)
		}

		return nil
	})
}

// ended sends the Disconnect that ends the last session of cl, at the Gen of the
// node's entry in the record as it is now. The first Record it reads gives the
// Gen of the ending, kept in end. Once the adapter has stopped, a later Gen
// ends the repeats: a Connect since then lists a session another adapter holds,
// whose registry this one cannot read.
func (h *Handlers) ended(
	ctx context.Context,
	call vfs.Call,
	cl vfs.ClientID,
	ref vfs.SessionRef,
	end *entry,
) error {
	rec, err := h.VFS.Record(ctx, call, cl)
	if errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleClient}) {
		return nil
	}

	if err != nil {
		return err
	}

	gen := rec.Reach.Gen

	switch {
	case !end.seen:
		end.seen, end.gen = true, gen
	case gen != end.gen && h.Stopped != nil && h.Stopped():
		return nil
	}

	return h.settle(ctx, call, cl, ref, gen)
}

// transient reports whether err is one the retrier's next try may not see: the
// service asking to try again or unreachable.
func transient(err error) bool {
	var d *vfs.Delay

	return errors.As(err, &d) || errors.Is(err, vfs.ErrUnavailable)
}
