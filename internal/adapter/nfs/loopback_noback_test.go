package nfs

import (
	"testing"
)

// A client that never bound a back channel is offered no delegation: nothing
// could recall it, so a conflicting open would wait the whole recall deadline
// (RFC 14 section 5.4). One whose other session has a back channel is offered
// one over any of its sessions, as the recall goes over that channel.
func TestAClientWithNoBackChannelIsOfferedNoDelegation(t *testing.T) {
	n := newDownNode(t)

	cl := n.client41(plainUID, "a fore channel only", 2, 8)
	if typ, _, _ := n.offered(cl, "never"); typ != delegateNone {
		t.Errorf("an OPEN for read with no back channel was offered type %d, want OPEN_DELEGATE_NONE", typ)
	}

	a, b := client(t, n.addr), client(t, n.addr)
	fore := &peer{sess: n.foreSession(t, b, n.session(t, a, nil)), seq: 2}

	if typ, _, _ := n.offered(n.v4(b, fore), "elsewhere"); typ != delegateRead {
		t.Errorf("an OPEN for read with a back channel on another session was offered type %d, want a read delegation", typ)
	}
}
