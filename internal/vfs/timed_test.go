package vfs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
