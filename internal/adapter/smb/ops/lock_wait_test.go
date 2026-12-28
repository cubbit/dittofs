package ops

import (
	"context"
	"errors"
	"testing"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// A LOCK that takes a range withdraws the wait of the open's earlier one before it
// asks for its own, whichever ranges the two name. Catches two waits of one open, of
// which the service's word tells no one apart (RFC 22 §7).
func TestALockEndsTheWaitBeforeIt(t *testing.T) {
	f := newOpenFile(t, nil)
	o, _ := f.s.Files.Get(f.s.Tree.ID, f.id)
	var answer error
	earlier := vfs.ByteRange{Offset: 5, Length: 1}
	if !o.Locks.Take(t.Context(), &core.Request{}, func() *protocol.LockWait {
		return &protocol.LockWait{
			Range: earlier,
			Cancel: func(ctx context.Context) (bool, error) {
				return f.Rec.CancelLock(ctx, f.call, o.Ref, o.LockOwner(f.call.Client), earlier)
			},
			Done: func(err error) { answer = err },
		}
	}) {
		t.Fatal("an open takes no LOCK")
	}
	got := smbharness.Row(t, f.Runner, f.table, smbharness.Request{
		Msg: lockOf(f.id, 0, one(0, 1, exclusive|failNow)...), Version: 0x0311, Call: f.call, State: f.s,
		Expect: adaptertest.Expect{Call: vfs.OpLock, Waits: []vfs.OpenRef{f.ref}},
	})
	if got.Status != 0 || !errors.Is(answer, vfs.ErrLocked) {
		t.Errorf("the LOCK was answered %#x and the one that waited %v; want a success and %v", uint32(got.Status), answer, vfs.ErrLocked)
	}
}

// A LOCK that reaches an open which has begun to close is answered as one of a closed
// open, and takes no lock. Catches a success for a lock the close then drops, or a
// wait the close missed, which no one ends.
func TestALockOfAnOpenThatCloses(t *testing.T) {
	f := newOpenFile(t, nil)
	o, _ := f.s.Files.Get(f.s.Tree.ID, f.id)
	o.Locks.Close(t.Context())
	if got := f.sends(t, 0x0311, lockOf(f.id, 0, one(0, 1, exclusive)...)); got.Status != statusFileClosed {
		t.Errorf("a LOCK of an open that closes was answered %#x, want %#x", uint32(got.Status), uint32(statusFileClosed))
	}
}
