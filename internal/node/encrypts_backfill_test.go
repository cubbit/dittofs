package node_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

// A node built over namespaces created before encrypts was declared gives
// each its value at its build, before any settings walk: false on a plain
// store, true on one whose chain holds aes-gcm. A settings write at such a
// namespace's scope is then judged over a whole record and accepted, where
// without the value it would be refused as missing a required key.
func TestNodeNewBackfillsEncrypts(t *testing.T) {
	h := nodetest.New(t)
	started(t, h)

	plain, enc := [16]byte(uuid.New()), [16]byte(uuid.New())
	nsPlain, nsEnc := entity.NewNamespaceID(), entity.NewNamespaceID()
	rows := append(wholeStore(t, h, plain), wholeStore(t, h, enc)...)
	rows = append(rows, entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: enc},
		Key: "remote.transforms", Value: []byte(`[{"name":"aes-gcm"}]`)})
	err := h.Store().ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		for _, r := range rows {
			if _, err := tx.PutSetting(r, 0); err != nil {
				return err
			}
		}
		for ns, st := range map[entity.NamespaceID][16]byte{nsPlain: plain, nsEnc: enc} {
			if _, err := tx.PutNamespace(entity.Namespace{ID: ns, Store: st, Bound: []byte(`{"schema":0,"settings":{"remote.prefix":"p/"}}`)}, 0); err != nil {
				return err
			}
			if _, err := tx.PutSetting(entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, Key: "remote.prefix", Value: []byte(`"p/"`)}, 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed the stores and the namespaces without encrypts: %v", err)
	}

	h.Restart(t)
	// The first started's cleanup stops whichever node the harness holds.
	if err := h.Node().Start(t.Context()); err != nil {
		t.Fatalf("Start after the restart: %v", err)
	}
	waitReady(t, h)

	for ns, want := range map[entity.NamespaceID]string{nsPlain: "false", nsEnc: "true"} {
		row, found, err := h.Store().ControlPlane().Setting(t.Context(), entity.SettingScope{Kind: entity.ScopeNamespace, ID: ns}, "encrypts")
		if err != nil || !found || string(row.Value) != want {
			t.Errorf("namespace %s's encrypts after the node's build: %s (found %v, %v), want %s", ns, row.Value, found, err, want)
		}
	}

	addr, _ := h.Node().Addrs()
	w := &wired{authNode: &authNode{h: h, addr: addr}}
	_, tk := h.SignedIn(t, addr, "backfill-admin", entity.RoleAdmin)
	r := w.putSetting(t, account{token: tk.Access}, "/api/v1/namespaces/"+uuid.UUID(nsPlain).String()+"/settings/remote.block_format_version", "1")
	if r.status != http.StatusOK {
		t.Errorf("PUT remote.block_format_version of a backfilled namespace: answered %d %s, want 200", r.status, r.body)
	}
}
