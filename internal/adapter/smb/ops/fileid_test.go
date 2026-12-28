package ops

import (
	"math"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The tree a chain's members are on in these tests, and another of the session.
const (
	onTree    = 1
	otherTree = 2
)

const (
	statusOK            core.Status = 0
	statusFileClosed    core.Status = 0xC0000128
	statusInvalidHandle core.Status = 0xC0000008
)

// relatedID is the FileId MS-SMB2 3.2.4.1.4 has a related member send.
var relatedID = wire.FileID{Persistent: math.MaxUint64, Volatile: math.MaxUint64}

// newChain is a chain's state on onTree, whose session has otherTree too.
func newChain() *protocol.State {
	files := &protocol.FileIDs{}
	files.AddTree(onTree)
	files.AddTree(otherTree)
	return &protocol.State{Tree: &protocol.Tree{ID: onTree}, Files: files}
}

// enter adds an open of tree, which the service knows as n, to s's table.
func enter(t *testing.T, s *protocol.State, tree uint32, n vfs.OpenID) wire.FileID {
	t.Helper()
	id, err := s.Files.Add(protocol.Open{Tree: tree, Ref: vfs.OpenRef{Kind: vfs.RefOpened, State: vfs.StateRef{Shard: 7}, Open: n}})
	if err != nil {
		t.Fatalf("Add of open %d: %v", n, err)
	}
	return id
}

// A FileId names an open of the request's tree, and a related member is on the
// chain's current open whatever it sends: the last a member used or made, gone
// once it left the table (MS-SMB2 3.3.5.2.7.2).
func TestAMembersFileIDNamesItsOpen(t *testing.T) {
	type ids struct{ a, b, other, ones wire.FileID }
	for _, c := range []struct {
		name string
		// before is the chain's members before, nil for a request that is not a
		// related member.
		before func(t *testing.T, s *protocol.State, i ids)
		sends  func(i ids) wire.FileID
		want   vfs.OpenID
		status core.Status
	}{
		{"its own FileId", nil, func(i ids) wire.FileID { return i.a }, 10, statusOK},
		{"another tree's", nil, func(i ids) wire.FileID { return i.other }, 0, statusFileClosed},
		{"all ones, not related", nil, func(i ids) wire.FileID { return i.ones }, 0, statusFileClosed},
		{"related, and no member had a file", func(*testing.T, *protocol.State, ids) {}, func(i ids) wire.FileID { return i.ones }, 0, statusInvalidHandle},
		{"related, sending a FileId where no member had a file", func(*testing.T, *protocol.State, ids) {}, func(i ids) wire.FileID { return i.a }, 0, statusInvalidHandle},
		{"related, after a member whose FileId named nothing", func(t *testing.T, s *protocol.State, i ids) {
			if _, err := openOf(&core.Request{State: s}, i.other); statusOf(err) != statusFileClosed {
				t.Fatalf("a member that sends another tree's FileId: %v", err)
			}
		}, func(i ids) wire.FileID { return i.a }, 0, statusFileClosed},
		{"related, after a member that sent a FileId", func(t *testing.T, s *protocol.State, i ids) {
			mustOpenOf(t, s, i.a)
		}, func(i ids) wire.FileID { return i.ones }, 10, statusOK},
		{"related, sending another open's FileId", func(t *testing.T, s *protocol.State, i ids) {
			mustOpenOf(t, s, i.a)
		}, func(i ids) wire.FileID { return i.b }, 10, statusOK},
		{"related, sending a FileId that names nothing", func(t *testing.T, s *protocol.State, i ids) {
			mustOpenOf(t, s, i.a)
		}, func(i ids) wire.FileID { return i.other }, 10, statusOK},
		{"related, after a member that made another open", func(t *testing.T, s *protocol.State, i ids) {
			b := mustOpenOf(t, s, i.b)
			mustOpenOf(t, s, i.a)
			setCurrent(s, b)
		}, func(i ids) wire.FileID { return i.ones }, 11, statusOK},
		{"related, after the current open was closed", func(t *testing.T, s *protocol.State, i ids) {
			mustOpenOf(t, s, i.a)
			s.Files.Remove(i.a)
		}, func(i ids) wire.FileID { return i.ones }, 0, statusFileClosed},
		{"related, after another open was closed", func(t *testing.T, s *protocol.State, i ids) {
			mustOpenOf(t, s, i.a)
			s.Files.Remove(i.b)
		}, func(i ids) wire.FileID { return i.ones }, 10, statusOK},
		{"related, on a tree the current open is not on", func(t *testing.T, s *protocol.State, i ids) {
			mustOpenOf(t, s, i.a)
			s.Tree = &protocol.Tree{ID: otherTree}
		}, func(i ids) wire.FileID { return i.ones }, 0, statusFileClosed},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newChain()
			i := ids{enter(t, s, onTree, 10), enter(t, s, onTree, 11), enter(t, s, otherTree, 12), relatedID}
			if c.before != nil {
				c.before(t, s, i)
				s.Chained = true
			}
			open, err := openOf(&core.Request{State: s}, c.sends(i))
			if got := statusOf(err); got != c.status || open.Ref.Open != c.want {
				t.Errorf("open %d, status %#x; want open %d, %#x", open.Ref.Open, uint32(got), c.want, uint32(c.status))
			}
		})
	}
}

