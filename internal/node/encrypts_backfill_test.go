package node_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/sim"
)

// A node built over namespaces created before encrypts was declared gives
// each its value at its build, before any settings walk: false on a plain
// store, true on one whose chain holds aes-gcm. The content lookup, filled
// from those rows, then answers each namespace with its value, where without
// it the fill fails and every namespace is answered as encrypting.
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

	lookup := content.NewEncrypts(h.Store().ControlPlane(), sim.NewTestClock(time.Unix(0, 0)), nil)
	for ns, want := range map[entity.NamespaceID]bool{nsPlain: false, nsEnc: true} {
		if err := lookup.Fill(t.Context(), ns); err != nil {
			t.Errorf("the content lookup's fill of backfilled namespace %s: %v, want nil", ns, err)
		}
		if v, ok := lookup.Known(ns); !ok || v != want {
			t.Errorf("the content lookup's answer for backfilled namespace %s: %v (filled %v), want %v (filled)", ns, v, ok, want)
		}
	}
}
