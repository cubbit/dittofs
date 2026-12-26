package memory

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
)

// sealPassword gives u the NT hash of password, sealed in cp as the API seals
// a user's, and answers the provider that opens it. The caller stores u.
func sealPassword(t testing.TB, cp metadata.ControlPlane, u *entity.User, password string) *secrets.Provider {
	t.Helper()
	sp, err := secrets.New(cp, map[secrets.Role]keyprovider.KeyProvider{secrets.Protocol: identitytest.KeyProvider(t)})
	must(t, err)
	h, err := identity.NewHashes(*u, []byte(password), identity.NTLMSetting{On: true})
	must(t, err)
	u.NTHash = entity.SecretRef(uuid.New())
	sec, err := sp.Seal(t.Context(), secrets.Protocol, entity.SecretNTHash,
		entity.UserSecretOwner(u.Principal.ID, entity.UserNTHashKey), u.NTHash, h.NTHash, secrets.Meta{})
	must(t, err)
	must(t, cp.PutSecret(t.Context(), sec, 0))
	return sp
}
