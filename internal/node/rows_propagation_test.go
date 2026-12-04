package node_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/internal/prof"
	"github.com/cubbit/dittofs/pkg/identity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/kvtest"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
	"github.com/cubbit/dittofs/pkg/settings"
	"github.com/cubbit/dittofs/pkg/sim"
)

// netbiosPath is the installation's netbios setting through the API, a live
// key of a real component, the only kind a propagation row can observe
// running.
const netbiosPath = "/api/v1/settings/" + identity.NetBIOSNameSetting

// putAnswer is the API's answer to the goroutine's write, moved to the test,
// which may be the only one to fail it.
type putAnswer struct {
	r   authReply
	err error
}

// §5 propagation. A live setting written through the API runs in its
// component within 5 s of its commit, on a store that offers no watch, so
// the change returns through the poll alone: the answer's wake is held by
// the awaited hook, and the clock alone turns the passes that carry the
// change to the component.
// Catches a node that stops polling and runs the committed change's old
// value forever.
func TestRowLiveSettingThroughTheApiRunsInItsComponent(t *testing.T) {
	prof.Watch(t, prof.Options{})

	called, release := make(chan struct{}, 1), make(chan struct{})

	var held atomic.Bool
	// Closed on every exit, so a hook that runs after the row failed returns too.
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()

	var armed *passes

	w := newWiredThen(t, false, nil, func(h *nodetest.Harness) {
		armed = armWaits(h)
		h.Node().OnAwaited(func() {
			if held.CompareAndSwap(false, true) {
				called <- struct{}{}
			}

			<-release
		})
	})
	waitsSettled(t, armed)

	// The operator and viewer sign-ins write to the store after start, so the
	// node begins behind on settings and principals: the poll that carries
	// the write must not be able to apply on that old lag, or the row proves
	// nothing about its own change. The turns are bounded, so a node that
	// never polls dies on the assertion below, not on a helper's wait. After
	// each turn the row also waits for every pass the loop has begun to end
	// and the next wait to be set, as a turn alone gives up after a second of
	// real time, which a stalled host can use up inside one pass.
	for range 10 {
		if covers(w.h.Node().Positions(), counters(t, w.h)) {
			break
		}

		turn(w.h)
		waitsSettled(t, armed)
	}

	// Claims is left out, as covers leaves it out.
	if p, c := w.h.Node().Positions(), counters(t, w.h); p.Settings != c.Settings ||
		p.ShareList != c.ShareList || p.Principals != c.Principals {
		t.Fatalf("the positions before the write: got %+v, want the store's counters %+v", p, c)
	}

	waitsSettled(t, armed)

	name, err := w.h.Node().ComputerName()
	if err != nil || name != "DITTOFS" {
		t.Fatalf("the component's name before the change: got %q, %v; want DITTOFS", name, err)
	}

	before := w.h.Node().Positions().Settings

	ctx := t.Context()
	answers := make(chan putAnswer, 1)

	go func() {
		cur, err := w.try(ctx, http.MethodGet, netbiosPath, w.admin.token, nil)
		if err != nil {
			answers <- putAnswer{err: err}
			return
		}

		cond := []string{"If-None-Match", "*"}
		if cur.status == http.StatusOK {
			cond = []string{"If-Match", cur.header.Get("ETag")}
		}

		r, err := w.try(
			ctx,
			http.MethodPut,
			netbiosPath,
			w.admin.token,
			json.RawMessage(`{"spec":{"value":"PROPAGATED"}}`),
			append(cond, idemKey()...)...)
		answers <- putAnswer{r: r, err: err}
	}()

	select {
	case <-called:
	case a := <-answers:
		t.Fatalf(
			"the write answered %d %s, %v before its wait for the node began",
			a.r.status,
			a.r.body,
			a.err,
		)
	case <-time.After(10 * time.Second):
		t.Fatal("the write's wait for the node never started within 10 s")
	}

	name, err = w.h.Node().ComputerName()
	if err != nil || name != "DITTOFS" {
		t.Fatalf(
			"the component's name with the change committed and its wake held: got %q, %v; "+
				"want DITTOFS, the change not yet run",
			name,
			err,
		)
	}

	if got := w.h.Node().Positions().Settings; got != before {
		t.Fatalf(
			"the settings position with the change committed and its wake held: got %d, want %d, "+
				"the one read before the write, no turn between them",
			got,
			before,
		)
	}

	for range 5 {
		turn(w.h)
		waitsSettled(t, armed)

		name, err = w.h.Node().ComputerName()
		if err != nil {
			t.Fatalf("read the component's name: %v", err)
		}

		if name == "PROPAGATED" {
			break
		}
	}

	if name != "PROPAGATED" {
		t.Fatalf(
			"5 s of turns after the commit the component's name: got %q; want PROPAGATED, "+
				"the change must run within 5 s of its commit",
			name,
		)
	}

	releaseOnce()

	var a putAnswer

	select {
	case a = <-answers:
	case <-time.After(10 * time.Second):
		t.Fatal("the write never answered within 10 s of its wait's release")
	}

	if a.err != nil || a.r.status != http.StatusOK {
		t.Fatalf(
			"the write through the API: %v, answered %d %s; want 200, the answer carries the "+
				"commit's own result whatever its wait returned",
			a.err,
			a.r.status,
			a.r.body,
		)
	}

	w.appliedReaches(t, netbiosPath, apiv1.Applied{Nodes: 1, Of: 1})
}

