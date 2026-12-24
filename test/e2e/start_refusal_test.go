//go:build e2e && unix

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/keyprovider"
	"github.com/cubbit/dittofs/test/e2e/helpers"
	"github.com/google/uuid"
)

// noRPCBind is the rpcbind socket the node is given: a path that never
// exists, so its rpcbind registration finds no rpcbind and leaves the host's
// alone.
const noRPCBind = "/nonexistent/rpcbind.sock"

// A start whose configuration names a protocol key file that does not exist
// refuses, naming the key, and prints no panic: an operator who moved the
// file, or named the wrong path, reads one sentence instead of a stack
// trace.
func TestStartRefusesAMissingProtocolKeyFile(t *testing.T) {
	bin := helpers.Binary(t)
	root := helpers.DataDir(t)
	passphrase := "the passphrase unwrapping both key files"
	password := "the administrator's password, long enough to pass the policy"

	// The installation the operator starts, over a fresh metadata store:
	// one journal device, a key file per role.
	storageKey := filepath.Join(root, "storage.key")
	protocolKey := filepath.Join(root, "protocol.key")
	for _, path := range []string{storageKey, protocolKey} {
		key, err := keyprovider.GenerateWeakKeyFile(passphrase)
		if err != nil {
			t.Fatalf("generating %s: %v", filepath.Base(path), err)
		}
		if err := os.WriteFile(path, key, 0o600); err != nil {
			t.Fatalf("writing %s: %v", filepath.Base(path), err)
		}
	}
	journal := filepath.Join(root, "journal")
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatalf("the journal device's directory: %v", err)
	}
	id := uuid.New()
	config := filepath.Join(root, "config.yaml")
	write := func(protocol string) {
		text := fmt.Sprintf(`logging: { output: stderr }
node: { id: %s }
metadata: { badger: { path: %q } }
journals: [ { path: %q } ]
keys: { storage: { kind: local, local: { file: %q } }, protocol: { kind: local, local: { file: %q } } }
api: { listen: ['127.0.0.1:0'] }
metrics: { listen: '127.0.0.1:0' }
sidecars: { rpcbind: { socket: %q } }
`, id, filepath.Join(root, "store"), journal, storageKey, protocol, noRPCBind)
		if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
			t.Fatalf("writing the configuration: %v", err)
		}
	}
	write(protocolKey)

	env := childEnv(t, root, passphrase, password)
	init := exec.Command(bin, "init", "--config", config, "--admin-password-env", "DT_E2E_START_ADMIN_PASSWORD")
	init.Env = env
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("dfs init over the installation: %v; its output:\n%s", err, out)
	}

	// The operator breaks the one key: the path now names a file that does
	// not exist.
	write(filepath.Join(root, "gone.key"))

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	start := exec.CommandContext(ctx, bin, "start", "--config", config)
	start.Env = env
	out, err := start.CombinedOutput()
	if err == nil {
		t.Fatalf("dfs start whose protocol key file is missing: exited 0, want a refusal; its output:\n%s", out)
	}
	switch {
	case strings.Contains(string(out), "panic"):
		t.Errorf("dfs start whose protocol key file is missing: panicked, want a refusal naming the key; its output:\n%s", out)
	case !strings.Contains(string(out), "the protocol key"):
		t.Errorf("dfs start whose protocol key file is missing: its output names no protocol key, want the refusal naming it; its output:\n%s", out)
	}
}

// childEnv is the environment a dfs command this test runs reads: this
// process's own, without any DITTOFS_ variable of the machine and without any
// home the command would read, with its home directories, the key passphrase
// and the administrator's password under root.
func childEnv(t *testing.T, root, passphrase, password string) []string {
	t.Helper()
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("the dfs commands' home directory: %v", err)
	}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "DITTOFS_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_")
	})
	return append(env,
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"XDG_STATE_HOME="+filepath.Join(home, "state"),
		"XDG_DATA_HOME="+filepath.Join(home, "data"),
		"XDG_CACHE_HOME="+filepath.Join(home, "cache"),
		"DITTOFS_ENCRYPTION_PASSPHRASE="+passphrase,
		"DT_E2E_START_ADMIN_PASSWORD="+password,
	)
}
