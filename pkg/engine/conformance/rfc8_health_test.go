//go:build engine_offload

package conformance

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/engine/enginetest"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/memory"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

// The health, drain and scheduler rows, RFC 8 §15.2. Rows read conditions
// from Stats, by the names RFC 8 §11.1 gives them, and the scheduler's
// figures from JournalStats.Work by source and shard.

const (
	// removalSource is the name the engine registers its removal batches and
	// prunes under on the work scheduler.
	removalSource = "removal"
	// watchdogBound is the watchdog's liveness bound: a loop that has not
	// turned within it fails liveness (RFC 25 §3.5).
	watchdogBound = 60 * time.Second
	// healthFile is the bytes each file of these rows holds.
	healthFile = 8192
	// stranded is the bytes left under a tag no share names.
	stranded = 64 << 10
	// drainDeadline is how long a drain waits before it names its blocker:
	// WaitOffloaded's deadline is its ctx's, in real time.
	drainDeadline = 2 * time.Second
	// joinHeld is how long a Close is watched not returning while a pass is
	// held in its put: no clock reaches the join, so a bounded wait is the
	// assertion.
	joinHeld = 200 * time.Millisecond
	// wedgeHorizon is how long a wedged removal is left retrying before the
	// row checks it is still held: past any backoff cap a removal source sets.
	wedgeHorizon = time.Hour
)

// errDrift is a put probe's answer once the store's Recheck finds a service
// setting changed under it (RFC 4 §4.11): a store no wait will fix.
var errDrift = fmt.Errorf("versioning drifted to suspended: %w", remote.ErrInvalid)

// §11.1 health per direction: with every put failing and gets succeeding,
// offload passes stop, a read of a Remote extent succeeds, and the share
// reports a put condition only; with the store's recheck reporting drift,
// puts stop and reads continue until a later recheck passes.
func TestRFC8B_HealthPerDirection(t *testing.T) {
	f := offloadFixture(t)
	r := f.Remote()

	// A file offloaded and evicted while the store is healthy, so a read of
	// it is a get.
	_, cold := f.File("cold")
	want := pattern(blockTarget, 11)
	offWrite(t, f, cold, 0, want)
	ageOut(f)
	offPass(t, f)
	if err := f.Evict(cold); err != nil {
		t.Fatalf("evict the cold file: %v", err)
	}

	legs := []struct {
		name string
		// fault makes the store put-unhealthy and returns its lift.
		fault func() (lift func())
	}{
		{"every put fails", func() func() {
			return r.Inject(memory.Rule{Op: "put"}, memory.Fail(remote.ErrTransient))
		}},
		{"the recheck reports drift", func() func() {
			return r.Inject(memory.Rule{Op: "health", Dir: remote.DirPut}, memory.Fail(errDrift))
		}},
	}
	for i, leg := range legs {
		_, dirty := f.File(fmt.Sprintf("dirty-%d", i))
		offWrite(t, f, dirty, 0, pattern(healthFile, uint64(20+i)))
		ageOut(f)

		before := len(stored(t, r))
		lift := leg.fault()
		healthUntil(t, f, leg.name+": store_put_unhealthy raised", func() bool {
			_ = f.RunPass(t.Context(), f.Share.ID) // its error is the fault's, while it is put-healthy
			return healthRaised(f, "store_put_unhealthy")
		})

		// Passes stop: a pass once put-unhealthy stores nothing and commits no ref.
		_ = f.RunPass(t.Context(), f.Share.ID)
		if got := carvedOf(t, f, dirty, 0, healthFile); len(got) != 0 {
			t.Errorf("%s: the dirty file has committed refs %v while the store is put-unhealthy, want none", leg.name, got)
		}
		if got := len(stored(t, r)); got > before {
			t.Errorf("%s: the store holds %d objects, %d before the fault, want no new put to land", leg.name, got, before)
		}
		if healthRaised(f, "store_get_unhealthy") {
			t.Errorf("%s: store_get_unhealthy raised while gets succeed, want the put condition only", leg.name)
		}
		if got := offRead(t, f, cold, 0, int64(len(want))); !bytes.Equal(got, want) {
			t.Errorf("%s: the Remote extent of the cold file reads other than its bytes", leg.name)
		}

		lift()
		healthUntil(t, f, leg.name+": the dirty file offloaded once the store is put-healthy again", func() bool {
			_ = f.RunPass(t.Context(), f.Share.ID)
			return len(carvedOf(t, f, dirty, 0, healthFile)) > 0
		})
		if healthRaised(f, "store_put_unhealthy") {
			t.Errorf("%s: store_put_unhealthy still raised once puts succeed", leg.name)
		}
	}
}

