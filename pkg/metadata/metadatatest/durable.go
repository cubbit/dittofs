package metadatatest

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/sim"
)

// Durable opens a store's data again over the same directory or key prefix,
// closing the store it returned before, with clock as its store time.
type Durable func(tb testing.TB, clock func() time.Time) (open func() kv.KV)

// RunDurable runs the cases that reopen a store over its data or move its
// clock. A backend held in memory cannot reopen, and one under a frozen clock
// cannot advance, so neither runs them.
func RunDurable(t *testing.T, d Durable) {
	for _, c := range []struct {
		name string
		fn   func(*testing.T, Durable)
	}{
		{"ReopenKeepsData", testReopenKeepsData},
		{"ClockAdvances", testClockAdvances},
		{"ShareRemovalAcrossReopens", testShareRemovalAcrossReopens},
		{"SweepExpires", testSweepExpires},
		{"SweepBatches", testSweepBatches},
	} {
		t.Run(c.name, func(t *testing.T) { c.fn(t, d) })
	}
}

// newClock is the store time a durable case moves. It never sleeps: a case
// jumps it, and the store reads it at its next open, since a store holds its
// time under a ceiling raised only at open and on its own ticker.
func newClock() *sim.TestClock { return sim.NewTestClock(time.Unix(1_800_000_000, 0)) }

// What a store wrote is there after it is reopened over the same data.
func testReopenKeepsData(t *testing.T, d Durable) {
	open := d(t, newClock().Now)
	u := user("alice", uid("1000"))
	db := open()
	must(t, metadata.Init(ctx, db, uuid.New()))
	first, err := metadata.Open(ctx, db)
	must(t, err)
	must(t, errOf(first.ControlPlane().PutUser(ctx, u, 0, entity.Alloc{})))
	sh := entity.Share{ID: entity.NewShareID(), Name: "data", Path: "/data", Root: entity.NewFileID(), DigestKey: [entity.DigestKeyLen]byte{1}}
	must(t, errOf(CreateShare(ctx, first.ControlPlane(), sh)))

	s, err := metadata.Open(ctx, open())
	if err != nil {
		t.Fatalf("store reopened over its data: %v, want the store initialised before", err)
	}
	if got, err := s.Principals().ByName(ctx, entity.PrincipalUser, "alice"); err != nil || got != u.Principal {
		t.Errorf("user alice after a reopen: got %v, %v; want %v", got, err, u.Principal)
	}
	got, _, err := s.ShareIndex().Share(ctx, sh.ID)
	must(t, err)
	if got, want := got.FileIDHigh(), sh.FileIDHigh(); got != want {
		t.Errorf("the share's file ID digest after a reopen: got %#x, want %#x", got, want)
	}
}

// A clock advanced by an hour moves the store time of the next transaction
// past it.
func testClockAdvances(t *testing.T, d Durable) {
	clk := newClock()
	open := d(t, clk.Now)
	storeTime := func(db kv.KV) (now time.Time) {
		must(t, db.Update(ctx, func(tx kv.Txn) error { now = tx.Now(); return nil }))
		return now
	}
	before := storeTime(open())
	clk.Jump(time.Hour)
	if after := storeTime(open()); after.Before(before.Add(time.Hour)) {
		t.Errorf("store time after the clock advanced an hour: got %v, want at or past %v", after, before.Add(time.Hour))
	}
}
