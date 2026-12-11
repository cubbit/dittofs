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
		}, {
			name:  "a standalone timer wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { <-time.After(time.Millisecond) }\n"},
			want:  "x_test.go:5",
		}, {
			name:  "a marked standalone timer wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { <-time.After(time.Millisecond) // bounded wait is the assertion: the span is the check\n}\n"},
		}, {
			name:  "a timer pause in a loop body",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor i := 0; i < 3; i++ {\n\t\t<-time.After(time.Millisecond)\n\t}\n}\n"},
		}, {
			name:  "a timer pause in a for post",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor i := 0; i < 3; <-time.After(time.Millisecond) {\n\t\ti++\n\t}\n}\n"},
		}, {
			name:  "a timer backstop in a select",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tdone := make(chan struct{})\n\tselect {\n\tcase <-done:\n\tcase <-time.After(time.Second):\n\t}\n}\n"},
		}, {
			name:  "an assigned timer wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\td := <-time.After(time.Second)\n\t_ = d\n}\n"},
			want:  "x_test.go:6",
		}, {
			name:  "a named and dot-imported time",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport (\n\t\"time\"\n\t. \"time\"\n)\n\nfunc f() { time.Sleep(time.Millisecond) }\n"},
			want:  "x_test.go:8",
		}, {
			name:  "a sleep as a polling loop's pause",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor i := 0; i < 3; i++ {\n\t\ttime.Sleep(time.Millisecond)\n\t}\n}\n"},
		}, {
			name:  "a sleep in a for post",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor i := 0; i < 3; time.Sleep(time.Millisecond) {\n\t\ti++\n\t}\n}\n"},
		}, {
			name:  "a sleep in a select case body",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tdone := make(chan struct{})\n\tselect {\n\tcase <-done:\n\tcase <-time.After(time.Second):\n\t\ttime.Sleep(time.Millisecond)\n\t}\n}\n"},
			want:  "x_test.go:10",
		}, {
			name:  "a block comment's marker does not exempt the line it ends on",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\t/* bounded wait is the assertion\n\t*/ time.Sleep(time.Millisecond)\n}\n"},
			want:  "x_test.go:7",
		}, {
			name:  "a block comment carrying the marker on the call's line",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { time.Sleep(time.Millisecond) /* bounded wait is the assertion */ }\n"},
		}, {
			name:  "a block comment opening on the call's line",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { time.Sleep(time.Millisecond) /* bounded wait is the assertion\n*/ }\n"},
		},
		{
			name:  "a timer wait in a one-case select",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tselect {\n\tcase <-time.After(time.Second):\n\t}\n}\n"},
			want:  "x_test.go:7",
		}, {
			name:  "a sleep inside a closure in a loop",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor range 3 {\n\t\tfunc() { time.Sleep(time.Second) }()\n\t}\n}\n"},
			want:  "x_test.go:7",
		}, {
			name:  "a timer wait inside a closure in a loop",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor range 3 {\n\t\tfunc() { <-time.After(time.Second) }()\n\t}\n}\n"},
			want:  "x_test.go:7",
		}, {
			name:  "a fixed-count loop's pause",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor range 3 {\n\t\ttime.Sleep(time.Millisecond)\n\t}\n}\n"},
		}, {
			name:  "a NewTimer wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { <-time.NewTimer(time.Second).C }\n"},
			want:  "x_test.go:5",
		}, {
			name:  "a NewTicker wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { <-time.NewTicker(time.Second).C }\n"},
			want:  "x_test.go:5",
		}, {
			name:  "a Tick wait",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() { <-time.Tick(time.Second) }\n"},
			want:  "x_test.go:5",
		}, {
			name:  "a NewTimer pause in a loop",
			files: map[string]string{"pkg/journal/x_test.go": "package p\n\nimport \"time\"\n\nfunc f() {\n\tfor range 3 {\n\t\t<-time.NewTimer(time.Second).C\n\t}\n}\n"},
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

// TestCheckAcceptsTheTreesBoundedWaits runs the check over the tree it
// guards: every sleep the journal's tests still hold is a marked bounded
// wait, so the run is clean.
func TestCheckAcceptsTheTreesBoundedWaits(t *testing.T) {
	root := filepath.Join("..", "..", "pkg", "journal")
	if _, err := os.Stat(root); err != nil {
		t.Skipf("the journal tree is not beside this test: %v", err)
	}
	findings, err := check([]string{root})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	for _, f := range findings {
		t.Errorf("unmarked sleep in the journal's tests: %v", f)
	}
}
