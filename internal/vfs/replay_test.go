package vfs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// durable is a durable open's request under the create ID id.
func durable(req vfs.OpenRequest, id byte) vfs.OpenRequest {
	req.Durability, req.Timeout, req.CreateID = entity.DurabilityDurable, time.Minute, [16]byte{id}
	return req
}

// A replayed create is answered with the open its first run made, whatever
// its disposition, and changes nothing: the bytes written since stay, and it
// is refused neither for the name it finds, nor for the deny modes of the
// open it replays, nor for a right the file it made grants no one. The same
// create sent again unmarked is ErrState CreateInUse and changes nothing
// either. Catches a replay judged as a new create.
func TestAReplayedCreateChangesNothing(t *testing.T) {
	const content = "0123456789"
	for _, tc := range []struct {
		name   string
		exists bool
		req    vfs.OpenRequest
	}{
		{"overwrite-if of a new file", false, vfs.OpenRequest{Disposition: vfs.OverwriteOrCreate, Create: regular(0o644)}},
		{"overwrite of an existing file", true, vfs.OpenRequest{Disposition: vfs.Overwrite}},
		{"create of a new file", false, vfs.OpenRequest{Disposition: vfs.CreateNew, Create: regular(0o644)}},
		{"create of a new file whose mode grants nothing", false, vfs.OpenRequest{Disposition: vfs.CreateNew, Create: regular(0)}},
		{"overwrite denying writes", true, vfs.OpenRequest{Disposition: vfs.Overwrite, Deny: entity.WriteData}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNames(t)
			n.writableRoot(t)
			alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
			pc := n.smbClient(t, "pc", alice.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			if tc.exists {
				n.create(t, pc, n.fs.Root, "f", vfs.CreateRegular)
			}
			req := durable(tc.req, 1)
			req.Dir, req.Name, req.Access = n.fs.Root, []byte("f"), entity.ReadData|entity.WriteData
			first, err := n.Open(t.Context(), pc, req)
			if err != nil {
				t.Fatalf("the first create: %v", err)
			}
			if _, err := n.Write(t.Context(), pc, first.Ref, 0, []byte(content), vfs.Unstable); err != nil {
				t.Fatalf("a write through it: %v", err)
			}
			unchanged := func(after string) {
				t.Helper()
				f, err := n.GetAttr(t.Context(), pc, first.Ref.Handle)
				if err != nil {
					t.Fatalf("the file after %s: %v", after, err)
				}
				if f.Size != int64(len(content)) {
					t.Errorf("size after %s = %d, want %d", after, f.Size, len(content))
				}
			}

			if _, err := n.Open(t.Context(), pc, req); !errors.Is(err, &vfs.StateError{Kind: vfs.StateCreateInUse}) {
				t.Errorf("the create sent again unmarked: %v, want ErrCreateInUse", err)
			}
			unchanged("the create sent again unmarked")

			req.Replay = true
			again, err := n.Open(t.Context(), pc, req)
			if err != nil {
				t.Fatalf("the replayed create: %v, want the open it made", err)
			}
			if again.Ref.Open != first.Ref.Open {
				t.Errorf("the replayed create answered open %v, want %v", again.Ref.Open, first.Ref.Open)
			}
			if again.File.Size != int64(len(content)) {
				t.Errorf("the replayed create answered size %d, want %d", again.File.Size, len(content))
			}
			if again.MaximalAccess != first.MaximalAccess {
				t.Errorf("the replayed create answered maximal access %v, want %v", again.MaximalAccess, first.MaximalAccess)
			}
			unchanged("the replayed create")
		})
	}
}

// A replayed overwrite by handle answers the open its first run made and
// keeps the bytes written since, and a replay whose create ID names no open
// held is judged as any other create: refused for the name it finds. Catches
// a replay by handle judged as a new open, and a replay flag trusted alone.
func TestAReplayIsFoundByItsCreateID(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	h := n.create(t, pc, n.fs.Root, "f", vfs.CreateRegular).Handle
	req := durable(vfs.OpenRequest{H: h, Disposition: vfs.Overwrite, Access: entity.WriteData}, 1)
	first, err := n.Open(ctx, pc, req)
	n.must(t, err)
	_, err = n.Write(ctx, pc, first.Ref, 0, []byte("abc"), vfs.Unstable)
	n.must(t, err)
	req.Replay = true
	again, err := n.Open(ctx, pc, req)
	if err != nil || again.Ref.Open != first.Ref.Open || again.File.Size != 3 {
		t.Errorf("a replayed overwrite by handle: open %v, size %d, %v; want open %v, size 3", again.Ref.Open, again.File.Size, err, first.Ref.Open)
	}
	other := durable(byName(n.fs.Root, "f", vfs.CreateNew, entity.ReadData), 2)
	other.Replay = true
	if _, err := n.Open(ctx, pc, other); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("a replay naming no open held, of a name taken: %v, want ErrExist", err)
	}
}

