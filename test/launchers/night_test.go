package launchers

// night.sh's DittoFS leg past its bring-up: the protocol key its setup makes
// and its bootstrap names, without which every password set is refused.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/bootstrap"
	"github.com/cubbit/dittofs/pkg/keyprovider"
)

// TestNightMakesTheProtocolKeyItNames builds the key program night.sh's build
// writes beside dfs, runs the setup's own call of it, and opens the protocol
// key the rendered bootstrap names under the passphrase the night exports, as
// the node does to seal a password's NT hash. A second call keeps the file,
// whose key the hashes already sealed need.
func TestNightMakesTheProtocolKeyItNames(t *testing.T) {
	body := launcherText(t, nightScript)
	for _, want := range []string{`cat >"$src/cmd/night-keygen/main.go" <<'KEYGEN'`, "./cmd/night-keygen"} {
		if !strings.Contains(body, want) {
			t.Errorf("night.sh's build no longer has %s", want)
		}
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	buildKeygen(t, quotedHeredoc(t, nightScript, "KEYGEN"), filepath.Join(bin, "night-keygen"))

	data := filepath.Join(dir, "dittofs")
	if err := os.MkdirAll(filepath.Join(data, "state"), 0o700); err != nil {
		t.Fatal(err)
	}

	call := keygenCall(t, body)
	runKeygenCall(t, call, data, bin)

	cfg := filepath.Join(dir, "config.yaml")
	rendered := renderBootstrap(t, map[string]string{
		"data": data, "PORT_API": "18480", "RUN": dir,
	}, bootstrapHeredoc(t, nightScript, "EOF"))
	if err := os.WriteFile(cfg, []byte(rendered), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, err := bootstrap.LoadWithSources(cfg, childEnv(t, ""))
	if err != nil {
		t.Fatalf("loading night.sh's bootstrap: %v", err)
	}

	protocol := loaded.Keys.Protocol.Provider()
	if protocol.File == loaded.Keys.Storage.Provider().File {
		t.Errorf("night.sh's two roles name one key file, %s", protocol.File)
	}

	if _, err := keyprovider.NewProviderWithPassphrase(t.Context(), protocol, passphrase); err != nil {
		t.Fatalf("the protocol key night.sh names does not open after its setup's %s: %v", call, err)
	}

	first := readFile(t, protocol.File)
	runKeygenCall(t, call, data, bin)

	if !bytes.Equal(first, readFile(t, protocol.File)) {
		t.Error("a second call of the setup's key program replaced the protocol key file")
	}

	// The key is made under the setup's umask, and before the init that seals
	// the admin's NT hash under it.
	umaskAt := regexp.MustCompile(`(?m)^[ \t]*umask 077[ \t]*$`).FindStringIndex(body)
	callAt, initAt := strings.Index(body, call), strings.Index(body, "dfs_install_init ")
	if umaskAt == nil || umaskAt[0] > callAt || initAt == -1 || callAt > initAt {
		t.Errorf("night.sh's %s does not run after its umask 077 and before dfs_install_init", call)
	}
}

// quotedHeredoc returns the body of the launcher's heredoc opened with
// <<'terminator', the text bash writes as it is.
func quotedHeredoc(t *testing.T, path, terminator string) string {
	t.Helper()

	_, rest, found := strings.Cut(launcherText(t, path), "<<'"+terminator+"'\n")
	if !found {
		t.Fatalf("%s: no heredoc opens with <<'%s'", path, terminator)
	}

	body, _, found := strings.Cut(rest, "\n"+terminator+"\n")
	if !found {
		t.Fatalf("%s: the heredoc opened with <<'%s' never closes with it", path, terminator)
	}

	return body + "\n"
}

// buildKeygen builds source as the module's cmd/night-keygen, through an
// overlay as night.sh's build adds it to the tree it extracts, into out.
func buildKeygen(t *testing.T, source, out string) {
	t.Helper()

	dir := t.TempDir()
	main := filepath.Join(dir, "main.go")
	if err := os.WriteFile(main, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		t.Fatal(err)
	}

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	overlay, err := json.Marshal(map[string]map[string]string{
		"Replace": {filepath.Join(root, "cmd", "night-keygen", "main.go"): main},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "overlay.json"), overlay, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "go", "build",
		"-overlay", filepath.Join(dir, "overlay.json"), "-o", out, "./cmd/night-keygen")
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building night.sh's key program: %v\n%s", err, b)
	}
}

// keygenCall returns the setup's call of the key program, the one line that
// starts with it.
func keygenCall(t *testing.T, body string) string {
	t.Helper()

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), `night-keygen "`) {
			return strings.TrimSpace(line)
		}
	}

	t.Fatal("night.sh: no line calls night-keygen")

	return ""
}

// runKeygenCall runs call in bash with data set and bin first on PATH, the
// way setup_boot does, under the passphrase the night exports.
func runKeygenCall(t *testing.T, call, data, bin string) {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "bash", "-c", fmt.Sprintf("data=%q\n%s", data, call))
	cmd.Env = append(childEnv(t, ""), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("night.sh's %s: %v\n%s", call, err, b)
	}
}
