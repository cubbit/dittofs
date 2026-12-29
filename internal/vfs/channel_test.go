package vfs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// channel is an SMB client's open of the file "f", its channel sequence 1, and
// a watch of the client's on the root.
type channel struct {
	*attrs
	pc    vfs.Call // the client's, naming no open
	open  vfs.OpenResult
	watch vfs.WatchID
}

func newChannel(t *testing.T) *channel {
	t.Helper()
	s := newAttrs(t)
	pc, _ := s.connected(t, signedIn(s.alice.Principal, 1), smb("pc", 1))
	s.file(t, "f", s.alice.Principal, 0o644)
	made := pc
	made.Channel.Seq = 1
	req := byName(s.fs.Root, "f", vfs.OpenExisting, vfs.ReadData|vfs.WriteData|vfs.ReadAttributes|vfs.WriteAttributes)
	req.Want = vfs.GrantRead | vfs.GrantWrite | vfs.GrantHandle
	res, err := s.Open(t.Context(), made, req)
	s.must(t, err)
	if res.Grant == nil {
		t.Fatal("the open alone on its file was granted no caching")
	}
	w, err := s.Watch(t.Context(), pc, vfs.WatchSpec{Dir: s.fs.Root, Filter: ^vfs.ChangeMask(0)})
	s.must(t, err)
	return &channel{attrs: s, pc: pc, open: res, watch: w}
}

// at is a call of the client's through its open under seq.
func (c *channel) at(seq uint16) vfs.Call {
	v := c.pc
	v.Channel = vfs.ChannelCheck{Open: c.open.Ref.Open, Seq: seq}
	return v
}

// refusing is at of a WRITE, a SET_INFO or an IOCTL.
func (c *channel) refusing(seq uint16) vfs.Call {
	v := c.at(seq)
	v.Channel.Refuse = true
	return v
}

// replay is refusing of a request sent again.
func (c *channel) replay(seq uint16) vfs.Call {
	v := c.refusing(seq)
	v.Channel.Replay = true
	return v
}

func (c *channel) write(ctx context.Context, v vfs.Call, p string) error {
	_, err := c.Write(ctx, v, c.open.Ref, 0, []byte(p), vfs.Unstable)
	return err
}

// holds fails the test unless the file starts with want.
func (c *channel) holds(t *testing.T, want string) {
	t.Helper()
	p := make([]byte, len(want))
	if _, err := c.Read(t.Context(), c.pc, c.open.Ref, 0, p); err != nil || string(p) != want {
		t.Errorf("the file holds %q, %v; want %q", p, err, want)
	}
}

// calls is a call of each way the service admits one.
func (c *channel) calls() map[string]func(context.Context, vfs.Call) error {
	ref := c.open.Ref
	return map[string]func(context.Context, vfs.Call) error{
		"GetAttr":       func(ctx context.Context, v vfs.Call) error { _, err := c.GetAttr(ctx, v, ref.Handle); return err },
		"DeletePending": func(ctx context.Context, v vfs.Call) error { _, err := c.DeletePending(ctx, v, ref.Handle); return err },
		"StatFS":        func(ctx context.Context, v vfs.Call) error { _, err := c.StatFS(ctx, v, ref.Handle); return err },
		"ReadDir": func(ctx context.Context, v vfs.Call) error {
			_, err := c.ReadDir(ctx, v, c.fs.Root, 0, 1, 0)
			return err
		},
		"SetAttr": func(ctx context.Context, v vfs.Call) error {
			_, err := c.SetAttr(ctx, v, vfs.Target{H: ref.Handle, Open: &ref}, size(1))
			return err
		},
		"Rename": func(ctx context.Context, v vfs.Call) error {
			root := vfs.Target{H: c.fs.Root, Open: &ref}
			_, err := c.Rename(ctx, v, root, []byte("f"), c.fs.Root, []byte("g"), false)
			return err
		},
		"Read": func(ctx context.Context, v vfs.Call) error {
			_, err := c.Read(ctx, v, ref, 0, make([]byte, 1))
			return err
		},
		"Write":  func(ctx context.Context, v vfs.Call) error { return c.write(ctx, v, "stale") },
		"Commit": func(ctx context.Context, v vfs.Call) error { _, err := c.Commit(ctx, v, ref, 0, 0); return err },
		"Copy": func(ctx context.Context, v vfs.Call) error {
			_, err := c.Copy(ctx, v, vfs.CopyArgs{Src: ref, Dst: ref, Extents: []vfs.Extent{{DstOff: 2, Len: 2}}})
			return err
		},
		"AckRecall": func(ctx context.Context, v vfs.Call) error {
			return c.AckRecall(ctx, v, c.open.Grant.ID, vfs.GrantNone)
		},
		"Unwatch": func(ctx context.Context, v vfs.Call) error { return c.Unwatch(ctx, v, c.watch) },
		"Close":   func(ctx context.Context, v vfs.Call) error { _, err := c.Close(ctx, v, ref, vfs.Seqs{}); return err },
	}
}

func isStale(err error) bool {
	return errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleChannel})
}

