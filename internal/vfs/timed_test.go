package vfs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/openstate"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs"
	"github.com/cubbit/dittofs/pkg/vfs/vfstest"
)

// Each call through the Service the node hands adapters is observed in
// vfs_op_seconds under its operation, the context's protocol label and its
// outcome, for the time the filesystem's clock moved while it ran: a GetAttr
// over NFSv3 whose admission takes 30ms lands in the 50ms bucket and not the
// 25ms one, a Lookup of a missing name with no label is an error under none,
// a chmod under another client's lease is a delay, and a series no call
// reached is not exported.
func TestEachCallIsTimedByOpProtocolAndOutcome(t *testing.T) {
	reg := prometheus.NewRegistry()
	clock := sim.NewTestClock(time.Unix(0, 0))
	s := startShares(t, newFixtureOf(t, Deps{Metrics: reg, Clock: clock}), nil)
	svc := s.Timed()
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)

	const took = 30 * time.Millisecond
	s.beforeShareRead = func() { clock.Advance(took) }
	if _, err := svc.GetAttr(vfs.WithProtocol(ctx, vfs.ProtocolNFSv3), admin, s.fs.Root); err != nil {
		t.Fatalf("GetAttr of the root: %v", err)
	}
	s.beforeShareRead = nil
	if _, _, err := svc.Lookup(ctx, admin, s.fs.Root, []byte("missing")); err == nil {
		t.Fatal("Lookup of a missing name answered no error")
	}

	h, _ := s.fs.Create(t, s.fs.Admin, s.fs.Root, "leased", metadata.Regular(0o644))
	f, err := s.fs.Store.Files().Get(ctx, s.fs.Admin, h)
	s.must(t, err)
	c := openstate.Client{ClientRecord: entity.ClientRecord{Protocol: entity.ProtocolSMB, Name: []byte("c"), Boot: [8]byte{1}, Recovery: entity.RecoverReconnect}}
	id, _, err := s.tab.Clients().Connect(ctx, c, nil)
	s.must(t, err)
	who := openstate.Caller{Client: id, Principal: s.fs.Admin.Principal, Caps: vfs.SMBCaps}
	res, err := s.tab.Opens().Open(ctx, who, keyOf(f), openstate.OpenRequest{Access: entity.ReadData | entity.WriteData, Want: openstate.GrantRead | openstate.GrantWrite, Lease: openstate.LeaseKey{1}})
	s.must(t, err)
	if res.Grant == nil {
		t.Fatal("open state offered no lease to recall")
	}
	if _, err := svc.SetAttr(ctx, admin, vfs.Target{H: h}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o600)}); !errors.Is(err, vfs.ErrDelay) {
		t.Fatalf("a chmod under another client's lease: %v, want ErrDelay", err)
	}

	for _, c := range []struct {
		op, protocol, outcome string
		le                    float64 // the lowest bucket holding the call
	}{
		{"get_attr", "nfs3", "ok", 0.05},
		{"lookup", "none", "error", 0.0001},
		{"set_attr", "none", "delay", 0.0001},
	} {
		h := opSeconds(t, reg, c.op, c.protocol, c.outcome)
		if h == nil {
			t.Errorf("vfs_op_seconds{op=%q,protocol=%q,outcome=%q}: no series", c.op, c.protocol, c.outcome)
			continue
		}
		if h.GetSampleCount() != 1 {
			t.Errorf("vfs_op_seconds{op=%q} count = %d, want 1", c.op, h.GetSampleCount())
		}
		for _, b := range h.GetBucket() {
			want := uint64(0)
			if b.GetUpperBound() >= c.le {
				want = 1
			}
			if b.GetCumulativeCount() != want {
				t.Errorf("vfs_op_seconds{op=%q} bucket le=%g holds %d, want %d", c.op, b.GetUpperBound(), b.GetCumulativeCount(), want)
			}
		}
	}
	// Each series is resolved on first use, so one no call reached is not
	// exported at all.
	if h := opSeconds(t, reg, "get_attr", "smb", "ok"); h != nil {
		t.Errorf("vfs_op_seconds{op=get_attr,protocol=smb,outcome=ok} is exported with no SMB call, want no series")
	}
	if h := opSeconds(t, reg, "get_attr", "nfs3", "ok"); h != nil && h.GetSampleSum() != took.Seconds() {
		t.Errorf("vfs_op_seconds{op=\"get_attr\"} sum = %g, want %g", h.GetSampleSum(), took.Seconds())
	}
}