// mustOpenOf is openOf of a FileId that has to name an open.
func mustOpenOf(t *testing.T, s *protocol.State, id wire.FileID) protocol.Open {
	t.Helper()
	open, err := openOf(&core.Request{State: s}, id)
	if err != nil {
		t.Fatalf("the open %+v names: %v", id, err)
	}
	return open
}

// An open the service answers gone is STATUS_FILE_CLOSED and leaves the table,
// so its FileId names nothing next. One that is another client's or
// principal's is answered the same and stays, as it does after any other
// refusal, and as the chain's current open does when another's is gone.
func TestAnOpenTheServiceNoLongerHasLeavesTheTable(t *testing.T) {
	for _, c := range []struct {
		err    error
		status core.Status
		stays  bool
	}{
		{&vfs.StateError{Kind: vfs.StateBadState}, statusFileClosed, false},
		{&vfs.StateError{Kind: vfs.StateStaleState}, statusFileClosed, false},
		{&vfs.StateError{Kind: vfs.StateStaleClient}, statusFileClosed, false},
		{&vfs.StateError{Kind: vfs.StateNotYours}, statusFileClosed, true},
		{&vfs.StateError{Kind: vfs.StateOpenMode}, statusAccessDenied, true},
		{vfs.ErrAccess, statusAccessDenied, true},
	} {
		t.Run(c.err.Error(), func(t *testing.T) {
			f := newOpened(t, 1)
			s := newChain()
			id, err := s.Files.Add(protocol.Open{Tree: onTree, Ref: f.refs[0]})
			if err != nil {
				t.Fatalf("Add: %v", err)
			}
			other := enter(t, s, onTree, 11)
			open := mustOpenOf(t, s, id)
			f.Faults.Fail(vfs.OpRead, c.err)
			_, err = f.Rec.Read(t.Context(), f.call, open.Ref, 0, make([]byte, 1))
			err = afterCall(s, open, err)
			if got, _, _, _ := errorTable(holds{}).Map(err, &core.Op{Code: wire.CommandRead}, 0x0311); got != c.status {
				t.Errorf("the call is answered %#x (%v), want %#x", uint32(got), err, uint32(c.status))
			}
			if _, err := openOf(&core.Request{State: s}, id); (err == nil) != c.stays {
				t.Errorf("the same FileId again: %v; want it found %t", err, c.stays)
			}
			s.Chained = true
			if _, err := openOf(&core.Request{State: s}, relatedID); (err == nil) != c.stays {
				t.Errorf("a related member after it: %v; want it found %t", err, c.stays)
			}
			s.Chained = false
			if got := mustOpenOf(t, s, other); got.Ref.Open != 11 {
				t.Errorf("another FileId names open %d, want 11", got.Ref.Open)
			}
		})
	}
	if err := afterCall(newChain(), protocol.Open{}, nil); err != nil {
		t.Errorf("a call that succeeded: %v, want nil", err)
	}
}
