package coverage

import (
	"os"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func profile(t *testing.T, text string) Profile {
	t.Helper()
	p, err := Read(strings.NewReader(text))
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return p
}

func TestMergeUnionsBlocks(t *testing.T) {
	a := profile(t, "mode: set\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 3 1\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:3.1,4.2 2 0\n")
	b := profile(t, "mode: set\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 3 0\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:3.1,4.2 2 1\n")

	got, err := Merge(a, b)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	covered, total := got.Statements()
	if covered != 5 || total != 5 {
		t.Fatalf("Statements = %d/%d, want 5/5", covered, total)
	}
}

func TestMergeRejectsMixedModes(t *testing.T) {
	a := profile(t, "mode: set\ngithub.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 1 1\n")
	b := profile(t, "mode: atomic\ngithub.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 1 1\n")

	if _, err := Merge(a, b); err == nil {
		t.Fatal("Merge of set and atomic profiles succeeded, want an error")
	}
}

func TestReadRejectsMalformedLine(t *testing.T) {
	if _, err := Read(strings.NewReader("mode: set\nnot a profile line\n")); err == nil {
		t.Fatal("Read of a malformed line succeeded, want an error")
	}
}

func TestStatementsCountAFileOnce(t *testing.T) {
	p := profile(t, "mode: set\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 3 1\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:3.1,4.2 2 0\n")
	covered, total := p.Statements()
	if covered != 3 || total != 5 {
		t.Fatalf("Statements = %d/%d, want 3/5", covered, total)
	}
}

func TestComponentsMatchPathsAndIgnore(t *testing.T) {
	cfg, err := ParseConfig(strings.NewReader(`
ignore:
  - "cmd/**"
  - "**/*.pb.go"
component_management:
  individual_components:
    - component_id: engine
      name: engine
      paths: [pkg/engine/**]
    - component_id: journal
      name: journal
      paths: [pkg/journal/**]
    - component_id: vfs
      name: vfs
      paths: [pkg/vfs/**, internal/vfs/**]
`))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	p := profile(t, "mode: set\n"+
		"github.com/cubbit/dittofs/pkg/engine/a.go:1.1,2.2 4 1\n"+
		"github.com/cubbit/dittofs/pkg/journal/b.go:1.1,2.2 1 0\n"+
		"github.com/cubbit/dittofs/pkg/vfs/f.go:1.1,2.2 1 1\n"+
		"github.com/cubbit/dittofs/internal/vfs/c.go:1.1,2.2 2 1\n"+
		"github.com/cubbit/dittofs/cmd/dfs/d.go:1.1,2.2 9 0\n"+
		"github.com/cubbit/dittofs/pkg/engine/e.pb.go:1.1,2.2 7 0\n")

	stats := p.Summarize(cfg)
	byName := map[string][2]int{}
	for _, s := range stats {
		byName[s.Name] = [2]int{s.Covered, s.Total}
	}
	if got := byName["engine"]; got != [2]int{4, 4} {
		t.Errorf("engine = %v, want [4 4]", got)
	}
	if got := byName["journal"]; got != [2]int{0, 1} {
		t.Errorf("journal = %v, want [0 1]", got)
	}
	if got := byName["vfs"]; got != [2]int{3, 3} {
		t.Errorf("vfs = %v, want [3 3]", got)
	}
}

func TestMatchPathDirectoryGlob(t *testing.T) {
	cases := []struct {
		name, pattern string
		want          bool
	}{
		{"pkg/identity/identitytest/x.go", "**/*test/**", true},
		{"pkg/journal/journaltest/kit/x.go", "**/*test/**", true},
		{"pkg/metadata/kv/kvtest/x.go", "**/*test/**", true},
		{"pkg/journal/x.go", "**/*test/**", false},
		{"pkg/journal/x_test.go", "**/*test/**", false},
		{"pkg/attestation/x.go", "**/*test/**", false},
		{"archtest/x.go", "**/*test/**", false},
		{"x.go", "**/*test/**", false},
	}
	for _, tc := range cases {
		if got := matchPath(tc.name, tc.pattern); got != tc.want {
			t.Errorf("matchPath(%q, %q) = %v, want %v", tc.name, tc.pattern, got, tc.want)
		}
	}
}

func TestCodecovIgnoreExcludesTestHelpers(t *testing.T) {
	f, err := os.Open("../../../codecov.yml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"pkg/metadata/metadatatest/x.go",
		"pkg/metadata/kv/kvtest/x.go",
		"internal/adapter/adaptertest/x.go",
		"internal/archtest/x.go",
		"internal/dfsbench/x.go",
		"pkg/sim/x.go",
		"pkg/carver/corpus/x.go",
		"internal/identity/identitymem/x.go",
		"pkg/remote/s3/s3fault/x.go",
		"internal/prof/x.go",
	} {
		if !ignored(name, cfg.Ignore) {
			t.Errorf("%s is not ignored by codecov.yml", name)
		}
	}
	for _, name := range []string{
		"pkg/metadata/x.go",
		"internal/logger/x.go",
		"pkg/remote/s3/x.go",
		"internal/identity/x.go",
		"pkg/resources/x.go",
	} {
		if ignored(name, cfg.Ignore) {
			t.Errorf("%s is ignored by codecov.yml", name)
		}
	}
}

func TestConfigDecodesComponents(t *testing.T) {
	cfg, err := ParseConfig(strings.NewReader("component_management:\n  individual_components:\n    - component_id: x\n      name: x\n      paths: [pkg/x/**]\n"))
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.Components) != 1 || len(cfg.Components[0].FlagRegexes) != 0 {
		t.Fatalf("components = %+v", cfg.Components)
	}
}

