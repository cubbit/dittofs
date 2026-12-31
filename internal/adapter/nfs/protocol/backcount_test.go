package protocol

import (
	"maps"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/adapter/core"
	"github.com/cubbit/dittofs/internal/adapter/nfs/wire"
	"github.com/cubbit/dittofs/pkg/adapter"
	"github.com/cubbit/dittofs/pkg/adapter/settings"
	"github.com/cubbit/dittofs/pkg/metrics"
	"github.com/cubbit/dittofs/pkg/resources"
)

const (
	expiredSeries   = "dittofs_nfs_cb_slots_retired_total deadline"
	refusedSeries   = "dittofs_nfs_cb_slots_retired_total refused"
	unhandledSeries = "dittofs_nfs_cb_unhandled_status_total"
)

// backCounts reads the back channel counters m exports, each under its name
// and its reason.
func backCounts(t *testing.T, m *metrics.Registry) map[string]float64 {
	t.Helper()

	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}

	got := map[string]float64{}

	for _, f := range families {
		if n := f.GetName(); n != "dittofs_nfs_cb_slots_retired_total" && n != unhandledSeries {
			continue
		}

		for _, s := range f.GetMetric() {
			key := f.GetName()
			for _, l := range s.GetLabel() {
				key += " " + l.GetValue()
			}

			got[key] = s.GetCounter().GetValue()
		}
	}

	return got
}

// servedBack is the two-slot back channel of a session whose protocol a server
// recording on m serves.
func servedBack(t *testing.T, m *metrics.Registry, clk Clock) *BackChannel {
	t.Helper()

	budgets := &resources.Budgets{
		Connection: resources.NewBudget("served-back", 8<<20),
		Conns:      resources.NewConnLimit(1),
	}
	s := NewSessions(budgets, clk, &ramp{})

	p := New(Tables{}, budgets, s, clk)
	if _, err := core.NewServer(adapter.Deps{Budgets: budgets, Metrics: m}, settings.NFS{}, core.Listener{
		Services: []string{"nfs"}, Network: "tcp", Protocol: p, Report: p.ReportTo,
	}); err != nil {
		t.Fatal(err)
	}

	return mustCreate(t, s, 1, Spec{
		Fore:     ask(1, 1<<20, 4<<10, 8),
		Back:     ask(2, 1<<20, 4<<10, 8),
		Callback: sysCallback(),
	}).Back
}

// Each slot the back channel retires and each status it does not handle is one
// count on the server's registry, under its own series, all exported at 0
// before the first (RFC 21 section 14). A second server on the registry, as an
// adapter started again is, counts on under the same series.
func TestTheServerCountsWhatABackChannelHandlesAlone(t *testing.T) {
	m := metrics.New("v", "c")
	want := map[string]float64{expiredSeries: 0, refusedSeries: 0, unhandledSeries: 0}

	check := func(after string) {
		t.Helper()

		if got := backCounts(t, m); !maps.Equal(got, want) {
			t.Fatalf("after %s the counters are %v, want %v", after, got, want)
		}
	}

	for _, start := range []string{"the first start", "a second start"} {
		clk := &fakeClock{}
		b := servedBack(t, m, clk)
		check(start)

		c, _, xid := sent(t, b)
		if !b.Reply(c, answered(t, b, xid, 0, wire.NFS4ErrServerFault, 0)) {
			t.Fatalf("Reply found no call under XID %d", xid)
		}

		want[unhandledSeries]++
		check(start + " and an unhandled status")

		b = servedBack(t, m, clk)
		c, _, xid = sent(t, b)
		sentSecond(t, b)

		if !b.Reply(c, answered(t, b, xid, 0, wire.NFS4ErrBadSlot, 0)) {
			t.Fatalf("Reply found no call under XID %d", xid)
		}

		want[refusedSeries]++
		check(start + " and a slot the client refused")

		clk.advance(backCallDeadline + time.Second)
		b.sweepLocked()

		want[expiredSeries]++
		check(start + " and a slot past its deadline")
	}
}
