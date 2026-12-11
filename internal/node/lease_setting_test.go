package node_test

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
)

// fattr4LeaseTime is FATTR4_LEASE_TIME's bit in the attribute bitmap (RFC
// 7530 section 5.6).
const fattr4LeaseTime = 10

// leaseTime is lease_time as GETATTR at the pseudo-root answers it to c.
func leaseTime(t *testing.T, c *v4c) uint32 {
	t.Helper()
	var w nfswire.Writer
	w.Uint32(op4GetAttr)
	w.Uint32(1) // one bitmap word
	w.Uint32(1 << fattr4LeaseTime)
	r := must(t, c.compound(t, "GETATTR of lease_time", putRootFH(), w.Bytes()), "GETATTR of lease_time")
	for n := u32(t, r, "the reply's bitmap length"); n > 0; n-- {
		u32(t, r, "a bitmap word")
	}
	if n := u32(t, r, "the attribute list's length"); n != xdrWord {
		t.Fatalf("GETATTR of lease_time answered %d bytes of attributes, want %d", n, xdrWord)
	}
	return u32(t, r, "lease_time")
}

// RFC 14 section 4.1 and RFC 21 section 5.1: the client lease is the node's
// open_state.lease setting, 90 s until set, read once as the node starts. A
// value written while it serves changes nothing until the restart; after it
// lease_time reports the value, and a client silent for it, well short of
// 90 s, is refused as expired.
func TestTheLeaseSettingReachesNFSv4Clients(t *testing.T) {
	n := newNLMNode(t)
	a := newV4c(n, minor40, host(1), "lease-a")
	if got, want := leaseTime(t, a), uint32(90); got != want {
		t.Errorf("lease_time before the setting is written: %d, want the default %d", got, want)
	}

	const lease = 20 * time.Second
	putSettings(t, n.h, map[string]string{"open_state.lease": `"20s"`})
	caughtUp(t, n.h)
	if got, want := leaseTime(t, a), uint32(90); got != want {
		t.Errorf("lease_time once open_state.lease is 20s, before a restart: %d, want the running %d", got, want)
	}

	n.restart(t)
	if got, want := leaseTime(t, a), uint32(lease/time.Second); got != want {
		t.Errorf("lease_time after a restart with open_state.lease 20s: %d, want %d", got, want)
	}
	a.setUp(t, false)
	must(t, a.renew(t), "A's RENEW within its lease")
	n.h.Clock().Advance(lease)
	if rep := a.renew(t); rep.status != nfs4ErrStaleClientID && rep.status != nfs4ErrExpired {
		t.Errorf("A's RENEW after %v silent under a %v lease: status %d, want NFS4ERR_STALE_CLIENTID or NFS4ERR_EXPIRED", lease, lease, rep.status)
	}
}

// nfs4ErrExpired is NFS4ERR_EXPIRED (RFC 7530 section 13.1.5.3).
const nfs4ErrExpired = 10011
