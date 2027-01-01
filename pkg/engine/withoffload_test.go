//go:build engine_offload

package engine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/syncer"
)

// The engine's Deps and Bind with offload on. Its rows run in the offload
// suite, by name, so the default engine's suites grade as before.

// withOffload turns offload on in d over sy, with the content wiring's
// carver, chain and puts as zero values: the rows here reach no pass, so
// nothing calls them.
func withOffload(d *engine.Deps, sy syncer.Syncer) {
	d.Offload, d.Syncer = true, sy
	d.Carver, d.Chain, d.Puts = content.Carver{}, content.Chain{}, content.Puts{}
}

// New refuses each absent offload member by name with offload on, and builds
// the engine with all four absent while it is off, as a default node's Deps
// carry none of them.
func TestWithOffloadNewRefusesAnAbsentMember(t *testing.T) {
	var d engine.Deps
	enginetest.NewUnit(t, enginetest.UnitOptions{Unstarted: true, OpenState: true, Deps: []func(*engine.Deps){func(got *engine.Deps) { d = *got }}})
	sy := enginetest.NewSyncer(t)

	e, err := engine.New(d)
	if err != nil {
		t.Fatalf("New with offload off and no offload member: %v", err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })

	for _, m := range []struct {
		name  string
		clear func(*engine.Deps)
	}{
		{"Syncer", func(d *engine.Deps) { d.Syncer = nil }},
		{"Carver", func(d *engine.Deps) { d.Carver = nil }},
		{"Chain", func(d *engine.Deps) { d.Chain = nil }},
		{"Puts", func(d *engine.Deps) { d.Puts = nil }},
	} {
		on := d
		withOffload(&on, sy)
		m.clear(&on)
		if _, err := engine.New(on); err == nil || !strings.Contains(err.Error(), "Deps."+m.name+" is missing") {
			t.Errorf("New with offload on and no %s = %v, want the refusal naming Deps.%s", m.name, err, m.name)
		}
	}
}

// With offload on, a Bind that waits for the lifecycle mutex, under which the
// share table is swapped, records its wait in the share_table series, timed
// by the engine's clock; a Bind that takes it at once records nothing.
func TestWithOffloadBindRecordsTableWaits(t *testing.T) {
	sy := enginetest.NewSyncer(t)
	u := enginetest.NewUnit(t, enginetest.UnitOptions{Unbound: true, OpenState: true, Deps: []func(*engine.Deps){func(d *engine.Deps) { withOffload(d, sy) }}})
	ctx := t.Context()

	// The share names no store the syncer knows, so each Bind is refused at
	// its flow, after both of its takes of the mutex.
	if err := u.E.Bind(ctx, u.Share); err == nil {
		t.Fatal("Bind of a share naming no registered store succeeded")
	}
	if n := u.E.Stats().ShareTableLockWaits.Count; n != 0 {
		t.Fatalf("an uncontended Bind recorded %d share_table waits, want 0", n)
	}

	release := u.E.HoldTable()
	done := make(chan error, 1)
	go func() { done <- u.E.Bind(ctx, u.Share) }()
	deadline := time.Now().Add(time.Minute)
	for u.E.TableWaiting() == 0 {
		if time.Now().After(deadline) {
			release()
			t.Fatal("the Bind never waited for the share table's lock")
		}
		time.Sleep(time.Millisecond)
	}
	u.Clock.Advance(tableHeld)
	release()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the held Bind of a share naming no registered store succeeded")
		}
	case <-time.After(time.Minute):
		t.Fatal("the held Bind never returned once the lock was released")
	}
	if w := u.E.Stats().ShareTableLockWaits; w.Count < 1 || w.Total < tableHeld {
		t.Errorf("share_table waits: %d totalling %v; want at least one, of at least %v in all", w.Count, w.Total, tableHeld)
	}
}
