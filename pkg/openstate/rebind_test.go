package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/vfs/caps"
)

// rebinding is c as a two-step client's Connect with no proposal sends it: the
// client ID it holds, and the Boot it connects under.
func rebinding(c Client, id entity.ClientID, boot byte) Client {
	c.HeldID = id
	c.Boot = [8]byte{boot}

	return c
}

// byName reads the confirmed record under c's name, failing the test on an
// error.
func (f *fixture) byName(t *testing.T, c Client) (Client, bool) {
	t.Helper()

	rec, found, _, err := f.ByName(ctx, c.Protocol, c.Name, c.Owner)
	if err != nil {
		t.Fatalf("ByName: %v", err)
	}

	return rec, found
}

// A two-step client's Connect with no proposal that holds the record's ID
// under its Boot answers that ID and changes nothing, for both two-step kinds.
func TestRebindKeepsTheRecord(t *testing.T) {
	for _, kind := range []entity.RecoveryKind{entity.RecoverStatus, entity.RecoverRefusal} {
		t.Run(kind.String(), func(t *testing.T) {
			f := newFixture(t)
			c := nfs("a", 5, entity.NewUser())
			c.Recovery = kind
			id := f.connect(t, c)

			got, _, err := f.Connect(ctx, rebinding(c, id, 5), nil)
			if err != nil || got != id {
				t.Fatalf("rebind of ID %d: answered %d, %v; want that ID", id, got, err)
			}

			if n := len(f.sink.endedOf(id)); n != 0 {
				t.Errorf("the rebind ended the client %d times, want 0", n)
			}
		})
	}
}

// A Connect with no proposal that holds no ID is ErrInvalid before any record
// is read: the record under the name, and a name with none, are left as they
// were and no ID is minted.
func TestRebindWithoutAnIDIsInvalid(t *testing.T) {
	f := newFixture(t)
	c := nfs("a", 5, entity.NewUser())
	id := f.connect(t, c)

	for _, boot := range []byte{5, 6} {
		got, _, err := f.Connect(ctx, rebinding(c, 0, boot), nil)
		if got != 0 || !errors.Is(err, ErrInvalid) {
			t.Errorf("boot %d holding no ID: ID %d, %v; want 0, ErrInvalid", boot, got, err)
		}
	}

	none := nfs("none", 5, entity.NewUser())
	if _, _, err := f.Connect(ctx, none, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("an unknown name holding no ID: %v, want ErrInvalid", err)
	}

	if rec, err := f.Record(ctx, id); err != nil || rec.Boot != c.Boot {
		t.Errorf("after the refusals: %+v, %v; want the record as it was", rec.ClientRecord, err)
	}

	if _, found := f.byName(t, none); found {
		t.Error("a record was created for a Connect that held no ID")
	}
}

// A Connect that holds no ID reads no record: a lapsed one is not expired by
// it, so the answer is ErrInvalid and the client is not ended.
func TestRebindWithoutAnIDReadsNoRecord(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.Table.sink = f.sink // no lease timer: only the Connect could expire the record
	c := nfs("a", 5, entity.NewUser())
	id := f.connect(t, c)
	f.clock.advance(leasePeriod + time.Second)

	if _, _, err := f.Connect(ctx, rebinding(c, 0, 5), nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a lapsed record, no held ID: %v, want ErrInvalid", err)
	}

	if n := len(f.sink.endedOf(id)); n != 0 {
		t.Errorf("a call holding no ID ended the client %d times, want 0", n)
	}
}

// A name with no confirmed record is ErrStaleClient and gets none, however
// the held ID looks: no record holds it.
func TestRebindOfAnUnknownNameIsStaleAndWritesNothing(t *testing.T) {
	f := newFixture(t)
	c := nfs("a", 5, entity.NewUser())

	if _, _, err := f.Connect(ctx, rebinding(c, 7, 5), nil); !errors.Is(err, ErrStaleClient) {
		t.Fatalf("a name with no record: %v, want ErrStaleClient", err)
	}

	if _, found := f.byName(t, c); found {
		t.Error("a Connect with no proposal created a record")
	}

	if _, err := f.Record(ctx, 7); !errors.Is(err, ErrStaleClient) {
		t.Errorf("the held ID 7 now reads %v, want ErrStaleClient", err)
	}
}

