package launchers

// night.sh's DittoFS leg past its bring-up: the protocol key its setup makes
// and its bootstrap names, without which every password set is refused, and
// the one failure the night exits 3 for, its share's mount refused at the SMB
// negotiate, which the known entry excuses.

import (
	"bytes"
	"encoding/json"
	"errors"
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

// The mount errors below are a failed cifs mount's as night.sh records them:
// the mount's own message, then the kernel's lines after the mark it wrote
// before the mount. Each was captured from the kernel client's mount of the
// night's DittoFS or Samba port, but sessionNotSupported: that is the logon
// refusal's with the session refused not supported in its place, as a
// server that answers the negotiate and no further would refuse it.
const (
	negotiateRefused = `mount error(95): Operation not supported
Refer to the mount.cifs(8) manual page (e.g. man mount.cifs) and kernel log messages (dmesg)
[  742.875462] CIFS: enabling forceuid mount option implicitly because uid= option is specified
[  742.875465] CIFS: enabling forcegid mount option implicitly because gid= option is specified
[  742.875474] CIFS: Attempting to mount //127.0.0.1/perf
[  742.876342] CIFS: VFS: \\127.0.0.1 Dialect not supported by server. Consider  specifying vers=1.0 or vers=2.0 on mount for accessing older servers
[  742.876362] CIFS: VFS: cifs_mount failed w/return code = -95
`
	nothingListening = `mount error(111): could not connect to 127.0.0.1Unable to find suitable address.
[  812.341210] CIFS: enabling forceuid mount option implicitly because uid= option is specified
[  812.341212] CIFS: enabling forcegid mount option implicitly because gid= option is specified
[  812.341213] CIFS: Attempting to mount //127.0.0.1/perf
[  812.341283] CIFS: VFS: Error connecting to socket. Aborting operation.
[  812.341284] CIFS: VFS: cifs_mount failed w/return code = -111
`
	logonRefused = `mount error(13): Permission denied
Refer to the mount.cifs(8) manual page (e.g. man mount.cifs) and kernel log messages (dmesg)
[  814.372843] CIFS: enabling forceuid mount option implicitly because uid= option is specified
[  814.372850] CIFS: enabling forcegid mount option implicitly because gid= option is specified
[  814.372851] CIFS: Attempting to mount //127.0.0.1/perf
[  814.376388] CIFS: Status code returned 0xc000006d STATUS_LOGON_FAILURE
[  814.376407] CIFS: VFS: \\127.0.0.1 failed to create a new SMB session with Unknown: -13
[  814.376426] CIFS: VFS: cifs_mount failed w/return code = -13
`
	sessionNotSupported = `mount error(95): Operation not supported
Refer to the mount.cifs(8) manual page (e.g. man mount.cifs) and kernel log messages (dmesg)
[  814.372843] CIFS: enabling forceuid mount option implicitly because uid= option is specified
[  814.372850] CIFS: enabling forcegid mount option implicitly because gid= option is specified
[  814.372851] CIFS: Attempting to mount //127.0.0.1/perf
[  814.376388] CIFS: Status code returned 0xc00000bb STATUS_NOT_SUPPORTED
[  814.376407] CIFS: VFS: \\127.0.0.1 failed to create a new SMB session with Unknown: -95
[  814.376426] CIFS: VFS: cifs_mount failed w/return code = -95
`
	dialectLine = `[  742.876342] CIFS: VFS: \\127.0.0.1 Dialect not supported by server. Consider  specifying vers=1.0 or vers=2.0 on mount for accessing older servers
`
)

// TestNightReadsANegotiateRefusalForDittoFSAlone runs night.sh's
// negotiate_refused over each mount error: only DittoFS's mount, failed
// EOPNOTSUPP with the kernel's refusal of the dialect, is the refused
// negotiate the night exits 3 for. Samba's same refusal, DittoFS's other
// failures and a not supported past the negotiate are not.
func TestNightReadsANegotiateRefusalForDittoFSAlone(t *testing.T) {
	refused := shellFunction(t, nightScript, "negotiate_refused")
	cases := []struct {
		name, target, mountError string
		want                     bool
	}{
		{"DittoFS refused at the negotiate", "dittofs", negotiateRefused, true},
		{"Samba refused at the negotiate", "samba", negotiateRefused, false},
		{"nothing listening on DittoFS's port", "dittofs", nothingListening, false},
		{"DittoFS refusing the sign-in", "dittofs", logonRefused, false},
		{"DittoFS refusing its session not supported", "dittofs", sessionNotSupported, false},
		{"the dialect refusal beside another mount error", "dittofs", nothingListening + dialectLine, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mount-error.txt")
			if err := os.WriteFile(path, []byte(c.mountError), 0o600); err != nil {
				t.Fatal(err)
			}

			err := exec.CommandContext(t.Context(), "bash", "-c",
				refused+`negotiate_refused "$1" "$2"`, "bash", c.target, path).Run()

			var exit *exec.ExitError
			if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
				t.Fatalf("negotiate_refused: %v", err)
			}

			if got := err == nil; got != c.want {
				t.Errorf("negotiate_refused %s over this mount error = %t, want %t:\n%s",
					c.target, got, c.want, c.mountError)
			}
		})
	}
}

