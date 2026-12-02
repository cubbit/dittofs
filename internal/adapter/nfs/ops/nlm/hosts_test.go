package nlm

import (
	"fmt"
	"net/netip"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// recoverNotice is the open state's RecoverNotice: the service reads the
// value, so a renumbering there would connect NLM hosts under another kind.
func TestRecoverNoticeIsOpenStates(t *testing.T) {
	if got := recoverNotice.String(); got != "notice" {
		t.Errorf("recoverNotice is %q, want notice", got)
	}
}

// Each NLM row's name and Role: UNLOCK, CANCEL and UNSHARE release, so they
// run while draining, and so do UNLOCK_MSG and CANCEL_MSG, the same releases,
// and every other procedure is refused then with the drain's error, which NLM
// answers with no reply (RFC 21 section 11.5); a row that should run while
// draining, or should not, fails here.
func TestEachRowsRole(t *testing.T) {
	want := map[uint32]struct {
		name string
		role core.Role
	}{
		0:           {"NLM_NULL", core.RoleNone},
		procTest:    {"NLM_TEST", core.RoleNone},
		procLock:    {"NLM_LOCK", core.RoleNone},
		procCancel:  {"NLM_CANCEL", core.RoleRelease},
		procUnlock:  {"NLM_UNLOCK", core.RoleRelease},
		procShare:   {"NLM_SHARE", core.RoleNone},
		procUnshare: {"NLM_UNSHARE", core.RoleRelease},
		procFreeAll: {"NLM_FREE_ALL", core.RoleNone},

		procTestMsg:   {"NLM_TEST_MSG", core.RoleNone},
		procLockMsg:   {"NLM_LOCK_MSG", core.RoleNone},
		procCancelMsg: {"NLM_CANCEL_MSG", core.RoleRelease},
		procUnlockMsg: {"NLM_UNLOCK_MSG", core.RoleRelease},
	}
	ops := Table(&Handlers{}).Ops
	if len(ops) != len(want) {
		t.Errorf("the table serves %d procedures, want %d", len(ops), len(want))
	}
	for code, row := range ops {
		w, ok := want[code]
		if !ok {
			t.Errorf("procedure %d (%s) is not one this table serves yet", code, row.Name)
			continue
		}
		if row.Name != w.name || row.Role != w.role {
			t.Errorf("procedure %d is %s with Role %d, want %s with Role %d", code, row.Name, row.Role, w.name, w.role)
		}
	}
}

// The Revoked that ends a client drops its share table entries and no other
// client's; a single grant's revocation ends no client and drops none.
func TestRevokedEndingAClientDropsItsShares(t *testing.T) {
	var h Handlers
	h.shares.put(shareKey{client: 1, fh: "f", oh: "o"}, vfs.OpenRef{})
	h.shares.put(shareKey{client: 2, fh: "f", oh: "o"}, vfs.OpenRef{})

	h.Revoked(t.Context(), vfs.Revocation{Client: 1, Reason: vfs.RevokedGrant})
	if _, ok := h.shares.m[shareKey{client: 1, fh: "f", oh: "o"}]; !ok {
		t.Error("a grant's revocation dropped the client's share entry")
	}
	h.Revoked(t.Context(), vfs.Revocation{Client: 1, Reason: vfs.RevokedLeaseExpired})
	if _, ok := h.shares.m[shareKey{client: 1, fh: "f", oh: "o"}]; ok {
		t.Error("the client's share entry is kept after the Revoked that ended it")
	}
	if _, ok := h.shares.m[shareKey{client: 2, fh: "f", oh: "o"}]; !ok {
		t.Error("another client's share entry was dropped")
	}
}

// The host table holds at most maxHostsPerSource entries from one source, an
// IPv6 /64 as one, whatever names it is given there, and a full source
// leaves another source's entry in place.
func TestTheHostTableIsBoundedPerSource(t *testing.T) {
	var tab hosts
	other := netip.MustParseAddr("192.0.2.9")
	tab.put(other, []byte("other"), hostEntry{id: 1})
	for i := range 10000 {
		a := netip.MustParseAddr("192.0.2.1")
		if i%2 == 1 {
			a = netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 15: byte(i)}) // one /64, many addresses
		}
		tab.put(a, fmt.Appendf(nil, "host%05d", i), hostEntry{id: vfs.ClientID(i + 2)})
	}
	for p, names := range tab.m {
		if len(names) > maxHostsPerSource {
			t.Errorf("source %s holds %d entries, want at most %d", p, len(names), maxHostsPerSource)
		}
	}
	if len(tab.m) != 3 {
		t.Errorf("the table holds %d sources, want 3", len(tab.m))
	}
	if e, ok := tab.get(other, []byte("other")); !ok || e.id != 1 {
		t.Errorf("another source's entry is %+v, %v after one source filled; want client 1", e, ok)
	}
}
