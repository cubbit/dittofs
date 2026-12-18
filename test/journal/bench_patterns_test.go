package journal

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/test/harness/registry"
)

// benchFuncs returns the names of the J1 to J3, Stats and raw-twin benchmark
// functions in the journal's conformance package, whatever build tags they
// carry: a row the runner patterns never select is invisible, so the patterns
// and the functions are checked against each other.
func benchFuncs(t *testing.T) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(suitesRoot, "pkg/journal/conformance/*_bench_test.go"))
	if err != nil {
		t.Fatalf("glob benchmark files: %v", err)
	}
	var names []string
	fset := token.NewFileSet()
	for _, path := range files {
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			for _, prefix := range []string{"BenchmarkJ1_", "BenchmarkJ2_", "BenchmarkJ3_", "BenchmarkStats", "BenchmarkRaw"} {
				if strings.HasPrefix(fn.Name.Name, prefix) {
					names = append(names, fn.Name.Name)
					break
				}
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func benchPattern(t *testing.T, s *registry.Suite) string {
	t.Helper()
	if s == nil || len(s.Cmd) == 0 {
		t.Fatalf("test/suites.yaml: no benchmark suite command")
	}
	line := s.Cmd[0].Line
	if line == "" {
		line = s.Cmd[0].Sh
	}
	m := regexp.MustCompile(`-bench\s+'([^']+)'`).FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("suite %s: command names no quoted -bench pattern", s.Name)
	}
	return m[1]
}

// TestJournalBenchRowsAreSelected holds every J1 to J3, Stats and raw-twin
// benchmark to the full journal-bench pattern and to at least one of the
// nightly small groups: a row missing from both never runs in a scheduled
// cell.
func TestJournalBenchRowsAreSelected(t *testing.T) {
	reg, err := registry.Load(suitesRoot)
	if err != nil {
		t.Fatalf("test/suites.yaml: %v", err)
	}

	full := regexp.MustCompile(benchPattern(t, reg.Suite("journal-bench")))

	data, err := os.ReadFile(filepath.Join(suitesRoot, "test/journal/bench-data.sh"))
	if err != nil {
		t.Fatalf("read bench-data.sh: %v", err)
	}
	patterns := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^(\w+)\) pattern='([^']+)'`).FindAllStringSubmatch(string(data), -1) {
		patterns[m[1]] = m[2]
	}
	nightlySuite := reg.Suite("journal-bench-data")
	if nightlySuite == nil {
		t.Fatalf("test/suites.yaml: no journal-bench-data suite")
	}
	var nightly []string
	for _, group := range nightlySuite.Tests.Names {
		pattern, ok := patterns[group]
		if !ok {
			t.Fatalf("journal-bench-data names group %q, which bench-data.sh has no pattern for", group)
		}
		nightly = append(nightly, pattern)
	}

	for _, name := range benchFuncs(t) {
		if !full.MatchString(name) {
			t.Errorf("journal-bench: benchmark %s is missed by the full pattern %q", name, full.String())
		}
		matched := false
		for _, pattern := range nightly {
			if regexp.MustCompile(pattern).MatchString(name) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("journal-bench-data: benchmark %s is missed by every nightly group pattern %v", name, nightly)
		}
	}
}