// Every top-level package of pkg/ and internal/ is named by at least one
// component card, so a new tree cannot land outside the weekly dashboard.
func TestCodecovComponentsCoverTheTree(t *testing.T) {
	f, err := os.Open("../../../codecov.yml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(f)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Components) == 0 {
		t.Fatal("codecov.yml names no components")
	}
	for _, c := range cfg.Components {
		if len(c.FlagRegexes) != 1 || c.FlagRegexes[0] != "^full$" {
			t.Errorf("%s flag_regexes = %v, want [^full$]", c.Name, c.FlagRegexes)
		}
		for _, p := range c.Paths {
			if !strings.HasSuffix(p, "/**") {
				t.Errorf("%s path %q does not end in /**", c.Name, p)
			}
		}
	}
	for _, root := range []string{"pkg", "internal"} {
		entries, err := os.ReadDir("../../../" + root)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := root + "/" + e.Name() + "/"
			if !namedByAnyCard(dir, cfg.Components) {
				t.Errorf("%s is in no component card", dir)
			}
		}
	}
}

func namedByAnyCard(dir string, components []Component) bool {
	for _, c := range components {
		if matchesAny(dir+"x.go", c.Paths) {
			return true
		}
	}
	return false
}

// Coverage runs only in coverage.yml, and never on a pull request or in the
// merge queue: a change's CI pays nothing for a weekly figure.
func TestOnlyCoverageWorkflowRunsCoverage(t *testing.T) {
	dir := "../../../.github/workflows"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".yml") && !strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		body, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		hasCoverage := strings.Contains(text, "codecov/codecov-action") || strings.Contains(text, "--coverage")
		if e.Name() != "coverage.yml" {
			if hasCoverage {
				t.Errorf("%s runs coverage; only coverage.yml may", e.Name())
			}
			continue
		}
		var parsed struct {
			On map[string]any `yaml:"on"`
		}
		if err := yaml.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("coverage.yml: %v", err)
		}
		for _, trigger := range []string{"pull_request", "merge_group"} {
			if _, ok := parsed.On[trigger]; ok {
				t.Errorf("coverage.yml has a %s trigger", trigger)
			}
		}
		if ok, why := coverageSuiteLists(text); !ok {
			t.Error(why)
		}
	}
}

