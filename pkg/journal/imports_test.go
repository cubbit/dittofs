package journal

import (
	"errors"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	modulePath  = "github.com/cubbit/dittofs"
	journalPath = modulePath + "/pkg/journal"
	clockPath   = modulePath + "/pkg/clock"
	profPath    = modulePath + "/internal/prof"
	statfsPath  = modulePath + "/internal/statfs"
	simPath     = modulePath + "/pkg/sim"
	xsysPath    = "golang.org/x/sys"
	fuzzPath    = modulePath + "/test/fuzz"
)

// TestImportRule walks every package under this directory, internal, test and
// conformance packages included, and fails on any import the journal may not
// have. The rule:
//
//   - the standard library and the journal's own packages are allowed
//     everywhere, except that the conformance checks reach the journal only
//     through its public package and the test components, so a check tests
//     the surface a caller has and not the implementation behind it, and
//     that journaltest and the packages below it are imported by test
//     files only, and journaltest/raw imports no package of the journal at
//     all, so it stays an account of the bytes that shares no code with the
//     codecs it checks;
//   - golang.org/x/sys is allowed in internal/platform only;
//   - the leak profiler is allowed in journaltest and in test files, never
//     in the journal's own code;
//   - the set's clock package is allowed in journaltest only, and its
//     test-clock and fault package in journaltest and conformance, whose
//     checks build fault rules; they reach the clock only through the
//     fixture;
//   - the generic fuzz harness is allowed in test files only;
//   - anything else is forbidden.
//
// Test files are checked like any other file, and so are files built only for
// another platform.
//
// Deliberately go/build and not go/packages: the latter lives in
// golang.org/x/tools, which this rule forbids.
func TestImportRule(t *testing.T) {
	checked := 0
	err := filepath.WalkDir(".", func(dir string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == "testdata" {
			return filepath.SkipDir
		}
		rel := filepath.ToSlash(dir)
		for _, imp := range packageImports(t, dir) {
			if reason := forbidden(rel, imp.kind, imp.path); reason != "" {
				t.Errorf("%s: forbidden %s %q: %s", rel, imp.kind, imp.path, reason)
			}
		}

		checked++
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if checked == 0 {
		t.Fatal("no package checked")
	}
}

type importRef struct {
	kind string
	path string
}

// packageImports returns every import of the package in dir: those of the files
// built for this platform, of its test files, and of the files built only for
// another platform. A directory with no Go files yields nothing.
func packageImports(t *testing.T, dir string) []importRef {
	t.Helper()
	pkg, err := build.ImportDir(dir, 0)

	if err != nil {
		// A directory whose Go files are all for another platform is a
		// NoGoError, but its IgnoredGoFiles are still listed and checked
		// below. A directory with no Go files at all lists nothing.
		var noGo *build.NoGoError
		if !errors.As(err, &noGo) {
			t.Fatalf("build.ImportDir %s: %v", dir, err)
		}
	}

	// build.ImportDir resolves build constraints and _GOOS/_GOARCH suffixes
	// against the host, so a file for another platform lands in
	// IgnoredGoFiles and its imports are not listed. Parse those files
	// directly so the rule holds for every platform, not only the one the test
	// runs on.
	var refs []importRef
	fset := token.NewFileSet()
	for _, name := range pkg.IgnoredGoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(pkg.Dir, name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", filepath.Join(dir, name), err)
		}

		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatalf("unquote %s in %s: %v", spec.Path.Value, name, err)
			}
			kind := "other-platform import"
			if strings.HasSuffix(name, "_test.go") {
				kind = "other-platform test import"
			}
			refs = append(refs, importRef{kind, path})
		}
	}

	for _, group := range []struct {
		kind    string
		imports []string
	}{
		{"import", pkg.Imports},
		{"test import", pkg.TestImports},
		{"external test import", pkg.XTestImports},
	} {
		for _, path := range group.imports {
			refs = append(refs, importRef{group.kind, path})
		}
	}

	return refs
}

// forbidden returns why the package at rel, a slash-separated path relative to
// this directory, may not import path as an import of the given kind, or ""
// when it may.
func forbidden(rel, kind, path string) string {
	switch {
	case within(rel, "journaltest/raw") && !isStdlib(path):
		return "journaltest/raw may import the standard library only, so it shares no code with what it checks"
	case within(rel, "journaltest/kit") && (path == journalPath || path == journalPath+"/journaltest"):
		return "journaltest/kit stays free of the journal's public package, so the in-package tests of the packages that package imports can use it"
	case within(path, journalPath+"/journaltest") && !within(rel, "journaltest"):
		if strings.Contains(kind, "test import") {
			return ""
		}
		return "journaltest and the packages below it are test helpers: only test files import them"
	case within(path, journalPath):
		if within(rel, "conformance") && path != journalPath && !within(path, journalPath+"/journaltest") {
			return "the conformance checks may import the journal's public package and its test components only"
		}
		return ""
	case within(path, xsysPath):
		if within(rel, "internal/platform") {
			return ""
		}
		return "golang.org/x/sys is allowed in internal/platform only"
	case within(path, statfsPath):
		if within(rel, "internal/platform") {
			return ""
		}
		return "the statfs helper is allowed in internal/platform only"
	case within(path, profPath):
		if within(rel, "journaltest") || strings.Contains(kind, "test import") {
			return ""
		}
		return "the leak profiler is allowed in journaltest and in test files only"
	case within(path, simPath):
		if within(rel, "journaltest") || within(rel, "conformance") {
			return ""
		}
		return "the set's test-clock and fault package is allowed in journaltest and conformance only"
	case within(path, clockPath):
		if within(rel, "journaltest") {
			return ""
		}
		return "the set's clock package is allowed in journaltest only"
	case within(path, fuzzPath):
		if strings.Contains(kind, "test import") {
			return ""
		}
		return "the fuzz harness is allowed in test files only"
	case isStdlib(path):
		return ""
	default:
		return "the journal may import only the standard library"
	}
}

