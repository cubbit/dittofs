package deadcode

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type fixture struct {
	root string
	tool string
}

func skipWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake tools are shell scripts")
	}
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n\ngo 1.23\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(dir, "fake-deadcode")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nif [ -n \"$FAKE_FAIL\" ]; then echo 'fake deadcode failed' >&2; exit \"$FAKE_FAIL\"; fi\nprintf '%s\\n' \"$FAKE_OUT\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := fixture{root: dir, tool: tool}
	f.write(t, "pkg/pkg.go", "package pkg\n\nfunc Foo() {}\n")
	f.write(t, "pkg/pkg_test.go", "package pkg\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n")
	f.baseline(t, "example.com/x/pkg\tFoo\n")
	return f
}

func (f fixture) write(t *testing.T, rel, text string) {
	t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) baseline(t *testing.T, text string) {
	t.Helper()
	f.write(t, BaselinePath, baselineHeader+text)
}

func (f fixture) run(t *testing.T, opts Options) (int, string, string, error) {
	t.Helper()
	if opts.GOOS == "" {
		opts.GOOS = "linux"
	}
	if opts.ChunkSize == 0 {
		opts.ChunkSize = 100
	}
	if opts.Tool == nil {
		opts.Tool = []string{f.tool}
	}
	var out, errOut bytes.Buffer
	code, err := Run(context.Background(), f.root, &out, &errOut, opts)
	return code, out.String(), errOut.String(), err
}

func TestMatchingBaselinePasses(t *testing.T) {
	skipWindows(t)
	f := newFixture(t)
	t.Setenv("FAKE_OUT", "pkg/pkg.go:1:1: unreachable func: Foo")
	code, out, errOut, err := f.run(t, Options{})
	if err != nil || code != 0 || !strings.Contains(out, "deadcode: ok") {
		t.Fatalf("code=%d err=%v out=%q errOut=%q", code, err, out, errOut)
	}
}

func TestNewAndStaleFindingsFail(t *testing.T) {
	skipWindows(t)
	f := newFixture(t)
	t.Setenv("FAKE_OUT", "pkg/pkg.go:1:1: unreachable func: NewOne")
	code, out, _, err := f.run(t, Options{})
	if err != nil || code != 1 || !strings.Contains(out, "NewOne") || !strings.Contains(out, "new finding") {
		t.Fatalf("new: code=%d err=%v out=%q", code, err, out)
	}
	t.Setenv("FAKE_OUT", "pkg/pkg.go:1:1: unreachable func: Other")
	code, out, _, err = f.run(t, Options{})
	if err != nil || code != 1 || !strings.Contains(out, "Foo") || !strings.Contains(out, "stale") {
		t.Fatalf("stale: code=%d err=%v out=%q", code, err, out)
	}
}

func TestToolAndOutputErrorsFailClosed(t *testing.T) {
	skipWindows(t)
	f := newFixture(t)
	t.Setenv("FAKE_FAIL", "2")
	code, _, errOut, err := f.run(t, Options{})
	if err != nil || code != 2 || !strings.Contains(errOut, "fake deadcode failed") {
		t.Fatalf("tool error: code=%d err=%v errOut=%q", code, err, errOut)
	}
	t.Setenv("FAKE_FAIL", "")
	t.Setenv("FAKE_OUT", "not a deadcode line")
	code, _, errOut, err = f.run(t, Options{})
	if err != nil || code != 2 || !strings.Contains(errOut, "unreadable output") {
		t.Fatalf("unreadable: code=%d err=%v errOut=%q", code, err, errOut)
	}
}

func TestNonLinuxRefused(t *testing.T) {
	f := newFixture(t)
	code, _, errOut, err := f.run(t, Options{GOOS: "darwin"})
	if err != nil || code != 1 || !strings.Contains(errOut, "baseline is the Linux build's") {
		t.Fatalf("code=%d err=%v errOut=%q", code, err, errOut)
	}
}