// V49: a call under a sequence older than its open's is refused before it does
// anything where it sets Refuse, whatever the call, and runs where it does not,
// and one that names no open is never judged. Catches a method that skips the
// check, and a refused call left counted against its share.
func TestACallIsJudgedByItsOpensChannel(t *testing.T) {
	c := newChannel(t)
	ctx := t.Context()
	c.must(t, c.write(ctx, c.refusing(2), "new..."))
	for name, call := range c.calls() {
		if err := call(ctx, c.refusing(1)); !isStale(err) {
			t.Errorf("a stale %s: %v, want StaleChannel", name, err)
		}
	}
	c.holds(t, "new...")
	if f, err := c.GetAttr(ctx, c.pc, c.open.Ref.Handle); err != nil || f.Size != int64(len("new...")) {
		t.Errorf("after the stale calls the file is %d bytes, %v; want %d", f.Size, err, len("new..."))
	}
	for _, name := range []string{"GetAttr", "Read"} {
		if err := c.calls()[name](ctx, c.at(1)); err != nil {
			t.Errorf("a stale %s that is not to be refused: %v", name, err)
		}
	}
	if err := c.write(ctx, c.pc, "none.."); err != nil {
		t.Errorf("a write that names no open: %v", err)
	}
	if err := c.Unwatch(ctx, c.refusing(2), c.watch); err != nil {
		t.Errorf("the watch after a stale Unwatch: %v, want it still held", err)
	}
	within, cancel := context.WithTimeout(ctx, backstop)
	defer cancel()
	if err := c.JoinShare(within, c.share); err != nil {
		t.Errorf("calls are still counted against the share once each has answered: %v", err)
	}
}

// A call is counted in its open's channel until it returns and no longer,
// whatever it answers. Catches a call left counted, which refuses every replay
// after it.
func TestEveryCallLeavesItsChannel(t *testing.T) {
	c := newChannel(t)
	ctx := t.Context()
	seq := uint16(1)
	calls := c.calls()
	delete(calls, "Close") // it takes the channel with it
	for name, call := range calls {
		if err := call(ctx, c.refusing(seq)); isStale(err) {
			t.Fatalf("a %s under the open's own sequence is stale", name)
		}
		seq++
		if err := c.write(ctx, c.replay(seq), "again"); err != nil {
			t.Errorf("a replay under the next sequence once a %s has returned: %v", name, err)
		}
	}
	if err := calls["Copy"](ctx, c.at(seq)); err != nil {
		t.Errorf("a copy under the open's own sequence: %v", err)
	}
	if err := c.calls()["Close"](ctx, c.refusing(seq)); err != nil {
		t.Errorf("a close under the open's own sequence: %v", err)
	}
	if err := calls["GetAttr"](ctx, c.at(seq)); !errors.Is(err, &vfs.StateError{Kind: vfs.StateBadState}) {
		t.Errorf("a call that names a closed open: %v, want BadState", err)
	}
}

// V49: a write held behind a clone is in flight while it waits, so its replay
// under a newer sequence is refused until it returns, and it is judged once, so
// that replay doesn't refuse it. Catches a write counted for each attempt alone,
// beside which its replay runs.
func TestACallHeldBehindACloneStaysCounted(t *testing.T) {
	c := newChannel(t)
	c.failOnce(contenttest.OpWrite, &vfs.Delay{Cause: vfs.DelayClone})
	var meanwhile error
	held := vfs.WithWaitGate(vfs.WithHold(t.Context(), time.Minute), func() (func(), bool) {
		meanwhile = c.write(t.Context(), c.replay(2), "again")
		return func() {}, true
	})
	if err := c.write(held, c.refusing(1), "first"); err != nil {
		t.Errorf("the write once the clone ended: %v", err)
	}
	if !isStale(meanwhile) {
		t.Errorf("its replay while it waited: %v, want StaleChannel", meanwhile)
	}
	c.holds(t, "first")
	if err := c.write(t.Context(), c.replay(2), "again"); err != nil {
		t.Errorf("its replay once it returned: %v", err)
	}
	c.holds(t, "again")
}

// V49: a write answered ErrDelay counts nowhere until its caller runs it again,
// and is judged again then: its replay under a newer sequence runs, and the write
// itself never does after it. Catches a verdict kept for the next attempt, which
// would put back what the client has overwritten since.
func TestACallDelayedToItsCallerIsJudgedAgain(t *testing.T) {
	c := newChannel(t)
	ctx := t.Context()
	c.failOnce(contenttest.OpWrite, &vfs.Delay{Cause: vfs.DelayFrozen})
	if err := c.write(ctx, c.refusing(1), "first"); !errors.Is(err, vfs.ErrDelay) {
		t.Fatalf("the write into a frozen share: %v, want a delay", err)
	}
	if err := c.write(ctx, c.replay(2), "again"); err != nil {
		t.Errorf("its replay between its attempts: %v", err)
	}
	if err := c.write(ctx, c.refusing(1), "first"); !isStale(err) {
		t.Errorf("its next attempt: %v, want StaleChannel", err)
	}
	c.holds(t, "again")
}

// A call names an open of its own client's: another client's is refused as any
// use of it is, and raises nothing. Catches the check made for whoever asks.
func TestAnotherClientsChannelIsNotTheCallers(t *testing.T) {
	c := newChannel(t)
	ctx := t.Context()
	other, _ := c.connected(t, signedIn(c.bob.Principal, 1), smb("other-pc", 1))
	other.Channel = c.at(2).Channel
	if _, err := c.GetAttr(ctx, other, c.open.Ref.Handle); !errors.Is(err, &vfs.StateError{Kind: vfs.StateNotYours}) {
		t.Errorf("a call through another client's channel: %v, want NotYours", err)
	}
	if err := c.write(ctx, c.refusing(1), "mine"); err != nil {
		t.Errorf("the client's own write after it: %v", err)
	}
}

// failOnce has the next call of op answer err, and every later one reach the
// engine.
func (f *fixture) failOnce(op contenttest.Op, err error) {
	f.engine.On(op, func(context.Context, contenttest.Call) error {
		f.engine.On(op, nil)
		return err
	})
}