// within reports whether path is root or a package below it.
func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+"/")
}

// isStdlib reports whether path names a standard-library package: one whose
// first element carries no dot, the rule the go command uses to tell a
// standard-library path from a module path.
func isStdlib(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

// TestImportRuleScopesSim pins where the set's fault package may be
// imported: by the test components and the conformance checks, which build
// fault rules, and nowhere else; and the clock package by the test
// components only.
func TestImportRuleScopesSim(t *testing.T) {
	for _, c := range []struct {
		rel, path string
		allowed   bool
	}{
		{"journaltest", simPath, true},
		{"conformance", simPath, true},
		{"internal/core", simPath, false},
		{".", simPath, false},
		{"conformance", clockPath, false},
		{"journaltest", clockPath, true},
	} {
		if got := forbidden(c.rel, "test import", c.path) == ""; got != c.allowed {
			t.Errorf("%s importing %s: allowed %v, want %v", c.rel, c.path, got, c.allowed)
		}
	}
}

// TestImportRuleKeepsTheProfilerOutOfTheJournal pins where the leak profiler
// may be imported: by the test components and by test files, never by the
// journal's own code.
func TestImportRuleKeepsTheProfilerOutOfTheJournal(t *testing.T) {
	for _, c := range []struct {
		rel, kind string
		allowed   bool
	}{
		{"internal/core", "import", false},
		{".", "import", false},
		{"journaltest", "import", true},
		{"internal/core", "test import", true},
		{"conformance", "other-platform test import", true},
		{"internal/platform", "other-platform import", false},
		{"internal/core", "external test import", true},
	} {
		if got := forbidden(c.rel, c.kind, profPath) == ""; got != c.allowed {
			t.Errorf("%s with a %s of the profiler: allowed %v, want %v", c.rel, c.kind, got, c.allowed)
		}
	}
}

// TestImportRuleKeepsConformanceOnThePublicSurface pins that the conformance
// checks may import the journal's public package and its test components, and
// none of its internal packages, while the test components may.
func TestImportRuleKeepsConformanceOnThePublicSurface(t *testing.T) {
	for _, c := range []struct {
		rel, path string
		allowed   bool
	}{
		{"conformance", journalPath, true},
		{"conformance", journalPath + "/journaltest", true},
		{"conformance", journalPath + "/journaltest/model", true},
		{"conformance", journalPath + "/internal/core", false},
		{"conformance", journalPath + "/internal/index", false},
		{"journaltest", journalPath + "/internal/core", true},
		{"internal/index", journalPath + "/internal/core", true},
	} {
		if got := forbidden(c.rel, "test import", c.path) == ""; got != c.allowed {
			t.Errorf("%s importing %s: allowed %v, want %v", c.rel, c.path, got, c.allowed)
		}
	}
}

// TestForbidden pins the rules that no package of the tree breaks today, so
// the walk above cannot pass because a rule matches nothing.
func TestForbidden(t *testing.T) {
	const (
		raw    = journalPath + "/journaltest/raw"
		format = journalPath + "/internal/format"
		core   = journalPath + "/internal/core"
	)

	for _, c := range []struct {
		name            string
		rel, kind, path string
		forbidden       bool
	}{
		{"production code imports raw", "internal/format", "import", raw, true},
		{"production code of another platform imports raw", "internal/format", "other-platform import", raw, true},
		{"a test imports raw", "internal/format", "test import", raw, false},
		{"an external test imports raw", "internal/format", "external test import", raw, false},
		{"a test of another platform imports raw", "internal/format", "other-platform test import", raw, false},
		{"raw imports the codec", "journaltest/raw", "import", format, true},
		{"a test of raw imports the codec", "journaltest/raw", "test import", format, true},
		{"raw imports core", "journaltest/raw", "import", core, true},
		{"raw imports the standard library", "journaltest/raw", "import", "hash/crc32", false},
		{"journaltest imports raw", "journaltest", "import", raw, false},
		{"production code imports the codec", "journaltest", "import", format, false},
		{"the root package imports journaltest", ".", "import", journalPath + "/journaltest", true},
		{"kit imports the public package", "journaltest/kit", "import", journalPath, true},
		{"a test of kit imports the public package", "journaltest/kit", "test import", journalPath, true},
		{"kit imports journaltest", "journaltest/kit", "test import", journalPath + "/journaltest", true},
		{"kit imports core", "journaltest/kit", "import", core, false},
		{"kit imports the set's clock", "journaltest/kit", "import", clockPath, false},
		{"an internal test imports kit", "internal/segment", "test import", journalPath + "/journaltest/kit", false},
		{"production code imports kit", "internal/segment", "import", journalPath + "/journaltest/kit", true},
	} {
		if got := forbidden(c.rel, c.kind, c.path) != ""; got != c.forbidden {
			t.Errorf("%s: forbidden(%q, %q, %q) = %t, want %t", c.name, c.rel, c.kind, c.path, got, c.forbidden)
		}
	}
}
