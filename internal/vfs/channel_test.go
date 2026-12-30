package vfs

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/vfs/contenttest"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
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

// calls is a call of every method the check is made for, but Close, which takes the
// channel with it.
func (c *channel) calls() map[string]func(context.Context, vfs.Call) error {
	ref, root := c.open.Ref, c.fs.Root
	file, dir := vfs.Target{H: ref.Handle, Open: &ref}, vfs.Target{H: root}
	x := vfs.Xattr{Name: []byte("user.x"), Value: []byte("v")}
	owner := vfs.LockOwner{Client: c.pc.Client, Name: []byte("o")}
	within := vfs.ByteRange{Length: 1}
	part := vfs.CopyArgs{Src: ref, Dst: ref, Extents: []vfs.Extent{{DstOff: 2, Len: 2}}}
	return map[string]func(context.Context, vfs.Call) error{
		"Lookup": func(ctx context.Context, v vfs.Call) error {
			_, _, err := c.Lookup(ctx, v, root, []byte("f"))
			return err
		},
		"LookupEntry": func(ctx context.Context, v vfs.Call) error { return errOf(c.LookupEntry(ctx, v, root, []byte("f"), 0)) },
		"ReadDir":     func(ctx context.Context, v vfs.Call) error { return errOf(c.ReadDir(ctx, v, root, 0, 1, 0)) },
		"Create": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Create(ctx, v, root, []byte("made"), vfs.CreateArgs{Kind: vfs.CreateRegular}))
		},
		"Link": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Link(ctx, v, root, []byte("linked"), ref.Handle))
		},
		"Unlink": func(ctx context.Context, v vfs.Call) error { return errOf(c.Unlink(ctx, v, dir, []byte("none"))) },
		"Rmdir":  func(ctx context.Context, v vfs.Call) error { return errOf(c.Rmdir(ctx, v, dir, []byte("none"))) },
		"Rename": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Rename(ctx, v, file, nil, root, []byte("g"), false))
		},
		"GetAttr":       func(ctx context.Context, v vfs.Call) error { return errOf(c.GetAttr(ctx, v, ref.Handle)) },
		"DeletePending": func(ctx context.Context, v vfs.Call) error { return errOf(c.DeletePending(ctx, v, ref.Handle)) },
		"SetAttr":       func(ctx context.Context, v vfs.Call) error { return errOf(c.SetAttr(ctx, v, file, size(1))) },
		"GetACL": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.GetACL(ctx, v, file, entity.ACLAccess))
		},
		"SetACL": func(ctx context.Context, v vfs.Call) error { return errOf(c.SetACL(ctx, v, file, vfs.ACL{})) },
		"Xattrs": func(ctx context.Context, v vfs.Call) error { return errOf(c.Xattrs(ctx, v, ref.Handle)) },
		"XattrSizes": func(ctx context.Context, v vfs.Call) error {
			_, _, err := c.XattrSizes(ctx, v, ref.Handle, nil, 1)
			return err
		},
		"XattrValues": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.XattrValues(ctx, v, ref.Handle, nil))
		},
		"SetXattr": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.SetXattr(ctx, v, file, x, vfs.XattrEither))
		},
		"ChangeXattrs": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.ChangeXattrs(ctx, v, file, []vfs.Xattr{x}))
		},
		"RemoveXattr": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.RemoveXattr(ctx, v, file, []byte("user.none")))
		},
		"Streams": func(ctx context.Context, v vfs.Call) error { return errOf(c.Streams(ctx, v, ref.Handle)) },
		"Access": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Access(ctx, v, ref.Handle, nil, vfs.ReadData))
		},
		"Open": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Open(ctx, v, byName(root, "f", vfs.OpenExisting, vfs.ReadData)))
		},
		"Downgrade": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Downgrade(ctx, v, ref, vfs.Seqs{}, vfs.ReadData|vfs.WriteData, 0))
		},
		"ConfirmOpen": func(ctx context.Context, v vfs.Call) error { return errOf(c.ConfirmOpen(ctx, v, ref, vfs.Seqs{})) },
		"Refuse": func(ctx context.Context, v vfs.Call) error {
			return c.Refuse(ctx, v, ref, owner, vfs.Seqs{}, vfs.RefusedInvalid)
		},
		"Read":       func(ctx context.Context, v vfs.Call) error { return errOf(c.Read(ctx, v, ref, 0, make([]byte, 1))) },
		"Write":      func(ctx context.Context, v vfs.Call) error { return c.write(ctx, v, "stale") },
		"Commit":     func(ctx context.Context, v vfs.Call) error { return errOf(c.Commit(ctx, v, ref, 0, 0)) },
		"Deallocate": func(ctx context.Context, v vfs.Call) error { return errOf(c.Deallocate(ctx, v, ref, 0, 1)) },
		"Seek": func(ctx context.Context, v vfs.Call) error {
			_, _, err := c.Seek(ctx, v, ref, 0, vfs.SeekData, 0)
			return err
		},
		"Copy":  func(ctx context.Context, v vfs.Call) error { return errOf(c.Copy(ctx, v, part)) },
		"Clone": func(ctx context.Context, v vfs.Call) error { return errOf(c.Clone(ctx, v, part)) },
		"Lock": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Lock(ctx, v, ref, vfs.LockReq{Owner: owner, Ranges: []vfs.LockRange{{ByteRange: within, Exclusive: true}}}))
		},
		"CancelLock": func(ctx context.Context, v vfs.Call) error { return errOf(c.CancelLock(ctx, v, ref, owner, within)) },
		"TestLock": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.TestLock(ctx, v, ref, owner, within, false))
		},
		"Unlock": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Unlock(ctx, v, ref, &owner, []vfs.ByteRange{within}, vfs.Seqs{}, nil))
		},
		"AckRecall": func(ctx context.Context, v vfs.Call) error {
			return c.AckRecall(ctx, v, c.open.Grant.ID, vfs.GrantNone)
		},
		"Watch": func(ctx context.Context, v vfs.Call) error {
			return errOf(c.Watch(ctx, v, vfs.WatchSpec{Dir: root, Filter: ^vfs.ChangeMask(0)}))
		},
		"Unwatch": func(ctx context.Context, v vfs.Call) error { return c.Unwatch(ctx, v, c.watch) },
		"Root": func(ctx context.Context, v vfs.Call) error {
			_, _, err := c.Root(ctx, v, vfs.ShareRef{Name: "data"})
			return err
		},
		"SecInfo": func(ctx context.Context, v vfs.Call) error { return errOf(c.SecInfo(ctx, v, root, []byte("f"))) },
		"StatFS":  func(ctx context.Context, v vfs.Call) error { return errOf(c.StatFS(ctx, v, ref.Handle)) },
		"Quota": func(ctx context.Context, v vfs.Call) error {
			_, _, err := c.Quota(ctx, v, ref.Handle, c.alice.Principal)
			return err
		},
		"Snapshots":  func(ctx context.Context, v vfs.Call) error { return errOf(c.Snapshots(ctx, v, ref.Handle)) },
		"MoveTarget": func(ctx context.Context, v vfs.Call) error { return errOf(c.MoveTarget(ctx, v, ref.Handle)) },
	}
}

