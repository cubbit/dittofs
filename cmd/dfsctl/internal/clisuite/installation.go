package clisuite

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/node/apiv1/client"
)

// installationRows are the rows of the node, audit, domain and status
// commands. The domain's actions need a directory, which no server the
// suite starts wires, so their rows are of the refusal; their success is
// the integration suite's.
func installationRows() []row {
	return []row{
		{name: "node list and get name the server's node", run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			var want []string
			for n, err := range c.Nodes().List(t.Context(), nil) {
				if err != nil {
					t.Fatalf("list the nodes: %v", err)
				}
				want = append(want, n.ID)
			}
			if len(want) == 0 {
				t.Fatal("list the nodes: got none, want at least the server's own")
			}
			if s.Harness != nil {
				if id := uuid.UUID(s.Harness.NodeID()).String(); len(want) != 1 || want[0] != id {
					t.Fatalf("the harness's nodes: got %v, want [%s]", want, id)
				}
			}
			out := mustRun(t, run, "node", "list")
			for _, id := range want {
				if !strings.Contains(out, id) {
					t.Errorf("node list: got %q, want a row for %s", out, id)
				}
				var got apiv1.Node
				decodeJSON(t, mustRun(t, run, "node", "get", id, "-o", "json"), &got)
				if got.ID != id {
					t.Errorf("node get %s: got %+v", id, got)
				}
			}
		}},
		{name: "node reload-provisioning --wait ends failed on a node naming no provisioning file", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, _ *client.Client) {
			id := uuid.UUID(s.Harness.NodeID()).String()
			errOut, status := s.waited(t, run, "node", "reload-provisioning", id)
			if status == 0 || !strings.Contains(errOut, "dfsctl node reload-provisioning: operation ") || !strings.Contains(errOut, " failed") ||
				!strings.Contains(errOut, "names no provisioning file") {
				t.Errorf("dfsctl node reload-provisioning %s --wait: status %d, stderr %q, want non-zero and its operation failed naming no provisioning file", id, status, errOut)
			}
		}},
		{name: "audit list --actor shows the records of the actor's changes and of no one else's", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			mine, err := c.Groups().Create(t.Context(), apiv1.GroupSpec{Name: "g-" + uuid.NewString()[:8]})
			if err != nil {
				t.Fatalf("create a group: %v", err)
			}
			other := s
			other.User, other.Password = "o-"+uuid.NewString()[:8], "the other's password"
			s.Harness.Account(t, other.User, other.Password, entity.RoleAdmin)
			theirs, err := other.Client(t).Groups().Create(t.Context(), apiv1.GroupSpec{Name: "g-" + uuid.NewString()[:8]})
			if err != nil {
				t.Fatalf("create a group as %s: %v", other.User, err)
			}
			var got []apiv1.AuditRecord
			decodeJSON(t, mustRun(t, run, "audit", "list", "--actor", s.User, "-o", "json"), &got)
			found := false
			for _, r := range got {
				if r.ActorName != s.User || r.Target.ID == theirs.ID {
					t.Errorf("audit list --actor %s: got a record of %q on %s:%s", s.User, r.ActorName, r.Target.Kind, r.Target.ID)
				}
				found = found || r.Target.ID == mine.ID
			}
			if !found {
				t.Errorf("audit list --actor %s: got %d records, want one of group %s's create", s.User, len(got), mine.ID)
			}
		}},
		{name: "audit list --target takes the target audit list prints", harnessOnly: true, run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			mustRun(t, run, "adapter", "set", "smb", "--setting", "port=23445")
			if out := mustRun(t, run, "audit", "list"); !strings.Contains(out, " adapter:smb ") {
				t.Errorf("audit list after adapter set smb: printed %q, want a row of adapter:smb", out)
			}
			var got []apiv1.AuditRecord
			decodeJSON(t, mustRun(t, run, "audit", "list", "--target", "adapter:smb", "-o", "json"), &got)
			if len(got) == 0 {
				t.Error("audit list --target adapter:smb after adapter set smb: no record, want one at least")
			}
			for _, r := range got {
				if r.Target != (apiv1.Ref{Kind: "adapter", ID: "smb"}) {
					t.Errorf("audit list --target adapter:smb: got a record of %s:%s", r.Target.Kind, r.Target.ID)
				}
			}
			if _, errOut, status := run(t.Context(), "audit", "list", "--target", "adapter:ftp"); status == 0 || !strings.Contains(errOut, "not adapter:nfs or adapter:smb") {
				t.Errorf("audit list --target adapter:ftp: status %d, stderr %q, want non-zero and the form of an adapter's target", status, errOut)
			}
		}},
		{name: "installation remap-ids --check prints the report and its ETag, and a run given that ETag ends succeeded", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, _ *client.Client) {
			awaited := func(args ...string) string {
				t.Helper()
				out, errOut, status := s.awaitRun(t, run, args...)
				if status != 0 {
					t.Fatalf("dfsctl %s: status %d, stderr %q, want 0", strings.Join(args, " "), status, errOut)
				}
				return out
			}
			var r apiv1.RemapIDsReport
			decodeJSON(t, awaited("installation", "remap-ids", "--check", "-o", "json"), &r)
			etag, err := strconv.Unquote(r.ETag)
			if err != nil {
				t.Fatalf("installation remap-ids --check -o json: ETag %q, want a quoted ETag: %v", r.ETag, err)
			}
			if out := awaited("installation", "remap-ids", "--check"); !strings.Contains(out, "--etag "+etag) {
				t.Errorf("installation remap-ids --check: printed %q, want the run's --etag %s", out, etag)
			}
			n, err := strconv.ParseUint(etag, 10, 64)
			if err != nil {
				t.Fatalf("installation remap-ids --check -o json: ETag %q holds no generation: %v", r.ETag, err)
			}
			stale := strconv.FormatUint(n+1, 10)
			if _, errOut, status := run(t.Context(), "installation", "remap-ids", "--etag", stale); status == 0 || !strings.Contains(errOut, "412 ") {
				t.Errorf("installation remap-ids --etag %s: status %d, stderr %q, want non-zero and the server's 412", stale, status, errOut)
			}
			var op apiv1.Operation
			decodeJSON(t, awaited("installation", "remap-ids", "--etag", etag, "--wait", "-o", "json"), &op)
			if op.Kind != apiv1.OpRemapIDs || op.State != apiv1.OpSucceeded {
				t.Errorf("installation remap-ids --etag %s --wait: printed %+v, want a %s operation succeeded", etag, op, apiv1.OpRemapIDs)
			}
		}},
		{name: "installation remap-ids without --check refuses --after and needs --etag, before the server", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			for _, tc := range []struct {
				args []string
				want string
			}{
				{[]string{"--after", "user:00000000-0000-0000-0000-000000000001", "--etag", "1"}, "it needs --check"},
				{nil, "a run takes --etag"},
			} {
				args := append([]string{"installation", "remap-ids"}, tc.args...)
				if _, errOut, status := run(t.Context(), args...); status == 0 || strings.Contains(errOut, "400 ") || strings.Contains(errOut, "428 ") || !strings.Contains(errOut, tc.want) {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero naming %q before the server", strings.Join(args, " "), status, errOut, tc.want)
				}
			}
		}},
		{name: "domain actions end failed with no directory wired", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, _ *client.Client) {
			pw := secretFile(t, "a password\n")
			for _, args := range [][]string{
				{"domain", "resolve", `CORP\bob`},
				{"domain", "test"},
				{"domain", "rotate-machine-password"},
				{"domain", "join", "--user", "administrator@corp.example.com", "--password-file", pw},
				{"domain", "join", "--offline", "--account", "FILESRV", "--password-file", pw},
			} {
				errOut, status := s.waited(t, run, args...)
				if status == 0 || !strings.Contains(errOut, "dfsctl "+strings.Join(args[:2], " ")+": operation ") || !strings.Contains(errOut, " failed") {
					t.Errorf("dfsctl %s --wait: status %d, stderr %q, want non-zero and its operation failed", strings.Join(args, " "), status, errOut)
				}
			}
		}},
		{name: "domain resolve with neither a name nor --sid, or both, is refused before the server", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			for _, args := range [][]string{{"domain", "resolve"}, {"domain", "resolve", `CORP\bob`, "--sid", "S-1-5-21-1-2-3-1104"}} {
				if _, errOut, status := run(t.Context(), args...); status == 0 || strings.Contains(errOut, "400 ") || !strings.Contains(errOut, "name or --sid, exactly one") {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero naming the one of name and --sid it takes", strings.Join(args, " "), status, errOut)
				}
			}
		}},
		{name: "domain actions send their arguments", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			pw := secretFile(t, "a password\n")
			// Each argument is one the server refuses before it starts
			// anything, naming the field it arrived in.
			long := strings.Repeat("x", 2048)
			for _, tc := range []struct {
				args          []string
				field, detail string
			}{
				{[]string{"domain", "resolve", long}, "name", "at most "},
				{[]string{"domain", "resolve", "--sid", "not-a-sid"}, "sid", "not a SID"},
				{[]string{"domain", "join", "--user", "administrator", "--dns-host-name", "host", "--password-file", pw}, "spec.dns_host_name", "not a DNS host name"},
				{[]string{"domain", "join", "--offline", "--account", long, "--password-file", pw}, "spec.account", "at most "},
				{[]string{"domain", "leave", "--offline", "--delete"}, "spec.delete", "cannot delete the account"},
			} {
				_, errOut, status := run(t.Context(), tc.args...)
				if status == 0 || !strings.Contains(errOut, "400 ") || !strings.Contains(errOut, tc.detail) || !strings.Contains(errOut, "(field "+tc.field+")") {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero and the server's 400 naming %s: %s", strings.Join(tc.args[:2], " "), status, errOut, tc.field, tc.detail)
				}
			}
		}},
		{name: "domain join sends no idempotency key, online or offline", harnessOnly: true, run: func(t *testing.T, run Runner, s Server, c *client.Client) {
			pw := secretFile(t, "a password\n")
			for _, args := range [][]string{
				{"domain", "join", "--user", "administrator", "--password-file", pw},
				{"domain", "join", "--offline", "--account", "FILESRV", "--password-file", pw},
				// A rotation does send one, so the audit is seen to hold it.
				{"domain", "rotate-machine-password"},
			} {
				s.waited(t, run, args...)
			}
			seen, keys := map[string]int{}, map[string]bool{}
			for r, err := range c.Audit(t.Context(), nil) {
				if err != nil {
					t.Fatalf("read the audit: %v", err)
				}
				var req struct {
					Path           string `json:"path"`
					IdempotencyKey string `json:"idempotency_key"`
				}
				if err := json.Unmarshal(r.Request, &req); err != nil {
					t.Fatalf("audit record %s: request %s: %v", r.ID, r.Request, err)
				}
				for _, verb := range []string{"join-domain", "rotate-machine-password"} {
					if strings.HasSuffix(req.Path, ":"+verb) {
						seen[verb]++
						keys[verb] = keys[verb] || req.IdempotencyKey != ""
					}
				}
			}
			if seen["join-domain"] < 2 {
				t.Errorf("domain join: %d audited requests, want the online and the offline join", seen["join-domain"])
			}
			if keys["join-domain"] {
				t.Error("domain join: an audited request carried an idempotency key, want none")
			}
			if !keys["rotate-machine-password"] {
				t.Error("domain rotate-machine-password: no audited request carried an idempotency key, want one, as the audit records keys")
			}
		}},
		{name: "domain leave with a credential offline, or none online, is refused before the server", run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			pw := secretFile(t, "a password\n")
			for _, tc := range []struct {
				args []string
				want string
			}{
				{[]string{"domain", "leave", "--offline", "--user", "administrator"}, "an offline leave takes no credential"},
				{[]string{"domain", "leave", "--offline", "--password-file", pw}, "an offline leave takes no credential"},
				{[]string{"domain", "leave", "--password-file", pw}, "pass --user, or --offline"},
			} {
				if _, errOut, status := run(t.Context(), tc.args...); status == 0 || strings.Contains(errOut, "400 ") || !strings.Contains(errOut, tc.want) {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero and %q, not the server's 400", strings.Join(tc.args, " "), status, errOut, tc.want)
				}
			}
		}},
		{name: "domain leave of an installation not joined is refused not_joined, online or offline", harnessOnly: true, run: func(t *testing.T, run Runner, _ Server, _ *client.Client) {
			// A key sent would be refused 400 first, so the 409 shows none was.
			pw := secretFile(t, "a password\n")
			for _, args := range [][]string{
				{"domain", "leave", "--user", "administrator", "--password-file", pw},
				{"domain", "leave", "--offline"},
			} {
				if _, errOut, status := run(t.Context(), args...); status == 0 || !strings.Contains(errOut, "409 not_joined") {
					t.Errorf("dfsctl %s: status %d, stderr %q, want non-zero and the server's 409 not_joined", strings.Join(args, " "), status, errOut)
				}
			}
		}},
		{name: "status names the node's readiness", run: func(t *testing.T, run Runner, _ Server, c *client.Client) {
			want, err := c.Health(t.Context())
			if err != nil {
				t.Fatalf("read the health: %v", err)
			}
			var got apiv1.Health
			decodeJSON(t, mustRun(t, run, "status", "-o", "json"), &got)
			if got.Ready != want.Ready || got.Ready == "" {
				t.Errorf("status -o json: ready %q, want %q", got.Ready, want.Ready)
			}
			if out := mustRun(t, run, "status"); !strings.Contains(out, want.Ready) {
				t.Errorf("status: got %q, want it to name %q", out, want.Ready)
			}
		}},
	}
}

// waited runs args with --wait to the end of the operation the command
// starts, which on a harness's node only the clock Await advances ends,
// and returns its stderr and exit status.
func (s Server) waited(t *testing.T, run Runner, args ...string) (string, int) {
	t.Helper()
	type answered struct {
		errOut string
		status int
	}
	done := make(chan answered, 1)
	go func() {
		_, errOut, status := run(t.Context(), append(args, "--wait")...)
		done <- answered{errOut, status}
	}()
	a := Await(t, s, "dfsctl "+strings.Join(args, " ")+" --wait", done)
	return a.errOut, a.status
}
