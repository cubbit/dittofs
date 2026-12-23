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

// j1Twins pairs each raw twin with the J1 rows it twins: a twin runs in the
// same j1 split group as the rows it is read against.
var j1Twins = []struct {
	raw  string
	rows []string
}{
	{"BenchmarkRawSequential", []string{"BenchmarkJ1_WriteSequential", "BenchmarkJ1_WriteSequentialStreams4", "BenchmarkJ1_WriteSequentialStreams16"}},
	{"BenchmarkRawSequentialOneFile", []string{"BenchmarkJ1_WriteSequential", "BenchmarkJ1_WriteSequentialStreams1"}},
	{"BenchmarkRawRandom", []string{"BenchmarkJ1_WriteRandomStreams4", "BenchmarkJ1_WriteRandomStreams16"}},
	{"BenchmarkRawRandomOneFile", []string{"BenchmarkJ1_WriteRandom", "BenchmarkJ1_WriteRandomStreams1"}},
	{"BenchmarkRawWriteAtP99", []string{"BenchmarkJ1_WriteAtP99"}},
	{"BenchmarkRawLargeSequential", []string{"BenchmarkJ1_LargeSequential"}},
	{"BenchmarkRawColdPages", []string{"BenchmarkJ1_WriteColdPages"}},
	{"BenchmarkRawOverwriteSequential", []string{"BenchmarkJ1_OverwriteSequential", "BenchmarkJ1_OverwriteSequentialStreams16"}},
	{"BenchmarkRawOverwriteRandom", []string{"BenchmarkJ1_OverwriteRandom", "BenchmarkJ1_OverwriteRandomStreams16"}},
}

// TestJournalBenchRowsAreSelected holds every conformance benchmark to the
// full journal-bench pattern, the manual probes aside, and every J1 to J3,
// Stats and raw-twin row to exactly one of the nightly small groups: a row
// missing from them never runs in a scheduled cell, and one in two runs twice
// with its metrics under two entries. A J1 row and its raw twins share one j1
// split group.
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
	type group struct {
		name string
		re   *regexp.Regexp
	}
	var nightly []group
	for _, name := range nightlySuite.Tests.Names {
		pattern, ok := patterns[name]
		if !ok {
			t.Fatalf("journal-bench-data names group %q, which bench-data.sh has no pattern for", name)
		}
		nightly = append(nightly, group{name, regexp.MustCompile(pattern)})
	}
	if len(nightly) == 0 {
		t.Fatal("journal-bench-data names no nightly group")
	}
	handPattern, ok := patterns["j1"]
	if !ok {
		t.Fatal("bench-data.sh has no j1 hand-run group")
	}
	hand := regexp.MustCompile(handPattern)
	var split []group
	for name, pattern := range patterns {
		if strings.HasPrefix(name, "j1") && name != "j1" {
			split = append(split, group{name, regexp.MustCompile(pattern)})
		}
	}
	if len(split) == 0 {
		t.Fatal("bench-data.sh has no j1 split groups")
	}
	slices.SortFunc(split, func(a, b group) int { return strings.Compare(a.name, b.name) })

	matching := func(groups []group, name string) []string {
		var names []string
		for _, g := range groups {
			if g.re.MatchString(name) {
				names = append(names, g.name)
			}
		}
		return names
	}

	funcs := benchFuncs(t)
	for _, name := range funcs {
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
		if got := matching(nightly, name); len(got) != 1 {
			t.Errorf("journal-bench-data: benchmark %s is in nightly groups %v, want exactly one", name, got)
		}
		inSplit := matching(split, name)
		if len(inSplit) > 0 && !hand.MatchString(name) {
			t.Errorf("bench-data.sh: benchmark %s is in a j1 split group but missed by the j1 hand-run pattern %q", name, handPattern)
		}
		if strings.HasPrefix(name, "BenchmarkJ1_") && len(inSplit) != 1 {
			t.Errorf("bench-data.sh: benchmark %s is in j1 split groups %v, want exactly one", name, inSplit)
		}
	}
	for _, twin := range j1Twins {
		got := matching(split, twin.raw)
		if len(got) != 1 {
			t.Errorf("bench-data.sh: raw twin %s is in j1 split groups %v, want exactly one", twin.raw, got)
			continue
		}
		for _, row := range twin.rows {
			if rowGroups := matching(split, row); !slices.Equal(rowGroups, got) {
				t.Errorf("bench-data.sh: raw twin %s is in j1 split group %v, want its row %s in the same, got %v", twin.raw, got, row, rowGroups)
			}
		}
	}
	for _, g := range nightly {
		if !slices.ContainsFunc(funcs, g.re.MatchString) {
			t.Errorf("bench-data.sh: nightly group %s pattern %q matches no benchmark", g.name, g.re.String())
		}
	}
	for _, g := range split {
		if !slices.ContainsFunc(funcs, g.re.MatchString) {
			t.Errorf("bench-data.sh: j1 split group %s pattern %q matches no benchmark", g.name, g.re.String())
		}
	}
	if !slices.ContainsFunc(funcs, hand.MatchString) {
		t.Errorf("bench-data.sh: hand-run j1 pattern %q matches no benchmark", handPattern)
	}
}
