package ops

import (
	"errors"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// errFileClosed is a FileId that names no open of the request's tree.
var errFileClosed = errors.New("smb: a FileId that names no open")

// openOf is the open a request that sends id is on, one of its tree, and makes
// it the chain's current one. A related member is on the last open a member
// before it named or made, whatever FileId it sends itself, and is core.ErrNoFH
// where none did (MS-SMB2 3.3.5.2.7.2). An id that names no open is errFileClosed, as
// all ones is in any other request, and the related members after it are
// answered the same. A row that calls it needs a tree, so r's state has one and
// the session's table.
//
// A handler calls it before it refuses the request for anything else, so that a
// chain's CLOSE closes the file of a refused member (RFC 22 §16.5).
//
// On 3.x it also names the open in r's Call, so that the service judges each call the
// request makes by the open's channel sequence (RFC 22 §6.5).
//
// decision: a member with no FileId, such as an ECHO, leaves the current open as
// it was, where MS-SMB2 3.3.5.2.7.2 has the members after it refused.
// Overturned if a client is seen to count on the refusal.
//
// decision: the current open is looked up in the table again and never taken
// from the chain's copy, so one closed by a member of the chain, by another
// request or with its tree is gone without anything clearing it, a named
// pipe's included. The cost is one hold of the table's lock for each related
// member. Overturned if a mutex profile shows that lock.
func openOf(r *core.Request, id wire.FileID) (protocol.Open, error) {
	s := r.State.(*protocol.State)
	if s.Chained {
		if s.Current == nil {
			return protocol.Open{}, core.ErrNoFH
		}
		id = s.Current.ID
	}
	open, ok := s.Files.Get(s.Tree.ID, id)
	if !ok {
		setCurrent(s, protocol.Open{ID: id})
		if !s.Files.HasTree(s.Tree.ID) { // it ended while the request was held
			return protocol.Open{}, core.ErrNoTree
		}
		return protocol.Open{}, errFileClosed
	}
	setCurrent(s, open)
	if r.Version >= wire.Dialect300 {
		r.Call.Channel.Open = open.Ref.Open
	}
	return open, nil
}

// setCurrent makes open the chain's current open.
func setCurrent(s *protocol.State, open protocol.Open) {
	s.Slot = open
	s.Current = &s.Slot
}

// afterCall is err, what a service call on open was answered, having dropped
// the open's entry when err says the service no longer has it, so a later
// request with its FileId reaches no service call. An open of another client or
// principal is live, and its entry stays.
func afterCall(s *protocol.State, open protocol.Open, err error) error {
	var state *vfs.StateError
	if errors.As(err, &state) {
		switch state.Kind {
		case vfs.StateBadState, vfs.StateStaleState, vfs.StateStaleClient:
			s.Files.Remove(open.ID)
		}
	}
	return err
}
