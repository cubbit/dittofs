//go:build unix

package commands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// SIGHUP has dfs start apply its provisioning file again: a file changed
// since the start is applied, which GET /nodes/{id} reads at its new
// revision, and the apply's audit records name the host as actor and the
// signal as what started it.
func TestSIGHUPReloadsTheProvisioningFile(t *testing.T) {
	config, _ := crashInstall(t, nil)
	path := filepath.Join(t.TempDir(), "provisioning.yaml")
	write := func(file string) {
		if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("source: site\nrevision: 1\nusers:\n  alice: {}\n")
	c := serve(t, config, "DITTOFS_PROVISIONING_FILE="+path)
	provisioned := func(ctx context.Context) (*apiv1.Provisioned, error) {
		n, err := c.api.Nodes().Get(ctx, nodeUUID)
		return n.Status.Provisioned, err
	}
	at := func(rev uint64) func(*apiv1.Provisioned) bool {
		return func(p *apiv1.Provisioned) bool { return p != nil && p.Revision == rev }
	}
	poll(t, c, "revision 1 applied at start", provisioned, at(1))

	write("source: site\nrevision: 2\nusers:\n  alice: {}\n  bob: {}\n")
	if err := c.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("SIGHUP: %v", err)
	}
	poll(t, c, "revision 2 applied on SIGHUP", provisioned, at(2))

	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	signalled := 0
	for r, err := range c.api.Audit(t.Context(), nil) {
		if err != nil {
			t.Fatalf("read the audit: %v", err)
		}
		var req struct{ Command, Path string }
		if json.Unmarshal(r.Request, &req) != nil || req.Command != "SIGHUP" {
			continue
		}
		signalled++
		if r.Credential != entity.HostCredential+host || r.ActorName != host || req.Path != path {
			t.Errorf("an apply's audit record on SIGHUP: actor %q credential %q path %q, want the host %q and the path %s", r.ActorName, r.Credential, req.Path, host, path)
		}
	}
	if signalled == 0 {
		t.Error("the audit after SIGHUP: no record of an apply the signal started, want one per record written")
	}
	c.stop(t)
}
