package engine_test

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
)

// TestStartKeepsSalvagePathRefusal starts the engine with its journal in a
// temporary directory and salvage.path beneath the test's working directory:
// Start succeeds, the share binds and its shard serves (NewUnit fails the
// test otherwise), the refusal is logged at Warn, and the refusal kept for
// the exports names the journal, whether the two share a device or the
// journal's cannot be checked. On Windows, where the working directory may
// lie on another volume, the path lies in the journal's directory instead.
//
// Where the temporary directory is a loop device, the refusal names the
// journal as unidentifiable; the shared-device route is
// TestSalvagePathIDHost's and TestCheckSalvagePath's.
func TestStartKeepsSalvagePathRefusal(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	salvage := filepath.Join(wd, "salvage-not-made")
	if runtime.GOOS == "windows" {
		salvage = filepath.Join(dir, "salvage")
	}
	var logged bytes.Buffer
	u := enginetest.NewUnit(t, enginetest.UnitOptions{OpenState: true, Deps: []func(*engine.Deps){func(d *engine.Deps) {
		d.Devices = []string{dir}
		d.SalvagePath = salvage
		d.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}}})
	err = u.E.SalvageRefused()
	// Without CI set, a host whose working and temporary directories lie on
	// separate disks, or whose working directory cannot be checked, skips.
	separate := err == nil
	unchecked := err != nil && !strings.Contains(err.Error(), "journal "+dir) && strings.Contains(err.Error(), "cannot be checked")
	if os.Getenv("CI") == "" && (separate || unchecked) {
		t.Skipf("the working and temporary directories cannot be compared on this host: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "journal "+dir) {
		t.Fatalf("salvage.path %s, journal %s: kept refusal %v, want one naming the journal", salvage, dir, err)
	}
	if !strings.Contains(logged.String(), `level=WARN msg="salvage path refused"`) {
		t.Fatalf("salvage.path %s refused: Start logged %q at Warn, want the refusal", salvage, logged.String())
	}
}

// TestStartKeepsSalvagePathUnset starts the engine with no salvage.path: Start
// succeeds, logs nothing about salvage at Info or above, and the refusal kept is the unset
// path's.
func TestStartKeepsSalvagePathUnset(t *testing.T) {
	var logged bytes.Buffer
	u := enginetest.NewUnit(t, enginetest.UnitOptions{OpenState: true, Deps: []func(*engine.Deps){func(d *engine.Deps) {
		d.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}}})
	if err := u.E.SalvageRefused(); !errors.Is(err, engine.ErrSalvageUnset) {
		t.Fatalf("no salvage.path: kept refusal %v, want ErrSalvageUnset", err)
	}
	if strings.Contains(logged.String(), "salvage") {
		t.Fatalf("no salvage.path: Start logged %q at Info or above, want nothing about it", logged.String())
	}
}
