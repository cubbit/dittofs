package clisuite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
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

// kerberosRows are the rows of the commands that give the installation its
// keytab and a user its Kerberos name.
func kerberosRows() []row {
	return []row{
		{name: "installation import-keytab seals the keytab once and prints its reference, never its keys", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			kt := identitytest.NewRealm("AD.EXAMPLE", "cifs/nas.ad.example").Keytab()
			file := secretFile(t, string(kt))
			out, errOut, status := run(t.Context(), "installation", "import-keytab", "--keytab-file", file, "-o", "json")
			if status != 0 {
				t.Fatalf("installation import-keytab: status %d, stderr %q, want 0", status, errOut)
			}
			for _, form := range []string{base64.StdEncoding.EncodeToString(kt), string(kt)} {
				if strings.Contains(out, form) || strings.Contains(errOut, form) {
					t.Errorf("installation import-keytab: stdout %q, stderr %q, want neither to hold the keytab", out, errOut)
				}
			}
			ref := decodeAs[apiv1.SecretRef](t, out)
			t.Cleanup(func() {
				// The test's own context has ended by the time a cleanup runs.
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := c.DeleteKeytab(ctx, strconv.Quote(fmt.Sprint(ref.Version))); err != nil {
					t.Errorf("delete the imported keytab at version %d: %v", ref.Version, err)
				}
			})
			s, err := c.Settings(client.ScopeInstallation, "").Get(t.Context(), "identity.keytab")
			if err != nil {
				t.Fatalf("read identity.keytab: %v", err)
			}
			var stored apiv1.SecretRef
			if err := json.Unmarshal(s.Spec.Value, &stored); err != nil || ref.Ref == "" || stored.Ref != ref.Ref {
				t.Errorf("identity.keytab after import-keytab: value %s (%v), want the printed reference %q", s.Spec.Value, err, ref.Ref)
			}

			if _, errOut, status := run(t.Context(), "installation", "import-keytab", "--keytab-file", file); status == 0 || !strings.Contains(errOut, "409 ") || !strings.Contains(errOut, "delete it through the API first") {
				t.Errorf("installation import-keytab a second time: status %d, stderr %q, want non-zero, the server's 409 and how to replace it", status, errOut)
			}
		}},
		{name: "installation import-keytab of a file that is not a keytab is refused by the server", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			bad := secretFile(t, "not a keytab\n")
			if _, errOut, status := run(t.Context(), "installation", "import-keytab", "--keytab-file", bad); status == 0 || !strings.Contains(errOut, "400 ") || !strings.Contains(errOut, "not a keytab of AES keys alone") || !strings.Contains(errOut, "(field spec.value)") {
				t.Errorf("installation import-keytab of a text file: status %d, stderr %q, want non-zero and the server's 400 naming spec.value", status, errOut)
			}
			missing := filepath.Join(t.TempDir(), "absent.keytab")
			if _, errOut, status := run(t.Context(), "installation", "import-keytab", "--keytab-file", missing); status == 0 || !strings.Contains(errOut, missing) {
				t.Errorf("installation import-keytab of a missing file: status %d, stderr %q, want non-zero naming %s", status, errOut, missing)
			}
		}},
		{name: "user update --kerberos is sent as the user's Kerberos name", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			name := unique("u")
			mustRun(t, run, "user", "create", name)
			if _, errOut, status := run(t.Context(), "user", "update", name, "--kerberos", "no-realm"); status == 0 || !strings.Contains(errOut, "400 ") || !strings.Contains(errOut, "(field spec.kerberos)") {
				t.Errorf("user update --kerberos no-realm: status %d, stderr %q, want non-zero and the server's 400 naming spec.kerberos", status, errOut)
			}
		}},
		{name: "user update --kerberos --wait moves a machine's name to the user, and --kerberos \"\" clears it", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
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
			mustRun(t, run, "user", "update", name, "--kerberos", "")
			if u := userNamed(t, c, name); u.Spec.Kerberos != "" {
				t.Errorf("user %s after update --kerberos \"\": Kerberos name %q, want none", name, u.Spec.Kerberos)
			}
		}},
	}
}
