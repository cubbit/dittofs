package ops

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest"
	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbharness"
	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/smb/protocol"
	"github.com/cubbit/dittofs/internal/adapter/smb/wire"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest/memory"
)

// opened is a tree of one SMB client's session, with the opens made on it.
type opened struct {
	*trees
	call  vfs.Call
	state *protocol.State
	refs  []vfs.OpenRef
	ids   []wire.FileID // of each of refs
	waits []vfs.OpenRef // those a LOCK waits on
}

// newOpened connects a client and a tree and makes n opens of one file on it.
func newOpened(t *testing.T, n int) *opened {
	t.Helper()
	return newOpenedOver(t, n, memory.New)
}

// newOpenedOver is newOpened over the service newMem makes.
func newOpenedOver(t *testing.T, n int, newMem func(*testing.T) *memory.Service) *opened {
	t.Helper()
	f := &opened{trees: newTrees(t, newMem)}
	f.call = f.signedIn()
	f.call.Session = vfs.SessionRef{ID: 1}
	f.connectClient(t)
	made, err := f.Mem.Create(t.Context(), f.Mem.Admin(), f.Mem.Store.Root, []byte("file.txt"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: vfs.Attrs{}.WithMode(0o600)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.state = f.trees.state(protocol.SessionAuthenticated, sealed())
	rep, _ := f.run(t, f.state, f.call, connect(t, f.share()))
	connected(t, rep, f.state)
	for range n {
		res, err := f.Mem.Open(t.Context(), f.call, vfs.OpenRequest{H: made.Handle, Disposition: vfs.OpenExisting, Access: 1})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		f.refs = append(f.refs, res.Ref)
		id, err := f.state.Files.Add(protocol.Open{Tree: f.state.Tree.ID, Ref: res.Ref})
		if err != nil {
			t.Fatalf("the FileId table refused the open: %v", err)
		}
		f.ids = append(f.ids, id)
	}
	return f
}

// connectClient connects a client of f.call's caller, and f.call names it.
func (f *opened) connectClient(t *testing.T) {
	t.Helper()
	info := vfs.ClientInfo{Name: []byte("pc"), Boot: [8]byte{1}}
	if err := errors.Join(info.Protocol.UnmarshalText([]byte("smb")), info.Recovery.UnmarshalText([]byte("reconnect"))); err != nil {
		t.Fatal(err)
	}
	var err error
	if f.call.Client, _, err = f.Mem.Connect(t.Context(), f.call, info, &vfstest.Callbacks{}); err != nil {
		t.Fatalf("Connect: %v", err)
	}
}

// disconnect sends the tree's TREE_DISCONNECT, fails t where it is not
// answered success, and answers how long it took and the opens it asked to
// close, by their tokens, in order.
func (f *opened) disconnect(t *testing.T, name string) (took time.Duration, closes []uint64) {
	t.Helper()
	start := time.Now()
	rep := smbharness.Row(t, f.Runner, f.table, smbharness.Request{
		Msg: disconnect, Version: 0x0311, Call: f.call, State: f.state, Expect: adaptertest.Expect{TreeOpens: f.refs, Waits: f.waits},
	})
	if rep.Status != 0 {
		t.Errorf("%s: the disconnect is answered %#x, want success", name, uint32(rep.Status))
	}
	took = time.Since(start)
	for _, m := range f.Rec.Calls() {
		if m.Op == vfs.OpClose {
			closes = append(closes, uint64(m.Open.State.Token))
		}
	}
	return took, closes
}

// left is how many of the opens the service still holds, each closed by it.
func (f *opened) left(t *testing.T) (n int) {
	t.Helper()
	for _, ref := range f.refs {
		if _, err := f.Mem.Close(t.Context(), f.call, ref, vfs.Seqs{}); err == nil {
			n++
		}
	}
	return n
}

// A disconnect tries every open of its tree once, one after another, before it
// repeats the one that was delayed, 10 ms later; an open of another tree
// stays.
func TestADisconnectClosesTheTreesOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOpened(t, 3)
		f.state.Files.AddTree(9)
		other := f.refs[0]
		other.State.Token++
		id, err := f.state.Files.Add(protocol.Open{Tree: 9, Ref: other})
		if err != nil {
			t.Fatal(err)
		}
		f.Faults.Fail(vfs.OpClose, &vfs.Delay{Cause: vfs.DelayConflict})
		took, closes := f.disconnect(t, "one Close delayed")
		if len(closes) != 4 || closes[3] != closes[0] {
			t.Fatalf("the Closes are of opens %v, want each open once and then the first again", closes)
		}
		for _, ref := range f.refs {
			if !slices.Contains(closes[:3], uint64(ref.State.Token)) {
				t.Errorf("open %+v is not closed before the repeat, which came after %v", ref, closes[:3])
			}
		}
		if took != 10*time.Millisecond {
			t.Errorf("the disconnect took %s, want the backoff's first 10ms", took)
		}
		if n := f.left(t); n != 0 {
			t.Errorf("the service holds %d of the tree's opens after the disconnect, want none", n)
		}
		if _, ok := f.state.Files.Get(9, id); !ok {
			t.Error("the disconnect took another tree's open out of the table")
		}
	})
}

