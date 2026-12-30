package fixture

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/cmd/dfsctl/cmdutil"
	"github.com/cubbit/dittofs/cmd/dfsctl/commands"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// smbConformance is the directory of the SMB suites' shares file.
var smbConformance = filepath.Join("..", "..", "smb-conformance")

// sharesFile writes a shares file holding text and returns its path.
func sharesFile(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shares.yaml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A shares file gives its shares in its order, each with the flags it names;
// with none, the fixture has its one default share.
func TestLoadShares(t *testing.T) {
	names, flags, err := loadShares(sharesFile(t, `# the first is the default
- name: plain
- { name: sealed, smb-encrypt: true }
- { name: listed, smb-access-based-enumeration: true, smb-encrypt: false }
- { name: kept, smb-continuously-available: true }
`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"plain", "sealed", "listed", "kept"}; !slices.Equal(names, want) {
		t.Errorf("the shares are %v, want %v", names, want)
	}
	if want := map[string]apiv1.SMBShare{"plain": {}, "sealed": {Encrypt: true}, "listed": {AccessBasedEnumeration: true}, "kept": {ContinuouslyAvailable: true}}; !maps.Equal(flags, want) {
		t.Errorf("their flags are %+v, want %+v", flags, want)
	}
	if names, flags, err := loadShares(""); err != nil || !slices.Equal(names, []string{"export"}) || len(flags) != 0 {
		t.Errorf("without a shares file: %v, %v, %v; want export alone, with no flag", names, flags, err)
	}
}

// A shares file that names no share, a share without a name, a flag dt
// doesn't set, or a value that isn't true or false is refused, naming the
// file and the share. Read past, a suite would run on a share without what
// its file asks for.
func TestLoadSharesRefuses(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"", "holds no share"},
		{"[]", "holds no share"},
		{"- name: a\n- { smb-encrypt: true }", "share 2 has no name"},
		{"- { name: a, encrypt-data: true }", "share a: encrypt-data is no flag dt sets"},
		{"- { name: a, smb-encrypt: maybe }", "share a: smb-encrypt is maybe, want true or false"},
		{"- { name: a, smb-encrypt: }", "share a: smb-encrypt is <nil>, want true or false"},
		{"name: a", "cannot unmarshal"},
	} {
		path := sharesFile(t, tc.text)
		if _, _, err := loadShares(path); err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want an error naming %s and saying %q", tc.text, err, path, tc.want)
		}
	}
	if _, _, err := loadShares(filepath.Join(t.TempDir(), "none.yaml")); !os.IsNotExist(err) {
		t.Errorf("a shares file that isn't there: %v, want it reported", err)
	}
}

// Each key a shares file may name is a flag of dfsctl share create, as RFC 29
// §4.2 has it, so a flag dfsctl renames is renamed here too.
func TestShareFlagsAreDfsctls(t *testing.T) {
	create, _, err := commands.NewRoot(cmdutil.Env{In: strings.NewReader(""), Out: io.Discard, Err: io.Discard}).Find([]string{"share", "create"})
	if err != nil || create.Name() != "create" {
		t.Fatalf("dfsctl has no share create: %v", err)
	}
	for flag := range shareFlags {
		if create.Flags().Lookup(flag) == nil {
			t.Errorf("a shares file may name %s, which is no flag of dfsctl share create", flag)
		}
	}
}

// The SMB suites' shares file loads, and holds every share a line of
// smbtorture's list names: a test whose share is missing would never run.
func TestSMBSuitesShares(t *testing.T) {
	names, _, err := loadShares(filepath.Join(smbConformance, "shares.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile(filepath.Join(smbConformance, "smbtorture", "tests.txt"))
	if err != nil {
		t.Fatal(err)
	}
	named := regexp.MustCompile(`(?m)^[^#\n]* share=(\S+)`).FindAllStringSubmatch(string(list), -1)
	if len(named) == 0 {
		t.Fatal("no line of smbtorture's list names a share, want those of the shares other than the first")
	}
	for _, m := range named {
		if !slices.Contains(names, m[1]) {
			t.Errorf("%q names a share the shares file lacks; it holds %v", m[0], names)
		}
	}
}