// opSeconds is reg's vfs_op_seconds histogram with these labels, nil if it
// has none.
func opSeconds(t *testing.T, reg *prometheus.Registry, op, protocol, outcome string) *dto.Histogram {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"op": op, "protocol": protocol, "outcome": outcome}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_vfs_op_seconds" {
			continue
		}
	metric:
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if want[l.GetName()] != l.GetValue() {
					continue metric
				}
			}
			return m.GetHistogram()
		}
	}
	return nil
}

// opSeries names one vfs_op_seconds series by its labels.
type opSeries struct{ op, protocol, outcome string }

// opCounts is how many calls each of reg's vfs_op_seconds series counted.
func opCounts(t *testing.T, reg *prometheus.Registry) map[opSeries]uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	counts := map[opSeries]uint64{}
	for _, mf := range mfs {
		if mf.GetName() != "dittofs_vfs_op_seconds" {
			continue
		}
		for _, m := range mf.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			counts[opSeries{l["op"], l["protocol"], l["outcome"]}] = m.GetHistogram().GetSampleCount()
		}
	}
	return counts
}

// Every Service method is timed under its own operation: one call of each
// through Timed, against a serving filesystem with the context labelled
// NFSv4, adds one call to its operation's series for the outcome it answered
// and moves no other series. A call the filesystem refuses, where success
// would need more than this fixture holds, still proves its label. The rows
// are checked against Service's method set, so a method added to Service
// without a row fails here.
func TestEveryMethodIsTimedUnderItsOwnOp(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := startShares(t, newFixtureOf(t, Deps{Metrics: reg}), nil)
	svc := s.Timed()
	ctx := vfs.WithProtocol(t.Context(), vfs.ProtocolNFSv4)
	admin := proven(s.fs.Admin.Principal, inLab)
	root := s.fs.Root

	// What the rows act on is made beforehand and untimed, a file or client
	// of its own for each row that ends or changes one, so no row depends on
	// another having run.
	file := func(name string, nf metadata.NewFile) vfs.Handle {
		h, _ := s.fs.Create(t, s.fs.Admin, root, name, nf)
		return h
	}
	f, content, dst := file("f", metadata.Regular(0o666)), file("content", metadata.Regular(0o666)), file("dst", metadata.Regular(0o666))
	opened, locked := file("opened", metadata.Regular(0o666)), file("locked", metadata.Regular(0o666))
	file("unlinked", metadata.Regular(0o666))
	file("renamed", metadata.Regular(0o666))
	file("removed", metadata.Dir(0o755))
	_, err := s.Write(ctx, admin, vfs.Anonymous(content), 0, []byte("data"), vfs.Unstable)
	s.must(t, err)
	_, err = s.SetXattr(ctx, admin, vfs.Target{H: f}, entity.Xattr{Name: []byte("user.removed"), Value: []byte("v")}, vfs.XattrEither)
	s.must(t, err)
	copied := vfs.CopyArgs{Src: vfs.Anonymous(content), Dst: vfs.Anonymous(dst), Extents: []vfs.Extent{{Len: 1}}}

	s.user(t, "alice", "1000", s.share, entity.AccessReadWrite)
	v40 := s.nfs41(t, "v40", 1000, 0) // on no session, as NFSv4.0
	destroyed := s.nfs41(t, "destroyed", 1000, 0)
	pc, _ := s.connected(t, signedIn(s.fs.Admin.Principal, 1), smb("pc", 1))
	gone, _ := s.connected(t, signedIn(s.fs.Admin.Principal, 2), smb("gone", 1))
	host, _ := s.connected(t, admin, nlmHost("host", 1))

	open := func(c vfs.Call, req vfs.OpenRequest) vfs.OpenRef {
		r, err := s.Open(ctx, c, req)
		s.must(t, err)
		return r.Ref
	}
	rw := vfs.OpenRequest{H: opened, Disposition: vfs.OpenExisting, Access: entity.ReadData | entity.WriteData}
	downgraded, closed := open(pc, rw), open(pc, rw)
	numbered := rw
	numbered.Owner, numbered.Seqs = vfs.LockOwner{Client: v40.Client, Name: []byte("oo")}, seqAt(1)
	unconfirmed := open(v40, numbered)

	// The host holds a lock throughout, as a host left holding nothing is
	// ended.
	owner := func(name string) vfs.LockOwner { return vfs.LockOwner{Client: host.Client, Name: []byte(name)} }
	for i, name := range []string{"held", "unlocked"} {
		_, err := s.Lock(ctx, host, vfs.Anonymous(locked), vfs.LockReq{Owner: owner(name), Ranges: span(uint64(i), 1, true)})
		s.must(t, err)
	}
	w, err := s.Watch(ctx, pc, vfs.WatchSpec{Dir: root, Filter: vfs.ChangeAddEntry})
	s.must(t, err)

	rows := []struct {
		op      vfs.Op
		outcome string
		call    func() error
	}{
		{vfs.OpPropose, "ok", func() error {
			_, err := svc.Propose(ctx, admin, vfs.ClientInfo{Protocol: vfs.ProtocolNFSv4, Name: []byte("proposed"), Boot: [8]byte{1}, Recovery: vfs.RecoverStatus})
			return err
		}},
		{vfs.OpConnect, "ok", func() error {
			_, _, err := svc.Connect(ctx, signedIn(s.fs.Admin.Principal, 3), smb("connected", 1), &vfstest.Callbacks{})
			return err
		}},
		{vfs.OpAddSession, "ok", func() error { _, err := svc.AddSession(ctx, pc, pc.Client, nil, []byte("next")); return err }},
		{vfs.OpRecord, "ok", func() error { _, err := svc.Record(ctx, v40, v40.Client); return err }},
		{vfs.OpClientByName, "ok", func() error {
			_, _, _, err := svc.ClientByName(ctx, v40, vfs.ProtocolNFSv4, []byte("v40"))
			return err
		}},
		{vfs.OpOwns, "ok", func() error { _, err := svc.Owns(ctx, v40, v40.Client); return err }},
		{vfs.OpChannelDown, "ok", func() error { return svc.ChannelDown(ctx, v40, v40.Client) }},
		{vfs.OpRenew, "ok", func() error { _, err := svc.Renew(ctx, v40, v40.Client); return err }},
		{vfs.OpDisconnect, "ok", func() error {
			_, err := svc.Disconnect(ctx, gone, gone.Client, gone.Session, vfs.SessionEnd{})
			return err
		}},
		{vfs.OpDestroy, "ok", func() error { return svc.Destroy(ctx, destroyed, destroyed.Client) }},
		{vfs.OpReclaimComplete, "ok", func() error { return svc.ReclaimComplete(ctx, v40, v40.Client, nil) }},
		// The zero reference names no state.
		{vfs.OpFreeState, "error", func() error { return svc.FreeState(ctx, v40, v40.Client, vfs.StateRef{}) }},
		// Its answers are per reference: once it returns, the call is ok.
		{vfs.OpTestState, "ok", func() error { svc.TestState(ctx, v40, v40.Client, []vfs.StateRef{{}}); return nil }},
		{vfs.OpReleaseLockOwner, "ok", func() error {
			return svc.ReleaseLockOwner(ctx, v40, v40.Client, vfs.LockOwner{Client: v40.Client, Name: []byte("lo")})
		}},
		{vfs.OpHostRestarted, "ok", func() error { return svc.HostRestarted(ctx, admin, []byte("rebooted"), 2) }},
		{vfs.OpNoticeCallbacks, "ok", func() error { return svc.NoticeCallbacks(ctx, &vfstest.Callbacks{}) }},

		{vfs.OpLookup, "ok", func() error { _, _, err := svc.Lookup(ctx, admin, root, []byte("f")); return err }},
		{vfs.OpReadDir, "ok", func() error {
			_, err := svc.ReadDir(ctx, admin, root, 0, 16, vfs.EntryHandle|vfs.EntryFile)
			return err
		}},
		{vfs.OpCreate, "ok", func() error {
			_, err := svc.Create(ctx, admin, root, []byte("created"), vfs.CreateArgs{Kind: vfs.CreateRegular})
			return err
		}},
		{vfs.OpLink, "ok", func() error { _, err := svc.Link(ctx, admin, root, []byte("linked"), f); return err }},
		{vfs.OpUnlink, "ok", func() error { _, err := svc.Unlink(ctx, admin, vfs.Target{H: root}, []byte("unlinked")); return err }},
		{vfs.OpRmdir, "ok", func() error { _, err := svc.Rmdir(ctx, admin, vfs.Target{H: root}, []byte("removed")); return err }},
		{vfs.OpRename, "ok", func() error {
			_, err := svc.Rename(ctx, admin, vfs.Target{H: root}, []byte("renamed"), root, []byte("renamed again"), false)
			return err
		}},

		{vfs.OpGetAttr, "ok", func() error { _, err := svc.GetAttr(ctx, admin, f); return err }},
		{vfs.OpSetAttr, "ok", func() error {
			_, err := svc.SetAttr(ctx, admin, vfs.Target{H: f}, vfs.AttrChange{Attrs: entity.Attrs{}.WithMode(0o644)})
			return err
		}},
		{vfs.OpGetACL, "ok", func() error { _, err := svc.GetACL(ctx, admin, f, vfs.ACLAccess); return err }},
		{vfs.OpSetACL, "ok", func() error {
			_, err := svc.SetACL(ctx, admin, vfs.Target{H: f}, entity.ACLFromMode(0o644, false))
			return err
		}},
		{vfs.OpXattrs, "ok", func() error { _, err := svc.Xattrs(ctx, admin, f); return err }},
		{vfs.OpSetXattr, "ok", func() error {
			_, err := svc.SetXattr(ctx, admin, vfs.Target{H: f}, entity.Xattr{Name: []byte("user.set"), Value: []byte("v")}, vfs.XattrEither)
			return err
		}},
		{vfs.OpRemoveXattr, "ok", func() error {
			_, err := svc.RemoveXattr(ctx, admin, vfs.Target{H: f}, []byte("user.removed"))
			return err
		}},
		{vfs.OpStreams, "ok", func() error { _, err := svc.Streams(ctx, admin, f); return err }},
		{vfs.OpAccess, "ok", func() error { _, err := svc.Access(ctx, admin, f, nil, entity.ReadData); return err }},

		{vfs.OpOpen, "ok", func() error { _, err := svc.Open(ctx, pc, rw); return err }},
		{vfs.OpDowngrade, "ok", func() error {
			_, err := svc.Downgrade(ctx, pc, downgraded, vfs.Seqs{}, entity.ReadData|entity.WriteData, 0)
			return err
		}},
		{vfs.OpConfirmOpen, "ok", func() error { _, err := svc.ConfirmOpen(ctx, v40, unconfirmed, seqAt(2)); return err }},
		{vfs.OpClose, "ok", func() error { _, err := svc.Close(ctx, pc, closed, vfs.Seqs{}); return err }},
		{vfs.OpRefuse, "ok", func() error {
			return svc.Refuse(ctx, v40, vfs.Anonymous(root), vfs.LockOwner{Client: v40.Client, Name: []byte("refused")}, seqAt(1), vfs.RefusedInvalid)
		}},
		{vfs.OpRead, "ok", func() error {
			_, err := svc.Read(ctx, admin, vfs.Anonymous(content), 0, make([]byte, 4))
			return err
		}},
		{vfs.OpWrite, "ok", func() error {
			_, err := svc.Write(ctx, admin, vfs.Anonymous(content), 0, []byte("w"), vfs.Unstable)
			return err
		}},
		{vfs.OpCommit, "ok", func() error { _, err := svc.Commit(ctx, admin, vfs.Anonymous(content), 0, 0); return err }},
		{vfs.OpDeallocate, "ok", func() error { _, err := svc.Deallocate(ctx, admin, vfs.Anonymous(content), 3, 1); return err }},
		{vfs.OpSeek, "ok", func() error {
			_, _, err := svc.Seek(ctx, admin, vfs.Anonymous(content), 0, vfs.SeekData, 0)
			return err
		}},
		{vfs.OpCopy, "ok", func() error { _, err := svc.Copy(ctx, admin, copied); return err }},
		{vfs.OpClone, "ok", func() error { _, err := svc.Clone(ctx, admin, copied); return err }},

		{vfs.OpLock, "ok", func() error {
			_, err := svc.Lock(ctx, host, vfs.Anonymous(locked), vfs.LockReq{Owner: owner("locks"), Ranges: span(2, 1, true)})
			return err
		}},
		{vfs.OpCancelLock, "ok", func() error {
			_, err := svc.CancelLock(ctx, host, vfs.Anonymous(locked), owner("waits"), vfs.ByteRange{Offset: 3, Length: 1})
			return err
		}},
		{vfs.OpTestLock, "ok", func() error {
			_, err := svc.TestLock(ctx, host, vfs.Anonymous(locked), owner("tests"), vfs.ByteRange{Offset: 3, Length: 1}, true)
			return err
		}},
		{vfs.OpUnlock, "ok", func() error {
			_, err := svc.Unlock(ctx, host, vfs.Anonymous(locked), new(owner("unlocked")), []vfs.ByteRange{{Offset: 1, Length: 1}}, vfs.Seqs{}, nil)
			return err
		}},
		// The zero grant was never offered.
		{vfs.OpAckRecall, "error", func() error { return svc.AckRecall(ctx, pc, vfs.GrantID{}, vfs.GrantNone) }},
		{vfs.OpWatch, "ok", func() error {
			_, err := svc.Watch(ctx, pc, vfs.WatchSpec{Dir: root, Filter: vfs.ChangeAddEntry})
			return err
		}},
		{vfs.OpUnwatch, "ok", func() error { return svc.Unwatch(ctx, pc, w) }},

		{vfs.OpRoot, "ok", func() error { _, _, err := svc.Root(ctx, admin, vfs.ShareRef{Name: "data"}); return err }},
		{vfs.OpSecInfo, "ok", func() error { _, err := svc.SecInfo(ctx, admin, root, []byte("f")); return err }},
		{vfs.OpListShares, "ok", func() error { _, err := svc.ListShares(ctx, admin); return err }},
		{vfs.OpStatFS, "ok", func() error { _, err := svc.StatFS(ctx, admin, root); return err }},
		{vfs.OpQuota, "ok", func() error { _, _, err := svc.Quota(ctx, admin, root, s.fs.Admin.Principal); return err }},
		{vfs.OpSnapshots, "ok", func() error { _, err := svc.Snapshots(ctx, admin, root); return err }},
		{vfs.OpMoveTarget, "ok", func() error { _, err := svc.MoveTarget(ctx, admin, root); return err }},

		// The fixture holds no identity server, so the Principals area
		// refuses every call.
		{vfs.OpSignIn, "error", func() error { _, err := svc.SignIn(ctx, vfs.SignInStep{}); return err }},
		{vfs.OpSpell, "error", func() error { _, err := svc.Spell(ctx, s.fs.Admin.Principal, vfs.SchemeUID); return err }},
		{vfs.OpFind, "error", func() error { _, err := svc.Find(ctx, admin, vfs.Spelling{}); return err }},

		{vfs.OpLease, "ok", func() error { _, err := svc.Lease(ctx); return err }},
	}

	it := reflect.TypeFor[vfs.Service]()
	rowFor := map[string]bool{}
	for _, r := range rows {
		if _, ok := it.MethodByName(r.op.String()); !ok || rowFor[r.op.String()] {
			t.Errorf("the row for %s names no Service method, or one another row names", r.op)
		}
		rowFor[r.op.String()] = true
	}
	for i := range it.NumMethod() {
		if m := it.Method(i).Name; !rowFor[m] {
			t.Errorf("Service method %s has no row calling it through Timed", m)
		}
	}

	for _, r := range rows {
		want := opSeries{r.op.Label(), "nfs4", r.outcome}
		before := opCounts(t, reg)
		err := r.call()
		moved := map[opSeries]uint64{}
		for k, n := range opCounts(t, reg) {
			if n != before[k] {
				moved[k] = n - before[k]
			}
		}
		if len(moved) != 1 || moved[want] != 1 {
			t.Errorf("%s answered %v and moved %v, want one call in %v alone", r.op, err, moved, want)
		}
	}
}