func TestUpdateGuardsAndWrite(t *testing.T) {
	skipWindows(t)
	f := newFixture(t)
	t.Setenv("FAKE_OUT", "")
	code, _, errOut, err := f.run(t, Options{Update: true})
	if err != nil || code != 1 || !strings.Contains(errOut, "refusing to write an empty baseline") {
		t.Fatalf("empty: code=%d err=%v errOut=%q", code, err, errOut)
	}
	t.Setenv("FAKE_OUT", "pkg/pkg.go:1:1: unreachable func: NewOne")
	code, _, _, err = f.run(t, Options{Update: true})
	if err != nil || code != 0 {
		t.Fatalf("update: code=%d err=%v", code, err)
	}
	data, err := os.ReadFile(filepath.Join(f.root, BaselinePath))
	if err != nil || !strings.Contains(string(data), "example.com/x/pkg\tNewOne") {
		t.Fatalf("baseline=%q err=%v", data, err)
	}
	// A baseline of five entries shrinking to one trips the guard.
	f.baseline(t, "example.com/x/pkg\tA\nexample.com/x/pkg\tB\nexample.com/x/pkg\tC\nexample.com/x/pkg\tD\nexample.com/x/pkg\tFoo\n")
	t.Setenv("FAKE_OUT", "pkg/pkg.go:1:1: unreachable func: Foo")
	code, _, errOut, err = f.run(t, Options{Update: true})
	if err != nil || code != 1 || !strings.Contains(errOut, "refusing to shrink") {
		t.Fatalf("shrink: code=%d err=%v errOut=%q", code, err, errOut)
	}
	code, _, _, err = f.run(t, Options{Update: true, AllowShrink: true})
	if err != nil || code != 0 {
		t.Fatalf("allow shrink: code=%d err=%v", code, err)
	}
}

func TestChunkMergeTestOnlyAndPositive(t *testing.T) {
	skipWindows(t)
	f := fixture{root: t.TempDir(), tool: filepath.Join(t.TempDir(), "unused")}
	f.write(t, "go.mod", "module example.com/x\n\ngo 1.23\n")
	f.write(t, "a/a.go", "package a\n\nfunc Foo() {}\n")
	f.write(t, "a/a_test.go", "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) { Foo() }\n")
	f.write(t, "b/b.go", "package b\n\nimport \"example.com/x/a\"\n\nfunc Use() { a.Foo() }\n")
	f.write(t, "b/b_test.go", "package b\n\nimport \"testing\"\n\nfunc TestB(t *testing.T) { Use() }\n")

	// Alive when only one of the two loading chunks reports it.
	aliveTool := filepath.Join(f.root, "alive")
	if err := os.WriteFile(aliveTool, []byte("#!/bin/sh\nfor p in \"$@\"; do case \"$p\" in example.com/x/a) echo 'a/a.go:1:1: unreachable func: Foo';; esac; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.baseline(t, "")
	code, _, _, err := f.run(t, Options{Tool: []string{aliveTool}, ChunkSize: 1})
	if err != nil || code != 0 {
		t.Fatalf("alive: code=%d err=%v", code, err)
	}
	// Dead when every loading chunk reports it.
	alwaysTool := filepath.Join(f.root, "always")
	if err := os.WriteFile(alwaysTool, []byte("#!/bin/sh\necho 'a/a.go:1:1: unreachable func: Foo'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, _, err := f.run(t, Options{Tool: []string{alwaysTool}, ChunkSize: 1})
	if err != nil || code != 1 || !strings.Contains(out, "example.com/x/a Foo") {
		t.Fatalf("always: code=%d err=%v out=%q", code, err, out)
	}
	// A dead helper in a _test.go file is kept when its package is a root.
	testTool := filepath.Join(f.root, "testonly")
	if err := os.WriteFile(testTool, []byte("#!/bin/sh\nfor p in \"$@\"; do case \"$p\" in example.com/x/a) echo 'a/a_test.go:1:1: unreachable func: DeadHelper';; esac; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, _, err = f.run(t, Options{Tool: []string{testTool}, ChunkSize: 1})
	if err != nil || code != 1 || !strings.Contains(out, "DeadHelper") {
		t.Fatalf("test-only: code=%d err=%v out=%q", code, err, out)
	}
}

func TestInvalidChunkSize(t *testing.T) {
	f := newFixture(t)
	code, _, errOut, err := f.run(t, Options{ChunkSize: -1})
	if err != nil || code != 2 || !strings.Contains(errOut, "positive integer") {
		t.Fatalf("code=%d err=%v errOut=%q", code, err, errOut)
	}
}

func TestSplitChunksAlwaysHasARoot(t *testing.T) {
	roots := map[string]bool{"b": true}
	got := splitChunks([]string{"a", "b", "c"}, roots, 2)
	if len(got) != 1 || strings.Join(got[0], ",") != "a,b,c" {
		t.Fatalf("chunks=%v", got)
	}
	got = splitChunks([]string{"a", "b", "c", "d"}, map[string]bool{"a": true, "c": true}, 2)
	if len(got) != 2 || strings.Join(got[0], ",") != "a,b" || strings.Join(got[1], ",") != "c,d" {
		t.Fatalf("chunks=%v", got)
	}
}

func TestMissingBaselineFails(t *testing.T) {
	skipWindows(t)
	f := newFixture(t)
	if err := os.Remove(filepath.Join(f.root, BaselinePath)); err != nil {
		t.Fatal(err)
	}
	code, _, errOut, err := f.run(t, Options{})
	if err != nil || code != 2 || !strings.Contains(errOut, "is missing") {
		t.Fatalf("code=%d err=%v errOut=%q", code, err, errOut)
	}
}
