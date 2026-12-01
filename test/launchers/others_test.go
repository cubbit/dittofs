package launchers

// The two launchers this file covers are the perf night builder and the NLM
// interop driver, the last two that still booted the server on the retired
// layout. Every test pins the v2 bring-up they ship: a heredoc the load
// accepts, one init behind the helper's marker, a start that signs in over
// the API the bootstrap declares, and provisioning through the current CLI.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	nightScript = "../../bench/ditto/night.sh"
	nlmScript   = "../../test/e2e/testdata/nlm/nlm_axis_interop.sh"
)

// theLaunchers pairs each script's name with its path, the list every test
// below walks so both launchers carry the same guarantees.
func theLaunchers() []struct{ name, path string } {
	return []struct{ name, path string }{
		{"night.sh", nightScript},
		{"nlm_axis_interop.sh", nlmScript},
	}
}

// launcherText returns one launcher's whole text.
func launcherText(t *testing.T, path string) string {
	t.Helper()

	return string(readFile(t, path))
}

// TestLaunchersHaveNoV1BootstrapKeys refuses every v1 spelling the v2 load
// throws out. A launcher that ships one dies at its first server start, and a
// night run would report a failure nobody ties back to the script.
func TestLaunchersHaveNoV1BootstrapKeys(t *testing.T) {
	refused := []struct {
		name     string
		spelling *regexp.Regexp
	}{
		{"the controlplane section", regexp.MustCompile(`(?m)^\s*controlplane:`)},
		{"the database section", regexp.MustCompile(`(?m)^\s*database:`)},
		{"the blockstore section", regexp.MustCompile(`(?m)^\s*blockstore:`)},
		{"the jwt key", regexp.MustCompile(`jwt:`)},
		{"the blockstore.journal key", regexp.MustCompile(`blockstore\.journal`)},
		{"the admin password variable", regexp.MustCompile(`NIGHT_ADMIN_PASSWORD`)},
		{"the in-memory store flag", regexp.MustCompile(`--in-memory`)},
		{"the journal-size flag", regexp.MustCompile(`--journal-size`)},
		{"the root_to_admin squash value", regexp.MustCompile(`root_to_admin`)},
	}

	for _, s := range theLaunchers() {
		body := launcherText(t, s.path)
		for _, r := range refused {
			if r.spelling.MatchString(body) {
				t.Errorf("%s still writes %s, which the v2 load refuses", s.name, r.name)
			}
		}
	}
}

// TestLaunchersHaveNoV1CommandsOrRoutes pins the provisioning half: the v1
// commands and routes are gone, each of which v2 answered with an unknown
// command and turned the run into a false failure, and the v2 commands are
// in, the init before the start it installs.
func TestLaunchersHaveNoV1CommandsOrRoutes(t *testing.T) {
	gone := []string{
		"adapter edit", "adapter enable", "adapter settings nfs update",
		"store metadata add", "store block add", "share permission grant",
		"nfs-config set", "/api/v1/auth/login", "/api/v1/users",
	}
	wanted := []string{
		"dfs_install_init", "store create", "namespace create", "share create",
		"adapter set", "--password-file", "--client 0.0.0.0/0=read-write",
	}
	startSpelling := map[string]string{
		"night.sh":            "dfs start",
		"nlm_axis_interop.sh": "$DFS start",
	}

	for _, s := range theLaunchers() {
		body := launcherText(t, s.path)
		for _, g := range gone {
			if strings.Contains(body, g) {
				t.Errorf("%s still runs %q, a v1 command or route v2 does not serve", s.name, g)
			}
		}

		for _, w := range wanted {
			if !strings.Contains(body, w) {
				t.Errorf("%s no longer runs %q", s.name, w)
			}
		}

		if !regexp.MustCompile(`(?m)^\s*#.*dfsctl`).MatchString(body) {
			t.Errorf("%s names no CLI: its provisioning lines carry no dfsctl comment", s.name)
		}

		initAt := strings.Index(body, "dfs_install_init")

		startAt := strings.Index(body, startSpelling[s.name])
		if startAt != -1 && (initAt == -1 || initAt > startAt) {
			t.Errorf(
				"%s runs its server start before the dfs_install_init that installs it",
				s.name,
			)
		}
	}

	if !strings.Contains(launcherText(t, nightScript), "dfs_install_pair") {
		t.Error("night.sh no longer writes the API pair through dfs_install_pair")
	}
}

