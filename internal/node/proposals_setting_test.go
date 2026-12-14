package node_test

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/nfswire"
	"github.com/cubbit/dittofs/pkg/openstate"
)

// exchangeID sends one EXCHANGE_ID from src for a client named owner, left
// unconfirmed, and answers its status.
func exchangeID(t *testing.T, n *nlmNode, src netip.Addr, owner string) uint32 {
	t.Helper()
	c := newV4c(n, minor41, src, owner)
	var w nfswire.Writer
	w.Uint32(op4ExchangeID)
	w.Fixed(c.verifier[:])
	w.String(owner)
	w.Uint32(0) // flags
	w.Uint32(0) // SP4_NONE
	w.Uint32(0) // no implementation ID
	return c.compound(t, "EXCHANGE_ID of "+owner, w.Bytes()).status
}

// proposeUpTo sends EXCHANGE_IDs for unconfirmed clients from src until want
// are held, each answered NFS4_OK, then one more, and answers its status.
func proposeUpTo(t *testing.T, n *nlmNode, src netip.Addr, prefix string, want int) uint32 {
	t.Helper()
	for i := range want {
		if st := exchangeID(t, n, src, fmt.Sprint(prefix, i)); st != nfsOK {
			t.Fatalf("EXCHANGE_ID %d of %d from one source: status %d, want NFS4_OK", i+1, want, st)
		}
	}
	return exchangeID(t, n, src, prefix+"over")
}

// RFC 14 section 2.9: a source holds at most the node's
// open_state.proposals_per_source unconfirmed clients, 16 until set, and one
// more is answered NFS4ERR_DELAY. The setting is read once as the node
// starts, so a value written while it serves takes effect at the restart.
func TestTheProposalsPerSourceSettingReachesNFSv4Clients(t *testing.T) {
	n := newNLMNode(t)
	if st := proposeUpTo(t, n, host(1), "before-", openstate.DefaultProposalsPerSource); st != nfs4Delay {
		t.Errorf("EXCHANGE_ID %d from one source under the default cap: status %d, want NFS4ERR_DELAY",
			openstate.DefaultProposalsPerSource+1, st)
	}

	const raised = 2 * openstate.DefaultProposalsPerSource
	putSettings(t, n.h, map[string]string{"open_state.proposals_per_source": fmt.Sprint(raised)})
	caughtUp(t, n.h)
	if st := exchangeID(t, n, host(1), "pending-restart"); st != nfs4Delay {
		t.Errorf("EXCHANGE_ID from a full source once the cap is %d, before a restart: status %d, want NFS4ERR_DELAY", raised, st)
	}

	n.restart(t)
	if st := proposeUpTo(t, n, host(1), "after-", raised); st != nfs4Delay {
		t.Errorf("EXCHANGE_ID %d from one source after a restart with the cap %d: status %d, want NFS4ERR_DELAY",
			raised+1, raised, st)
	}
}
