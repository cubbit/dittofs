package adaptertest

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every package under internal/adapter whose tests call testing.AllocsPerRun,
// or AllocsPerRecord, which calls it for them, is in unit/adapter-allocs's
// command: an allocation gate skips under -race, which unit runs everything
// with, so a package missing from the one cell that runs without it has gates
// that never run.
//
// decision: test/suites.yaml is read as text, the adapter-allocs option's cmd
// line split on spaces, since its shape is one go test line naming each
// package, and a YAML decoder would add a dependency to read one line.
// Overturned if the cell's command becomes a list.
func TestEveryAllocationGateIsInTheAllocsCell(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	suites, err := os.ReadFile(filepath.Join(root, "test", "suites.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cell := allocsCell(t, suites)

	gated := map[string]bool{}
	err = filepath.WalkDir(filepath.Join(root, "internal", "adapter"), func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(file, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		if callsAllocsPerRun(f) {
			rel, _ := filepath.Rel(root, filepath.Dir(file))
			gated["./"+filepath.ToSlash(rel)+"/"] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gated) == 0 {
		t.Fatal("no package under internal/adapter calls testing.AllocsPerRun: the walk found none")
	}
	for pkg := range gated {
		if !cell[pkg] {
			t.Errorf("%s counts allocations but is not in unit/adapter-allocs's command, want it there", pkg)
		}
	}
}

// callsAllocsPerRun reports whether f names testing.AllocsPerRun or
// adaptertest.AllocsPerRecord.
func callsAllocsPerRun(f *ast.File) bool {
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok {
			x, _ := s.X.(*ast.Ident)
			found = found || x != nil && (x.Name == "testing" && s.Sel.Name == "AllocsPerRun" || x.Name == "adaptertest" && s.Sel.Name == "AllocsPerRecord")
		}
		return !found
	})
	return found
}

// allocsCell is the packages adapter-allocs's cmd line names.
func allocsCell(t *testing.T, suites []byte) map[string]bool {
	t.Helper()
	_, after, ok := bytes.Cut(suites, []byte("\n      adapter-allocs:\n"))
	if !ok {
		t.Fatal("test/suites.yaml has no adapter-allocs option")
	}
	line, _, _ := bytes.Cut(after, []byte("\n"))
	cmd, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "cmd: go test ")
	if !ok {
		t.Fatalf("adapter-allocs's first line is %q, want its cmd: go test line", line)
	}
	pkgs := map[string]bool{}
	for _, f := range strings.Fields(cmd) {
		if strings.HasPrefix(f, "./") {
			pkgs[f] = true
		}
	}
	return pkgs
}