// §11.1 offload health: with the remote healthy and every offload commit
// refused by the store, the share raises an offload condition, distinct from
// the remote being unreachable, before the journal fills.
func TestRFC8B_OffloadHealth(t *testing.T) {
	f := offloadFixture(t)
	_, id := f.File("a")
	offWrite(t, f, id, 0, pattern(blockTarget, 31))
	ageOut(f)

	// Every commit writing a ref of the share's files fails, as one that
	// conflicts on every try does.
	prefix := keys.ID([]byte{keys.KindF}, f.Share.ID[:])
	f.FailUpdatesSetting(func(key []byte) bool {
		rest, ok := bytes.CutPrefix(key, prefix)
		return ok && len(rest) > len(entity.FileID{}) && rest[len(entity.FileID{})] == keys.FRef
	})

	healthUntil(t, f, "offload_stalled raised for the share whose commits all fail", func() bool {
		_ = f.RunPass(t.Context(), f.Share.ID)
		return healthRaised(f, "offload_stalled")
	})
	if healthRaised(f, "store_put_unhealthy") {
		t.Error("store_put_unhealthy raised with the remote healthy, want the offload condition alone")
	}
	if healthRaised(f, "journal_full") {
		t.Error("journal_full raised: the offload condition came only once the journal filled")
	}
	offWrite(t, f, id, blockTarget, pattern(pageSize, 32)) // the journal still accepts a write
}

// §11.1 stranded_export_failed: a stranded tag's salvage export refused by
// its directory names the tag while the share is served, and once the
// directory accepts writes a retry exports the tag and the condition clears
// with no restart. The directory is a path under a regular file, which
// refuses even a root process.
func TestRFC8B_StrandedExportFailed(t *testing.T) {
	f := enginetest.New(t, enginetest.WithChain())
	const tag journal.ShareTag = 0xfee1 // no share record names it

	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatalf("write the regular file the salvage path runs under: %v", err)
	}
	f.LeaveTag(tag, stranded)
	f.SalvageTo(filepath.Join(blocker, "salvage"))
	f.Restart()

	named := func() bool {
		for _, c := range f.E.Stats().Node.Conditions {
			if c.Name == "stranded_export_failed" && strings.Contains(c.Subject.Name+" "+c.Detail, fmt.Sprint(tag)) {
				return true
			}
		}
		return false
	}
	healthUntil(t, f, "stranded_export_failed raised naming the tag", named)

	// Service continues while the export fails.
	_, id := f.File("served")
	p := pattern(healthFile, 41)
	offWrite(t, f, id, 0, p)
	if got := offRead(t, f, id, 0, healthFile); !bytes.Equal(got, p) {
		t.Error("the share reads other than what was written while the export fails")
	}

	dir := t.TempDir()
	f.SalvageTo(dir)
	healthUntil(t, f, "stranded_export_failed cleared once the export retried", func() bool { return !named() })
	if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
		t.Errorf("the salvage directory holds %d entries, %v, once the condition cleared, want the tag's export", len(entries), err)
	}
}

// §11.4 drain names its blocker: WaitOffloaded started with one file whose
// offered reader fails every read, and another file truncated mid-drain,
// returns at its deadline naming the failing file and file_offload_failing,
// never the truncated one.
func TestRFC8B_DrainNamesItsBlocker(t *testing.T) {
	f := enginetest.New(t, enginetest.WithSegmentCap(mebi),
		enginetest.WithCarver(), enginetest.WithChain(), enginetest.WithSyncer())

	// The truncated file is written first, and a file of a whole segment
	// after it, so the failing file's bytes start in a segment of their own.
	_, truncated := f.File("truncated")
	pt := pattern(healthFile, 51)
	offWrite(t, f, truncated, 0, pt)
	_, pad := f.File("pad")
	offWrite(t, f, pad, 0, pattern(mebi, 52))
	_, failing := f.File("failing")
	pf := pattern(healthFile, 53)
	offWrite(t, f, failing, 0, pf)
	ageOut(f)

	bad := f.SegmentHolding(pf)
	if image, err := f.Seam.Durable(bad); err != nil || bytes.Contains(image, pt) {
		t.Fatalf("segment %s holds the truncated file's bytes too (%v), so its reads would fail as well", bad, err)
	}
	f.FailReads(bad)

	ctx, cancel := context.WithTimeout(t.Context(), drainDeadline)
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- f.E.WaitOffloaded(ctx) }()

	healthUntil(t, f, "file_offload_failing raised for the file whose reads fail", func() bool {
		_ = f.RunPass(t.Context(), f.Share.ID)
		return healthRaised(f, "file_offload_failing")
	})
	if err := f.E.Truncate(t.Context(), f.Share.ID, truncated, 0); err != nil {
		t.Fatalf("truncate mid-drain: %v", err)
	}

	err := recv(t, waited, "WaitOffloaded at its deadline")
	if err == nil {
		t.Fatal("WaitOffloaded returned nil with a file whose reads fail, want its deadline's error")
	}
	msg := err.Error()
	if !strings.Contains(msg, failing.String()) || !strings.Contains(msg, "file_offload_failing") {
		t.Errorf("WaitOffloaded's error %q, want it naming file %v and file_offload_failing", msg, failing)
	}
	if strings.Contains(msg, truncated.String()) {
		t.Errorf("WaitOffloaded's error %q names the truncated file %v", msg, truncated)
	}
}

