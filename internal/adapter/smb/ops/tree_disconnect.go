package ops

import (
	"context"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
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

// treeDisconnect ends the request's tree (MS-SMB2 3.3.5.8), takes it out of
// the session's FileId table and leaves its chain none. A tree another request
// ended first is core.ErrNoTree.
//
// ponytail: it closes no open, since no command makes one yet. Close each open
// RemoveTree answers once one does.
func (*Handlers) treeDisconnect(_ context.Context, r *core.Request, _ treeDisconnectRequest) (treeDisconnectResponse, error) {
	s := r.State.(*protocol.State)
	t := s.Tree
	s.Tree, s.TreeMade = nil, false
	if t == nil || !s.Session.Trees.Remove(t.ID) {
		return treeDisconnectResponse{}, core.ErrNoTree
	}
	s.Files.RemoveTree(t.ID)
	return treeDisconnectResponse{}, nil
}
