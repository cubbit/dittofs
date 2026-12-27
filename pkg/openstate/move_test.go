package openstate

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// elsewhere is who signed in from another machine, a client of its own.
func (f *fixture) elsewhere(t *testing.T, who Caller, name string) Caller {
	t.Helper()
	c := f.caller(t, smbMachine(name))
	c.Principal = who.Principal
	return c
}

// adopting matches an open of file under no lease key and the create ID create,
// for a client that may receive it.
func adopting(file FileKey, create byte) ReconnectMatch {
	return ReconnectMatch{Share: file.Share, Create: [16]byte{create}, Adopt: true}
}

// parkedOplock is a persistent or durable open of a new file by a, under an
// oplock and the create ID 1, holding two locks, whose session s1 ended.
func (f *fixture) parkedOplock(t *testing.T, a Caller, d entity.Durability) (FileKey, Open) {
	t.Helper()
	file, r := f.fileIn(t, "disk")
	r.Access, r.Want = rd|wr, rwh
	o, g := f.grantOpen(t, a, file, keep(r, d, s1, time.Hour, 1))
	if g == nil || g.Kind != rwh {
		t.Fatalf("the open's grant: %+v, want an oplock that caches handles", g)
	}
	f.mustLock(t, a, file, LockReq{Owner: smbOwner(a, o), Open: byID(o), Ranges: []LockRange{x(0, 10), x(20, 10)}})
	f.disconnect(t, a, s1)
	return file, o
}

// invariants fails the test where an index still names what a move left.
func (f *fixture) invariants(t *testing.T, when string) {
	t.Helper()
	if err := f.check(); err != nil {
		t.Errorf("%s: %v", when, err)
	}
}

// An open under no lease key that another machine of its principal reconnects
// is that machine's: it does I/O through it, unlocks and locks, answers its
// oplock's break, and reconnects it again, while the machine it left can do none
// of it. Catches a reference, a lock, an oplock or a charge left with the old
// client, and a session the open was not attached to.
func TestAnOpenUnderNoLeaseMovesToTheClientReconnectingIt(t *testing.T) {
	for what, d := range map[string]entity.Durability{"durable": entity.DurabilityDurable, "persistent": entity.DurabilityPersistent} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, smbMachine("pc-a"))
			b, c := f.elsewhere(t, a, "pc-b"), f.caller(t, smbMachine("pc-c"))
			file, o := f.parkedOplock(t, a, d)
			back, err := f.reconnect(b, o, adopting(file, 1), s2)
			if err != nil {
				t.Fatalf("a reconnect from another machine: %v", err)
			}
			if back.Open.ID != o.ID || back.Open.Client != b.Client || back.Open.Session != s2 {
				t.Errorf("reconnected as %+v, want the open as pc-b's on its session", back.Open)
			}
			if g := back.Grant; g == nil || g.ID != o.Grant || g.Client != b.Client || g.Kind != rwh {
				t.Errorf("reconnected with %+v, want the open's oplock as pc-b's", g)
			}
			f.invariants(t, "after the move")

			if err := f.checkIO(a, file, byID(o), br(0, 1), entity.WriteData); !errors.Is(err, ErrNotYours) {
				t.Errorf("a write by the machine it left: %v, want ErrNotYours", err)
			}
			if err := f.checkIO(b, file, byID(o), br(0, 1), entity.WriteData); err != nil {
				t.Errorf("a write by its new machine within its lock: %v", err)
			}
			if _, err := f.Locks().Unlock(ctx, b, file, byID(o), new(smbOwner(b, o)), []ByteRange{br(0, 10)}, Seqs{}, nil); err != nil {
				t.Errorf("an unlock of a range locked before the move: %v", err)
			}
			f.mustLock(t, b, file, LockReq{Owner: smbOwner(b, o), Open: byID(o), Ranges: []LockRange{x(40, 10)}})

			f.disconnect(t, b, s2)
			if _, err := f.reconnect(b, o, ReconnectMatch{Share: file.Share, Create: [16]byte{1}}, s3); err != nil {
				t.Fatalf("its new machine's next reconnect: %v", err)
			}
			if _, err := f.open(c, file, OpenRequest{Access: rd}); delayedFor(err) != DelayRecall {
				t.Fatalf("a conflicting open: %v, want the oplock recalled", err)
			}
			rc := f.sink.takeRecalls()
			if len(rc) != 1 || rc[0].g.Client != b.Client {
				t.Fatalf("recalls %+v, want one, from pc-b", rc)
			}
			if err := f.ack(a, &rc[0].g, rc[0].to); !errors.Is(err, ErrNotYours) {
				t.Errorf("the break answered by the machine it left: %v, want ErrNotYours", err)
			}
			if err := f.ack(b, &rc[0].g, rc[0].to); err != nil {
				t.Errorf("the break answered by its new machine: %v", err)
			}
			f.close(t, b, back.Open)
			f.invariants(t, "after its close")
			if h := f.holder(t, file, br(0, 100)); h != nil {
				t.Errorf("a lock outlived the open: %+v", h)
			}
		})
	}
}