// The table holds a cell for every protocol kind: the kind past its last
// slot has no label of its own, so a kind added after SMB fails here until
// protocolSlots counts it.
func TestOpTableHoldsEveryProtocol(t *testing.T) {
	if got := entity.Protocol(protocolSlots).Label(); got != "none" {
		t.Errorf("protocol kind %d is labelled %q past the table's %d slots, want none", protocolSlots, got, protocolSlots)
	}
}

// A call that panics is counted as an error, the class of the fault the
// adapter answers it, and the panic still reaches the caller: a GetAttr
// whose admission panics leaves get_attr's error series at one call and no
// ok series.
func TestACallThatPanicsIsTimedAsAnError(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := startShares(t, newFixtureOf(t, Deps{Metrics: reg}), nil)
	ctx := vfs.WithProtocol(t.Context(), vfs.ProtocolNFSv3)
	s.beforeShareRead = func() { panic("admission") }
	func() {
		defer func() {
			if r := recover(); r != "admission" {
				t.Errorf("the GetAttr's panic reached the caller as %v, want admission", r)
			}
		}()
		_, _ = s.Timed().GetAttr(ctx, proven(s.fs.Admin.Principal, inLab), s.fs.Root)
	}()
	s.beforeShareRead = nil
	if h := opSeconds(t, reg, "get_attr", "nfs3", "error"); h.GetSampleCount() != 1 {
		t.Errorf("vfs_op_seconds{op=get_attr,protocol=nfs3,outcome=error} counted %d calls for one that panicked, want 1", h.GetSampleCount())
	}
	if h := opSeconds(t, reg, "get_attr", "nfs3", "ok"); h != nil {
		t.Errorf("vfs_op_seconds{op=get_attr,protocol=nfs3,outcome=ok} counted %d calls, want no series", h.GetSampleCount())
	}
}