// A lapsed record is expired as the timer would, once, and the call is
// ErrStaleClient: it does not revive the record and mints no ID.
func TestRebindOfALapsedRecordExpiresItAndIsStale(t *testing.T) {
	f0 := newFixture(t)
	f := unstarted(t, f0.fs, f0.clock)
	f.Table.sink = f.sink // no lease timer: only the Connect could expire the record
	c := nfs("a", 5, entity.NewUser())
	id := f.connect(t, c)
	f.clock.advance(leasePeriod + time.Second)

	if _, _, err := f.Connect(ctx, rebinding(c, id, 5), nil); !errors.Is(err, ErrStaleClient) {
		t.Fatalf("a lapsed record: %v, want ErrStaleClient", err)
	}

	if n := len(f.sink.endedOf(id)); n != 1 {
		t.Errorf("ClientEnded raised %d times, want once", n)
	}

	if _, found := f.byName(t, c); found {
		t.Error("the name still has a record after its lapsed one was expired")
	}
}

// A Boot other than the record's, older or newer, is ErrStaleClient and
// reboots nothing: the record keeps its ID and Boot and its state, for both
// two-step kinds.
func TestRebindWithAnotherBootKeepsTheRecord(t *testing.T) {
	for _, kind := range []entity.RecoveryKind{entity.RecoverStatus, entity.RecoverRefusal} {
		for _, boot := range []byte{0, 4, 6} {
			f := newFixture(t)
			c := nfs("a", 5, entity.NewUser())
			c.Recovery = kind
			id := f.connect(t, c)

			_, _, err := f.Connect(ctx, rebinding(c, id, boot), nil)
			if !errors.Is(err, ErrStaleClient) {
				t.Errorf(
					"%s boot %d against a record under 5: %v, want ErrStaleClient",
					kind,
					boot,
					err,
				)
			}

			rec, err := f.Record(ctx, id)
			if err != nil || rec.Boot != c.Boot {
				t.Errorf(
					"%s boot %d: record %+v, %v; want ID %d kept",
					kind,
					boot,
					rec.ClientRecord,
					err,
					id,
				)
			}

			if n := len(f.sink.endedOf(id)); n != 0 {
				t.Errorf("%s boot %d ended the client %d times, want 0", kind, boot, n)
			}
		}
	}
}

// A late call for an ID that ended does not take over the client that took
// its name under the same Boot: that client is reached by its own confirm.
func TestRebindOfAnEndedIDLeavesTheNewerClient(t *testing.T) {
	f := newFixture(t)
	c := nfs("a", 5, entity.NewUser())
	old := f.connect(t, c)

	if err := f.Destroy(ctx, Caller{Client: old, Principal: c.Owner}); err != nil {
		t.Fatal(err)
	}

	newer := f.connect(t, c)
	if newer == old {
		t.Fatalf("a confirm after the destroy kept ID %d, want a new one", old)
	}

	if _, _, err := f.Connect(ctx, rebinding(c, old, 5), nil); !errors.Is(err, ErrStaleClient) {
		t.Fatalf("the ended ID %d: %v, want ErrStaleClient", old, err)
	}

	if got, found := f.byName(t, c); !found || got.ID != newer {
		t.Errorf("the name holds %d, %v; want ID %d kept", got.ID, found, newer)
	}
}

