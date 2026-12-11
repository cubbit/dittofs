package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// write lays out files under a temp root and returns it. Paths are relative
// to the root; a path outside it is written beside it.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return root
}

func TestCheck(t *testing.T) {
	const sleep = "package p\n\nimport \"time\"\n\nfunc f() { time.Sleep(time.Millisecond) }\n"

	for _, tc := range []struct {
		name  string
		files map[string]string
		root  func(root string) string
		want  string // substring of the one finding; "" means none
	}{
		{
			name:  "an unmarked sleep in a journal test",
			files: map[string]string{"pkg/journal/x_test.go": sleep},
			want:  "x_test.go:5",
		}, {
			name:  "a marked bounded wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { time.Sleep(30 * time.Millisecond) // bounded wait is the assertion: no clock reaches the worker\n}\n"},
		}, {
			name:  "the marker in another case",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { time.Sleep(time.Millisecond) // A Bounded Wait Is The Assertion\n}\n"},
		}, {
			name:  "the marker on the line above is not the line carrying it",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\n// bounded wait is the assertion\nfunc f() { time.Sleep(time.Millisecond) }\n"},
			want:  "x_test.go:6",
		}, {
			name:  "a sleep named in a comment",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\n// time.Sleep(time.Millisecond) would hide the race here.\nfunc f() {}\n"},
		}, {
			name:  "a sleep named in a string",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nconst s = \"time.Sleep(time.Millisecond)\"\n"},
		}, {
			name:  "a sleep in a non-test file",
			files: map[string]string{"pkg/journal/x.go": sleep},
		}, {
			name:  "a sleep in a test outside the root",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n", "pkg/engine/x_test.go": sleep},
			root:  func(root string) string { return filepath.Join(root, "pkg/journal") },
		}, {
			name:  "a renamed time import",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport tm \"time\"\n\nfunc f() { tm.Sleep(tm.Millisecond) }\n"},
			want:  "x_test.go:5",
		}, {
			name:  "a dot-imported time",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport . \"time\"\n\nfunc f() { Sleep(Millisecond) }\n"},
			want:  "x_test.go:5",
		}, {
			name:  "a call split over two lines carries the marker on its first",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\ttime.Sleep( // bounded wait is the assertion\n\t\ttime.Millisecond,\n\t)\n}\n"},
		}, {
			name:  "a testdata fixture is not a test",
			files: map[string]string{"pkg/journal/testdata/x_test.go": sleep},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := write(t, tc.files)
			if tc.root != nil {
				root = tc.root(root)
			}
			findings, err := check([]string{root})
			if err != nil {
				t.Fatalf("check: %v", err)
			}
			if tc.want == "" {
				if len(findings) != 0 {
					t.Fatalf("findings = %v, want none", findings)
				}
				return
			}
			if len(findings) != 1 || !strings.Contains(findings[0].String(), tc.want) {
				t.Fatalf("findings = %v, want one containing %q", findings, tc.want)
			}
		})
	}
}

// TestCheckFindsTheTreesSleeps pins the check to the tree it guards: the
// journal's tests carry sleeps today, so a run over them must report, and
// every report must name a _test.go under the root.
func TestCheckFindsTheTreesSleeps(t *testing.T) {
	root := filepath.Join("..", "..", "pkg", "journal")
	if _, err := os.Stat(root); err != nil {
		t.Skipf("the journal tree is not beside this test: %v", err)
	}
	findings, err := check([]string{root})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(findings) == 0 {
		t.Fatal("no findings over pkg/journal, want the sleeps the tree still holds")
	}
	for _, f := range findings {
		if !strings.HasSuffix(f.path, "_test.go") || !strings.Contains(f.path, "pkg/journal") {
			t.Errorf("finding outside the journal's tests: %v", f)
		}
	}
}
