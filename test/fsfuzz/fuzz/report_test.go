//go:build linux

package fuzz

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReportWriteBeforeStability holds the early write a timed-out round leaves:
// the original plan and trace are on disk, and the summary says stability was
// never checked instead of claiming the run is unstable.
func TestReportWriteBeforeStability(t *testing.T) {
	p, err := Generate("smb", LatestGen, 42)
	if err != nil {
		t.Fatal(err)
	}
	rp := &Report{Round: 42, Gen: LatestGen, Original: &Result{Plan: p}}
	dir, err := rp.Write(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"original.plan", "original.trace", "summary.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "summary.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); strings.Contains(got, "UNSTABLE") || !strings.Contains(got, "stability not checked") {
		t.Errorf("summary before stability = %q, want it to say stability was not checked", got)
	}

	rp.Stable = true
	dir2, err := rp.Write(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(dir2, "summary.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); !strings.Contains(got, "stable over") || strings.Contains(got, "not checked") {
		t.Errorf("stable summary = %q, want the stable verdict", got)
	}

	rp.Minimized = &Minimized{Plan: p, Result: &Result{Plan: p}, Incomplete: true}
	dir3, err := rp.Write(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(filepath.Join(dir3, "summary.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); !strings.Contains(got, "minimisation incomplete") {
		t.Errorf("incomplete summary = %q, want the capped state", got)
	}

	root := t.TempDir()
	stale := filepath.Join(root, "round-42", "minimized.plan")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	rp.Minimized = nil
	if _, err := rp.Write(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("a report without minimisation left a stale minimised plan: %v", err)
	}
}