// lockedBuffer is a log sink the filesystem's goroutines and the test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A call the store fails is answered unavailable and logged at Error with
// the store's cause, which the adapter's status drops. Not logged: any other
// refusal, such as a missing name; a call whose context ended in the store,
// as a client's disconnect ends it; and a call a draining filesystem
// refuses, a refusal with no cause.
func TestAnUnavailableAnswerLogsItsCause(t *testing.T) {
	var logs lockedBuffer
	db := &failKV{}
	d := Deps{Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	s := startShares(t, newFixtureOver(t, d, metadatatest.NewFS(t, func(tb testing.TB) kv.KV { db.KV = memKV(tb); return db })), nil)
	svc := s.Timed()
	ctx := t.Context()
	admin := proven(s.fs.Admin.Principal, inLab)

	const cause = "the store's disk is gone"
	db.failing(func(update bool) error {
		if !update && onStack("metadata.Namespace.Lookup") {
			return errors.New(cause)
		}
		return nil
	})
	if _, _, err := svc.Lookup(ctx, admin, s.fs.Root, []byte("f")); !errors.Is(err, vfs.ErrUnavailable) {
		t.Fatalf("Lookup with the store failing = %v, want ErrUnavailable", err)
	}
	db.failing(nil)
	got := logs.String()
	if !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "op=lookup") || !strings.Contains(got, cause) {
		t.Errorf("log after a Lookup the store failed = %q, want an ERROR line naming op=lookup and %q", got, cause)
	}

	seen := logs.String()
	if _, _, err := svc.Lookup(ctx, admin, s.fs.Root, []byte("missing")); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("Lookup of a missing name = %v, want ErrNotFound", err)
	}
	if after := logs.String(); after != seen {
		t.Errorf("a missing name logged %q, want nothing", after[len(seen):])
	}

	before := logs.String()
	gone, disconnect := context.WithCancel(ctx)
	db.failing(func(update bool) error {
		if !update && onStack("metadata.Namespace.Lookup") {
			disconnect()
			return gone.Err()
		}
		return nil
	})
	if _, _, err := svc.Lookup(gone, admin, s.fs.Root, []byte("f")); err == nil {
		t.Fatal("Lookup whose context ended in the store answered no error")
	}
	db.failing(nil)
	if after := logs.String(); strings.Contains(after[len(before):], "unavailable") {
		t.Errorf("a call whose context ended in the store logged %q, want nothing", after[len(before):])
	}

	s.must(t, s.Drain(ctx))
	before = logs.String()
	if _, _, err := svc.Lookup(ctx, admin, s.fs.Root, []byte("f")); err != vfs.ErrUnavailable {
		t.Fatalf("Lookup on a drained filesystem = %v, want the bare ErrUnavailable", err)
	}
	if after := logs.String(); strings.Contains(after[len(before):], "unavailable") {
		t.Errorf("a drained filesystem's refusal logged %q, want nothing", after[len(before):])
	}
}
