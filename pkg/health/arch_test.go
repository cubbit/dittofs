package health_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/archtest"
)

// table holds the health contract to the standard library, so importing it
// brings in no component's behaviour, and the monitor that implements it to
// the contract (RFC 0 §1.2).
var table = []archtest.Row{
	{Pkg: "pkg/health"},
	{Pkg: "pkg/health/monitor", Reach: []string{"pkg/health"}},
}

func TestImportWalk(t *testing.T) {
	graphs, err := archtest.Walk(".", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range graphs {
		for _, root := range []string{"pkg/health", "pkg/health/monitor"} {
			if !slices.Contains(g.Roots, archtest.Module+root) {
				t.Fatalf("the walk listed %q, not %s", g.Roots, root)
			}
		}
	}

	for _, v := range archtest.Check(table, graphs...) {
		t.Error(v)
	}

	unwalked, err := archtest.Unwalked(".", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range unwalked {
		t.Error(v)
	}
}

// The table refuses the contract reaching its monitor or any other package of
// the module, and the monitor reaching past the contract.
func TestImportWalkRefuses(t *testing.T) {
	m := func(p string) string { return archtest.Module + p }
	g := archtest.Graph{
		Roots: []string{m("pkg/health"), m("pkg/health/monitor")},
		Imports: map[string][]string{
			m("pkg/health"):         {m("pkg/health/monitor")},
			m("pkg/health/monitor"): {m("pkg/sim")},
		},
	}

	want := []string{
		"pkg/health reaches pkg/health/monitor, which row pkg/health does not allow",
		"pkg/health reaches pkg/sim through pkg/health/monitor, which row pkg/health does not allow",
		"pkg/health/monitor reaches pkg/sim, which row pkg/health/monitor does not allow",
	}
	if got := archtest.Check(table, g); !slices.Equal(got, want) {
		t.Errorf("violations: got %q, want %q", got, want)
	}
}

// The contract keeps no state (RFC 0 §1.2): it declares no package-level
// variable, so a planted one is reported and the files as they are report
// nothing.
func TestContractKeepsNoState(t *testing.T) {
	for _, tc := range []struct {
		planted []string
		want    []string
	}{
		{nil, nil},
		{[]string{filepath.Join("testdata", "arch", "state.go")}, []string{"var planted is state"}},
	} {
		got, err := archtest.Impurities(archtest.ExportImporter("."), archtest.Module+"pkg/health", ".",
			archtest.Purity{Funcs: true, Interfaces: true}, tc.planted...)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("planted %q: impurities %q, want %q", tc.planted, got, tc.want)
		}
	}
}

// monitorImporters returns each non-test .go file under root, testdata
// skipped, that imports the monitor from outside the dirs allowed.
func monitorImporters(root string, allowed ...string) ([]string, error) {
	var bad []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") && path != root):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		case slices.ContainsFunc(allowed, func(dir string) bool {
			return filepath.Dir(path) == filepath.Join(root, filepath.FromSlash(dir))
		}):
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			if spec.Path.Value == strconv.Quote(archtest.Module+"pkg/health/monitor") {
				rel, _ := filepath.Rel(root, path)
				bad = append(bad, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return bad, err
}

// Only the node's production code imports the monitor: every other component
// raises its conditions through the contract.
//
// decision: the engine's fixture imports it too, though its files are not
// _test files: it runs each journal's work scheduler under a real watchdog, and
// only tests import it. Withdraw it if production code ever imports the fixture.
func TestOnlyTheNodeImportsTheMonitor(t *testing.T) {
	bad, err := monitorImporters("../..", "internal/node", "pkg/engine/enginetest")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range bad {
		t.Errorf("%s imports pkg/health/monitor: only internal/node may", f)
	}
}

// The check finds an importer outside the allowed dirs, in any file built for
// any platform, and passes theirs and every test file.
func TestMonitorImportersFindsAnImporter(t *testing.T) {
	root := t.TempDir()
	imp := "package x\n\nimport _ \"" + archtest.Module + "pkg/health/monitor\"\n"
	for path, body := range map[string]string{
		"internal/node/node.go":      imp,
		"pkg/engine/enginetest/a.go": imp,
		"internal/node/api/api.go":   imp,
		"pkg/engine/health_linux.go": imp,
		"pkg/engine/health_test.go":  imp,
		"pkg/engine/clean.go":        "package x\n",
	} {
		p := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := monitorImporters(root, "internal/node", "pkg/engine/enginetest")
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"internal/node/api/api.go", "pkg/engine/health_linux.go"}; !slices.Equal(got, want) {
		t.Errorf("importers: got %q, want %q", got, want)
	}
}
