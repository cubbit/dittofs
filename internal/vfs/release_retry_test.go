package vfs

import (
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// RFC 17 §5.3: a release the engine refuses before its journal step, which
// dropped nothing (here the share not bound, as while its journal waits for
// a retried open), is run again once the engine takes it, within the same
// process: the file's content is not held until the next start.
func TestARefusedReleaseIsRunAgainWithoutARestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"share not bound", &vfs.Delay{Cause: vfs.DelayFrozen}},
		{"a commit owed", &vfs.Delay{Cause: vfs.DelayCommit}},
		{"journal full", &vfs.Delay{Cause: vfs.DelayCapacity}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNames(t)
			f := n.create(t, n.admin, n.fs.Root, "f", vfs.CreateRegular).File
			n.stored(t, f.ID)
			n.fail(contenttest.OpDelete, tc.err)
			if _, err := n.Unlink(t.Context(), n.admin, vfs.Target{H: n.fs.Root}, []byte("f")); err != nil {
				t.Fatalf("an unlink whose release was refused: %v, want success", err)
			}
			if !n.held(t, f.ID) {
				t.Fatal("the refused release dropped the content")
			}
			n.fail(contenttest.OpDelete, nil)
			if !n.released(t, f.ID, time.Minute) {
				t.Errorf("file %v's release refused with %v was never run again without a restart", f.ID, tc.err)
			}
		})
	}
}