// Only an open under no lease key moves, to a client that may receive one and
// holds none under its create ID, for its own principal, and each refusal
// leaves it to its first client. Catches a lease followed to another machine, a
// move nobody allowed, two opens under one create ID, and a refusal that names
// another principal's open to a client the open could not move to.
func TestAnOpenIsRefusedToAClientThatMayNotReceiveIt(t *testing.T) {
	for what, c := range map[string]struct {
		lease    LeaseKey
		stay     bool // the match does not allow a move
		stranger bool
		taken    bool
		want     error
	}{
		"not allowed":                               {stay: true, want: ErrNoReclaim},
		"under a lease":                             {lease: LeaseKey{1}, want: ErrNoReclaim},
		"another principal":                         {stranger: true, want: ErrAccess},
		"its create ID taken":                       {taken: true, want: ErrNoReclaim},
		"another principal, its create ID taken":    {stranger: true, taken: true, want: ErrNoReclaim},
		"another principal, not allowed":            {stranger: true, stay: true, want: ErrNoReclaim},
		"another principal, of an open under lease": {stranger: true, lease: LeaseKey{1}, want: ErrNoReclaim},
	} {
		t.Run(what, func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, smbMachine("pc-a"))
			b := f.elsewhere(t, a, "pc-b")
			if c.stranger {
				b.Principal = entity.NewUser()
			}
			file := anyFile()
			o := f.mustOpen(t, a, file, keep(OpenRequest{Access: rd, Want: rwh, Lease: c.lease}, entity.DurabilityDurable, s1, time.Hour, 1))
			f.disconnect(t, a, s1)
			if c.taken {
				f.mustOpen(t, b, anyFile(), keep(OpenRequest{Access: rd, Want: rwh}, entity.DurabilityDurable, s2, time.Hour, 1))
			}
			m := adopting(file, 1)
			m.Lease, m.Adopt = c.lease, !c.stay
			if res, err := f.reconnect(b, o, m, s2); !errors.Is(err, c.want) {
				t.Errorf("a reconnect from another machine: %+v, %v; want %v", res, err, c.want)
			}
			m.Adopt = false
			if res, err := f.reconnect(a, o, m, s3); err != nil || res.Open.Client != a.Client {
				t.Errorf("its own machine's reconnect after it: %+v, %v; want the open", res.Open, err)
			}
		})
	}
}

// Two opens with no create ID, as every v1 durable open is, move one after the
// other. Catches the zero ID taken for one the client already holds.
func TestOpensOfNoCreateIDMoveOneAfterAnother(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smbMachine("pc-a"))
	b := f.elsewhere(t, a, "pc-b")
	for _, on := range []entity.SessionRef{s1, s3} {
		file := anyFile()
		o := f.mustOpen(t, a, file, keep(OpenRequest{Access: rd, Want: rwh}, entity.DurabilityDurable, on, time.Hour, 0))
		f.disconnect(t, a, on)
		if _, err := f.reconnect(b, o, adopting(file, 0), s2); err != nil {
			t.Errorf("a move of an open with no create ID: %v", err)
		}
	}
}