// §6.1.1 a stuck run, over the engine's instances: with two tenants holding
// work, runs of one that ignore their ctx and block in every slot that tenant
// may hold raise work_queue_stalled naming the source and the tenant within
// twice RunTimeout, the overdue figure rises, and the other tenant's work
// still runs; with every slot of the source held by overdue runs, liveness
// fails within the watchdog's bound. The lost-dispatch-wakeup leg is the
// scheduler's own single-instance test, which no engine row can reach.
//
// Overdue is a gauge of the runs overdue now; engine_work_runs_overdue_total
// has no Stats field yet, so the row reads the gauge until it does.
func TestRFC8B_AStuckRun(t *testing.T) {
	f := enginetest.New(t)
	ctx := t.Context()
	one, other := f.Share.Shard, f.Second.Shard

	// One slot blocked whatever the source's limits, so the row meets the
	// control before it reads them.
	releases := []func(){f.BlockNextRun(removalSource, one)}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	limits := f.E.Stats().Journals[f.Dir].WorkLimits[removalSource]
	if limits.Concurrency < 2 {
		t.Fatalf("the removal source runs %d at once, want at least 2, one left for the other tenant", limits.Concurrency)
	}
	// Every slot but one: what one tenant may hold while another holds work.
	for range limits.Concurrency - 2 {
		releases = append(releases, f.BlockNextRun(removalSource, one))
	}

	if err := f.E.Bind(ctx, f.Second); err != nil {
		t.Fatalf("Bind the second share: %v", err)
	}
	for i := range limits.Concurrency - 1 {
		_, id := f.File(fmt.Sprintf("stuck-%d", i))
		offWrite(t, f, id, 0, pattern(healthFile, uint64(60+i)))
		if err := f.E.Truncate(ctx, f.Share.ID, id, 0); err != nil {
			t.Fatalf("truncate %v: %v", id, err)
		}
	}
	theirs := healthSecondFile(t, f, "theirs")
	if _, err := f.E.Write(ctx, f.Second.ID, theirs, 0, pattern(healthFile, 70), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write the other tenant's file: %v", err)
	}

	f.Clock.Advance(2 * limits.RunTimeout)
	if !healthNamed(f, "work_queue_stalled", removalSource, fmt.Sprint(one)) {
		t.Errorf("work_queue_stalled not raised naming source %q and tenant %v within twice RunTimeout %v", removalSource, one, limits.RunTimeout)
	}
	if got := f.E.Stats().Journals[f.Dir].Work[removalSource][one].Overdue; got == 0 {
		t.Errorf("Work[%q][%v].Overdue = 0 past twice RunTimeout, want the stuck runs counted", removalSource, one)
	}

	// The other tenant's work still runs: its truncate's removal finishes.
	if err := f.E.Truncate(ctx, f.Second.ID, theirs, 0); err != nil {
		t.Fatalf("truncate the other tenant's file: %v", err)
	}
	healthUntil(t, f, "the other tenant's removal finishes while the first's runs are stuck", func() bool {
		f.Clock.Advance(removalBackoff)
		return len(healthUnfinished(t, f, f.Second.ID)) == 0
	})
	if err := f.Liveness(); err != nil {
		t.Errorf("liveness fails with a slot of the source free: %v", err)
	}

	// The last slot held too: every slot of the source is overdue.
	releases = append(releases, f.BlockNextRun(removalSource, other))
	again := healthSecondFile(t, f, "again")
	if _, err := f.E.Write(ctx, f.Second.ID, again, 0, pattern(healthFile, 71), engine.WriteOpts{Done: func() {}}); err != nil {
		t.Fatalf("write the other tenant's second file: %v", err)
	}
	if err := f.E.Truncate(ctx, f.Second.ID, again, 0); err != nil {
		t.Fatalf("truncate the other tenant's second file: %v", err)
	}
	f.Clock.Advance(2*limits.RunTimeout + watchdogBound)
	if err := f.Liveness(); err == nil {
		t.Errorf("liveness passes %v after every slot of %q holds an overdue run, want it failing", watchdogBound, removalSource)
	}
}