// coverageSuiteLists compares the cover matrix with the suites the merge step
// requires, so a suite added to one is added to the other.
func coverageSuiteLists(text string) (bool, string) {
	list := func(prefix, close string) []string {
		i := strings.Index(text, prefix)
		if i < 0 {
			return nil
		}
		rest := text[i+len(prefix):]
		j := strings.Index(rest, close)
		if j < 0 {
			return nil
		}
		var out []string
		for _, s := range strings.FieldsFunc(rest[:j], func(r rune) bool {
			return r == ',' || r == ' ' || r == '\n' || r == '\t'
		}) {
			s = strings.Trim(s, "[]'\"")
			if s != "" {
				out = append(out, s)
			}
		}
		slices.Sort(out)
		return out
	}
	matrix := list("suite: [", "]")
	merged := list("suites=(", ")")
	if len(matrix) == 0 || !slices.Equal(matrix, merged) {
		return false, "the cover matrix and the merge step's suite list differ: " + strings.Join(matrix, ",") + " vs " + strings.Join(merged, ",")
	}
	return true, ""
}

func TestReadRejectsAnOversizedProfile(t *testing.T) {
	body := "mode: set\ngithub.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 1 1\n"
	if _, err := ReadLimited(strings.NewReader(body), int64(len(body)-1)); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("ReadLimited over the limit: %v, want a size error", err)
	}
	if _, err := ReadLimited(strings.NewReader(body), 0); err == nil {
		t.Fatal("ReadLimited with a zero limit succeeded, want an error")
	}
	if _, err := ReadLimited(strings.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("ReadLimited at the limit: %v", err)
	}
}

func TestReadRejectsUnknownMode(t *testing.T) {
	if _, err := Read(strings.NewReader("mode: set <!channel>\na.go:1.1,2.2 1 1\n")); err == nil {
		t.Fatal("Read of an unknown mode succeeded, want an error")
	}
}

func TestSetModeCountsClampToOne(t *testing.T) {
	a := profile(t, "mode: set\ngithub.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 1 7\n")
	b := profile(t, "mode: set\ngithub.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 1 7\n")
	merged, err := Merge(a, b)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var out strings.Builder
	if err := merged.Write(&out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out.String(), " 1 1\n") {
		t.Fatalf("merged set count = %q, want a clamped 1", out.String())
	}
}

// go test -coverpkg writes each instrumented block once per test binary, hit
// in one and missed in another. Read must union them, not keep the last.
func TestReadUnionsDuplicateBlocks(t *testing.T) {
	p := profile(t, "mode: set\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 3 0\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 3 1\n")
	covered, total := p.Statements()
	if covered != 3 || total != 3 {
		t.Fatalf("Statements = %d/%d, want 3/3", covered, total)
	}
}

func TestStatementsIgnoringLeavesOutThePatterns(t *testing.T) {
	p := profile(t, "mode: set\n"+
		"github.com/cubbit/dittofs/pkg/a/a.go:1.1,2.2 3 1\n"+
		"github.com/cubbit/dittofs/pkg/a/b.pb.go:1.1,2.2 4 0\n")
	covered, total := p.StatementsIgnoring([]string{"**/*.pb.go"})
	if covered != 3 || total != 3 {
		t.Fatalf("StatementsIgnoring = %d/%d, want 3/3", covered, total)
	}
}

func TestReadRejectsAProfileWithNoBlocks(t *testing.T) {
	if _, err := Read(strings.NewReader("mode: set\n")); err == nil {
		t.Fatal("Read of a mode line only succeeded, want an error")
	}
}

func TestReadRejectsUnsafeFileNames(t *testing.T) {
	for _, name := range []string{"pkg/a/../../cmd/a.go", "pkg/a/a\x00.go", "pkg/a/a\r.go", ""} {
		line := name + ":1.1,2.2 1 1\n"
		if _, err := Read(strings.NewReader("mode: set\n" + line)); err == nil {
			t.Errorf("Read accepted file %q, want an error", name)
		}
	}
}
