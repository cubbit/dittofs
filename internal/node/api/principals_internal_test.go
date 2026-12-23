package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/badgerkv"
)

// An address is optional and taken only bare and valid, and never on a
// directory principal, one holding a directory entry's ID, which no write
// through the store can yet make, so the rule is tested here.
func TestEmailFor(t *testing.T) {
	local := entity.User{IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "5000"}}}
	dir := entity.User{IDs: entity.ProtocolIDs{{Scheme: entity.SchemeDir, Value: "entry-1"}}}
	for _, tc := range []struct {
		name  string
		u     entity.User
		email string
		ok    bool
	}{
		{"none on a local user", local, "", true},
		{"a bare address", local, "alice@example.com", true},
		{"not an address", local, "alice", false},
		{"a display name", local, "Alice <alice@example.com>", false},
		{"none on a directory principal", dir, "", true},
		{"an address on a directory principal", dir, "alice@example.com", false},
	} {
		if err := emailFor(tc.u, tc.email); (err == nil) != tc.ok {
			t.Errorf("%s: emailFor(%q) = %v, want accepted %v", tc.name, tc.email, err, tc.ok)
		}
	}
}

// Under sssd the span rule judges a local principal's number and never a
// directory principal's, whose number the source gives.
func TestRefuseLocalInSpanSkipsDirectoryPrincipal(t *testing.T) {
	db, err := badgerkv.Open(badgerkv.Options{NodeID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := metadata.Init(t.Context(), db, uuid.New()); err != nil {
		t.Fatal(err)
	}
	st, err := metadata.Open(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	const inSpan = "1842609999" // inside SSSD's default span [200000, 2000200000)
	uid := entity.ProtocolID{Scheme: entity.SchemeUID, Value: inSpan}
	dir := entity.ProtocolID{Scheme: entity.SchemeDir, Value: "entry-1"}
	if err := st.ControlPlane().Write(t.Context(), entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, err := tx.PutSetting(entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeInstallation},
			Key: identity.IDSourceSetting, Value: []byte(`{"source":"sssd"}`)}, 0); err != nil {
			return err
		}
		if err := refuseLocalInSpan(tx, nil, entity.ProtocolIDs{uid, dir}); err != nil {
			t.Errorf("a directory principal holding uid %s: %v, want not judged", inSpan, err)
		}
		if err := refuseLocalInSpan(tx, nil, entity.ProtocolIDs{uid}); err == nil {
			t.Errorf("a local principal holding uid %s: accepted, want refused", inSpan)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