// §2.5 join: Close with an offload parked in a stalled put closes no
// component while the pass runs: Close returns only after the pass, which
// commits its block once the put is released.
func TestRFC8B_JoinWaitsForAPassInAStalledPut(t *testing.T) {
	f := offloadFixture(t)
	_, id := f.File("a")
	p := pattern(blockTarget, 81)
	offWrite(t, f, id, 0, p)
	ageOut(f)

	entered, release := holdPuts(t, f.Remote())
	passed := make(chan error, 1)
	go func() { passed <- f.RunPass(t.Context(), f.Share.ID) }()
	recv(t, entered, "the pass's put held")

	closed := make(chan error, 1)
	go func() { closed <- f.E.Close(context.WithoutCancel(t.Context())) }()

	// No clock reaches the join: a bounded wait is the assertion that Close
	// does not return while the pass is held in its put.
	select {
	case err := <-closed:
		t.Fatalf("Close returned %v while a pass was held in its put, want it joining the pass", err)
	case <-time.After(joinHeld):
	}

	release()
	// The pass's commit needs the store and the journal open: it fails if
	// Close closed either while it ran.
	if err := recv(t, passed, "the held pass's return"); err != nil {
		t.Errorf("the pass held across Close: %v, want its commit to land on open components", err)
	}
	if err := recv(t, closed, "Close's return once the pass returned"); err != nil {
		t.Errorf("Close: %v", err)
	}
	if got := carvedOf(t, f, id, 0, blockTarget); len(got) == 0 {
		t.Error("the held pass committed no ref, so Close's join is unproved")
	}
}

// §8.1 removal wedge, the undecodable ref: a truncate over a file whose ref
// record does not decode, and a clone from a source whose ref record does
// not decode, each retry at the backoff cap, removal_stalled names each file,
// other removals complete meanwhile, and both finish once the records are
// repaired. The wedged items stay counted for their shard, never dropped or
// expired, however long they retry.
func TestRFC8B_RemovalWedgeUndecodableRef(t *testing.T) {
	f := enginetest.New(t)
	ctx := t.Context()

	files := map[string]entity.FileID{}
	for _, name := range []string{"bad", "src", "dst", "good"} {
		h, id := f.File(name)
		offWrite(t, f, id, 0, bytes.Repeat([]byte(name[:1]), healthFile))
		healthSettle(t, f, h)
		files[name] = id
	}
	bad, src, dst, good := files["bad"], files["src"], files["dst"], files["good"]

	// A ref record no decoder reads: a value of one byte where a ref's
	// fields are.
	undecodable := []byte{0xff}
	repairs := []func(){
		f.PutRecord(healthRefKey(f, bad, 0), undecodable),
		f.PutRecord(healthRefKey(f, src, 0), undecodable),
	}

	truncated := make(chan error, 1)
	go func() { truncated <- f.E.Truncate(ctx, f.Share.ID, bad, 0) }()
	cloned := make(chan error, 1)
	go func() {
		cloned <- f.E.Clone(ctx, f.Share.ID, src, f.Share.ID, dst, vfserr.Extent{Len: healthFile})
	}()

	shard := f.Share.Shard
	work := func() (engine.JournalStats, bool) {
		j := f.E.Stats().Journals[f.Dir]
		_, ok := j.Work[removalSource][shard]
		return j, ok
	}
	healthUntil(t, f, "the removal source reports no retry of the wedged file", func() bool {
		f.Clock.Advance(removalBackoff)
		j, ok := work()
		return ok && j.Work[removalSource][shard].Backoff > 0
	})

	// Retried at the cap: an hour of retries on, whatever the cap, both items
	// are still held, neither dropped nor expired.
	for range wedgeHorizon / removalBackoff {
		f.Clock.Advance(removalBackoff)
	}
	j, _ := work()
	if st := j.Work[removalSource][shard]; st.Pending+st.Backoff+st.Running < 2 || st.Dropped != 0 || st.Expired != 0 {
		t.Errorf("Work[%q][%v] = %+v after %v of retries, want both wedged items held, none dropped or expired", removalSource, shard, st, wedgeHorizon)
	}

	for _, id := range []entity.FileID{bad, dst} {
		if !healthNamed(f, "removal_stalled", id.String()) {
			t.Errorf("removal_stalled does not name file %v", id)
		}
	}

	// The other file's removal starts while both are wedged.
	if err := f.E.Truncate(ctx, f.Share.ID, good, 0); err != nil {
		t.Fatalf("the other file's truncate: %v", err)
	}
	healthUntil(t, f, "the other file's removal finishes while the wedged ones retry", func() bool {
		f.Clock.Advance(removalBackoff)
		return !healthPending(t, f, good)
	})

	for _, repair := range repairs {
		repair()
	}
	healthUntil(t, f, "both wedged removals finish once their records are repaired", func() bool {
		f.Clock.Advance(removalBackoff)
		return !healthPending(t, f, bad) && !healthPending(t, f, dst) && !healthRaised(f, "removal_stalled")
	})
	for what, ch := range map[string]chan error{"truncate": truncated, "clone": cloned} {
		if err := recv(t, ch, "the wedged "+what+"'s answer"); err != nil {
			t.Errorf("the wedged %s: %v", what, err)
		}
	}
	if got := offRead(t, f, dst, 0, healthFile); !bytes.Equal(got, bytes.Repeat([]byte("s"), healthFile)) {
		t.Error("the clone's destination reads other than its source once the clone finished")
	}
}

