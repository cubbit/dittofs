package node_test

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/pkg/openstate"
)

// RFC 22 section 18's "§6.3 fence and budget", its fence: a machine that leaves a break
// unanswered for 35 s holds up the CREATE it stands in the way of no longer, and is
// granted no lease for the 90 s after, then again, while another machine is granted its own
// throughout. The seconds are the node's clock's. Catches a fence the node does not keep,
// one with no end, as of a client whose lease is never renewed, and one on every machine.
func TestAMachineThatLetsABreakLapseIsGrantedNoLeaseFor90s(t *testing.T) {
	const (
		answer = 35 * time.Second // to a break
		fenced = 90 * time.Second
	)
	adaptertest.CheckLeaks(t, nil)
	n := buildSMBNode(t, nil, nil)
	for _, name := range []string{"plain", "shared", "during", "last", "after", "theirs"} {
		n.file(t, name)
	}
	silent, other := n.machine(t, 1, 16).open(t, n.sh, "plain"), n.machine(t, 2, 16).open(t, n.sh, "plain")
	grants := func(o *smbOpen, path string, want uint32, when string) {
		t.Helper()
		if _, got := o.leases(t, path, smbOpenBody(path)); got != want {
			t.Fatalf("%s, a CREATE is granted the lease states %#x, want %#x", when, got, want)
		}
	}
	grants(silent, "shared", smbReadWriteHandle, "before any break")

	const what = "a lease whose holder answers no break"
	create := n.machine(t, 2, 16).open(t, n.sh, "plain").sends(t, smbCreate, 1, smbOpenBody("shared"))
	create.waits(t, what)
	silent.broken(t, "shared")
	n.lapses(t, create, answer)
	create.ends(t, what, smbOK, 0)

	grants(silent, "during", 0, "just after its break lapsed")
	grants(other, "theirs", smbReadWriteHandle, "to the machine that let none lapse")
	n.h.Clock().Advance(fenced - time.Second)
	grants(silent, "last", 0, "a second before the fence's end")
	n.h.Clock().Advance(2 * time.Second)
	grants(silent, "after", smbReadWriteHandle, "past the fence's end")
}

// lapses moves the node's clock past a break's deadline, answer after it was sent, and the
// sweep that ends it, and returns with create, which waits for it, about to be answered.
// The deadline starts a moment after the holder has read its break, so a clock moved in
// between is moved again.
func (n *smbNode) lapses(t *testing.T, create *smbSent, answer time.Duration) {
	t.Helper()
	const reruns = 10 * time.Second // a held request is run again each second at least
	for range 3 {
		n.h.Clock().Advance(answer + openstate.SweepEvery)
		select {
		case f := <-create.final:
			create.final <- f
			return
		case <-time.After(reruns):
		}
	}
	t.Fatalf("the CREATE still waits 3 times %v after the break", answer)
}