func (c *channel) close(ctx context.Context, v vfs.Call) error {
	return errOf(c.Close(ctx, v, c.open.Ref, vfs.Seqs{}))
}

// unjudged are the methods taking a Call that no check is made for: each names a
// client, a share or an account, and no request that names an open is served by it
// alone.
var unjudged = []string{
	"Propose", "Connect", "AddSession", "Record", "ClientByName", "Owns", "ChannelDown", "Renew", "Disconnect", "Destroy",
	"ReclaimComplete", "FreeState", "TestState", "ReleaseLockOwner", "HostRestarted", "ListShares", "Find",
}

func isStale(err error) bool {
	return errors.Is(err, &vfs.StateError{Kind: vfs.StateStaleChannel})
}

// V49: a call under a sequence older than its open's is refused before it does
// anything where it sets Refuse, whatever the call, and runs where it does not,
// and one that names no open is never judged. Catches a method that skips the
// check, one added with no row here included, and a refused call left counted
// against its share.
func TestACallIsJudgedByItsOpensChannel(t *testing.T) {
	c := newChannel(t)
	ctx := t.Context()
	c.must(t, c.write(ctx, c.refusing(2), "new..."))
	calls := c.calls()
	calls["Close"] = c.close
	for i, svc := 0, reflect.TypeFor[vfs.Service](); i < svc.NumMethod(); i++ {
		m := svc.Method(i)
		if m.Type.NumIn() < 2 || m.Type.In(1) != reflect.TypeFor[vfs.Call]() {
			continue
		}
		if calls[m.Name] == nil != slices.Contains(unjudged, m.Name) {
			t.Errorf("%s is to be either judged by a row here or listed in unjudged", m.Name)
		}
	}
	for name, call := range calls {
		if err := call(ctx, c.refusing(1)); !isStale(err) {
			t.Errorf("a stale %s: %v, want StaleChannel", name, err)
		}
	}
	ref := c.open.Ref
	for name, err := range map[string]error{
		"Read":   errOf(c.Read(ctx, c.refusing(1), ref, -1, nil)),
		"Commit": errOf(c.Commit(ctx, c.refusing(1), ref, -1, 0)),
		"Seek":   func() error { _, _, err := c.Seek(ctx, c.refusing(1), ref, 0, vfs.SeekData, -1); return err }(),
		"Clone":  errOf(c.Clone(ctx, c.refusing(1), vfs.CopyArgs{Src: ref, Dst: ref})),
	} {
		if !isStale(err) {
			t.Errorf("a stale %s of a range that is none: %v, want StaleChannel, as the sequence is judged first", name, err)
		}
	}
	c.holds(t, "new...")
	if f, err := c.GetAttr(ctx, c.pc, c.open.Ref.Handle); err != nil || f.Size != int64(len("new...")) {
		t.Errorf("after the stale calls the file is %d bytes, %v; want %d", f.Size, err, len("new..."))
	}
	for _, name := range []string{"GetAttr", "Read"} {
		if err := calls[name](ctx, c.at(1)); err != nil {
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

// A call admitted and then refused, for a range that is none or by what its file
// is, no longer counts against its share. Catches a refusal that returns with the
// call still counted, so the share never drains.
func TestARefusedRangeLeavesItsShare(t *testing.T) {
	c := newChannel(t)
	ctx := t.Context()
	ref, root := c.open.Ref, vfs.Anonymous(c.fs.Root)
	for name, got := range map[string]struct{ err, want error }{
		"Read":                {errOf(c.Read(ctx, c.at(1), ref, -1, nil)), vfs.ErrInvalid},
		"Write":               {errOf(c.Write(ctx, c.refusing(1), ref, -1, nil, vfs.Unstable)), vfs.ErrInvalid},
		"Deallocate":          {errOf(c.Deallocate(ctx, c.refusing(1), ref, 0, -1)), vfs.ErrInvalid},
		"Commit":              {errOf(c.Commit(ctx, c.at(1), ref, -1, 0)), vfs.ErrInvalid},
		"Read of a directory": {errOf(c.Read(ctx, c.pc, root, 0, make([]byte, 1))), vfs.ErrIsDir},
	} {
		if !errors.Is(got.err, got.want) {
			t.Errorf("a refused %s: %v, want %v", name, got.err, got.want)
		}
	}
	within, cancel := context.WithTimeout(ctx, backstop)
	defer cancel()
	if err := c.JoinShare(within, c.share); err != nil {
		t.Errorf("a refused call is still counted against its share: %v", err)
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
	if err := c.close(ctx, c.refusing(seq)); err != nil {
		t.Errorf("a close under the open's own sequence: %v", err)
	}
	if err := calls["GetAttr"](ctx, c.at(seq)); !errors.Is(err, &vfs.StateError{Kind: vfs.StateBadState}) {
		t.Errorf("a call that names a closed open: %v, want BadState", err)
	}
}

// V49: a call held behind a clone is in flight while it waits, so a replay under a
// newer sequence is refused until it returns, and it is judged once, so that replay
// doesn't refuse it. Catches a call counted for each attempt alone, beside which the
// replay runs.
func TestACallHeldBehindACloneStaysCounted(t *testing.T) {
	for name, meets := range map[string]contenttest.Op{
		"Read": contenttest.OpRead, "Write": contenttest.OpWrite, "SetAttr": contenttest.OpTruncate, "Deallocate": contenttest.OpDeallocate,
		"Seek": contenttest.OpAllocation, "Copy": contenttest.OpCopy, "Clone": contenttest.OpClone,
	} {
		t.Run(name, func(t *testing.T) {
			c := newChannel(t)
			c.must(t, c.write(t.Context(), c.pc, "first"))
			c.failOnce(meets, &vfs.Delay{Cause: vfs.DelayClone})
			var meanwhile error
			held := vfs.WithWaitGate(vfs.WithHold(t.Context(), time.Minute), func() (func(), bool) {
				meanwhile = c.write(t.Context(), c.replay(2), "again")
				return func() {}, true
			})
			if err := c.calls()[name](held, c.refusing(1)); err != nil {
				t.Errorf("the call once the clone ended: %v", err)
			}
			if !isStale(meanwhile) {
				t.Errorf("a replay while it waited: %v, want StaleChannel", meanwhile)
			}
			if err := c.write(t.Context(), c.replay(2), "again"); err != nil {
				t.Errorf("the replay once it returned: %v", err)
			}
			c.holds(t, "again")
		})
	}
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

// guest is a client signed in as no one, whom each share takes for its own Anonymous:
// p, on s's share.
func (s *attrs) guest(t *testing.T, p entity.Principal) vfs.Call {
	t.Helper()
	s.must(t, errOf(s.cp.PutExportPolicy(t.Context(), entity.ExportPolicy{Share: s.share, Anonymous: p}, policyVersion(t, s.cp, s.share))))
	info := smb("node 1, epoch 1, session 1", 0)
	info.Recovery = entity.RecoverNever
	c, _ := s.connected(t, smbCall(vfs.Call{Identity: vfs.Identity{Proof: vfs.ProofNone, Client: inLab}, Session: vfs.SessionRef{ID: 1}}), info)
	return c
}

// opensAs is c's open of h, and c's calls through it under seq, each a WRITE's, a
// SET_INFO's or an IOCTL's.
func (s *attrs) opensAs(t *testing.T, c vfs.Call, h vfs.Handle, access vfs.Access) (vfs.OpenRef, func(seq uint16) vfs.Call) {
	t.Helper()
	c.Channel.Seq = 1
	res, err := s.Open(t.Context(), c, vfs.OpenRequest{H: h, Disposition: vfs.OpenExisting, Access: access})
	s.must(t, err)
	return res.Ref, func(seq uint16) vfs.Call {
		v := c
		v.Channel = vfs.ChannelCheck{Open: res.Ref.Open, Seq: seq, Refuse: true}
		return v
	}
}

// A guest ends its watch through the open it was set by: the call names no share, and
// the guest is the principal the watch's share opened the directory as. Catches the
// guest judged as no share's principal, whose the open isn't.
func TestAGuestEndsItsWatchThroughItsOpen(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	guest := s.guest(t, s.alice.Principal)
	_, through := s.opensAs(t, guest, s.fs.Root, entity.ListDirectory)
	w, err := s.Watch(ctx, through(1), vfs.WatchSpec{Dir: s.fs.Root, Filter: ^vfs.ChangeMask(0)})
	s.must(t, err)
	if err := s.Unwatch(ctx, through(0), w); !isStale(err) {
		t.Errorf("a stale Unwatch: %v, want StaleChannel", err)
	}
	if err := s.Unwatch(ctx, through(1), w); err != nil {
		t.Errorf("the guest's Unwatch through its own open: %v", err)
	}
}

// A copy is judged by its destination's channel, as the caller the destination's share
// admits and once it has: a guest copies between two shares that take it for different
// principals, and a copy the destination's share refuses moves no sequence. Catches the
// check made as the source's caller, or before the destination's admission.
func TestACopyIsJudgedAtItsDestination(t *testing.T) {
	s := newAttrs(t)
	ctx := t.Context()
	guest := s.guest(t, s.alice.Principal)
	policy := entity.ExportPolicy{Anonymous: s.bob.Principal}
	first, _, err := s.cp.Share(ctx, s.share)
	s.must(t, err)
	other, root := s.mountShare(t, entity.Share{Name: "other", Path: "/other", Namespaces: first.Namespaces}, policy)
	s.must(t, errOf(s.cp.SetGrant(ctx, entity.ShareGrant{Share: other, Principal: s.bob.Principal, Access: entity.AccessReadWrite}, 0)))
	admin := proven(s.fs.Admin.Principal, inLab)
	src := s.file(t, "f", s.alice.Principal, 0o600)
	s.must(t, errOf(s.Write(ctx, admin, vfs.Anonymous(src), 0, []byte("copied"), vfs.Unstable)))
	made, err := s.Create(ctx, admin, root, []byte("g"), vfs.CreateArgs{Kind: vfs.CreateRegular, Attrs: entity.Attrs{}.WithMode(0o666)})
	s.must(t, err)
	from, _ := s.opensAs(t, guest, src, vfs.ReadData)
	to, through := s.opensAs(t, guest, made.Handle, vfs.ReadData|vfs.WriteData)
	copies := func(v vfs.Call) error {
		return errOf(s.Copy(ctx, v, vfs.CopyArgs{Src: from, Dst: to, Extents: []vfs.Extent{{Len: 6}}}))
	}

	policy.Share, policy.MinProof = other, entity.ProofTicket
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, policy, policyVersion(t, s.cp, other))))
	if err := copies(through(2)); !errors.Is(err, vfs.ErrWrongSecurity) {
		t.Errorf("a copy into a share that asks for a ticket: %v, want ErrWrongSecurity", err)
	}
	policy.MinProof = entity.ProofNone
	s.must(t, errOf(s.cp.PutExportPolicy(ctx, policy, policyVersion(t, s.cp, other))))
	if err := copies(through(1)); err != nil {
		t.Errorf("a guest's copy between two shares, after one the destination's share refused: %v", err)
	}
	if err := copies(through(0)); !isStale(err) {
		t.Errorf("a stale copy: %v, want StaleChannel", err)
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