// A replay answers the open its create ID names wherever the file's name went
// since, and whatever became of the right to look it up: it makes no file and
// leaves alone one that took the name. Catches a replay found by its name.
func TestAReplayFollowsItsOpenNotItsName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		since func(t *testing.T, n *names, pc vfs.Call)
		left  []string // the names the directory lists afterwards
	}{
		{"unlinked", func(t *testing.T, n *names, pc vfs.Call) {
			_, err := n.Unlink(t.Context(), pc, vfs.Target{H: n.fs.Root}, []byte("f"))
			n.must(t, err)
		}, nil},
		{"renamed", func(t *testing.T, n *names, pc vfs.Call) {
			_, err := n.Rename(t.Context(), pc, vfs.Target{H: n.fs.Root}, []byte("f"), n.fs.Root, []byte("g"), false)
			n.must(t, err)
		}, []string{"g"}},
		{"replaced", func(t *testing.T, n *names, pc vfs.Call) {
			_, err := n.Rename(t.Context(), pc, vfs.Target{H: n.fs.Root}, []byte("f"), n.fs.Root, []byte("g"), false)
			n.must(t, err)
			r, err := n.Open(t.Context(), pc, byName(n.fs.Root, "f", vfs.CreateNew, entity.WriteData))
			n.must(t, err)
			_, err = n.Write(t.Context(), pc, r.Ref, 0, []byte("another"), vfs.Unstable)
			n.must(t, err)
			_, err = n.Close(t.Context(), pc, r.Ref, vfs.Seqs{})
			n.must(t, err)
		}, []string{"f", "g"}},
		{"its directory closed to the caller", func(t *testing.T, n *names, _ vfs.Call) {
			_, err := n.fs.Store.Files().SetAttrs(t.Context(), n.fs.Admin, n.fs.Root, entity.Attrs{}.WithMode(0o700), nil, nil, nil)
			n.must(t, err)
		}, []string{"f"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNames(t)
			ctx := t.Context()
			n.writableRoot(t)
			alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
			pc := n.smbClient(t, "pc", alice.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			req := durable(byName(n.fs.Root, "f", vfs.OverwriteOrCreate, entity.ReadData|entity.WriteData), 1)
			first, err := n.Open(ctx, pc, req)
			n.must(t, err)
			_, err = n.Write(ctx, pc, first.Ref, 0, []byte("abc"), vfs.Unstable)
			n.must(t, err)
			tc.since(t, n, pc)

			req.Replay = true
			again, err := n.Open(ctx, pc, req)
			if err != nil || again.Ref.Open != first.Ref.Open || again.File.Size != 3 {
				t.Errorf("the replay: open %v, size %d, %v; want open %v, size 3", again.Ref.Open, again.File.Size, err, first.Ref.Open)
			}
			got := n.list(t, n.admin, n.fs.Root, 0, 100)
			slices.Sort(got)
			if !slices.Equal(got, tc.left) {
				t.Errorf("names after the replay = %q, want %q", got, tc.left)
			}
			if tc.name == "replaced" {
				_, f, err := n.Lookup(ctx, n.admin, n.fs.Root, []byte("f"))
				if err != nil || f.Size != int64(len("another")) {
					t.Errorf("the file that took the name after the replay: size %d, %v; want %d", f.Size, err, len("another"))
				}
			}
		})
	}
}

// slowOpens delays the first Open of open state until free is closed, as a
// slow record write does, and closes entered once it is reached.
type slowOpens struct {
	openstate.Opens
	once          sync.Once
	entered, free chan struct{}
}

func (s *slowOpens) Open(ctx context.Context, who openstate.Caller, f openstate.FileKey, r openstate.OpenRequest) (openstate.OpenResult, error) {
	s.once.Do(func() { close(s.entered); <-s.free })
	return s.Opens.Open(ctx, who, f, r)
}

