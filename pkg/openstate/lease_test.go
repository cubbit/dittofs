package openstate

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// A lease is whole seconds from MinLease to MaxLease; SetLease refuses any
// other and keeps the lease it had. A table nobody set arms DefaultLease.
func TestSetLeaseRefusesOutOfBounds(t *testing.T) {
	f := newFixture(t)
	if got := f.Lease(); got != DefaultLease {
		t.Fatalf("a new table's lease: %v, want %v", got, DefaultLease)
	}
	for _, c := range []struct {
		d  time.Duration
		ok bool
	}{
		{0, false},
		{MinLease - time.Second, false},
		{MinLease, true},
		{MinLease + time.Second/2, false},
		{MaxLease, true},
		{MaxLease + time.Second, false},
	} {
		before := f.Lease()
		err := f.SetLease(c.d)
		if (err == nil) != c.ok {
			t.Errorf("SetLease(%v): %v, want accepted %v", c.d, err, c.ok)
		}
		if want := map[bool]time.Duration{true: c.d, false: before}[c.ok]; f.Lease() != want {
			t.Errorf("after SetLease(%v), the lease is %v, want %v", c.d, f.Lease(), want)
		}
	}
}

// The renewal interval is a ninth of the lease, so a short lease is renewed
// by a client's activity: at the floor a marked read halfway through the
// lease moves its end.
func TestAShortLeaseIsRenewedByActivity(t *testing.T) {
	f := newFixture(t)
	if err := f.SetLease(MinLease); err != nil {
		t.Fatal(err)
	}
	c := f.caller(t, nfs("c", 1, entity.NewUser()))
	file := in(5)
	o := f.mustOpen(t, c, file, OpenRequest{Access: rd})
	f.pass(t, MinLease/2)
	if err := f.Checks().CheckIO(ctx, holderOf(c), file, refOf(o), br(0, 1), rd); err != nil {
		t.Fatalf("the opener's marked read: %v", err)
	}
	if got, want := f.expires(t, c.Client), f.clock.Elapsed()+MinLease; got != want {
		t.Errorf("after a marked read halfway through a %v lease, it ends at %v, want %v", MinLease, got, want)
	}
}