// §5 propagation with §8's condition. A node held inside its read of the
// settings rows still says where it stands: config_generation_behind is
// raised once the position has been behind for longer than the 5 s
// propagation bound, counting from the first read past the write, and it
// clears when the read returns and the change runs.
// Catches a condition that stays silent over stale data, a "healthy" node
// serving values the whole installation left behind.
func TestRowBehindIsRaisedOverFrozenReads(t *testing.T) {
	h, f := faulted(t)
	ch := watchStatus(h)
	started(t, h)
	awaitTurn(t, ch)
	caughtUp(t, h)
	drain(ch)

	held := sim.NewTestClock(time.Unix(0, 0))
	setFault(t, f, held, sim.Rule{
		Op:     kvtest.OpScan,
		Key:    settingsScan,
		Count:  1,
		Action: sim.FaultAction{Delay: time.Hour},
	})
	// The scan stays held on that clock whatever ends the test, so a failed
	// assertion must still let the harness stop: Cleanup runs registered last
	// first, so this feeds the clock before the Stop started registered.
	t.Cleanup(func() { held.Advance(time.Hour) })

	gen := putRowGen(t, h, installationScope, identity.NetBIOSNameSetting, []byte(`"HELD"`))
	h.Node().Wake()
	wait(t, "the settings walk held in its scan", func() bool { return held.Pending() == 1 })

	for lag := 1.0; lag <= 6; lag++ {
		tr := nextTurn(t, h, ch)
		if got := series(t, h, "dittofs_config_generation_lag_seconds", "settings"); got != lag {
			t.Fatalf("%v s past the read: the settings lag reported %v, want %v", lag, got, lag)
		}

		if raised := behind(t, tr.s, "settings"); raised != (lag > 5) {
			t.Fatalf(
				"config_generation_behind of settings at a lag of %v s: raised %v; "+
					"want raised only past 5 s (conditions %+v)",
				lag,
				raised,
				conditionsOf(t, tr.s),
			)
		}
	}

	s := readStatus(t, h)

	want := []storedCondition{
		{
			Name:    "config_generation_behind",
			Scope:   "node",
			ID:      fmt.Sprintf("%x", h.NodeID()),
			Subject: "settings",
		},
	}
	if got := conditionsOf(t, s); !slices.Equal(got, want) {
		t.Fatalf(
			"conditions read back with the reads held: got %+v; want config_generation_behind "+
				"alone, naming the node's settings counter",
			got,
		)
	}

	if name, err := h.Node().ComputerName(); err != nil || name != "DITTOFS" {
		t.Fatalf(
			"the component's name with its reads held: got %q, %v; "+
				"want DITTOFS, the change never read",
			name,
			err,
		)
	}

	held.Advance(time.Hour)
	caughtUp(t, h)

	tr := turnAt(
		t,
		h,
		ch,
		"the cleared condition",
		func(tr statusTurn) bool { return tr.wrote && tr.s.Settings == gen },
	)
	if behind(t, tr.s, "settings") {
		t.Errorf(
			"conditions once the reads returned: got %+v; want config_generation_behind cleared",
			conditionsOf(t, tr.s),
		)
	}

	if got := conditionsOf(t, readStatus(t, h)); len(got) != 0 {
		t.Errorf("conditions read back once the reads returned: got %+v; want none", got)
	}

	if got := series(t, h, "dittofs_config_generation_lag_seconds", "settings"); got != 0 {
		t.Errorf("the settings lag once the reads returned: got %v; want 0", got)
	}

	if name, err := h.Node().ComputerName(); err != nil || name != "HELD" {
		t.Errorf(
			"the component's name once the reads returned and the change ran: got %q, %v; "+
				"want HELD",
			name,
			err,
		)
	}
}