// A disconnect ends the wait of each open's LOCK, answered as one whose open closed,
// before it closes that open, all on the one context that its answer waits for at most.
// Catches a lock granted after the disconnect to a client that is told of none, a wait
// of one open only ended, and 30 s for each open.
func TestADisconnectEndsTheWaitsOfItsOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOpened(t, 2)
		var answers []error
		until := time.Now().Add(30 * time.Second)
		for _, id := range f.ids {
			o, _ := f.state.Files.Get(f.state.Tree.ID, id)
			owner, rng := o.LockOwner(f.call.Client), vfs.ByteRange{Length: 1}
			if !o.Locks.Take(t.Context(), &core.Request{}, func() *protocol.LockWait {
				return &protocol.LockWait{
					Range: rng,
					Cancel: func(ctx context.Context) (bool, error) {
						if end, ok := ctx.Deadline(); !ok || !end.Equal(until) {
							t.Errorf("a wait is taken back until %v, want %v, 30 s after the disconnect came", end, until)
						}
						return f.Rec.CancelLock(ctx, f.call, o.Ref, owner, rng)
					},
					Done: func(err error) { answers = append(answers, err) },
				}
			}) {
				t.Fatal("an open takes no LOCK")
			}
		}
		f.waits = f.refs
		if _, closes := f.disconnect(t, "a LOCK waiting on each open"); len(closes) != 2 {
			t.Errorf("the disconnect closed %d opens, want 2", len(closes))
		}
		if len(answers) != 2 || !errors.Is(answers[0], vfs.ErrRangeNotLocked) || !errors.Is(answers[1], vfs.ErrRangeNotLocked) {
			t.Errorf("the LOCKs that waited are answered %v, want %v each", answers, vfs.ErrRangeNotLocked)
		}
	})
}

// A disconnect succeeds 30 s after it started where no Close does, having
// repeated them each second at most, and leaves the opens to their session.
func TestADisconnectEndsAt30Seconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOpened(t, 2)
		share := f.state.Tree.Share
		f.Mem.Unserve(share)
		took, closes := f.disconnect(t, "a share not served")
		f.Mem.Serve(share)
		if took != 30*time.Second {
			t.Errorf("the disconnect took %s, want 30s", took)
		}
		// 10 ms doubling to 1 s is 7 waits in 1.27 s, then one a second to 30 s.
		if want := 2 * (1 + 7 + 28); len(closes) != want {
			t.Errorf("the disconnect made %d Closes of 2 opens, want %d", len(closes), want)
		}
		if n := f.left(t); n != 2 {
			t.Errorf("the service holds %d opens after Closes that failed, want both", n)
		}
	})
}

// A Close is repeated for the errors a request is held on and for no other.
func TestADisconnectRepeatsTheErrorsItHolds(t *testing.T) {
	for _, c := range []struct {
		err  error
		want int // the Closes made
	}{
		{vfs.ErrGrace, 2},
		{vfs.ErrUnavailable, 2},
		{&vfs.Delay{Cause: vfs.DelayRecall}, 2},
		{&vfs.Delay{Cause: vfs.DelayClone}, 2},
		{&vfs.Delay{Cause: vfs.DelayConflict}, 2},
		{&vfs.Delay{Cause: vfs.DelayCapacity}, 2},
		{&vfs.Delay{Cause: vfs.DelayFrozen}, 2},
		{&vfs.Delay{Cause: vfs.DelayCommit}, 2},
		{&vfs.Delay{Cause: vfs.DelayJournal}, 2},
		{&vfs.Delay{Cause: vfs.DelayFrozen, Moved: true}, 1},
		{&vfs.Delay{Cause: vfs.DelayResources}, 1},
		{vfs.ErrAccess, 1},
		{&vfs.StateError{Kind: vfs.StateRevoked}, 1},
	} {
		synctest.Test(t, func(t *testing.T) {
			f := newOpened(t, 1)
			f.Faults.Fail(vfs.OpClose, c.err)
			if _, closes := f.disconnect(t, c.err.Error()); len(closes) != c.want {
				t.Errorf("%v: %d Closes, want %d", c.err, len(closes), c.want)
			}
		})
	}
}

// A request whose connection closes while its first Close runs closes every
// open all the same.
func TestADisconnectOutlivesItsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOpened(t, 3)
		f.Rec.Reset()
		hold := f.Faults.Hold(vfs.OpClose)
		ctx, closed := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := (&Handlers{VFS: f.calls}).treeDisconnect(ctx, &core.Request{Call: f.call, State: f.state}, treeDisconnectRequest{})
			done <- err
		}()
		<-hold.Reached()
		closed()
		synctest.Wait()
		hold.Release()
		if err := <-done; err != nil {
			t.Errorf("the disconnect: %v, want success", err)
		}
		if n := f.left(t); n != 0 {
			t.Errorf("the service holds %d opens once the connection closed, want none", n)
		}
	})
}

// Closes that block share the disconnect's one 30 s: the first returns after
// 20 s and the second is ended at 30 s.
func TestADisconnectsSlowClosesShareOneContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOpened(t, 2)
		slow := f.Faults.Hold(vfs.OpClose)
		f.Faults.Hold(vfs.OpClose) // never released
		time.AfterFunc(20*time.Second, slow.Release)
		if took, _ := f.disconnect(t, "two slow Closes"); took != 30*time.Second {
			t.Errorf("the disconnect took %s, want 30s", took)
		}
	})
}
