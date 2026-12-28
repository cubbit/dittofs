package openstate

import (
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// An open asking durable is granted it only under handle caching, a persistent
// one whatever it caches, and is answered the durability it holds: refused, it
// says none, with no Timeout. A replay finds the open by its create ID either
// way and is told the same. Catches an open told the durability it asked.
func TestAnOpenIsDurableOnlyUnderHandleCaching(t *testing.T) {
	const timeout = time.Minute
	key := LeaseKey{1}
	for name, c := range map[string]struct {
		lease     LeaseKey
		want      GrantKind
		writer    bool // another client holds the file open for writing
		ask, held entity.Durability
	}{
		"under no caching":                    {ask: entity.DurabilityDurable},
		"under a lease caching reads":         {lease: key, want: GrantRead, ask: entity.DurabilityDurable},
		"under an oplock caching reads":       {want: GrantRead, ask: entity.DurabilityDurable},
		"whose lease a writer keeps from it":  {lease: key, want: rh, writer: true, ask: entity.DurabilityDurable},
		"under a lease caching handles":       {lease: key, want: rh, ask: entity.DurabilityDurable, held: entity.DurabilityDurable},
		"under a batch oplock":                {want: rwh, ask: entity.DurabilityDurable, held: entity.DurabilityDurable},
		"persistent, under no caching":        {ask: entity.DurabilityPersistent, held: entity.DurabilityPersistent},
		"asking none, under a caching lease":  {lease: key, want: rh},
		"asking none, under a batch oplock":   {want: rwh},
		"asking none, with no caching either": {},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a, b := f.caller(t, smb("pc-a")), f.caller(t, smb("pc-b"))
			file, r := f.fileIn(t, "disk")
			if c.writer {
				f.mustOpen(t, b, file, OpenRequest{Access: wr})
			}
			r.Access, r.Lease, r.Want = rd, c.lease, c.want
			r = keep(r, c.ask, s1, timeout, 1)
			kept := time.Duration(0)
			if c.held != entity.DurabilityNone {
				kept = timeout
			}
			first := f.mustOpen(t, a, file, r)
			if first.Durability != c.held || first.Durable.Timeout != kept {
				t.Errorf("answered durability %v for %v, want %v for %v", first.Durability, first.Durable.Timeout, c.held, kept)
			}
			r.Replay = true
			again, err := f.Opens().Open(ctx, a, file, r)
			if err != nil || !again.Replayed || again.Open.ID != first.ID {
				t.Fatalf("its replay: %+v, %v; want the open, Replayed", again, err)
			}
			if again.Open.Durability != c.held || again.Open.Durable.Timeout != kept {
				t.Errorf("its replay answered durability %v for %v, want %v for %v", again.Open.Durability, again.Open.Durable.Timeout, c.held, kept)
			}
		})
	}
}

// An open of a file with no entry left is recorded with the durability its
// client is told of, not the one it asked. Catches the record written before
// the open's durability is judged.
func TestAnUnlinkedFilesOpenIsRecordedAsGranted(t *testing.T) {
	const timeout = time.Minute
	for name, c := range map[string]struct {
		lease LeaseKey
		want  GrantKind
		held  entity.Durability
	}{
		"under no caching":              {},
		"under a lease caching reads":   {lease: LeaseKey{1}, want: GrantRead},
		"under a lease caching handles": {lease: LeaseKey{1}, want: rh, held: entity.DurabilityDurable},
		"under a batch oplock":          {want: rwh, held: entity.DurabilityDurable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a := f.caller(t, smb("pc-a"))
			file, r := f.fileIn(t, "disk")
			r.Access = rd
			first := f.mustOpen(t, a, file, r) // keeps the file through the unlink
			f.unlink(t, file, "disk")
			f.close(t, a, first)

			r.Unlinked, r.Lease, r.Want = true, c.lease, c.want
			o := f.mustOpen(t, a, file, keep(r, entity.DurabilityDurable, s1, timeout, 1))
			kept := time.Duration(0)
			if c.held != entity.DurabilityNone {
				kept = timeout
			}
			if o.Durability != c.held || o.Durable.Timeout != kept {
				t.Fatalf("answered durability %v for %v, want %v for %v", o.Durability, o.Durable.Timeout, c.held, kept)
			}
			got := f.stored(t, file)
			if len(got) != 1 || got[0].Nonce != o.Ref.Token {
				t.Fatalf("stored opens: %v, want the open's", ids(got))
			}
			if got[0].Durability != c.held || got[0].Timeout != kept {
				t.Errorf("recorded with durability %v for %v, want %v for %v", got[0].Durability, got[0].Timeout, c.held, kept)
			}
		})
	}
}

