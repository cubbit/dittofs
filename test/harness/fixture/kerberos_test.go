package fixture

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// The KDC holds the server's principal for each protocol a client asks a
// ticket for, cifs/ for SMB and nfs/ for NFS; and a Kerberos fixture gives
// its cell the realm, the krb5.conf, {user}'s ticket cache and the hosts file,
// each as one of the placeholders it declares, the cache as KRB5CCNAME takes it.
// The hosts file gives the server's name its address, whatever else the name is.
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
		{"hosts", filepath.Join(dir, "hosts")},
	} {
		if got[tc.name] != tc.want {
			t.Errorf("{%s} = %q, want %q", tc.name, got[tc.name], tc.want)
		}
	}
	if got, want := string(hosts("10.0.0.9", "localhost")), "10.0.0.9 localhost\n"; !strings.HasPrefix(got, want) {
		t.Errorf("the hosts file of a machine named localhost starts %q, want %q first", got, want)
	}
	declared := Placeholders(registry.Fixture{Profile: "badger", NFS: registry.NFS{Version: "export"}, Kerberos: true})
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if !slices.Contains(declared, name) {
			t.Errorf("{%s} is given but not among the placeholders a Kerberos fixture declares, %q", name, declared)
		}
	}
}
