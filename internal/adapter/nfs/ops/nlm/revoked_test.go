package nlm

import (
	"testing"

	"github.com/cubbit/dittofs/pkg/vfs"
)

// A Revoked that ends a client drops its entries in the host and share
// tables, and no other client's; one that keeps the client, a lost shard's
// or a single grant's, drops none, so a call after an ending notice never
// runs under the ended client's ID.
func TestARevokedThatEndsAClientDropsItsEntries(t *testing.T) {
	h := &Handlers{}
	h.hosts.put([]byte("a"), hostEntry{id: 5, state: 1})
	h.hosts.put([]byte("b"), hostEntry{id: 6, state: 1})
	h.shares.put(shareKey{5, "f", "o"}, vfs.OpenRef{})
	h.shares.put(shareKey{6, "f", "o"}, vfs.OpenRef{})
	check := func(when string, a, sa bool) {
		t.Helper()
		if _, ok := h.hosts.get([]byte("a")); ok != a {
			t.Errorf("%s: client 5's host entry kept %t, want %t", when, ok, a)
		}
		if _, ok := h.shares.m[shareKey{5, "f", "o"}]; ok != sa {
			t.Errorf("%s: client 5's share entry kept %t, want %t", when, ok, sa)
		}
		if _, ok := h.hosts.get([]byte("b")); !ok {
			t.Errorf("%s: client 6's host entry dropped", when)
		}
		if _, ok := h.shares.m[shareKey{6, "f", "o"}]; !ok {
			t.Errorf("%s: client 6's share entry dropped", when)
		}
	}

	for _, why := range []vfs.RevokeReason{vfs.RevokedShardState, vfs.RevokedGrant} {
		h.Revoked(t.Context(), vfs.Revocation{Client: 5, Reason: why})
	}
	check("a lost shard and a grant revoked", true, true)
	h.Revoked(t.Context(), vfs.Revocation{Client: 5, Reason: vfs.RevokedLeaseExpired})
	check("the client ended", false, false)
}
