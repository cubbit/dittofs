package launchers

// The install script's install step, run as shipped.

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const installScript = "../../scripts/install.sh"

// scriptFunction returns the definition of a shell function in a script,
// from its opening line to the first line that is a lone closing brace, so a
// test runs exactly the text the script ships.
func scriptFunction(t *testing.T, path, name string) string {
	t.Helper()

	var (
		body strings.Builder
		in   bool
	)

	for _, line := range strings.Split(string(readFile(t, path)), "\n") {
		if line == name+"() {" {
			in = true
		}

		if !in {
			continue
		}

		fmt.Fprintln(&body, line)

		if line == "}" {
			return body.String()
		}
	}

	t.Fatalf("%s: no function %s() { ... } closed by a lone }", path, name)

	return ""
}

// TestInstallScriptCreatesMissingDir runs the script's install step against
// a folder that does not exist, as after a package removal took
// /usr/local/bin: the step must create it and install the program. PATH holds
// only the tools the step needs, so sudo is not there to hide a missing step.
func TestInstallScriptCreatesMissingDir(t *testing.T) {
	tmp := t.TempDir()
	tools := filepath.Join(tmp, "tools")
	dest := filepath.Join(tmp, "missing", "bin")
	src := filepath.Join(tmp, "dfs")
	want := []byte("dfs program\n")

	if err := os.Mkdir(tools, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tool := range []string{"install", "mkdir"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("looking up %s: %v", tool, err)
		}

		if err := os.Symlink(path, filepath.Join(tools, tool)); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(src, want, 0o644); err != nil {
		t.Fatal(err)
	}

	script := "set -e\nINSTALL_DIR=$1\n" + scriptFunction(t, installScript, "install_program") +
		"install_program \"$2\" dfs\n"

	cmd := exec.Command("/bin/sh", "-c", script, "sh", dest, src)
	cmd.Env = []string{"PATH=" + tools}

	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install_program into the missing folder %s: %v\n%s", dest, err, out)
	}

	path := filepath.Join(dest, "dfs")

	if got := readFile(t, path); !bytes.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", path, got, want)
	}

	if mode := statMode(t, path).Perm(); mode != 0o755 {
		t.Errorf("%s has mode %v, want %v", path, mode, os.FileMode(0o755))
	}
}