// TestNightReadsTheKernelLogAfterItsMark runs night.sh's after_mark over a
// kernel log where an earlier mount's dialect refusal precedes the mark: only
// the lines after the mark are read for the mount, so an earlier repeat's
// refusal never grades a later mount's failure.
func TestNightReadsTheKernelLogAfterItsMark(t *testing.T) {
	const mark = "night.sh: mount of dittofs, 1796286031.034433"

	after := "[  812.341213] CIFS: Attempting to mount //127.0.0.1/perf\n" +
		"[  812.341283] CIFS: VFS: Error connecting to socket. Aborting operation.\n"
	log := dialectLine + "[  812.341200] " + mark + "\n" + after

	cmd := exec.CommandContext(t.Context(), "bash", "-c",
		shellFunction(t, nightScript, "after_mark")+`after_mark "$1"`, "bash", mark)
	cmd.Stdin = strings.NewReader(log)

	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("after_mark: %v", err)
	}

	if string(out) != after {
		t.Errorf("after_mark read this kernel log as:\n%s\nwant the lines after its mark alone:\n%s", out, after)
	}
}

// TestNightExitsThreeAtTheRefusedMountAlone pins the one exit 3 in night.sh,
// on the mount failure negotiate_refused reads as the refused negotiate. A
// second one anywhere would leave with the status the known entry excuses as
// that refusal.
func TestNightExitsThreeAtTheRefusedMountAlone(t *testing.T) {
	var exits []string

	for line := range strings.SplitSeq(launcherText(t, nightScript), "\n") {
		code := strings.TrimSpace(line)
		if !strings.HasPrefix(code, "#") && regexp.MustCompile(`\bexit 3\b`).MatchString(code) {
			exits = append(exits, code)
		}
	}

	if len(exits) != 1 || !strings.Contains(exits[0], `negotiate_refused "$1" `) {
		t.Errorf("night.sh exits 3 on %q, want the one line that follows negotiate_refused alone", exits)
	}
}

// shellFunction returns the definition of the launcher's shell function name,
// its one line or its lines through the closing brace, ready to run in bash.
func shellFunction(t *testing.T, path, name string) string {
	t.Helper()

	var def strings.Builder

	for line := range strings.SplitSeq(launcherText(t, path), "\n") {
		if def.Len() == 0 && !strings.HasPrefix(line, name+"() {") {
			continue
		}

		fmt.Fprintln(&def, line)

		if line == "}" || (strings.HasPrefix(line, name+"() {") && strings.HasSuffix(line, "}")) {
			return def.String()
		}
	}

	t.Fatalf("%s: no function %s", path, name)

	return ""
}