// §5.5 dead node. No start raises an active version: after initialisation and
// three restarts the store's actives stay what initialisation wrote, and so
// does its format as read before each restart's start (the format is cached
// when the store opens, so the last start's own is not read). The registry
// reports the same series, and the last restart still serves.
func TestRowNoStartRaisesAnActiveVersion(t *testing.T) {
	h := nodetest.New(t, nodetest.Watch())

	// What initialisation wrote is this row's reference: each start must leave
	// exactly it in place, whatever format the binary's registered versions
	// make it.
	initFormat := h.Store().Format()

	in, err := h.Store().Installation(t.Context())
	if err != nil {
		t.Fatalf("read the installation: %v", err)
	}

	initActive := maps.Clone(in.Active)

	started(t, h)

	for restart := range 3 {
		h.Restart(t)
		started(t, h)

		if got := h.Store().Format(); got != initFormat {
			t.Fatalf(
				"the store format before restart %d's start: got %d, want %d, the one initialisation wrote",
				restart+1,
				got,
				initFormat,
			)
		}

		in, err := h.Store().Installation(t.Context())
		if err != nil {
			t.Fatalf("read the installation after restart %d: %v", restart+1, err)
		}

		if !maps.Equal(in.Active, initActive) {
			t.Fatalf(
				"the installation's actives after restart %d: got %v; want %v, "+
					"the ones initialisation wrote, every start raises none",
				restart+1,
				in.Active,
				initActive,
			)
		}

		// A format with no entry reads as its first version (RFC 13 §5.5).
		want := map[string]float64{}
		for f := range settings.Versions() {
			want[f.String()] = float64(f.FirstVersion())
		}

		for f, v := range initActive {
			want[f.String()] = float64(v)
		}
		// Last, as register sets it: the store's format overwrites an active.
		want["store"] = float64(initFormat)

		gauges := formatGauges(t, h.Metrics(), "format_active_version")
		if !maps.Equal(gauges, want) {
			t.Fatalf(
				"format_active_version after restart %d: got %v; want %v, "+
					"the store's format, the other formats at their first version and no raise",
				restart+1,
				gauges,
				want,
			)
		}
	}

	api, _ := h.Node().Addrs()
	if got := get(t, api, "/health/ready"); got != (answer{http.StatusOK, "ready"}) {
		t.Errorf(
			"readiness after the last restart: got %d %q; want 200 ready, the node serves",
			got.status,
			got.body,
		)
	}
}