// Handle caching that a later open under the same lease key adds makes no
// earlier open durable: its client was told it is not, so a replay still says
// none, and its session's end closes it with its deny mode while the later one
// is kept. Catches durability judged only at the disconnect.
func TestHandleCachingAddedLaterMakesNoOpenDurable(t *testing.T) {
	f := newFixture(t)
	a := f.caller(t, smb("pc-a"))
	file := anyFile()
	early := keep(OpenRequest{Access: rd, Lease: LeaseKey{1}, Want: GrantRead}, entity.DurabilityDurable, s1, time.Minute, 1)
	late := early
	late.Want, late.Durable.Create = rh, [16]byte{2}
	first := f.mustOpen(t, a, file, early)
	second, g := f.grantOpen(t, a, file, late)
	if g == nil || g.Kind != rh || second.Durability != entity.DurabilityDurable {
		t.Fatalf("the later open: durability %v under %+v; want it durable under a lease caching handles", second.Durability, g)
	}
	early.Replay = true
	if res, err := f.Opens().Open(ctx, a, file, early); err != nil || res.Open.ID != first.ID || res.Open.Durability != entity.DurabilityNone {
		t.Errorf("the earlier open's replay: open %v durability %v, %v; want open %v, none", res.Open.ID, res.Open.Durability, err, first.ID)
	}
	f.disconnect(t, a, s1)
	if _, err := f.reconnect(a, first, ReconnectMatch{Create: [16]byte{1}, Lease: LeaseKey{1}}, s2); !errors.Is(err, ErrNoReclaim) {
		t.Errorf("a reconnect of the open told it is not durable: %v, want ErrNoReclaim", err)
	}
	if _, err := f.reconnect(a, second, ReconnectMatch{Create: [16]byte{2}, Lease: LeaseKey{1}}, s2); err != nil {
		t.Errorf("a reconnect of the open granted durable: %v", err)
	}
}

// A later open by the same owner, which widens the one it holds, is told the
// durability that open holds then, none once a break took its handle caching.
// Catches an open widened and answered as it was granted.
func TestAWidenedOpenIsToldTheDurabilityHeldNow(t *testing.T) {
	f := newFixture(t)
	a, b := f.caller(t, smb("pc-a")), f.caller(t, smb("pc-b"))
	file := anyFile()
	r := keep(OpenRequest{Access: rd, Deny: wr, Owner: owner(a, "oo"), Lease: LeaseKey{1}, Want: rh}, entity.DurabilityDurable, s1, time.Minute, 1)
	o, g := f.grantOpen(t, a, file, r)
	if o.Durability != entity.DurabilityDurable {
		t.Fatalf("the first open: durability %v under %+v, want it durable", o.Durability, g)
	}
	if _, err := f.open(b, file, OpenRequest{Access: wr}); delayedFor(err) != DelayRecall {
		t.Fatalf("a write open against its deny mode: %v, want its handle caching recalled first", err)
	}
	if err := f.ack(a, g, f.sink.takeRecalls()[0].to); err != nil {
		t.Fatal(err)
	}
	wider := f.mustOpen(t, a, file, OpenRequest{Access: rd | entity.Execute, Deny: wr, Owner: owner(a, "oo"), Lease: LeaseKey{1}, Session: s1})
	if wider.ID != o.ID || wider.Durability != entity.DurabilityNone || wider.Durable.Timeout != 0 {
		t.Errorf("widened after the break: open %v durability %v for %v; want open %v, none", wider.ID, wider.Durability, wider.Durable.Timeout, o.ID)
	}
}

// A replay of an open granted durable says none while a break has taken its
// handle caching, as a disconnect then would close it, and durable again once
// a later open under its lease key brings the caching back: the open itself is
// unchanged by the break, and its session's end keeps it. Catches a replay told
// what the create was granted, and one that writes its answer into the open.
func TestAReplayIsToldTheDurabilityHeldNow(t *testing.T) {
	f := newFixture(t)
	a, b := f.caller(t, smb("pc-a")), f.caller(t, smb("pc-b"))
	file := anyFile()
	r := keep(OpenRequest{Access: rd, Deny: wr, Lease: LeaseKey{1}, Want: rh}, entity.DurabilityDurable, s1, time.Minute, 1)
	o, g := f.grantOpen(t, a, file, r)
	replayed := func(when string, want entity.Durability, timeout time.Duration) {
		t.Helper()
		again := r
		again.Replay = true
		res, err := f.Opens().Open(ctx, a, file, again)
		if err != nil || res.Open.ID != o.ID || res.Open.Durability != want || res.Open.Durable.Timeout != timeout {
			t.Errorf("a replay %s: open %v durability %v for %v, %v; want open %v, %v for %v",
				when, res.Open.ID, res.Open.Durability, res.Open.Durable.Timeout, err, o.ID, want, timeout)
		}
	}
	replayed("before the break", entity.DurabilityDurable, time.Minute)
	if _, err := f.open(b, file, OpenRequest{Access: wr}); delayedFor(err) != DelayRecall {
		t.Fatalf("a write open against its deny mode: %v, want its handle caching recalled first", err)
	}
	if err := f.ack(a, g, f.sink.takeRecalls()[0].to); err != nil {
		t.Fatal(err)
	}
	replayed("once the break took its handle caching", entity.DurabilityNone, 0)

	f.pass(t, coversDeadline+time.Second, a.Client) // the file is offered no grant until then
	if _, g := f.grantOpen(t, a, file, OpenRequest{Access: rd, Lease: LeaseKey{1}, Want: rh, Session: s1}); g == nil || g.Kind != rh {
		t.Fatalf("a later open under the lease key: grant %+v, want handle caching back", g)
	}
	replayed("once a later open brought it back", entity.DurabilityDurable, time.Minute)
	f.disconnect(t, a, s1)
	if _, err := f.reconnect(a, o, ReconnectMatch{Create: [16]byte{1}, Lease: LeaseKey{1}}, s2); err != nil {
		t.Errorf("a reconnect of the open granted durable, under handle caching again: %v", err)
	}
}