// A create replayed by the client an open moved to is answered the open, and
// the client it left may use its create ID again. Catches an ID left naming the
// open for its old client.
func TestACreateIDMovesWithItsOpen(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smbMachine("pc-a"))
	b := f.elsewhere(t, a, "pc-b")
	file := anyFile()
	r := keep(OpenRequest{Access: rd, Want: rwh}, entity.DurabilityDurable, s1, time.Hour, 1)
	o := f.mustOpen(t, a, file, r)
	f.disconnect(t, a, s1)
	if _, err := f.reconnect(b, o, adopting(file, 1), s2); err != nil {
		t.Fatal(err)
	}
	r.Session, r.Replay = s2, true
	if res, err := f.Opens().Open(ctx, b, file, r); err != nil || res.Open.ID != o.ID {
		t.Errorf("the create replayed by its new client: %+v, %v; want the open", res.Open, err)
	}
	r.Session, r.Replay = s3, false
	again, err := f.open(a, anyFile(), r)
	if err != nil {
		t.Fatalf("the old client's next create under the ID: %v", err)
	}
	f.close(t, a, again)
	f.close(t, b, o)
	if x := f.kept(); len(x.creates) != 0 {
		t.Errorf("create IDs %v named with every open closed, want none", x.creates)
	}
}

// A client at its caps is given the open it reconnects all the same, and is
// then refused what would take it further. Catches a client that loses its open,
// its locks and what it cached to a cap, and a charge not made.
func TestAMoveIsNotRefusedForACap(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smbMachine("pc-a"))
	b := f.elsewhere(t, a, "pc-b")
	f.mustOpen(t, b, anyFile(), OpenRequest{Access: rd, Session: s2})
	file, o := f.parkedOplock(t, a, entity.DurabilityDurable)
	f.lower(cappedOpens, 1)
	f.lower(cappedRanges, 1)
	f.idx.Lock()
	f.granted[b.Client] = maxGrants - 1 // a stand-in for as many files
	f.idx.Unlock()
	if _, err := f.reconnect(b, o, adopting(file, 1), s2); err != nil {
		t.Fatalf("a move past the client's caps: %v", err)
	}
	if n, full := f.kept().granted[b.Client], f.sink.takeRecallAny(); n != maxGrants || len(full) != 1 || full[0].c != b.Client {
		t.Errorf("the client counts %d grants and was asked for %+v, want its budget reached and grants asked back once", n, full)
	}
	f.idx.Lock()
	f.granted[b.Client] = 1
	f.idx.Unlock()
	if _, err := f.open(b, anyFile(), OpenRequest{Access: rd, Session: s2}); delayedFor(err) != DelayResources {
		t.Errorf("its next open: %v, want it delayed for resources", err)
	}
	if _, err := f.lock(b, file, LockReq{Owner: smbOwner(b, o), Open: byID(o), Ranges: []LockRange{x(60, 1)}}); delayedFor(err) != DelayResources {
		t.Errorf("its next lock: %v, want it delayed for resources", err)
	}
}

// A persistent open that moved is its new client's after a restart, whose record
// lists the shard it is in, and the record of the client it left goes once that
// client holds nothing. Catches a move the store was not told of, a shard whose
// grace would not know the client, and a record kept for ever.
func TestAMovedPersistentOpenIsItsNewClientsAfterARestart(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smbMachine("pc-a"))
	b := f.elsewhere(t, a, "pc-b")
	file, o := f.parkedOplock(t, a, entity.DurabilityPersistent)
	rec, err := f.Record(ctx, a.Client)
	if err != nil {
		t.Fatal(err)
	}
	last := entity.SessionRef{ID: 9} // of the node Connect lists the client on
	if _, err := f.Disconnect(ctx, a.Client, last, SessionEnd{Last: true, Gen: rec.Reach.GenOf(nodeOf(last))}); err != nil {
		t.Fatal(err)
	}
	if f.releaseLeftBehind(ctx); !f.recorded(t, a) {
		t.Fatal("the old client's record is gone while its open can be reconnected")
	}
	if _, err := f.reconnect(b, o, adopting(file, 1), s2); err != nil {
		t.Fatal(err)
	}
	f.releaseLeftBehind(ctx)
	if f.recorded(t, a) {
		t.Error("the old client's record is kept with nothing under it")
	}
	if rec, err := f.Record(ctx, b.Client); err != nil || !slices.ContainsFunc(rec.Shards, func(m entity.ShardMark) bool { return m.Shard == o.Ref.Shard }) {
		t.Errorf("the new client's record lists %v, %v; want the open's shard", rec.Shards, err)
	}

	g := f.restart(t)
	m := ReconnectMatch{Share: file.Share, Create: [16]byte{1}}
	if _, err := g.reconnect(a, o, m, s1); !errors.Is(err, ErrNoReclaim) {
		t.Errorf("the old client's reconnect after a restart: %v, want ErrNoReclaim", err)
	}
	if res, err := g.reconnect(b, o, m, s1); err != nil || res.Open.Client != b.Client {
		t.Errorf("the new client's reconnect after a restart: %+v, %v; want the open", res.Open, err)
	}
	if h := g.holder(t, file, br(0, 100)); h == nil || h.Owner.Client != b.Client {
		t.Errorf("the lock held after a restart: %+v, want the new client's", h)
	}
}

