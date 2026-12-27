package nodetest

import (
	"crypto/rand"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	apiclient "github.com/cubbit/dittofs/pkg/node/apiv1/client"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// Secrets is a secret provider over the harness's store and storage key, as
// another node's would be.
func (h *Harness) Secrets(t testing.TB) *secrets.Provider {
	t.Helper()
	kp, err := keyprovider.NewProvider(t.Context(), keyprovider.Config{Kind: keyprovider.KindLocal, File: h.StorageKeyFile()})
	if err != nil {
		t.Fatalf("nodetest: open the storage key: %v", err)
	}
	t.Cleanup(func() { _ = kp.Close() })
	p, err := secrets.New(h.store.ControlPlane(), map[secrets.Role]keyprovider.KeyProvider{secrets.Storage: kp})
	if err != nil {
		t.Fatalf("nodetest: %v", err)
	}
	return p
}

// Account stores an account named name holding role and password, its
// password sealed as the initialisation step seals the administrator's, and
// returns its principal. It holds no spelling, as an API-only account does.
func (h *Harness) Account(t testing.TB, name, password string, role entity.APIRole) entity.Principal {
	t.Helper()
	ctx := t.Context()
	u := entity.User{Principal: entity.NewUser(), Name: name, Role: role, Password: entity.SecretRef(uuid.New())}
	hs, err := identity.NewHashes(u, []byte(password), identity.NTLMSetting{})
	if err != nil {
		t.Fatalf("nodetest: hash %s's password: %v", name, err)
	}
	owner := entity.UserSecretOwner(u.Principal.ID, entity.UserPasswordKey)
	sec, err := h.Secrets(t).Seal(ctx, secrets.Storage, entity.SecretPassword, owner, u.Password, hs.Password, secrets.Meta{})
	if err != nil {
		t.Fatalf("nodetest: seal %s's password: %v", name, err)
	}
	err = h.store.ControlPlane().Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, err := tx.PutUser(u, 0, entity.Alloc{}); err != nil {
			return err
		}
		return tx.PutSecret(sec, 0)
	})
	if err != nil {
		t.Fatalf("nodetest: store %s: %v", name, err)
	}
	return u.Principal
}

// NTLMAccount stores a user named name, whose UID is uid, who signs in to
// files over NTLM with password, its hash sealed under the protocol key as a
// password set seals it, and returns its principal.
func (h *Harness) NTLMAccount(t testing.TB, name, password string, uid uint32) entity.Principal {
	t.Helper()
	ctx := t.Context()
	u := entity.User{Principal: entity.NewUser(), Name: name, NTHash: entity.SecretRef(uuid.New()),
		IDs: entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: strconv.FormatUint(uint64(uid), 10)}}}
	hs, err := identity.NewHashes(u, []byte(password), identity.NTLMSetting{On: true})
	if err != nil {
		t.Fatalf("nodetest: hash %s's password: %v", name, err)
	}
	owner := entity.UserSecretOwner(u.Principal.ID, entity.UserNTHashKey)
	sec, err := h.protocolSecrets(t).Seal(ctx, secrets.Protocol, entity.SecretNTHash, owner, u.NTHash, hs.NTHash, secrets.Meta{})
	if err != nil {
		t.Fatalf("nodetest: seal %s's NT hash: %v", name, err)
	}
	err = h.store.ControlPlane().Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if _, err := tx.PutUser(u, 0, entity.Alloc{RID: true}); err != nil {
			return err
		}
		return tx.PutSecret(sec, 0)
	})
	if err != nil {
		t.Fatalf("nodetest: store %s: %v", name, err)
	}
	return u.Principal
}

// Keytab stores a keytab holding a key for each service name, such as
// "cifs/nas.test", as an import does: a node that starts over it, or is running,
// takes Kerberos tickets for them.
func (h *Harness) Keytab(t testing.TB, services ...string) {
	t.Helper()
	ctx, ref := t.Context(), entity.SecretRef(uuid.New())
	at := entity.SettingScope{Kind: entity.ScopeInstallation}
	sec, err := h.protocolSecrets(t).Seal(ctx, secrets.Protocol, entity.SecretKeytab, entity.SecretOwner{Scope: at, Key: "identity.keytab"}, ref,
		identitytest.NewRealm("NAS.TEST", services...).Keytab(), secrets.Meta{})
	if err != nil {
		t.Fatalf("nodetest: seal a keytab: %v", err)
	}
	value, err := json.Marshal(ref)
	if err != nil {
		t.Fatalf("nodetest: %v", err)
	}
	err = h.store.ControlPlane().Write(ctx, entity.WriteMeta{}, func(tx entity.ControlPlaneTx) error {
		if err := tx.PutSecret(sec, 0); err != nil {
			return err
		}
		_, err := tx.PutSetting(entity.Setting{Scope: at, Key: "identity.keytab", Value: value}, 0)
		return err
	})
	if err != nil {
		t.Fatalf("nodetest: store a keytab: %v", err)
	}
}

// protocolSecrets is a secret provider over the harness's store and protocol key.
func (h *Harness) protocolSecrets(t testing.TB) *secrets.Provider {
	t.Helper()
	kp, err := keyprovider.NewProvider(t.Context(), keyprovider.Config{Kind: keyprovider.KindLocal, File: h.ProtocolKeyFile()})
	if err != nil {
		t.Fatalf("nodetest: open the protocol key: %v", err)
	}
	t.Cleanup(func() { _ = kp.Close() })
	p, err := secrets.New(h.store.ControlPlane(), map[secrets.Role]keyprovider.KeyProvider{secrets.Protocol: kp})
	if err != nil {
		t.Fatalf("nodetest: %v", err)
	}
	return p
}

// SignedIn stores an account named name holding role, with a password of
// its own, and signs it in through the API the started node serves at addr,
// which the test reads from the node, since the node exposes its bound
// address only to its own tests: a caller of that role, its principal and
// its tokens.
func (h *Harness) SignedIn(t testing.TB, addr, name string, role entity.APIRole) (entity.Principal, apiv1.Tokens) {
	t.Helper()
	password := rand.Text()
	p := h.Account(t, name, password, role)
	c, err := apiclient.New("http://" + addr)
	if err != nil {
		t.Fatalf("nodetest: %v", err)
	}
	tk, err := c.SignIn(t.Context(), name, []byte(password))
	if err != nil {
		t.Fatalf("nodetest: sign %s in: %v", name, err)
	}
	return p, tk
}
