//go:build engine_offload

package engine_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/node/content"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/remote/codec"
	"github.com/cubbit/dittofs/pkg/syncer"
	"github.com/cubbit/dittofs/pkg/syncer/pool"
)

// The engine's Deps and Bind with offload on. Its rows run in the offload
// suite, by name, so the default engine's suites grade as before.

// offloadFormat is the block format version the rows' syncer sizes its
// headers by.
const offloadFormat = 1

// offloadChunks is the block format's count cap the rows' syncer sizes its
// charges by (RFC 2 P4).
const offloadChunks = 1024

// hostClock is the host's monotonic time, the syncer's clock.
type hostClock struct{ origin time.Time }

func (c hostClock) Elapsed() time.Duration { return time.Since(c.origin) }

func (c hostClock) After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}

// emptySyncer is RFC 3's syncer with no store registered, closed when the
// test ends, after the engine built over it.
func emptySyncer(t *testing.T) syncer.Syncer {
	t.Helper()
	hdr, ok := codec.WriteHeaderLen(offloadFormat)
	if !ok {
		t.Fatalf("WriteHeaderLen(%d): unknown version", offloadFormat)
	}
	sy, err := pool.New(pool.Config{
		UploadWorkers: 1, FetchWorkers: 1, Max: 1 << 20, MaxDecodeLen: 1 << 20, HeaderCap: int64(hdr),
		BlockTarget: 4 << 20, MaxChunks: offloadChunks, Clock: hostClock{time.Now()}, Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("pool.New: %v", err)
	}
	t.Cleanup(func() {
		if err := sy.Close(); err != nil {
			t.Errorf("syncer Close: %v", err)
		}
	})
	return sy
}

// withOffload turns offload on in d over sy, with the content wiring's
// carver, chain and puts.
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
	sy := emptySyncer(t)

	if _, err := engine.New(d); err != nil {
		t.Fatalf("New with offload off and no offload member: %v", err)
	}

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
	sy := emptySyncer(t)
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
	u.Clock.Advance(3 * time.Second)
	release()
	if err := <-done; err == nil {
		t.Fatal("the held Bind of a share naming no registered store succeeded")
	}
	if w := u.E.Stats().ShareTableLockWaits; w.Count != 1 || w.Total < 3*time.Second {
		t.Errorf("share_table waits: %d totalling %v; want one of at least 3s", w.Count, w.Total)
	}
}
