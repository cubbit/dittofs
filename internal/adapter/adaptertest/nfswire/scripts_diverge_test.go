package nfswire

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// The statuses DittoFS's side of the divergence scripts answers: the
// session gone (RFC 8881 section 15.1.11.1).
const st4BadSession = 10052

// dittoLease is DittoFS's lease, RFC 14 section 4.1's 90 seconds.
const dittoLease = 90 * time.Second

// expiry is how long a lease wait waits for the session's charge to leave
// the connection-state budget once the clock is past the lease: a
// generous backstop, as the sweep and the revocation it sends take
// milliseconds.
const expiry = time.Minute

// pollPause is the pause between two polls of a condition a test waits on.
const pollPause = 10 * time.Millisecond

// TestUDPNullAgainstTheLoopbackServer runs udp-null against the adapter,
// which serves NFS and MOUNT over TCP alone (RFC 21 section 2.2): the
// script passes with no reply recorded, DittoFS's side of the udp-null
// entry. A script that took silence for a failure, or a server that
// answered a NULL over UDP, fails here.
func TestUDPNullAgainstTheLoopbackServer(t *testing.T) {
	addr := serve(t, allVersions)
	steps, err := run(t.Context(), addr, addr, "udp-null")
	if err != nil {
		t.Fatalf("udp-null: %v", err)
	}
	if len(steps) != 0 {
		t.Errorf("udp-null recorded the replies %v over UDP, want none", stepNames(steps))
	}
}

// TestCourtesyLeaseAgainstTheLoopbackServer runs courtesy-lease against
// the adapter, its lease wait an advance of the filesystem's clock past
// the lease: every step before the wait is NFS4_OK, and the SEQUENCE after
// it is answered NFS4ERR_BADSESSION, DittoFS's side of the courtesy-lease
// entry (RFC 21 section 5.1). A script that sends its SEQUENCE before the
// wait, or a lease that outlives it, fails here.
func TestCourtesyLeaseAgainstTheLoopbackServer(t *testing.T) {
	addr, mem, b := serveOver(t, nfsSettings(allVersions))
	wait := leaseOut(mem.Clock.Advance, b.Connection.Reserved)
	steps, err := runWaiting(t.Context(), addr, addr, "courtesy-lease", wait)
	if err != nil {
		t.Fatalf("courtesy-lease: %v", err)
	}
	checkStatuses(t, steps, append(append([]stepStatus(nil), setup41...),
		stepStatus{"open-create", stOK}, stepStatus{"lock", stOK},
		stepStatus{"sequence-after-lease", st4BadSession},
	))
}

// leaseOut is a DittoFS run's lease wait, over an advance of the server's
// clock and what
// its connection-state budget holds, reserved: it advances the clock past the lease and one sweep of lapsed
// leases, then waits for the revocation the sweep sends to end the
// client's session, which gives the session's charge back to the
// connection-state budget. Only then is a SEQUENCE sure to find the
// session gone, since the revocation is delivered on its own goroutine.
func leaseOut(advance func(time.Duration), reserved func() int64) func(context.Context) error {
	return func(context.Context) error {
		held, bound := reserved(), time.Now().Add(expiry)
		advance(dittoLease + memory.SweepEvery)
		for reserved() >= held {
			if time.Now().After(bound) {
				return fmt.Errorf("the session still holds its charge %v past the lease", expiry)
			}
			time.Sleep(pollPause)
		}

		return nil
	}
}

// TestCourtesyLeaseNeedsALeaseWait runs courtesy-lease with no lease wait
// set: the run fails rather than send its SEQUENCE inside the lease.
func TestCourtesyLeaseNeedsALeaseWait(t *testing.T) {
	addr := serve(t, allVersions)
	if _, err := run(t.Context(), addr, addr, "courtesy-lease"); err == nil ||
		!strings.Contains(err.Error(), "sets no lease wait") {
		t.Fatalf("courtesy-lease with no lease wait ended %v, want it refused for want of one", err)
	}
}

// emptyLocations is fs_locations4 with no fs_root component and no
// location (RFC 7530 section 2.2.7): two empty arrays' lengths.
const emptyLocations = 2 * lenWord

// TestReferralAgainstTheLoopbackServer runs referral against the adapter,
// with a second share holding an ordinary directory of the referral's
// name: every operation is NFS4_OK and fs_locations lists no fs_root
// component and no location, DittoFS's side of the referral entry (RFC 21
// section 7.4). A script that looks up another path, asks another
// attribute, or a server that lists a location, fails here.
func TestReferralAgainstTheLoopbackServer(t *testing.T) {
	addr, mem, _ := serveOver(t, nfsSettings(allVersions))
	share, root := mem.AddShare(t, referralShare, "/"+referralShare)
	mem.Grant(t, share, vfs.Everyone)
	if _, err := mem.Create(t.Context(), mem.Admin(), root, []byte(referralDir),
		vfs.CreateArgs{Kind: vfs.CreateDir, Attrs: vfs.Attrs{}.WithMode(modeDir)}); err != nil {
		t.Fatalf("make %s in %s: %v", referralDir, referralShare, err)
	}

	steps, err := run(t.Context(), addr, addr, "referral")
	if err != nil {
		t.Fatalf("referral: %v", err)
	}
	checkStatuses(t, steps, []stepStatus{{"getattr-fs-locations", stOK}})
	const step = "getattr-fs-locations"
	r := NewReader(steps[0].body)
	if _, err := r.Uint32(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Opaque(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Uint32(); err != nil {
		t.Fatal(err)
	}
	if err := resultsOK(r, step, op4PutRootFH, op4Lookup, op4Lookup, op4GetAttr); err != nil {
		t.Fatal(err)
	}
	if err := skipBitmap(r, step); err != nil {
		t.Fatal(err)
	}
	attrs, err := r.Opaque()
	if err != nil {
		t.Fatal(err)
	}
	if want := make([]byte, emptyLocations); string(attrs) != string(want) {
		t.Errorf("fs_locations is % x, want % x: no fs_root component and no location", attrs, want)
	}
}