// Grace waits for an installed open's client no longer once another client
// reconnected the open, and forgets that client when it held nothing else.
// Catches a grace that runs to its end for a client that has nothing to come back
// for, and one that ends early for another client's open.
func TestAMoveEndsTheWaitForItsOldClient(t *testing.T) {
	f := newFixture(t)
	a, c := f.caller(t, smbMachine("pc-a")), f.caller(t, smbMachine("pc-c"))
	b := f.elsewhere(t, a, "pc-b")
	fa, ra := f.fileIn(t, "a")
	fc, rc := f.fileIn(t, "c")
	ra.Access, rc.Access = rd, rd
	oa := f.mustOpen(t, a, fa, keep(ra, entity.DurabilityPersistent, s1, time.Hour, 1))
	oc := f.mustOpen(t, c, fc, keep(rc, entity.DurabilityPersistent, s1, time.Hour, 2))
	g := f.restart(t)
	g.renew(t, b)
	other := FileKey{Share: fa.Share, Shard: fa.Shard, ID: entity.NewFileID()}
	if _, err := g.reconnect(b, oa, adopting(fa, 1), s2); err != nil {
		t.Fatal(err)
	}
	if _, err := g.open(b, other, OpenRequest{Access: rd}); !errors.Is(err, ErrGrace) {
		t.Errorf("an open while pc-c's is not back: %v, want ErrGrace", err)
	}
	if _, err := g.reconnect(c, oc, ReconnectMatch{Share: fc.Share, Create: [16]byte{2}}, s2); err != nil {
		t.Fatal(err)
	}
	if _, err := g.open(b, other, OpenRequest{Access: rd}); err != nil {
		t.Errorf("an open with every open back, one of them another client's: %v", err)
	}
	g.cmu.Lock()
	_, known := g.known[a.Client]
	g.cmu.Unlock()
	if known {
		t.Error("the client the open left is still known for what an install made it hold")
	}
}

// A move the store refused, whether or not its write landed, leaves the open,
// its record and its locks with its first client. Catches an open moved in the
// table alone, or in the store alone.
func TestARefusedMoveLeavesTheOpenWhereItWas(t *testing.T) {
	for what, refuse := range map[string]func(*failing){
		"the shard's mark refused":            func(st *failing) { st.updateAt.Store(st.updates.Load() + 1) },
		"the record's write refused":          func(st *failing) { st.updateAt.Store(st.updates.Load() + 2) },
		"the record written, its answer lost": func(st *failing) { st.loseAt.Store(st.updates.Load() + 2) },
	} {
		t.Run(what, func(t *testing.T) {
			fs, st := failingFS(t)
			f := reopen(t, fs, &fakeClock{})
			a := f.caller(t, smbMachine("pc-a"))
			b := f.elsewhere(t, a, "pc-b")
			file, o := f.parkedOplock(t, a, entity.DurabilityPersistent)
			refuse(st)
			if _, err := f.reconnect(b, o, adopting(file, 1), s2); !errors.Is(err, errWrite) {
				t.Fatalf("a move the store refused: %v, want its error", err)
			}
			f.invariants(t, "after the refusal")
			if got := f.stored(t, file); len(got) != 1 || got[0].Client != a.Client || got[0].Session != s1 {
				t.Errorf("stored %+v, want the open as its first client's", got)
			}
			if res, err := f.reconnect(a, o, ReconnectMatch{Share: file.Share, Create: [16]byte{1}}, s3); err != nil || res.Open.Client != a.Client {
				t.Errorf("its own client's reconnect after it: %+v, %v; want the open", res.Open, err)
			}
		})
	}
}