// healthConds is every condition Stats raises: the node's, the fixture's
// device's and every share's.
func healthConds(f *enginetest.Fixture) []engine.Condition {
	st := f.E.Stats()
	out := append(st.Node.Conditions, st.Journals[f.Dir].Conditions...)
	for _, s := range st.Shares {
		out = append(out, s.Conditions...)
	}
	return out
}

// healthRaised reports whether Stats raises the condition name anywhere.
func healthRaised(f *enginetest.Fixture, name string) bool {
	return healthNamed(f, name)
}

// healthNamed reports whether Stats raises the condition name with every one
// of words in its subject or its detail.
func healthNamed(f *enginetest.Fixture, name string, words ...string) bool {
	for _, c := range healthConds(f) {
		if c.Name != name {
			continue
		}
		text := c.Subject.ID + " " + c.Subject.Name + " " + c.Detail
		all := true
		for _, w := range words {
			all = all && strings.Contains(text, w)
		}
		if all {
			return true
		}
	}
	return false
}

// healthUntil waits, in real time, for cond to hold, failing the row with
// what once the backstop passes. cond advances the fixture's clock where the
// engine waits on it.
func healthUntil(t *testing.T, f *enginetest.Fixture, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 10s", what)
		}
		f.Clock.Advance(enginetest.Settings.OffloadRetryMin)
	}
}

// healthSettle moves the clock an existence age at a time until the store has
// committed file h's size.
func healthSettle(t *testing.T, f *enginetest.Fixture, h entity.Handle) {
	t.Helper()
	healthUntil(t, f, "the existence commit", func() bool {
		f.Clock.Advance(enginetest.Settings.ExistenceAge)
		return f.Committed(h).Size == healthFile
	})
}

// healthRefKey is the store key of file id's ref at off: F‖share‖file‖ref‖off.
func healthRefKey(f *enginetest.Fixture, id entity.FileID, off uint64) []byte {
	return keys.Uint64(append(keys.ID(keys.ID([]byte{keys.KindF}, f.Share.ID[:]), id[:]), keys.FRef), off)
}

// healthUnfinished is the removals of share s not yet pruned.
func healthUnfinished(t *testing.T, f *enginetest.Fixture, s entity.ShareID) []metadata.UnfinishedRemoval {
	t.Helper()
	var out []metadata.UnfinishedRemoval
	for u, err := range f.FS.Store.Content().UnfinishedRemovals(t.Context(), s, 0) {
		if err != nil {
			t.Fatalf("UnfinishedRemovals: %v", err)
		}
		out = append(out, u)
	}
	return out
}

// healthPending reports whether file id of the fixture's share has a removal
// not yet pruned.
func healthPending(t *testing.T, f *enginetest.Fixture, id entity.FileID) bool {
	t.Helper()
	for _, u := range healthUnfinished(t, f, f.Share.ID) {
		if u.File == id {
			return true
		}
	}
	return false
}

// healthSecondFile creates a regular file on the second share.
func healthSecondFile(t *testing.T, f *enginetest.Fixture, name string) entity.FileID {
	t.Helper()
	_, file := f.FS.Create(t, f.FS.Admin, f.SecondRoot, name, metadata.Regular(0o644))
	return file.ID
}
