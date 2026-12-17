package kit

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/cubbit/dittofs/pkg/journal/internal/platform"
	"github.com/cubbit/dittofs/pkg/journal/internal/storage"
)

// The kit's storages report the device size of the directory they serve, and
// a view reports fs.ErrClosed once a crash ended it.
func TestDeviceSize(t *testing.T) {
	dir := t.TempDir()
	want, err := platform.NewOS(dir).DeviceSize()
	if err != nil {
		t.Fatalf("platform.OS.DeviceSize: %v", err)
	}
	seam, err := NewSeam(dir)
	if err != nil {
		t.Fatalf("NewSeam: %v", err)
	}
	view := seam.FS()
	hold := NewHoldFS(dir)
	null := NewNullFS(dir)
	for name, sizer := range map[string]storage.DeviceSizer{
		"Seam":   seam,
		"view":   view.(storage.DeviceSizer),
		"HoldFS": hold,
		"NullFS": null,
	} {
		got, err := sizer.DeviceSize()
		if err != nil {
			t.Errorf("%s.DeviceSize: %v", name, err)
			continue
		}
		if got != want {
			t.Errorf("%s.DeviceSize = %d, want the platform's %d", name, got, want)
		}
	}

	if err := seam.Crash(); err != nil {
		t.Fatalf("Crash: %v", err)
	}
	if _, err := view.(storage.DeviceSizer).DeviceSize(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("a dead view's DeviceSize = %v, want fs.ErrClosed", err)
	}
}
