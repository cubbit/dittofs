package ops

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// treeDisconnectRequest is MS-SMB2 2.2.11's TREE_DISCONNECT request.
type treeDisconnectRequest struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}

// treeDisconnectResponse is MS-SMB2 2.2.12's TREE_DISCONNECT response.
type treeDisconnectResponse struct {
	_ uint16 `smb2:"size=4"`
	_ uint16
}

// treeDisconnect ends the request's tree (MS-SMB2 3.3.5.8), closes its opens
// and leaves its chain none. A tree another request ended first is
// core.ErrNoTree. It succeeds whatever a Close answered: an open left open ends
// with its session.
func (h *Handlers) treeDisconnect(ctx context.Context, r *core.Request, _ treeDisconnectRequest) (treeDisconnectResponse, error) {
	s := r.State.(*protocol.State)
	t := s.Tree
	s.Tree, s.TreeMade = nil, false
	if t == nil || !s.Session.Trees.Remove(t.ID) {
		return treeDisconnectResponse{}, core.ErrNoTree
	}
	h.closeAll(ctx, r, s.Files.RemoveTree(t.ID))
	return treeDisconnectResponse{}, nil
}

// closeAll closes opens, which left the session's table, one after another on
// one context the connection's close does not end, then repeats on the backoff
// of a held request those whose error waiting may clear, until that context
// ends (RFC 20 §4.3). A named pipe is closed with no service call.
func (h *Handlers) closeAll(ctx context.Context, r *core.Request, opens []protocol.Open) {
	opens = slices.DeleteFunc(opens, func(o protocol.Open) bool {
		if o.Pipe != nil {
			o.Pipe.Close()
		}
		return o.Pipe != nil
	})
	if len(opens) == 0 {
		return
	}
	ctx, cancel := r.Outlast(ctx)
	defer cancel()
	for wait := core.RedriveFirst; ; wait = min(2*wait, core.RedriveMax) {
		opens = slices.DeleteFunc(opens, func(o protocol.Open) bool {
			if ctx.Err() != nil {
				return false
			}
			_, err := h.VFS.Close(ctx, r.Call, o.Ref, vfs.Seqs{})
			return !held(err)
		})
		if len(opens) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// held reports an error RFC 22 §16.5 holds a request on: grace, an
// unavailable store, and every delay but a spent memory pool's and one of a
// share that moved away.
func held(err error) bool {
	return errors.Is(err, vfs.ErrGrace) || errors.Is(err, vfs.ErrUnavailable) || errors.Is(err, vfs.ErrDelay) &&
		!errors.Is(err, &vfs.Delay{Cause: vfs.DelayResources}) &&
		!errors.Is(err, &vfs.Delay{Cause: vfs.DelayFrozen, Moved: true})
}