// A replay sent while its first run is still going waits for it and answers
// the open it makes. Catches a replay asked only before the locks.
func TestAReplayWaitsForItsFirstRun(t *testing.T) {
	for _, byHandle := range []bool{false, true} {
		t.Run(fmt.Sprintf("by handle %v", byHandle), func(t *testing.T) {
			n := newNames(t)
			ctx := t.Context()
			n.writableRoot(t)
			alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
			pc := n.smbClient(t, "pc", alice.Principal)
			pc.Session = vfs.SessionRef{ID: 1}
			req := durable(byName(n.fs.Root, "f", vfs.CreateNew, entity.WriteData), 1)
			if byHandle {
				h := n.create(t, pc, n.fs.Root, "f", vfs.CreateRegular).Handle
				req = durable(vfs.OpenRequest{H: h, Disposition: vfs.Overwrite, Access: entity.WriteData, Deny: entity.WriteData}, 1)
			}
			slow := &slowOpens{Opens: n.opens, entered: make(chan struct{}), free: make(chan struct{})}
			n.opens = slow
			free := sync.OnceFunc(func() { close(slow.free) })
			t.Cleanup(free)

			var first, again vfs.OpenResult
			firstDone, againDone := make(chan error, 1), make(chan error, 1)
			go func() {
				var err error
				first, err = n.Open(ctx, pc, req)
				firstDone <- err
			}()
			<-slow.entered
			replay := req
			replay.Replay = true
			go func() {
				var err error
				again, err = n.Open(ctx, pc, replay)
				againDone <- err
			}()
			waits(t, "the replay", againDone)
			free()
			if err := <-firstDone; err != nil {
				t.Fatalf("the first run: %v", err)
			}
			if err := <-againDone; err != nil || again.Ref.Open != first.Ref.Open {
				t.Errorf("the replay: open %v, %v; want the first run's open %v", again.Ref.Open, err, first.Ref.Open)
			}
		})
	}
}

// A replay sent while its first run still truncates the file waits for it: the
// first run failing undoes its open, and the replay is then made as a create
// of its own, never answered with the open undone. Catches a replay answered
// as soon as open state holds the first run's open.
func TestAReplayWaitsForItsFirstRunsTruncate(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	n.create(t, pc, n.fs.Root, "f", vfs.CreateRegular)
	entered, free := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(free) })
	t.Cleanup(release)
	var once sync.Once
	n.engine.On(contenttest.OpTruncate, func(context.Context, contenttest.Call) (err error) {
		once.Do(func() { close(entered); <-free; err = errors.New("disk gone") })
		return err
	})
	req := durable(byName(n.fs.Root, "f", vfs.Overwrite, entity.WriteData), 1)
	firstDone, againDone := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := n.Open(ctx, pc, req)
		firstDone <- err
	}()
	<-entered
	replay := req
	replay.Replay = true
	var again vfs.OpenResult
	go func() {
		var err error
		again, err = n.Open(ctx, pc, replay)
		againDone <- err
	}()
	waits(t, "the replay", againDone)
	release()
	if err := <-firstDone; err == nil {
		t.Fatal("the first run whose truncate failed was granted")
	}
	if err := <-againDone; err != nil {
		t.Fatalf("the replay of a failed first run: %v, want an open of its own", err)
	}
	if _, err := n.Close(ctx, pc, again.Ref, vfs.Seqs{}); err != nil {
		t.Errorf("a close of the open the replay answered: %v, want it held", err)
	}
}

// A create ID names one open of a client in every share: a replay under it
// through another share is ErrState CreateInUse, and is not handed the open.
func TestAReplayOnAnotherShareIsRefused(t *testing.T) {
	n := newNames(t)
	ctx := t.Context()
	n.writableRoot(t)
	alice := n.user(t, "alice", "", n.share, entity.AccessReadWrite)
	_, other, _ := n.second(t, alice)
	pc := n.smbClient(t, "pc", alice.Principal)
	pc.Session = vfs.SessionRef{ID: 1}
	req := durable(byName(n.fs.Root, "f", vfs.OpenOrCreate, entity.ReadData), 1)
	_, err := n.Open(ctx, pc, req)
	n.must(t, err)
	req.Dir, req.Replay = other, true
	if r, err := n.Open(ctx, pc, req); !errors.Is(err, &vfs.StateError{Kind: vfs.StateCreateInUse}) {
		t.Errorf("a replay through another share: open %v, %v; want ErrState CreateInUse", r.Ref.Open, err)
	}
}

// regular is a create of a regular file of mode.
func regular(mode uint32) vfs.CreateArgs {
	return vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(mode)}
}