// TestNightBootstrapRendersAndLoads renders night.sh's config heredoc exactly
// as the script writes it and loads it with the built binary. show, not
// validate: show checks only what a start reads, while validate also demands
// both roles' keys and a loadable key file, which the launcher's bootstrap
// deliberately leaves to the init.
func TestNightBootstrapRendersAndLoads(t *testing.T) {
	dir := t.TempDir()
	heredoc := bootstrapHeredoc(t, nightScript, "EOF")
	rendered := renderBootstrap(t, map[string]string{
		"data":     filepath.Join(dir, "dittofs"),
		"PORT_API": "18480",
		"RUN":      dir,
	}, heredoc)

	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte(rendered), 0o600); err != nil {
		t.Fatalf("writing the rendered config: %v", err)
	}

	if _, stderr, err := runDfs(t, "config", "show", "--config", cfg); err != nil {
		t.Fatalf("night.sh's heredoc renders but its load is refused: %v\n%s", err, stderr)
	}
}

// TestNLMBootstrapRendersAndLoads renders the interop driver's heredoc the
// same way, so a change that the v2 load refuses fails here and not two
// netns layers deep in an interop run.
func TestNLMBootstrapRendersAndLoads(t *testing.T) {
	dir := t.TempDir()
	heredoc := bootstrapHeredoc(t, nlmScript, "CFG")
	rendered := renderBootstrap(t, map[string]string{"WORK": dir, "API": "18080"}, heredoc)

	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte(rendered), 0o600); err != nil {
		t.Fatalf("writing the rendered config: %v", err)
	}

	if _, stderr, err := runDfs(t, "config", "show", "--config", cfg); err != nil {
		t.Fatalf(
			"nlm_axis_interop.sh's heredoc renders but its load is refused: %v\n%s",
			err,
			stderr,
		)
	}
}

// bootstrapHeredoc returns a launcher's config heredoc, the lines between its
// cat and the terminator that closes it, so the tests load exactly the text
// the launcher writes.
func bootstrapHeredoc(t *testing.T, path, terminator string) string {
	t.Helper()

	lines := strings.Split(launcherText(t, path), "\n")
	start := -1

	for i, line := range lines {
		if strings.Contains(line, "config.yaml") && strings.Contains(line, "<<"+terminator) {
			start = i + 1

			break
		}
	}

	if start == -1 {
		t.Fatalf("%s: no config heredoc opens with <<%s", path, terminator)
	}

	var body strings.Builder

	for _, line := range lines[start:] {
		if strings.TrimSpace(line) == terminator {
			return body.String()
		}

		fmt.Fprintln(&body, line)
	}

	t.Fatalf("%s: the heredoc opened with <<%s never closes with it", path, terminator)

	return ""
}

// renderBootstrap hands a heredoc to bash the way the launcher does, with vars
// holding the values a run's directories would, and returns the rendered text.
func renderBootstrap(t *testing.T, vars map[string]string, heredoc string) string {
	t.Helper()

	var script strings.Builder
	for name, value := range vars {
		fmt.Fprintf(&script, "%s=%s\n", name, strconv.Quote(value))
	}

	fmt.Fprint(&script, "cat <<RENDERED\n", heredoc, "\nRENDERED\n")

	var out, errOut bytes.Buffer

	cmd := exec.Command("bash", "-c", script.String())

	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("rendering the heredoc: %v\n%s", err, errOut.String())
	}

	return out.String()
}

// TestNightReadyAndSignInVerified pins the night's API half: readiness on
// /health/ready over https with the pair's verifier, and the sign-in carrying
// the password in a file over the same verified server, so the first password
// never travels in cleartext or to a listener nothing vouches for.
func TestNightReadyAndSignInVerified(t *testing.T) {
	body := launcherText(t, nightScript)

	const readyURL = `https://localhost:$PORT_API/health/ready`
	if !strings.Contains(body, readyURL) {
		t.Errorf("night.sh: the readiness poll no longer reads %s", readyURL)
	}

	for line := range strings.SplitSeq(body, "\n") {
		if strings.Contains(line, readyURL) && !strings.Contains(line, "--cacert") {
			t.Errorf("night.sh: the readiness poll reads %s without --cacert", readyURL)
		}
	}

	var login string

	for line := range strings.SplitSeq(body, "\n") {
		if strings.Contains(line, "dfsctl login") {
			login = line

			break
		}
	}

	if login == "" {
		t.Fatal("night.sh: no dfsctl login line remains")
	}

	for _, want := range []string{`https://localhost:$PORT_API`, "--password-file", "--cacert"} {
		if !strings.Contains(login, want) {
			t.Errorf("night.sh: the sign-in line lost %s:\n%s", want, login)
		}
	}

	if strings.Contains(body, `http://127.0.0.1:$PORT_API`) {
		t.Error(
			"night.sh: the API is still addressed over plain http",
		)
	}
}

