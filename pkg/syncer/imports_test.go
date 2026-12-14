package syncer_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/archtest"
)

// table is every package under pkg/syncer and what its production code may
// reach in this module, transitively (RFC 3 §1.1, §1.4, RFC 0 §1.2): the
// contract may reach the remote tier's contract alone, pool the syncer's
// contract, the remote tier's and its scheduler, the scheduler the standard
// library alone, and syncertest those two and internal/prof,
// so it reaches no store of its own (RFC 3 §1.4). No implementation, and no library outside
// the standard one, a metrics library included. A package with no row fails,
// and so does one with no frozen surface. Tests are not walked: the rule binds
// production code only.
var table = []archtest.Row{
	{Pkg: "pkg/syncer", Reach: []string{"pkg/remote"}},
	{Pkg: "pkg/syncer/pool", Reach: []string{"pkg/syncer", "pkg/remote", "pkg/syncer/pool/internal/sched"}},
	{Pkg: "pkg/syncer/pool/internal/sched"},
	{Pkg: "pkg/syncer/syncertest", Reach: []string{"pkg/syncer", "pkg/remote", "internal/prof"}},
}

// banned are the standard library packages a syncer package may not import
// directly: each would bring a disk, a process, a network or a logger the
// syncer was not given (RFC 3 §1.4). The ban is on direct imports only, since
// time, context and log/slog reach them transitively.
//
// decision: a denylist of os, io/ioutil, syscall, log, log/syslog, net and
// their subpackages, as the syncer's design names them. Another standard
// package that reaches the outside world, such as crypto/tls, passes; replace
// the denylist with an allowlist of the standard packages the syncer imports
// if one ever lands.
func banned(path string) bool {
	for _, b := range []string{"os", "io/ioutil", "syscall", "log/syslog", "net"} {
		if path == b || strings.HasPrefix(path, b+"/") {
			return true
		}
	}

	return path == "log"
}

// directBans returns each banned package a walked package imports directly.
func directBans(graphs []archtest.Graph) []string {
	var bad []string

	for _, g := range graphs {
		for _, root := range g.Roots {
			for _, imp := range g.Imports[root] {
				if banned(imp) {
					bad = append(bad, strings.TrimPrefix(root, archtest.Module)+" imports "+imp)
				}
			}
		}
	}

	slices.Sort(bad)

	return slices.Compact(bad)
}

// ungiven is every package-level function, by package path, that reads what
// the syncer is given instead: the real clock, through time and context's
// deadlines, and the process's default logger.
var ungiven = map[string][]string{
	"time":     {"Now", "Since", "Until", "After", "AfterFunc", "Sleep", "Tick", "NewTimer", "NewTicker"},
	"context":  {"WithTimeout", "WithDeadline", "WithTimeoutCause", "WithDeadlineCause"},
	"log/slog": {"Default", "SetDefault", "Debug", "DebugContext", "Info", "InfoContext", "Warn", "WarnContext", "Error", "ErrorContext", "Log", "LogAttrs"},
}

// ungivenReads returns each use of an ungiven function in a non-test .go file
// under dir, a testdata directory below it skipped, whatever name its package
// is imported under: a call or a function value, so the syncer reads time and
// logs only through the clock and the logger it is given (RFC 3 §1.4). A dot
// import of such a package is refused, since its functions then carry no
// package name to scan for.
func ungivenReads(dir string) ([]string, error) {
	var bad []string

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() && d.Name() == "testdata" {
			return filepath.SkipDir
		}

		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		fset := token.NewFileSet()

		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}

		// pkgs maps each name a clock package is imported under to its path.
		pkgs := map[string]string{}

		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if _, ok := ungiven[p]; !ok {
				continue
			}

			name := p[strings.LastIndex(p, "/")+1:]
			if imp.Name != nil {
				name = imp.Name.Name
			}

			if name == "." {
				bad = append(bad, fmt.Sprintf("%s:%d dot-imports %s", filepath.ToSlash(path), fset.Position(imp.Pos()).Line, p))
			}

			pkgs[name] = p
		}

		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}

			if x, ok := sel.X.(*ast.Ident); ok && slices.Contains(ungiven[pkgs[x.Name]], sel.Sel.Name) {
				bad = append(bad, fmt.Sprintf("%s:%d reads what it is not given through %s.%s", filepath.ToSlash(path), fset.Position(sel.Pos()).Line, pkgs[x.Name], sel.Sel.Name))
			}

			return true
		})

		return nil
	})

	return bad, err
}

