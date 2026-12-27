//go:build wirediff && linux

package wire

import (
	"encoding/json"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// dittofs is a composed node that serves SMB on loopback, with the users and the shares the two
// Samba servers have and, as they do, a key for its SMB service name, and that ends with the test,
// which it watches for what it leaves behind.
//
// It serves at SMB's own port because tshark goes by it: what comes from one above 1023 it takes
// for a client's, and calls a server's list of sign-in mechanisms malformed.
func dittofs(t *testing.T) target {
	t.Helper()

	h := nodetest.New(t, nodetest.Watch(), nodetest.InMemory(), nodetest.StartAt(time.Now()))
	h.Keytab(t, "cifs/nas.test")
	alice, bob := h.NTLMAccount(t, "alice", servers.Password, 1001), h.NTLMAccount(t, "bob", servers.Password, 1002)

	err := h.Store().ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		// The remote store of the shares' content, which no request here reaches.
		remote := entity.SettingScope{Kind: entity.ScopeRemote, ID: [16]byte{1}}

		for _, s := range []entity.Setting{
			{Scope: entity.SettingScope{Kind: entity.ScopeInstallation}, Key: "adapters.smb.enabled", Value: []byte("true")},
			{Scope: entity.SettingScope{Kind: entity.ScopeInstallation}, Key: "adapters.smb.port", Value: strconv.AppendUint(nil, smbPort, 10)},
			{Scope: entity.SettingScope{Kind: entity.ScopeInstallation}, Key: "identity.netbios_name", Value: quoted(t, servers.Domain)},
			{Scope: remote, Key: "endpoint", Value: quoted(t, "https://store.invalid")},
		} {
			if _, err := tx.PutSetting(s, 0); err != nil {
				return err
			}
		}

		both := []entity.Principal{alice, bob}

		for name, grants := range map[string]struct {
			to     []entity.Principal
			access entity.ShareAccess
		}{
			files:    {both, entity.AccessReadWrite},
			readOnly: {both, entity.AccessRead},
			notBobs:  {both[:1], entity.AccessReadWrite},
		} {
			ns := entity.Namespace{ID: entity.NewNamespaceID(), Store: remote.ID}
			if _, err := tx.PutNamespace(ns, 0); err != nil {
				return err
			}

			share := entity.Share{
				ID: entity.NewShareID(), Name: name, Path: "/" + name, Root: entity.NewFileID(),
				Namespaces: []entity.NamespaceGen{{Generation: 1, Namespace: ns.ID}},
			}
			if _, err := tx.PutShare(share, 0); err != nil {
				return err
			}

			for _, p := range grants.to {
				if _, err := tx.SetGrant(entity.ShareGrant{Share: share.ID, Principal: p, Access: grants.access}, 0); err != nil {
					return err
				}
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { h.Stop(t) })

	serving(t, h)

	return target{loopback, netip.AddrPortFrom(loopback, smbPort)}
}

var loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

func quoted(t *testing.T, s string) []byte {
	t.Helper()

	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}

	return b
}

// serving waits for the node's SMB adapter to listen, once the node says it has caught up with all
// that was written for it. The node's clock moves only here.
func serving(t *testing.T, h *nodetest.Harness) {
	t.Helper()

	want, err := h.Store().Nodes().Counters(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for bound := time.Now().Add(2 * time.Minute); time.Now().Before(bound); time.Sleep(10 * time.Millisecond) {
		for st, err := range h.Store().Nodes().NodeStatuses(t.Context(), entity.NodeID{}) {
			if err != nil {
				t.Fatal(err)
			}

			if st.Settings < want.Settings || st.ShareList < want.ShareList || st.Principals < want.Principals {
				continue
			}

			for _, a := range st.Adapters {
				if a.Protocol == "smb" && a.State == entity.AdapterServing && a.Port == smbPort {
					return
				}
			}
		}

		h.Clock().Advance(time.Second)
	}

	t.Fatal("the node's SMB adapter does not serve")
}
