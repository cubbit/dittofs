package platform

import (
	"reflect"
	"testing"

	"github.com/cubbit/dittofs/internal/prof"
)

// TestUnsyncedOSDropsOnlyTheSyncs pins NewUnsyncedOS's table: fsync and
// fdatasync are not the system's, and every other entry is NewOS's, so its
// allocation, extent reports and spare conditioning stay the platform's.
func TestUnsyncedOSDropsOnlyTheSyncs(t *testing.T) {
	prof.Watch(t, prof.Options{})

	o := NewUnsyncedOS(t.TempDir())
	if _, own := any(o).(*OS); !own {
		t.Fatal("NewUnsyncedOS is not an *OS")
	}

	got, real := reflect.ValueOf(o.calls), reflect.ValueOf(realTable)
	for i := range got.NumField() {
		name := got.Type().Field(i).Name
		dropped := name == "fsync" || name == "fdatasync"
		if eq := got.Field(i).Pointer() == real.Field(i).Pointer(); eq == dropped {
			t.Errorf("the %s entry is NewOS's = %v, want %v", name, eq, !dropped)
		}
	}
}

// TestUnsyncedSyncReachesNoKernel checks a Sync and a SyncDir through the
// unsynced table make no fsync or fdatasync and report success.
func TestUnsyncedSyncReachesNoKernel(t *testing.T) {
	prof.Watch(t, prof.Options{})

	r := &recorder{}
	o := newOS(t.TempDir(), unsynced(r.table()))
	f := openOn(t, o, "a")
	r.take()

	if _, err := f.WriteAt([]byte("record"), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := o.SyncDir(); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	for _, c := range r.take() {
		if c.op == "fsync" || c.op == "fdatasync" {
			t.Errorf("call %v reached the kernel, want no sync", c)
		}
	}
}
