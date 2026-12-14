package platform

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestDeviceSizeUsesFrsize(t *testing.T) {
	c := realTable
	c.statfs = func(path string, st *unix.Statfs_t) error {
		if err := realTable.statfs(path, st); err != nil {
			return err
		}
		st.Bsize = 4096
		st.Frsize = 1024
		st.Blocks = 8
		return nil
	}
	o := newOS(t.TempDir(), c)

	got, err := o.DeviceSize()
	if err != nil {
		t.Fatalf("DeviceSize: %v", err)
	}
	if want := int64(8192); got != want {
		t.Errorf("DeviceSize = %d, want %d", got, want)
	}
}
