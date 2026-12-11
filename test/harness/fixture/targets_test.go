package fixture

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// TestMain clears DT_METRICS_TARGETS, so no test's server is named for a
// host's agent; a test that wants the file sets it again.
func TestMain(m *testing.M) {
	_ = os.Unsetenv(targetsEnv)
	os.Exit(m.Run())
}

// namedTarget fails the test unless dir holds s's cell's file, readable by
// every account and naming s's metrics listener, labelled with the cell,
// alone.
func namedTarget(t *testing.T, dir string, s *Server, when string) {
	t.Helper()
	path := filepath.Join(dir, "dt-"+s.cell+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: the cell's metrics target: %v", when, err)
	}
	var got []targetGroup
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("%s: %s is not a file service discovery file: %v", when, b, err)
	}
	want := []targetGroup{{Targets: []string{s.Metrics()}, Labels: map[string]string{"cell": s.cell}}}
	if s.Metrics() == "" || !reflect.DeepEqual(got, want) {
		t.Errorf("%s: the metrics target is %+v, want %+v", when, got, want)
	}
	if fi, err := os.Stat(path); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644 {
		t.Errorf("%s: the metrics target's mode is %v, want 0644, so the agent's account reads it", when, fi.Mode().Perm())
	}
}

// The file names the listener once the node logged it, names the new one
// after a restart, leaves no temporary file behind, and goes with Stop.
func TestMetricsTargetFollowsTheNode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(targetsEnv, dir)
	var w strings.Builder
	s := &Server{cell: "pynfs-badger-0", metrics: "127.0.0.1:41234", out: &w}
	s.publishMetrics()
	namedTarget(t, dir, s, "after the start")
	s.metrics = "127.0.0.1:41235"
	s.publishMetrics()
	namedTarget(t, dir, s, "after a restart")
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the directory holds %d files, want the cell's alone", len(entries))
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dt-pynfs-badger-0.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after Stop the metrics target is still there (%v)", err)
	}
	if w.Len() != 0 {
		t.Errorf("dt's lines: %q, want none", w.String())
	}
}

// Unset, the variable writes nothing; a directory that cannot be written is
// reported and the start goes on.
func TestMetricsTargetOnlyWhereAsked(t *testing.T) {
	var w strings.Builder
	s := &Server{cell: "unit", metrics: "127.0.0.1:41234", out: &w}
	s.publishMetrics()
	if s.target != "" || w.Len() != 0 {
		t.Errorf("with %s unset: wrote %q and said %q, want nothing", targetsEnv, s.target, w.String())
	}
	t.Setenv(targetsEnv, filepath.Join(t.TempDir(), "absent"))
	s.publishMetrics()
	if s.target != "" || !strings.Contains(w.String(), "not named for the host's agent") {
		t.Errorf("into a directory that is not there: wrote %q and said %q, want it reported", s.target, w.String())
	}
}
