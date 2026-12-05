package fixture

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// The KDC holds the server's principal for each protocol a client asks a
// ticket for, cifs/ for SMB and nfs/ for NFS; and a Kerberos fixture gives
// its cell the realm, the krb5.conf and {user}'s ticket cache, each as one
// of the placeholders it declares, the cache as KRB5CCNAME takes it.
func TestKerberosFixture(t *testing.T) {
	if got, want := principals("10.0.0.9"), []string{"cifs/10.0.0.9", "nfs/10.0.0.9"}; !slices.Equal(got, want) {
		t.Errorf("principals of 10.0.0.9: %q, want %q", got, want)
	}
	dir := filepath.Join("results", "kdc")
	got := kerberosPlaceholders(dir)
	for _, tc := range []struct{ name, want string }{
		{"realm", Realm},
		{"krb5-conf", filepath.Join(dir, "krb5.conf")},
		{"krb5-ccache", "FILE:" + filepath.Join(dir, "user.ccache")},
	} {
		if got[tc.name] != tc.want {
			t.Errorf("{%s} = %q, want %q", tc.name, got[tc.name], tc.want)
		}
	}
	declared := Placeholders(registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Kerberos: true})
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if !slices.Contains(declared, name) {
			t.Errorf("{%s} is given but not among the placeholders a Kerberos fixture declares, %q", name, declared)
		}
	}
}
