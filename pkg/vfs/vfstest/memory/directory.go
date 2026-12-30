package memory

import (
	"encoding/binary"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/internal/identity/identitymem"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/secrets"
	"github.com/cubbit/dittofs/pkg/sim"
)

// domainBase is the naming context of the domain a Service is joined to, and
// bindCredentialKey the setting its account's password is the secret of.
const (
	domainBase        = "DC=corp,DC=example"
	bindCredentialKey = "identity.directory.bind_credential"
)

// Directory is the directory of the Active Directory domain a Service is joined
// to, CORP, which a test adds accounts to.
type Directory struct {
	*identitytest.Directory
	asked *identitytest.FaultyDirectory
}

// WithDirectory is New on a server joined to a domain whose directory holds no
// account but its administrator's. Its SignIn accepts nothing.
func WithDirectory(t *testing.T) (*Service, *Directory) {
	t.Helper()
	never, err := sim.NewSchedule(0, nil)
	must(t, err)
	d := &Directory{Directory: identitytest.NewDirectory(domainBase)}
	d.asked = identitytest.NewFaultyDirectory(d.Dial, never)
	return serve(t, creds{domain: d}, entity.FoldIdentity), d
}

// Asked is how many searches the directory was sent.
func (d *Directory) Asked() int { return len(d.asked.Queries()) }

// SID is the bytes of the SID of the domain's account rid.
func (d *Directory) SID(rid uint32) []byte {
	const countAt = 1 // of its sub-authorities (MS-DTYP 2.4.2.2)
	b := d.DomainSID()
	b[countAt]++
	return binary.LittleEndian.AppendUint32(b, rid)
}

// join seals the password the server binds to d with in cp, and answers the
// provider that opens it and d as the identity server takes it.
func (d *Directory) join(t testing.TB, cp metadata.ControlPlane) (*secrets.Provider, *identitymem.Domain) {
	t.Helper()
	sp, err := secrets.New(cp, map[secrets.Role]keyprovider.KeyProvider{secrets.Protocol: identitytest.KeyProvider(t)})
	must(t, err)
	name, password := d.Account()
	owner := entity.SecretOwner{Scope: entity.SettingScope{Kind: entity.ScopeInstallation}, Key: bindCredentialKey}
	ref := entity.SecretRef(uuid.New())
	sec, err := sp.Seal(t.Context(), secrets.Protocol, entity.SecretDirectoryCredential, owner, ref, password, secrets.Meta{})
	must(t, err)
	must(t, cp.PutSecret(t.Context(), sec, 0))
	return sp, &identitymem.Domain{Dial: d.asked.Dial, Base: domainBase, BindName: name, Credential: ref}
}
