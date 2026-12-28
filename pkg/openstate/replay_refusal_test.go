package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// A replay by another principal, one naming another lease key than its open's,
// and one naming a key where an oplock covers the open are ErrAccess, from
// whichever session or share they come and once the open is disconnected too.
// Any other is answered the open and the grant it holds on the open's session
// and share, and is ErrCreateInUse elsewhere. The open is left as it was.
// Catches the session judged first, and a key not compared with an oplock's
// open.
func TestAReplayIsRefusedBeforeItsSessionIsJudged(t *testing.T) {
	mine, other := LeaseKey{1}, LeaseKey{2}
	for name, c := range map[string]struct {
		lease    LeaseKey // the create's
		want     GrantKind
		stranger bool // the replay's
		key      LeaseKey
		refused  bool
	}{
		"by another principal, of a leased open":        {lease: mine, want: rh, stranger: true, key: mine, refused: true},
		"by another principal, of an open caching none": {stranger: true, refused: true},
		"naming another key than the open's":            {lease: mine, want: rh, key: other, refused: true},
		"naming a key where an oplock covers the open":  {want: rwh, key: other, refused: true},
		"naming the open's key":                         {lease: mine, want: rh, key: mine},
		"naming no key where a lease covers the open":   {lease: mine, want: rh},
		"naming no key where an oplock covers the open": {want: rwh},
		"naming a key where nothing covers the open":    {key: other},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a, file := f.caller(t, smb("pc-a")), anyFile()
			r := keep(OpenRequest{Access: rd, Lease: c.lease, Want: c.want}, entity.DurabilityDurable, s1, time.Minute, 1)
			o, g := f.grantOpen(t, a, file, r)
			if (g != nil) != (c.want != GrantNone) {
				t.Fatalf("the create's grant %+v, asked %v", g, c.want)
			}
			who, again := a, r
			if again.Replay, again.Lease = true, c.key; c.stranger {
				who.Principal = entity.NewUser()
			}
			elsewhere := ErrCreateInUse
			if c.refused {
				elsewhere = ErrAccess
			}
			res, err := f.Opens().Replay(ctx, who, file.Share, again)
			switch {
			case c.refused:
				if !errors.Is(err, ErrAccess) {
					t.Errorf("on the open's session: %v, want ErrAccess", err)
				}
			case err != nil || !res.Replayed || res.Open.ID != o.ID || (res.Grant != nil) != (g != nil) || g != nil && res.Grant.Kind != g.Kind:
				t.Errorf("on the open's session: %+v, %v; want the open and its grant %+v", res, err, g)
			}
			if _, err := f.Opens().Replay(ctx, who, entity.NewShareID(), again); !errors.Is(err, elsewhere) {
				t.Errorf("on another share: %v, want %v", err, elsewhere)
			}
			away := again
			away.Session = s2
			if _, err := f.Opens().Replay(ctx, who, file.Share, away); !errors.Is(err, elsewhere) {
				t.Errorf("on another session: %v, want %v", err, elsewhere)
			}

			r.Replay = true
			if res, err := f.Opens().Replay(ctx, a, file.Share, r); err != nil || res.Open.ID != o.ID || (res.Grant != nil) != (g != nil) {
				t.Errorf("the create's own replay after them: %+v, %v; want the open as it was", res, err)
			}
			if c.want == GrantNone {
				return // its session's end closes it
			}
			f.disconnect(t, a, s1)
			for on, late := range map[string]OpenRequest{"another session": away, "the session that ended": again} {
				if _, err := f.Opens().Replay(ctx, who, file.Share, late); !errors.Is(err, elsewhere) {
					t.Errorf("once the open is disconnected, on %s: %v, want %v", on, err, elsewhere)
				}
			}
		})
	}
}

// A replay naming a lease key is answered its open where the create was refused
// that key, since another user of its client holds it, and where a break took
// all an oplock cached: nothing covers the open. Catches a create that
// succeeded reported to its client as failed.
func TestAReplayNamingAKeyItsOpenWasRefused(t *testing.T) {
	f := newFixture(t)
	alice, b := f.caller(t, smb("pc-a")), f.caller(t, smb("pc-b"))
	bob := alice
	bob.Principal = entity.NewUser()
	f.mustOpen(t, alice, anyFile(), OpenRequest{Access: rd, Lease: LeaseKey{1}, Want: rh, Session: s1})
	file := anyFile()
	r := keep(OpenRequest{Access: rd, Lease: LeaseKey{1}, Want: rh}, entity.DurabilityDurable, s1, time.Minute, 1)
	refused, g := f.grantOpen(t, bob, file, r)
	if g != nil {
		t.Fatalf("bob's open under alice's key: grant %+v, want none", g)
	}
	r.Replay = true
	if res, err := f.Opens().Replay(ctx, bob, file.Share, r); err != nil || res.Open.ID != refused.ID {
		t.Errorf("its replay naming that key: open %v, %v; want open %v", res.Open.ID, err, refused.ID)
	}

	cached := anyFile()
	q := keep(OpenRequest{Access: rd, Want: rwh}, entity.DurabilityDurable, s1, time.Minute, 2)
	broken, g := f.grantOpen(t, alice, cached, q)
	if _, err := f.open(b, cached, OpenRequest{Access: rd | wr}); delayedFor(err) != DelayRecall {
		t.Fatalf("another client's open for writing: %v, want the oplock recalled first", err)
	}
	q.Replay, q.Lease = true, LeaseKey{2}
	if _, err := f.Opens().Replay(ctx, alice, cached.Share, q); !errors.Is(err, ErrAccess) {
		t.Errorf("a replay naming a key before the break is answered: %v, want ErrAccess", err)
	}
	if err := f.ack(alice, g, GrantNone); err != nil {
		t.Fatal(err)
	}
	if res, err := f.Opens().Replay(ctx, alice, cached.Share, q); err != nil || res.Open.ID != broken.ID {
		t.Errorf("a replay naming a key once the oplock is gone: open %v, %v; want open %v", res.Open.ID, err, broken.ID)
	}
}