// TestNLMReadyHealthReadyPlainLoopback pins the interop driver's readiness to
// the route v2 serves, /health/ready, on the plain loopback listener that is
// the epic's stated TLS exemption for the netns runs.
func TestNLMReadyHealthReadyPlainLoopback(t *testing.T) {
	body := launcherText(t, nlmScript)

	const readyURL = `http://127.0.0.1:$API/health/ready`
	if !strings.Contains(body, readyURL) {
		t.Errorf("nlm_axis_interop.sh: the readiness poll no longer reads %s", readyURL)
	}

	n, ready := strings.Count(body, "/health"), strings.Count(body, "/health/ready")
	if n != ready {
		t.Errorf(
			"nlm_axis_interop.sh: %d health mentions, %d on /health/ready, a route v2 never serves",
			n,
			ready,
		)
	}

	var login string

	for line := range strings.SplitSeq(body, "\n") {
		if strings.Contains(line, "login") && strings.Contains(line, "--server") {
			login = line

			break
		}
	}

	if login == "" {
		t.Fatal("nlm_axis_interop.sh: no sign-in line remains")
	}

	if !strings.Contains(login, "--password-file") {
		t.Errorf("nlm_axis_interop.sh: the sign-in no longer reads --password-file:\n%s", login)
	}
}

// TestPasswordFileAndMarkerSplit pins the two pieces that keep the admin
// password safe through a bring-up: the file is written under umask 077, and
// the once-per-installation marker lives beside the store's directories,
// under /init/, not inside them, so it guards a store that is wiped and
// recreated. The admin's password reaches every consumer as a file, never as
// an exported variable the netns children would carry.
func TestPasswordFileAndMarkerSplit(t *testing.T) {
	for _, s := range theLaunchers() {
		body := launcherText(t, s.path)
		umaskAt := regexp.MustCompile(`(?m)^[ \t]*umask 077[ \t]*$`).FindStringIndex(body)

		passwordAt := strings.Index(body, "state/admin-password")
		if passwordAt == -1 {
			t.Errorf("%s: the admin password file is gone", s.name)
		} else if umaskAt == nil || umaskAt[0] > passwordAt {
			t.Errorf("%s: the admin password file is written before a umask 077 line", s.name)
		}

		var init string

		split := false

		for line := range strings.SplitSeq(body, "\n") {
			if strings.Contains(line, "dfs_install_init") {
				init = line
				split = strings.Contains(line, "/init/") && strings.Contains(line, "/state/")

				break
			}
		}

		if init == "" {
			t.Errorf("%s: dfs_install_init is not called", s.name)
		} else if !split {
			t.Errorf("%s: dfs_install_init does not split marker and password:\n%s",
				s.name, init)
		}

		if exportedPassword.MatchString(body) {
			t.Errorf("%s: an exported variable still carries the admin's password", s.name)
		}
	}
	// A second run over the same directory skips the init, so a password file
	// written again would no longer hold the password the init set.
	for line := range strings.SplitSeq(launcherText(t, nightScript), "\n") {
		if strings.Contains(line, ">") && strings.Contains(line, "state/admin-password") &&
			!strings.Contains(line, "test -s") {
			t.Errorf("night.sh: the admin password file is rewritten on every run:\n%s", line)
		}
	}

	if regexp.MustCompile(`(?m)^\s*export\b[^\n]*\bPW\b`).MatchString(launcherText(t, nlmScript)) {
		t.Error(
			"nlm_axis_interop.sh: the PW value is exported, so a child environment carries it",
		)
	}
}