// The checks run in order: a lapsed record is stale before the principal is
// read, the principal and a protected record's proof before the held ID and
// the Boot.
func TestRebindChecksRunInOrder(t *testing.T) {
	alice, bob := entity.NewUser(), entity.NewUser()
	unproved := func(c Client) Client { c.Proved = false; return c }

	cases := map[string]struct {
		call  func(c Client, id entity.ClientID) Client
		lapse bool
		want  error
	}{
		"another principal, a wrong ID and Boot": {
			call: func(c Client, id entity.ClientID) Client {
				c.Owner = bob

				return rebinding(c, id+1, 9)
			},
			want: ErrClientInUse,
		},
		"an unproved owner, a wrong Boot": {
			call: func(c Client, id entity.ClientID) Client { return unproved(rebinding(c, id, 9)) },
			want: ErrClientInUse,
		},
		"another principal, lapsed": {
			call: func(c Client, id entity.ClientID) Client {
				c.Owner = bob

				return rebinding(c, id, 5)
			},
			lapse: true,
			want:  ErrStaleClient,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := nfs("a", 5, alice)
			id := f.connect(t, c)

			if tc.lapse {
				f.clock.advance(leasePeriod + time.Second)
			}

			if _, _, err := f.Connect(ctx, tc.call(c, id), nil); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// A rebind compares principals only on a record with Protect: another
// principal holding an unprotected record's ID is admitted as the owner is,
// and the record keeps its Owner; one naming the client without its ID, or
// rebinding a protected record, is ErrClientInUse. A proposal or a confirm
// from another principal is refused whatever Protect says, while the client
// holds state.
func TestRebindComparesPrincipalsOnlyUnderProtect(t *testing.T) {
	alice, bob := entity.NewUser(), entity.NewUser()

	cases := map[string]struct {
		protect bool
		held    func(id entity.ClientID) entity.ClientID
		want    error
	}{
		"unprotected, holding the ID": {held: func(id entity.ClientID) entity.ClientID { return id }},
		"protected, holding the ID": {
			protect: true,
			held:    func(id entity.ClientID) entity.ClientID { return id },
			want:    ErrClientInUse,
		},
		"unprotected, holding another ID": {
			held: func(id entity.ClientID) entity.ClientID { return id + 1 },
			want: ErrClientInUse,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := nfs("a", 5, alice)
			c.Protect = tc.protect
			id := f.connect(t, c)

			other := c
			other.Owner = bob
			got, _, err := f.Connect(ctx, rebinding(other, tc.held(id), 5), nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("bob's rebind: %v, want %v", err, tc.want)
			}
			if tc.want == nil && got != id {
				t.Errorf("bob's rebind answered ID %d, want %d", got, id)
			}

			rec, err := f.Record(ctx, id)
			if err != nil || rec.Owner != alice {
				t.Errorf("after bob's rebind the record's Owner is %v, %v; want alice kept", rec.Owner, err)
			}
		})
	}

	t.Run("a proposal or a confirm from another principal", func(t *testing.T) {
		f := newFixture(t)
		c := nfs("a", 5, alice)
		c.Protect = false
		p, err := f.Propose(ctx, c, addr)
		if err != nil {
			t.Fatalf("alice's Propose: %v", err)
		}

		other := c
		other.Owner = bob
		if _, _, err := f.Connect(ctx, other, &p); !errors.Is(err, ErrClientInUse) {
			t.Fatalf("bob's confirm of alice's proposal: %v, want ErrClientInUse", err)
		}

		id, _, err := f.Connect(ctx, c, &p)
		if err != nil {
			t.Fatalf("alice's confirm: %v", err)
		}
		f.mustOpen(t, Caller{Client: id, Principal: alice, Caps: caps.NFSv4Caps}, anyFile(), OpenRequest{Access: rd, Owner: owner(Caller{Client: id}, "oo")})

		if _, err := f.Propose(ctx, other, addr); !errors.Is(err, ErrClientInUse) {
			t.Errorf("bob's proposal for alice's confirmed name holding state: %v, want ErrClientInUse", err)
		}
	})
}

// A renewal reports the back channel's loss as the table reads it: clear for a
// client never marked, set once ChannelDown marks it, clear again once a
// rebind clears it, and set for a record loaded Down after a restart.
func TestRenewReportsChannelDown(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, nfs("host-a", 1, entity.NewUser()))

	renew := func(g *fixture, when string, want bool) {
		t.Helper()

		st, err := g.Renew(ctx, a.Client)
		if err != nil || st.ChannelDown != want {
			t.Errorf("%s: ChannelDown %v, %v; want %v, nil", when, st.ChannelDown, err, want)
		}
	}

	renew(f, "a new client", false)

	if err := f.ChannelDown(ctx, a.Client); err != nil {
		t.Fatal(err)
	}

	renew(f, "after ChannelDown", true)

	if err := f.Rebind(ctx, a, entity.NodeID{1}); err != nil {
		t.Fatal(err)
	}

	renew(f, "after the rebind", false)

	if err := f.ChannelDown(ctx, a.Client); err != nil {
		t.Fatal(err)
	}

	renew(reopen(t, f.fs, f.clock), "a record loaded Down after a restart", true)
}
