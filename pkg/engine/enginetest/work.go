package enginetest

import (
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/remote"
)

// BlockNextRun makes the next Run the engine's work scheduler dispatches for
// source's items of shard ignore its ctx and block until release is called,
// keeping its slot; a row calls it once per slot it holds. The test's cleanup
// calls release too, so a row that fails first leaves no run blocked. It
// refuses by name until the engine runs its sources on the work scheduler.
func (f *Fixture) BlockNextRun(source string, shard entity.ShardID) (release func()) {
	f.t.Helper()
	f.t.Fatal(refuse("the engine's work queue"))
	return nil
}

// Liveness is the watchdog's verdict over the engine's work scheduler loops
// (RFC 25 §3.5), as the node's liveness probe reads it, on the fixture's
// clock: nil while every loop turns, else the error naming the loop that
// did not. It refuses by name until the fixture runs the scheduler under a
// watchdog.
func (f *Fixture) Liveness() error {
	f.t.Helper()
	f.t.Fatal(refuse("the work scheduler's watchdog"))
	return nil
}

// FlowHealth is the share's syncer flow's Health(d) (RFC 3 §2.8), the store's
// own state in direction d as the engine reads it: nil while healthy, else
// the cause. It refuses by name until the fixture composes the syncer.
func (f *Fixture) FlowHealth(d remote.Direction) error {
	f.t.Helper()
	f.t.Fatal(refuse("the share's syncer flow"))
	return nil
}
