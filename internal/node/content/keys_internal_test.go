package content

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

// An escrow check waiting for the slot another check holds gives up with
// its caller's context, and runs no check of its own.
func TestVerifyEscrowGivesUpWaitingForTheSlotWhenItsContextEnds(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{NodeID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the KV: %v", err)
		}
	})
	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}
	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	const pass = "the node's passphrase"
	raw, err := keyprovider.GenerateWeakKeyFile(pass)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	store := [16]byte(uuid.New())
	row := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeRemote, ID: store}, Key: keyMaterials, Value: []byte(`{"key_file":"` + path + `"}`)}
	if _, err := st.ControlPlane().PutSetting(t.Context(), row, 0); err != nil {
		t.Fatal(err)
	}
	k := &Keys{Records: st.KeyRecords(), Settings: st.ControlPlane(), Passphrase: pass}

	// Another check holds the slot for the whole test.
	k.once.Do(func() { k.slot = make(chan struct{}, 1) })
	k.slot <- struct{}{}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := k.VerifyEscrow(ctx, store, raw)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("VerifyEscrow waiting for a held slot, its context cancelled: %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second): // backstop: a waiter that ignores its context never returns
		t.Fatal("VerifyEscrow waiting for a held slot did not return once its context was cancelled")
	}
}

// A stored kmip block's timeout, text with a unit as the section writes it,
// decodes to its duration beside the block's other fields.
func TestDecodeMaterialsReadsTheTimeoutAsWritten(t *testing.T) {
	m, err := decodeMaterials([]byte(`{"kmip":{"endpoint":"kms:5696","key":"master","timeout":"5s"}}`))
	if err != nil {
		t.Fatalf("decode a kmip block with a timeout: %v", err)
	}
	if m.KMIP == nil || m.KMIP.Timeout != 5*time.Second || m.KMIP.Endpoint != "kms:5696" || m.KMIP.Key != "master" {
		t.Errorf("decoded kmip block %+v, want endpoint kms:5696, key master and timeout 5s", m.KMIP)
	}
	if _, err := decodeMaterials([]byte(`{"kmip":{"timeout":"5"}}`)); err == nil {
		t.Errorf("decode a timeout with no unit: nil error, want a refusal")
	}
}