// What ends or overtakes the new client while the store is written refuses the
// move, as nothing of the open was that client's to be found by it yet. Catches
// an open left attached to a session that ended, given to a client that is gone,
// and a second open under one create ID.
func TestAMoveOvertakenIsRefused(t *testing.T) {
	for what, c := range map[string]struct {
		meanwhile func(t *testing.T, f *fixture, b Caller)
		want      error
	}{
		"its session ended": {func(t *testing.T, f *fixture, b Caller) { f.disconnect(t, b, s2) }, ErrNoReclaim},
		"its client ended": {func(t *testing.T, f *fixture, b Caller) {
			if err := f.Expire(ctx, b.Client); err != nil {
				t.Error(err)
			}
		}, ErrStaleClient},
		"its client made an open under the create ID": {func(t *testing.T, f *fixture, b Caller) {
			f.mustOpen(t, b, in(1), keep(OpenRequest{Access: rd, Want: rwh}, entity.DurabilityDurable, s2, time.Hour, 1))
		}, ErrNoReclaim},
	} {
		t.Run(what, func(t *testing.T) {
			fs, st := failingFS(t)
			f := reopen(t, fs, &fakeClock{})
			a := f.caller(t, smbMachine("pc-a"))
			b := f.elsewhere(t, a, "pc-b")
			file, o := f.parkedOplock(t, a, entity.DurabilityPersistent)
			f.mustOpen(t, b, FileKey{Share: file.Share, Shard: file.Shard, ID: entity.NewFileID()}, OpenRequest{Access: rd, Session: s3}) // its record lists the shard already
			st.meanwhile.Store(new(func() { c.meanwhile(t, f, b) }))
			if _, err := f.reconnect(b, o, adopting(file, 1), s2); !errors.Is(err, c.want) {
				t.Errorf("a move overtaken: %v, want %v", err, c.want)
			}
			f.invariants(t, "after it")
			if got := f.stored(t, file); len(got) != 1 || got[0].Client != a.Client {
				t.Errorf("stored %+v, want the open as its first client's", got)
			}
			if res, err := f.reconnect(a, o, ReconnectMatch{Share: file.Share, Create: [16]byte{1}}, s3); err != nil || res.Open.Client != a.Client {
				t.Errorf("its own client's reconnect after it: %+v, %v; want the open", res.Open, err)
			}
		})
	}
}

// A client that ends as its open moves takes nothing of it: what it was listed
// to hold is judged again on the file. Catches a moved open closed, or its locks
// or its oplock dropped, for a client that no longer holds it.
func TestTheEndOfAnOpensOldClientLeavesItOpen(t *testing.T) {
	for what, end := range map[string]func(f *fixture, c entity.ClientID) error{
		"released": func(f *fixture, c entity.ClientID) error { f.releaseClient(ctx, c, &outbox{}); return nil },
		"revoked":  func(f *fixture, c entity.ClientID) error { return f.Revoke(ctx, c) },
	} {
		t.Run(what, func(t *testing.T) {
			fs, st := failingFS(t)
			f := reopen(t, fs, &fakeClock{})
			a := f.caller(t, smbMachine("pc-a"))
			b := f.elsewhere(t, a, "pc-b")
			file, o := f.parkedOplock(t, a, entity.DurabilityPersistent)
			ended := make(chan error, 1)
			st.meanwhile.Store(new(func() {
				go func() { ended <- end(f, a.Client) }()
				stripe := &f.files[file.ID[0]]
				for deadline, waits := time.Now().Add(5*time.Second), false; !waits; time.Sleep(time.Millisecond) {
					stripe.mu.Lock()
					waits = stripe.entries[file.ID].users == 2
					stripe.mu.Unlock()
					if time.Now().After(deadline) {
						t.Error("the client's end did not wait for the file's step within 5 s")
						return
					}
				}
			}))
			if _, err := f.reconnect(b, o, adopting(file, 1), s2); err != nil {
				t.Fatal(err)
			}
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			f.invariants(t, "after the old client's end")
			if err := f.checkIO(b, file, byID(o), br(0, 1), entity.WriteData); err != nil {
				t.Errorf("a write through the moved open: %v", err)
			}
			if h := f.holder(t, file, br(0, 10)); h == nil || h.Owner.Client != b.Client {
				t.Errorf("the lock of the moved open: %+v, want it held", h)
			}
			if g := f.grantNow(t, file, o.Grant); g.Kind != rwh || g.Client != b.Client {
				t.Errorf("the oplock of the moved open: %+v, want it held", g)
			}
		})
	}
}
