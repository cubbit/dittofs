package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/caps"
)

// guest is the client of one guest session, which never recovers.
func guest(name string) Client {
	c := smb(name)
	c.Recovery = entity.RecoverNever
	return c
}

// guestSession connects a guest's client, answering its caller and the Gen
// its session's end passes back.
func (f *fixture) guestSession(t *testing.T, name string) (Caller, uint64) {
	t.Helper()
	id, gen, err := f.Connect(ctx, guest(name), nil)
	if err != nil {
		t.Fatalf("Connect of guest %s: %v", name, err)
	}
	return Caller{Client: id, Principal: entity.AnonymousPrincipal, Sessioned: true, Caps: caps.SMBCaps}, gen
}

// The end of a guest's session, by a logoff or by its connection dropping,
// closes its open and releases its record, and leaves another guest's.
func TestAGuestSessionsEndClosesItsOpensAndDropsItsRecord(t *testing.T) {
	for name, logoff := range map[string]bool{"logoff": true, "disconnect": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			first, second := entity.SessionRef{ID: 1}, entity.SessionRef{ID: 2} // on this node, as Connect lists it
			a, gen := f.guestSession(t, "session 1")
			b, _ := f.guestSession(t, "session 2")
			mine, theirs := anyFile(), anyFile()
			f.mustOpen(t, a, mine, OpenRequest{Access: rd, Deny: wr, Session: first})
			f.mustOpen(t, b, theirs, OpenRequest{Access: rd, Deny: wr, Session: second})

			if kept, err := f.Disconnect(ctx, a.Client, first, SessionEnd{Logoff: logoff, Last: true, Gen: gen}); err != nil || kept != 0 {
				t.Fatalf("the guest session's end: Gen %d, %v; want zero, the entry gone", kept, err)
			}
			if _, err := f.Record(ctx, a.Client); !errors.Is(err, ErrStaleClient) {
				t.Errorf("the ended guest's record: %v, want it released, ErrStaleClient", err)
			}
			pc := f.caller(t, smb("pc"))
			if _, err := f.open(pc, mine, OpenRequest{Access: wr}); err != nil {
				t.Errorf("a write open of the ended guest's file: %v, want its open closed", err)
			}
			if _, err := f.open(pc, theirs, OpenRequest{Access: wr}); !errors.Is(err, ErrShareViolation) {
				t.Errorf("a write open of the other guest's file: %v, want ErrShareViolation, its open kept", err)
			}
		})
	}
}

// A live guest's record is joined by no other session, of a guest or of a
// machine, and a guest joins no machine's; once no live node lists it, a
// Connect under its own name finds it again.
func TestNoSessionJoinsAGuestsRecord(t *testing.T) {
	f := newFixture(t)
	mine, _ := f.guestSession(t, "guest")
	f.caller(t, smb("machine"))
	for _, tc := range []struct {
		what string
		c    Client
	}{
		{"another guest under a live guest's name", guest("guest")},
		{"a machine under a guest's name", smb("guest")},
		{"a guest under a machine's name", guest("machine")},
	} {
		if id, _, err := f.Connect(ctx, tc.c, nil); !errors.Is(err, ErrClientInUse) {
			t.Errorf("%s: client %d, %v; want ErrClientInUse", tc.what, id, err)
		}
	}
	g := f.restart(t) // no live node lists the guest's record now
	if id, _, err := g.Connect(ctx, smb("guest"), nil); !errors.Is(err, ErrClientInUse) {
		t.Errorf("a machine under a guest's name after a restart: client %d, %v; want ErrClientInUse", id, err)
	}
	if id, _, err := g.Connect(ctx, guest("guest"), nil); err != nil || id != mine.Client {
		t.Errorf("a guest under its name with no live node listing it: client %d, %v; want its record, client %d", id, err, mine.Client)
	}
}

// A guest's open is granted with no lease or oplock, and a durable or
// persistent one is refused, as no later session could reconnect it.
func TestAGuestHoldsNoGrantAndNoDurableOpen(t *testing.T) {
	f := newFixture(t)
	a, _ := f.guestSession(t, "session 1")
	for name, key := range map[string]LeaseKey{"lease": {1}, "oplock": {}} {
		res, err := f.Opens().Open(ctx, a, anyFile(), OpenRequest{Access: rd, Session: s1, Lease: key, Want: rwh})
		if err != nil || res.Grant != nil {
			t.Errorf("a guest's open asking for a %s: grant %+v, %v; want the open with none", name, res.Grant, err)
		}
	}
	for _, d := range []entity.Durability{entity.DurabilityDurable, entity.DurabilityPersistent} {
		if _, err := f.open(a, anyFile(), keep(OpenRequest{Access: rd}, d, s1, time.Minute, 1)); !errors.Is(err, ErrInvalid) {
			t.Errorf("a guest's open of durability %v: %v, want ErrInvalid", d, err)
		}
	}
}

// A guest's record left by a restart is told of the loss and holds no grace
// open: a shard only guests held state in grants at once.
func TestAGuestHoldsNoGraceOpen(t *testing.T) {
	f := newFixture(t)
	a, _ := f.guestSession(t, "session 1")
	file := in(5)
	f.mustOpen(t, a, file, OpenRequest{Access: rd, Deny: wr, Session: s1})
	g := f.restart(t)
	if got := g.sink.takeRevoked(); len(got) != 1 || got[0].Client != a.Client || got[0].Reason != RevokedShardState {
		t.Errorf("told of the shard's loss: %+v, want the guest's client", got)
	}
	if _, err := g.open(g.caller(t, smb("pc")), file, OpenRequest{Access: wr}); err != nil {
		t.Errorf("an open after a restart in a shard only a guest held state in: %v, want it granted", err)
	}
}
