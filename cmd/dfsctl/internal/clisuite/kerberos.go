package clisuite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
)

// kerberosRows are the rows of the commands that set the installation's
// keytab and a user's Kerberos name.
func kerberosRows() []row {
	return []row{
		{name: "domain import-keytab seals the keytab once and prints its reference, never its keys", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			kt := identitytest.NewRealm("AD.EXAMPLE", "cifs/nas.ad.example").Keytab()
			file := secretFile(t, string(kt))
			dropKeytabAtEnd(t, c)
			out, errOut, status := run(t.Context(), "domain", "import-keytab", "--keytab-file", file, "-o", "json")
			if status != 0 {
				t.Fatalf("domain import-keytab: status %d, stderr %q, want 0", status, errOut)
			}
			for _, form := range []string{base64.StdEncoding.EncodeToString(kt), string(kt)} {
				if strings.Contains(out, form) || strings.Contains(errOut, form) {
					t.Errorf("domain import-keytab: stdout %q, stderr %q, want neither to hold the keytab", out, errOut)
				}
			}
			ref := decodeAs[apiv1.SecretRef](t, out)
			s, err := c.Settings(client.ScopeInstallation, "").Get(t.Context(), "identity.keytab")
			if err != nil {
				t.Fatalf("read identity.keytab: %v", err)
			}
			var stored apiv1.SecretRef
			if err := json.Unmarshal(s.Spec.Value, &stored); err != nil || ref.Ref == "" || stored.Ref != ref.Ref {
				t.Errorf("identity.keytab after import-keytab: value %s (%v), want the printed reference %q", s.Spec.Value, err, ref.Ref)
			}

			if _, errOut, status := run(t.Context(), "domain", "import-keytab", "--keytab-file", file); status == 0 || !strings.Contains(errOut, "409 ") || !strings.Contains(errOut, "run 'dfsctl domain delete-keytab' first") {
				t.Errorf("domain import-keytab a second time: status %d, stderr %q, want non-zero, the server's 409 and how to replace it", status, errOut)
			}
		}},
		{name: "domain import-keytab of a file that is not a keytab is refused by the server", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			bad := secretFile(t, "not a keytab\n")
			if _, errOut, status := run(t.Context(), "domain", "import-keytab", "--keytab-file", bad); status == 0 || !strings.Contains(errOut, "400 ") || !strings.Contains(errOut, "not a keytab of AES keys alone") || !strings.Contains(errOut, "(field spec.value)") {
				t.Errorf("domain import-keytab of a text file: status %d, stderr %q, want non-zero and the server's 400 naming spec.value", status, errOut)
			}
			missing := filepath.Join(t.TempDir(), "absent.keytab")
			if _, errOut, status := run(t.Context(), "domain", "import-keytab", "--keytab-file", missing); status == 0 || !strings.Contains(errOut, missing) {
				t.Errorf("domain import-keytab of a missing file: status %d, stderr %q, want non-zero naming %s", status, errOut, missing)
			}
			// One byte past what the command reads, so a refusal before the
			// server's 400 shows the bound, not the server, refused it.
			big := secretFile(t, strings.Repeat("k", 512<<10+1))
			if _, errOut, status := run(t.Context(), "domain", "import-keytab", "--keytab-file", big); status == 0 || strings.Contains(errOut, "400 ") || !strings.Contains(errOut, "larger than 524288 bytes") {
				t.Errorf("domain import-keytab of a file past the bound: status %d, stderr %q, want non-zero and its size refused before the server", status, errOut)
			}
		}},
		{name: "domain delete-keytab deletes the imported keytab, so a keytab can be imported again", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			if _, errOut, status := run(t.Context(), "domain", "delete-keytab", "--force"); status == 0 || !strings.Contains(errOut, "no keytab is imported") {
				t.Errorf("domain delete-keytab with none imported: status %d, stderr %q, want non-zero and no keytab imported", status, errOut)
			}
			file := secretFile(t, string(identitytest.NewRealm("AD.EXAMPLE", "cifs/nas.ad.example").Keytab()))
			dropKeytabAtEnd(t, c)
			mustRun(t, run, "domain", "import-keytab", "--keytab-file", file)
			mustRun(t, run, "domain", "delete-keytab", "--force")
			if _, err := c.Settings(client.ScopeInstallation, "").Get(t.Context(), "identity.keytab"); !isStatus(err, http.StatusNotFound) {
				t.Errorf("identity.keytab after domain delete-keytab: %v, want 404", err)
			}
			if _, errOut, status := run(t.Context(), "domain", "import-keytab", "--keytab-file", file); status != 0 {
				t.Errorf("domain import-keytab after delete-keytab: status %d, stderr %q, want 0", status, errOut)
			}
		}},
		{name: "user update --kerberos is sent as the user's Kerberos name", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			name := unique("u")
			mustRun(t, run, "user", "create", name)
			if _, errOut, status := run(t.Context(), "user", "update", name, "--kerberos", "no-realm"); status == 0 || !strings.Contains(errOut, "400 ") || !strings.Contains(errOut, "(field spec.kerberos)") {
				t.Errorf("user update --kerberos no-realm: status %d, stderr %q, want non-zero and the server's 400 naming spec.kerberos", status, errOut)
			}
		}},
		{name: "user create and update refuse an empty --email or --kerberos before the server, naming the flag that clears it", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			name := unique("u")
			for _, tc := range []struct {
				args []string
				want string
			}{
				{[]string{"user", "create", name, "--email", ""}, "--email needs a value; leave it out for none"},
				{[]string{"user", "create", name, "--kerberos", ""}, "--kerberos needs a value; leave it out for none"},
			} {
				if _, errOut, status := run(t.Context(), tc.args...); status == 0 || strings.Contains(errOut, "400 ") || !strings.Contains(errOut, tc.want) {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero and %q, not the server's 400", strings.Join(tc.args, " "), status, errOut, tc.want)
				}
			}
			for u, err := range c.Users().List(t.Context(), map[string][]string{"name": {name}}) {
				t.Errorf("user create with an empty value: user %s exists (%+v, %v), want none created", name, u.ID, err)
			}
			mustRun(t, run, "user", "create", name, "--email", name+"@example.com")
			for _, tc := range []struct {
				args []string
				want string
			}{
				{[]string{"user", "update", name, "--email", ""}, "--email needs a value; use --no-email to clear it"},
				{[]string{"user", "update", name, "--kerberos", ""}, "--kerberos needs a value; use --no-kerberos to clear it"},
				{[]string{"user", "update", name, "--email", "a@example.com", "--no-email"}, "[email no-email] are set none of the others can be"},
				{[]string{"user", "update", name, "--kerberos", "a@AD.EXAMPLE", "--no-kerberos"}, "[kerberos no-kerberos] are set none of the others can be"},
			} {
				if _, errOut, status := run(t.Context(), tc.args...); status == 0 || strings.Contains(errOut, "400 ") || !strings.Contains(errOut, tc.want) {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero and %q, not the server's 400", strings.Join(tc.args, " "), status, errOut, tc.want)
				}
			}
			if u := userNamed(t, c, name); u.Spec.Email != name+"@example.com" {
				t.Errorf("user %s after refused updates: email %q, want %s@example.com kept", name, u.Spec.Email, name)
			}
		}},
		{name: "user create --kerberos --wait creates the user holding a machine's name", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			name, krb := unique("u"), unique("host/m")+"@AD.EXAMPLE"
			m := entity.User{Principal: entity.Principal{Kind: entity.PrincipalMachine, ID: entity.NewPrincipalID()},
				IDs: entity.ProtocolIDs{{Scheme: entity.SchemeKerberos, Value: krb}}}
			if _, err := s.Harness.Store().ControlPlane().PutUser(t.Context(), m, 0, entity.Alloc{}); err != nil {
				t.Fatalf("store a machine holding %s: %v", krb, err)
			}
			if _, errOut, status := s.awaitRun(t, run, "user", "create", name, "--kerberos", krb, "--wait"); status != 0 {
				t.Fatalf("user create %s --kerberos %s --wait: status %d, stderr %q, want 0", name, krb, status, errOut)
			}
			if u := userNamed(t, c, name); u.Spec.Kerberos != krb {
				t.Errorf("user %s after create --kerberos %s: Kerberos name %q, want %q", name, krb, u.Spec.Kerberos, krb)
			}
		}},
		{name: "user update --kerberos --wait moves a machine's name to the user, and --no-kerberos clears it", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			name, krb := unique("u"), unique("host/m")+"@AD.EXAMPLE"
			mustRun(t, run, "user", "create", name)
			m := entity.User{Principal: entity.Principal{Kind: entity.PrincipalMachine, ID: entity.NewPrincipalID()},
				IDs: entity.ProtocolIDs{{Scheme: entity.SchemeKerberos, Value: krb}}}
			if _, err := s.Harness.Store().ControlPlane().PutUser(t.Context(), m, 0, entity.Alloc{}); err != nil {
				t.Fatalf("store a machine holding %s: %v", krb, err)
			}
			out, errOut, status := s.awaitRun(t, run, "user", "update", name, "--kerberos", krb, "--wait", "-o", "json")
			if status != 0 {
				t.Fatalf("user update --kerberos %s --wait: status %d, stderr %q, want 0", krb, status, errOut)
			}
			if op := decodeAs[apiv1.Operation](t, out); op.Kind != apiv1.OpUserDelete || op.State != apiv1.OpSucceeded {
				t.Errorf("user update --kerberos %s --wait: printed %+v, want the machine's user.delete succeeded", krb, op)
			}
			if u := userNamed(t, c, name); u.Spec.Kerberos != krb {
				t.Errorf("user %s after update --kerberos %s: Kerberos name %q, want %q", name, krb, u.Spec.Kerberos, krb)
			}
			mustRun(t, run, "user", "update", name, "--no-kerberos")
			if u := userNamed(t, c, name); u.Spec.Kerberos != "" {
				t.Errorf("user %s after update --no-kerberos: Kerberos name %q, want none", name, u.Spec.Kerberos)
			}
		}},
	}
}

// dropKeytabAtEnd deletes, when the test ends, the keytab the installation
// then holds, if any, tagged with the version the setting naming it holds.
func dropKeytabAtEnd(t *testing.T, c *client.Client) {
	t.Cleanup(func() {
		// The test's own context has ended by the time a cleanup runs.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s, err := c.Settings(client.ScopeInstallation, "").Get(ctx, "identity.keytab")
		if isStatus(err, http.StatusNotFound) {
			return
		}
		var ref apiv1.SecretRef
		if err == nil {
			err = json.Unmarshal(s.Spec.Value, &ref)
		}
		if err == nil {
			err = c.DeleteKeytab(ctx, strconv.Quote(fmt.Sprint(ref.Version)))
		}
		if err != nil {
			t.Errorf("delete the installation's keytab: %v", err)
		}
	})
}
