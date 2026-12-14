package suite

import (
	"errors"
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

func clients(t *testing.T, newFile func(t *testing.T) File) {
	// A client whose back channel is lost is offered no grant, since a
	// recall it cannot be sent ends in a revocation; only a Connect that
	// re-registers the channel clears that, and grants are offered again.
	t.Run("LostBackChannel", func(t *testing.T) {
		f := newFile(t)
		ctx := t.Context()
		info := vfs.ClientInfo{
			Protocol: vfs.ProtocolNFSv4,
			Name:     []byte("lost-channel"),
			Boot:     [8]byte{1},
			Recovery: vfs.RecoverStatus,
		}

		c, id := connected(t, f, info)
		if err := f.ChannelDown(ctx, c, id); err != nil {
			t.Fatalf("ChannelDown: %v", err)
		}

		if rec, err := f.Record(ctx, c, id); err != nil || !rec.Reach.Down {
			t.Fatalf("the record after ChannelDown: Reach %+v, %v; want Down set", rec.Reach, err)
		}

		if g := openFor(t, f, c, id); g != nil {
			t.Fatalf("an open with the back channel down was offered grant %+v, want none", *g)
		}

		info.HeldID = id

		// A Connect that binds no back channel registers the callbacks and
		// leaves the mark: the renewal still reports the channel down, and
		// no grant is offered.
		got, _, err := f.Connect(ctx, c, info, &vfstest.Callbacks{})
		if err != nil || got != id {
			t.Fatalf("the Connect with no back channel answered %v, %v; want %v", got, err, id)
		}

		if rec, err := f.Record(ctx, c, id); err != nil || !rec.Reach.Down {
			t.Fatalf("the record after a Connect with no back channel: Reach %+v, %v; want Down set",
				rec.Reach, err)
		}

		if st, err := f.Renew(ctx, c, id); err != nil || !st.ChannelDown {
			t.Fatalf("the renewal after a Connect with no back channel: %+v, %v; want ChannelDown",
				st, err)
		}

		if g := openFor(t, f, c, id); g != nil {
			t.Fatalf("an open after a Connect with no back channel was offered grant %+v, want none", *g)
		}

		info.BackChannel = true

		got, _, err = f.Connect(ctx, c, info, &vfstest.Callbacks{})
		if err != nil || got != id {
			t.Fatalf("the Connect re-registering the channel answered %v, %v; want %v",
				got, err, id)
		}

		if rec, err := f.Record(ctx, c, id); err != nil || rec.Reach.Down {
			t.Fatalf("the record after the Connect: Reach %+v, %v; want Down clear", rec.Reach, err)
		}

		if g := openFor(t, f, c, id); g == nil {
			t.Error("an open after the channel is re-registered was offered no grant," +
				" want a read grant")
		}
	})

	// A record released is gone for ChannelDown too: it answers StaleClient.
	t.Run("ChannelDownAfterDestroy", func(t *testing.T) {
		f := newFile(t)
		ctx := t.Context()
		info := vfs.ClientInfo{
			Protocol: vfs.ProtocolNFSv4,
			Name:     []byte("destroyed"),
			Boot:     [8]byte{1},
			Recovery: vfs.RecoverStatus,
		}

		c, id := connected(t, f, info)
		if err := f.Destroy(ctx, c, id); err != nil {
			t.Fatalf("Destroy: %v", err)
		}

		stale := &vfs.StateError{Kind: vfs.StateStaleClient}
		if err := f.ChannelDown(ctx, c, id); !errors.Is(err, stale) {
			t.Errorf("ChannelDown of a destroyed client: %v, want StateError StaleClient", err)
		}
	})
}

// connected proposes and connects the two-step client info on f's call, and
// answers the call as that client's, with a session, and its ID.
func connected(t *testing.T, f File, info vfs.ClientInfo) (vfs.Call, vfs.ClientID) {
	t.Helper()

	c := f.Call

	p, err := f.Propose(t.Context(), c, info)
	if err != nil {
		t.Fatalf("Propose: %v", err)
	}

	info.Proposal = &p

	id, _, err := f.Connect(t.Context(), c, info, &vfstest.Callbacks{})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}

	c.Caps, c.Client, c.Session = vfs.NFSv4Caps, id, vfs.SessionRef{ID: 1}

	return c, id
}

// openFor opens f's file for reading as client id, asking for a read grant,
// closes the open and answers the grant offered.
func openFor(t *testing.T, f File, c vfs.Call, id vfs.ClientID) *vfs.CachingGrant {
	t.Helper()

	r, err := f.Open(t.Context(), c, vfs.OpenRequest{
		H: f.H, Disposition: vfs.OpenExisting, Access: vfs.ReadData, Want: vfs.GrantRead,
		Owner: vfs.LockOwner{Client: id, Name: []byte("owner")},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if _, err := f.Close(t.Context(), c, r.Ref, vfs.Seqs{}); err != nil {
		t.Fatalf("Close: %v", err)
	}

	return r.Grant
}
