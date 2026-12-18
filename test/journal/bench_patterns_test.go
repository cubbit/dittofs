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

// manualProbes are the standalone probe benchmarks outside the RFC 1 J rows
// and the scheduled bench set, which the runner patterns do not select.
var manualProbes = []string{"BenchmarkCommitStorm", "BenchmarkRollStopNull", "BenchmarkWriteCostNull"}

// benchFuncs returns the names of the benchmark functions in the journal's
// conformance package, whatever build tags they carry: a row the runner
// patterns never select is invisible, so the patterns and the functions are
// checked against each other.
func benchFuncs(t *testing.T) []string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(suitesRoot, "pkg/journal/conformance/*_test.go"))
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
			if strings.HasPrefix(fn.Name.Name, "Benchmark") {
				names = append(names, fn.Name.Name)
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

// TestJournalBenchRowsAreSelected holds every conformance benchmark to the
// full journal-bench pattern, the manual probes aside, and every J1 to J3,
// Stats and raw-twin row to at least one of the nightly small groups: a row
// missing from them never runs in a scheduled cell.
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
	if len(nightly) == 0 {
		t.Fatal("journal-bench-data names no nightly group")
	}
	handPattern, ok := patterns["j1"]
	if !ok {
		t.Fatal("bench-data.sh has no j1 hand-run group")
	}
	hand := regexp.MustCompile(handPattern)
	var split []*regexp.Regexp
	for group, pattern := range patterns {
		if strings.HasPrefix(group, "j1") && group != "j1" {
			split = append(split, regexp.MustCompile(pattern))
		}
	}
	if len(split) == 0 {
		t.Fatal("bench-data.sh has no j1 split groups")
	}

	for _, name := range benchFuncs(t) {
		if slices.Contains(manualProbes, name) {
			continue
		}
		if !full.MatchString(name) {
			t.Errorf("journal-bench: benchmark %s is missed by the full pattern %q", name, full.String())
			continue
		}
		if !strings.HasPrefix(name, "BenchmarkJ1_") && !strings.HasPrefix(name, "BenchmarkJ2_") &&
			!strings.HasPrefix(name, "BenchmarkJ3_") && !strings.HasPrefix(name, "BenchmarkStats") &&
			!strings.HasPrefix(name, "BenchmarkRaw") {
			continue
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
		inSplit := false
		for _, re := range split {
			if re.MatchString(name) {
				inSplit = true
				break
			}
		}
		if inSplit && !hand.MatchString(name) {
			t.Errorf("bench-data.sh: benchmark %s is in a j1 split group but missed by the j1 hand-run pattern %q", name, handPattern)
		}
	}
}