// TestStoreCredentialIsTheJSONObject pins the credential file each launcher
// hands to store create: one JSON object with the two names the store takes,
// access_key_id and secret_access_key, each non-empty and nothing else. Any
// other shape is refused by the create, and the run stops on that refusal
// before it provisions anything.
func TestStoreCredentialIsTheJSONObject(t *testing.T) {
	quoted := regexp.MustCompile(`printf '(\{[^']*\})(?:\\n)?' *>+ *"[^"]*store-credential"`)
	for _, s := range theLaunchers() {
		m := quoted.FindStringSubmatch(launcherText(t, s.path))
		if m == nil {
			t.Errorf("%s: no printf of a JSON object writes the store credential file", s.name)

			continue
		}

		var got map[string]string
		if err := json.Unmarshal([]byte(m[1]), &got); err != nil {
			t.Errorf("%s: the store credential is not a JSON object of strings: %v", s.name, err)

			continue
		}

		if len(got) != 2 || got["access_key_id"] == "" || got["secret_access_key"] == "" {
			t.Errorf(
				"%s: the store credential holds %v, want access_key_id and secret_access_key only",
				s.name,
				got,
			)
		}
	}
}

// TestShareCreateCarriesItsRequiredFlags pins the two flags a share's policy
// has no default for, --flavor and --client: without either, dfsctl refuses
// the create before it reaches the server.
func TestShareCreateCarriesItsRequiredFlags(t *testing.T) {
	for _, s := range theLaunchers() {
		found := false

		for line := range strings.SplitSeq(launcherText(t, s.path), "\n") {
			if !strings.Contains(line, "share create") ||
				strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}

			found = true

			for _, flag := range []string{"--flavor", "--client"} {
				if !strings.Contains(line, flag) {
					t.Errorf(
						"%s: the share create lacks %s, which dfsctl requires:\n%s",
						s.name,
						flag,
						line,
					)
				}
			}
		}

		if !found {
			t.Errorf("%s: no share create line remains", s.name)
		}
	}
}

// TestNightBindsAdaptersToLoopbackAndAPIOffIt pins night.sh's two listen
// addresses: the SMB adapter on loopback only, as the benchmark's header says
// and the old bind_address did, and the API off loopback, since a loopback
// listener never serves the TLS its sign-in and readiness use. The NLM driver
// leaves the adapters on every interface: its client mounts them from another
// network namespace.
func TestNightBindsAdaptersToLoopbackAndAPIOffIt(t *testing.T) {
	night := renderBootstrap(t, map[string]string{
		"data": "/d", "PORT_API": "18480", "RUN": "/r",
	}, bootstrapHeredoc(t, nightScript, "EOF"))
	if !regexp.MustCompile(`(?m)^adapters:\s*\n\s+listen: \["127\.0\.0\.1"\]`).MatchString(night) {
		t.Errorf("night.sh: the bootstrap no longer binds the adapters to 127.0.0.1:\n%s", night)
	}

	if !strings.Contains(night, `listen: ["0.0.0.0:18480"]`) {
		t.Errorf(
			"night.sh: the API no longer listens off loopback, so its TLS is never served:\n%s",
			night,
		)
	}

	nlm := renderBootstrap(t, map[string]string{"WORK": "/w", "API": "18080"},
		bootstrapHeredoc(t, nlmScript, "CFG"))
	if strings.Contains(nlm, "adapters:") {
		t.Errorf(
			"nlm_axis_interop.sh: the bootstrap restricts the adapters the client mounts:\n%s",
			nlm,
		)
	}
}

var exportedPassword = regexp.MustCompile(
	`(?m)^\s*export\b[^\n]*\b(NIGHT_ADMIN_PASSWORD|ADMIN_PASSWORD|ADMINPW|APW)\b`,
)

// TestNLMShareGrantsEveryoneReadWrite pins the grant that follows the NLM
// share's create: a caller with no grant of its own resolves to no access in
// v2, and an unsquashed one is refused at every mount, so the share needs its
// Everyone grant (the v1 default permission) for the mounts to open.
func TestNLMShareGrantsEveryoneReadWrite(t *testing.T) {
	const everyone = "00000000-0000-0000-0000-000000000003"

	body := launcherText(t, nlmScript)
	shareAt := strings.Index(body, "share create export")
	grantAt := strings.Index(body, "grant set export")

	if shareAt == -1 || grantAt == -1 || grantAt < shareAt {
		t.Fatalf(
			"nlm_axis_interop.sh: no grant set follows the share create (%d, %d)",
			shareAt,
			grantAt,
		)
	}

	line, _, _ := strings.Cut(body[grantAt:], "\n")
	for _, want := range []string{"--principal-id " + everyone, "--access read-write"} {
		if !strings.Contains(line, want) {
			t.Errorf("nlm_axis_interop.sh: the share's grant lacks %q:\n%s", want, line)
		}
	}
}
