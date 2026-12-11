package fixture

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// targetsEnv names a directory in which a DittoFS fixture names its node's
// metrics listener while the node runs, one file per cell, for a host's
// Prometheus agent to find with its file service discovery. Unset or empty,
// the fixture writes nothing.
const targetsEnv = "DT_METRICS_TARGETS"

// targetGroup is one entry of a file service discovery file: the addresses
// to scrape and the labels their series carry.
type targetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

// publishMetrics names the node's metrics listener, labelled with the cell,
// in dt-<cell>.json under $DT_METRICS_TARGETS. A restart binds another port
// and rewrites the file; the file of an earlier run of the cell, left by a
// dt that was killed, is replaced. A file that cannot be written is reported
// on dt's lines and the cell goes on: the metrics are the host's record, not
// the cell's result.
func (s *Server) publishMetrics() {
	dir := os.Getenv(targetsEnv)
	if dir == "" || s.metrics == "" {
		return
	}
	path := filepath.Join(dir, "dt-"+s.cell+".json")
	if err := writeTargets(path, targetGroup{Targets: []string{s.metrics}, Labels: map[string]string{"cell": s.cell}}); err != nil {
		_, _ = fmt.Fprintf(s.out, "[dt] fixture: the node's metrics listener is not named for the host's agent: %v\n", err)
		return
	}
	s.target = path
}

// withdrawMetrics removes the file publishMetrics wrote, once the node is
// gone.
func (s *Server) withdrawMetrics() {
	if s.target != "" {
		_ = os.Remove(s.target)
		s.target = ""
	}
}

// writeTargets writes g to path whole, through a rename, so the agent never
// reads half a file, and readable by every account, the agent's among them.
// The temporary file's name ends in no .json, so the agent never reads it.
func writeTargets(path string, g targetGroup) error {
	b, err := json.Marshal([]targetGroup{g})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".dt-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Chmod(0o644), f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