// Every package under pkg/syncer reaches, through its production code, only
// what its row allows, imports no disk, network or logger of its own, reads
// no real clock and no default logger, and is built for a platform the walk
// lists. A row's package missing from the walk fails, and so does a package
// with no row, so the table and the tree cannot drift apart; the walk's
// handling of an unbuilt file is internal/archtest's own test.
func TestImportRule(t *testing.T) {
	graphs, err := archtest.Walk(".", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range graphs {
		for _, r := range table {
			if !slices.Contains(g.Roots, archtest.Module+r.Pkg) {
				t.Fatalf("the walk listed %q, not %s", g.Roots, r.Pkg)
			}
		}
	}

	for _, v := range archtest.Check(table, graphs...) {
		t.Error(v)
	}

	for _, v := range directBans(graphs) {
		t.Error(v)
	}

	unwalked, err := archtest.Unwalked(".", false)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range unwalked {
		t.Error(v)
	}

	reads, err := ungivenReads(".")
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range reads {
		t.Error(v)
	}
}

// The walk over a planted module reports, by name, the codec the root reaches
// through the remote tier's contract grown a dependency, which a walk of
// direct imports misses, and pool through the root; a metrics library pool
// imports; pool's direct imports of net/http and os/exec, though not the os
// its test imports; the in-memory store the suite imports; and a package
// with no row.
func TestImportRuleCatchesPlantedViolations(t *testing.T) {
	graphs, err := archtest.Walk(filepath.Join("testdata", "arch", "walk", "pkg", "syncer"), false)
	if err != nil {
		t.Fatal(err)
	}

	got := append(archtest.Check(table, graphs...), directBans(graphs)...)
	want := []string{
		"pkg/syncer reaches pkg/remote/codec through pkg/remote, which row pkg/syncer does not allow",
		"pkg/syncer/pool imports example.com/metrics, which row pkg/syncer/pool does not allow",
		"pkg/syncer/pool reaches pkg/remote/codec through pkg/syncer -> pkg/remote, which row pkg/syncer/pool does not allow",
		"pkg/syncer/stray has no row",
		"pkg/syncer/syncertest reaches pkg/remote/memory, which row pkg/syncer/syncertest does not allow",
		"pkg/syncer/pool imports net/http",
		"pkg/syncer/pool imports os/exec",
	}

	if !slices.Equal(got, want) {
		t.Errorf("violations over the planted module %q, want %q", got, want)
	}
}

// Each read of the real clock or the default logger in a planted file is
// reported, under a renamed import, as a function value and through a dot
// import too, while a test file's read, time.Duration and a given logger's
// method are not.
func TestUngivenScanCatchesPlantedReads(t *testing.T) {
	got, err := ungivenReads(filepath.Join("testdata", "arch", "clock"))
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"testdata/arch/clock/clock.go:13 reads what it is not given through time.Now",
		"testdata/arch/clock/clock.go:14 reads what it is not given through time.Since",
		"testdata/arch/clock/clock.go:16 reads what it is not given through time.Sleep",
		"testdata/arch/clock/clock.go:17 reads what it is not given through context.WithTimeout",
		"testdata/arch/clock/clock.go:19 reads what it is not given through context.WithDeadlineCause",
		"testdata/arch/clock/clock.go:21 reads what it is not given through log/slog.Info",
		"testdata/arch/clock/dot.go:3 dot-imports time",
	}

	if !slices.Equal(got, want) {
		t.Errorf("ungiven reads in the planted files %q, want %q", got, want)
	}
}

// The root keeps no state and declares no function but methods, while it may
// declare interfaces, its contract (RFC 0 §1.2, RFC 3 §1.3); each planted
// impurity is caught.
func TestRootKeepsNoState(t *testing.T) {
	for _, tc := range []struct {
		planted string
		want    []string
	}{
		{"", nil},
		{"state.go", []string{"var registered is state"}},
		{"func.go", []string{"func helper is not a method"}},
		{"init.go", []string{"func init is not a method"}},
	} {
		var planted []string
		if tc.planted != "" {
			planted = []string{filepath.Join("testdata", "arch", "root", tc.planted)}
		}

		bad, err := archtest.Impurities(exportImporter, pathOf("."), ".", archtest.Purity{Interfaces: true}, planted...)
		if err != nil {
			t.Fatalf("with %q: %v", tc.planted, err)
		}

		if !slices.Equal(bad, tc.want) {
			t.Errorf("with %q: impurities %q, want %q", tc.planted, bad, tc.want)
		}
	}
}
