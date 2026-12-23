//go:build engine_bench

package integration

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/prof"
	filesystem "github.com/cubbit/dittofs/internal/vfs"
	"github.com/cubbit/dittofs/pkg/engine"
	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/benchdir"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	merrs "github.com/cubbit/dittofs/pkg/metadata/errors"
	"github.com/cubbit/dittofs/pkg/metadata/kv"
	"github.com/cubbit/dittofs/pkg/metadata/metadatatest"
	"github.com/cubbit/dittofs/pkg/vfs"
)

// The benchmark composition's sizes. The share limit holds every burst of a
// run, since nothing frees journal space while it runs; the existence age is
// short enough for the group commit to come due between two bursts and long
// enough that a burst on a fast device ends before it.
const (
	benchShareLimit   = 8 << 30
	benchExistenceAge = time.Second
	benchMaxFiles     = 64 // the group commit's batch bound, G
)

// benchCreators is how many goroutines create a composition's files, so a
// large pool is made in seconds rather than one transaction after another.
const benchCreators = 32

// benchDirEnv names a directory on the device under test. Without it the
// benchmarks skip: the temporary directory may be RAM, and measures no device.
const benchDirEnv = "DITTOFS_BENCH_DIR"

// bench is the filesystem service over the engine as the node composes it
// (composeNode): the journal on a real directory, the metadata store on
// Badger in a directory beside it, and the wall clock read by all of them.
// Counts is the store's kv.Counting: every Update the store committed or
// failed.
type bench struct {
	fs     *filesystem.Filesystem
	e      *engine.Engine
	store  *metadatatest.FS
	share  engine.Share
	admin  vfs.Call
	files  []entity.Handle
	ids    []entity.FileID // each file's ID, in the order of files
	counts *kv.Counting
	txns   *txnRecord    // the committed transactions, classified by the keys they wrote
	steps  *stepRecorder // the time of each step of a call, while a window is open
	// cutOffs keeps the cut-off of each existence commit's group commit.
	cutOffs *cutOffRecorder
	// poolIdle waits for the journal's spare pool to write nothing in the
	// background (nodeComposition.awaitPoolIdle).
	poolIdle func(context.Context) error
}

// composeBench builds the benchmark composition, with existence age age, and
// creates n files in the share's root, all before the benchmark's timer
// starts. heapSlack is the live heap growth the profiler allows; zero is its
// default. Its settings are those of a run that settles the pool, which the
// caller still does itself with settlePool.
func composeBench(b *testing.B, n int, age time.Duration, heapSlack uint64) *bench {
	b.Helper()

	return composeBenchOn(b, n, age, heapSlack, benchSettledSettings, nil)
}

// composeBenchOn is composeBench with the journal's settings set and over the
// storage that storage's option sets on the journal's directory; nil is the
// operating system's.
func composeBenchOn(
	b *testing.B,
	n int,
	age time.Duration,
	heapSlack uint64,
	settings journal.Settings,
	storage func(dir string) journal.Option,
) *bench {
	b.Helper()

	settings, suitable, err := benchScaleOf(os.Getenv(benchScaleEnv), settings)
	if err != nil {
		b.Fatal(err)
	}

	// Registered first, so its checks run after every other cleanup.
	prof.Watch(b, prof.Options{HeapSlack: heapSlack})

	base := benchBase(b)
	ctx := b.Context()
	rec := &txnRecord{}
	steps := newStepRecorder(time.Now)
	cutOffs := &cutOffRecorder{now: time.Now}
	nc := composeNode(b, base, nodeParams{
		journal:  settings,
		suitable: suitable,
		engine: func(s *engine.Settings) {
			s.ExistenceAge = age
			s.GroupCommitMaxFiles = benchMaxFiles
		},
		limit:   benchShareLimit,
		storage: storage,
		wrap: func(db kv.KV) kv.KV {
			rec.KV = timedKV{KV: db, steps: steps}
			return rec
		},
		deps: func(d *engine.Deps) {
			// Outermost, so it reads its clock right after the engine did.
			d.Tracer = cutOffs.tracer(timedTracer(steps, d.Tracer))
			d.Existence = timedExistence{Existence: d.Existence, steps: steps}
		},
		content: func(e filesystem.Content) filesystem.Content {
			return timedContent{Content: e, steps: steps}
		},
	})
	store := nc.store

	c := &bench{
		fs:       nc.fs,
		e:        nc.e,
		store:    store,
		share:    nc.share,
		counts:   store.Counts,
		txns:     rec,
		steps:    steps,
		cutOffs:  cutOffs,
		poolIdle: nc.awaitPoolIdle,
	}
	c.signIn(b)

	c.files, c.ids = make([]entity.Handle, n), make([]entity.FileID, n)
	created := time.Now()

	if err := togetherWithin(ctx, benchCreators, benchSetupDeadline, func(ctx context.Context, w int) error {
		for i := w; i < n; i += benchCreators {
			name := []byte(fmt.Sprintf("f%05d", i))
			ns := store.Store.Namespace()

			h, f, err := ns.Create(ctx, store.Admin, store.Root, name, metadata.Regular(0o644))
			if err != nil {
				return fmt.Errorf("create file %d: %w", i, err)
			}

			c.files[i], c.ids[i] = h, f.ID
		}

		return nil
	}); err != nil {
		b.Fatalf("bench: files: %v", err)
	}

	b.Logf("bench: %d files created in %v", n, time.Since(created))

	// Only the bench's own files' records are sizes: the node's fold of
	// their directory rewrites its record too, and is no existence commit.
	rec.watch(c.ids)

	printBox(b, base)

	return c
}

// splits is the engine's group commit splits so far,
// engine_group_commit_splits_total: each one a batch's call cut in halves,
// one transaction more.
func (c *bench) splits() int {
	return int(c.e.Stats().GroupCommitSplits)
}

// signIn records the store's administrator as a user holding a uid and its
// SID, so it signs in as itself rather than as the share's anonymous
// principal.
func (c *bench) signIn(b *testing.B) {
	b.Helper()

	cp := c.store.Store.ControlPlane()
	p := c.store.Admin.Principal

	u := entity.User{
		Principal: p,
		Name:      "admin",
		IDs: entity.ProtocolIDs{
			{Scheme: entity.SchemeUID, Value: "100"},
			{Scheme: entity.SchemeSID, Value: "sid-100"},
		},
	}
	// The administrator may already be a user with a grant: each write
	// expects what it replaces.
	old, err := c.store.Store.Principals().User(b.Context(), p)
	if err != nil && !merrs.IsNotFoundError(err) {
		b.Fatalf("bench: admin user: %v", err)
	}
	if _, err := cp.PutUser(b.Context(), u, old.Generation, entity.Alloc{}); err != nil {
		b.Fatalf("bench: admin user: %v", err)
	}

	g, _, err := cp.ShareGrant(b.Context(), c.share.ID, p)
	if err != nil {
		b.Fatalf("bench: admin grant: %v", err)
	}
	grant := entity.ShareGrant{
		Share:     c.share.ID,
		Principal: p,
		Access:    entity.AccessAdmin,
	}
	if _, err := cp.SetGrant(b.Context(), grant, g.Version); err != nil {
		b.Fatalf("bench: admin grant: %v", err)
	}

	c.admin = signedInAdmin(p)
}

// fill writes size bytes to each writer's file and commits their existence
// through the engine at once, so the content is committed without waiting out
// the existence age.
func (c *bench) fill(b *testing.B, size int64) {
	b.Helper()

	ctx := b.Context()
	data := make([]byte, size)

	if err := together(ctx, benchWriters, func(ctx context.Context, w int) error {
		ref := vfs.Anonymous(c.files[w])
		if _, err := c.fs.Write(ctx, c.admin, ref, 0, data, vfs.Unstable); err != nil {
			return err
		}

		return c.e.CommitExistence(ctx, c.share.ID, c.ids[w])
	}); err != nil {
		b.Fatalf("bench: the content to overwrite: %v", err)
	}

	c.awaitSizes(b, size, benchBurstDeadline)
}

// committedSize is file i's size as the store has committed it.
func (c *bench) committedSize(b *testing.B, i int) int64 {
	b.Helper()

	f, err := c.store.Store.Files().Get(b.Context(), c.store.Admin, c.files[i])
	if err != nil {
		b.Fatalf("bench: read file %d's record: %v", i, err)
	}

	return f.Size
}

// committedSizes is the committed size of each writer's file, the first
// benchWriters files.
func (c *bench) committedSizes(b *testing.B) []int64 {
	b.Helper()

	sizes := make([]int64, min(len(c.files), benchWriters))
	for i := range sizes {
		sizes[i] = c.committedSize(b, i)
	}

	return sizes
}

// awaitSizes waits until every writer's file has committed size want, polling the
// store, and fails at the deadline.
func (c *bench) awaitSizes(b *testing.B, want int64, deadline time.Duration) {
	b.Helper()

	ctx, cancel := context.WithTimeout(b.Context(), deadline)
	defer cancel()

	for {
		differ := func(s int64) bool {
			return s != want
		}
		if !slices.ContainsFunc(c.committedSizes(b), differ) {
			return
		}

		select {
		case <-ctx.Done():
			b.Fatalf(
				"bench: committed sizes %v after %v, want every one %d",
				c.committedSizes(b),
				deadline,
				want,
			)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// benchSpares is the journal's spare target: every write holds a spare for as
// long as it runs, so a burst of benchWriters concurrent writes needs one each,
// plus one per stream of the default 16 for its first roll. The default target,
// one per stream, refuses the rest of a 64-writer burst as retry-later. It
// covers one burst: a run of them takes benchBurstSettings.
const benchSpares = benchWriters + 16

// benchSettledSettings are the journal's defaults but for the spare target and
// idle sealing, which is off, for a run that settles the pool before its timer:
// a segment idle-seals only past IdleSealBytes, which none passes at the
// segment cap. A settle longer than the idle seal age could otherwise seal the
// prefilled segments, and the first timed writes would roll them.
var benchSettledSettings = journal.Settings{
	SpareTarget:   benchSpares,
	IdleSealBytes: journaltest.SegmentCap,
}

// benchBurstSettings are benchSettledSettings for a run of bursts bursts, each
// of benchWriters writes of 1 MiB, between two settles of the pool: the target
// holds the segments the bursts fill besides. The pool makes a spare for each
// one a roll takes, but in the background, so bursts that follow each other at
// once can draw it below one spare per write in flight while a make is slow,
// and the journal then refuses a write as retry-later. A run that starts from
// this target does not depend on how fast the pool makes spares.
//
// decision: the target grows rather than the bursts waiting for the pool
// between them, since a wait would add to the time between a file's writes,
// which benchB5AppendInterval's check reads. It costs two or three spares at
// the format's segment size and about 500 MiB at the small scale's. It covers
// one iteration, the -benchtime=1x every suite runs. Withdraw this if a run
// grows past what a device can hold as spares.
func benchBurstSettings(b *testing.B, bursts int) journal.Settings {
	b.Helper()

	settings, _, err := benchScaleOf(os.Getenv(benchScaleEnv), benchSettledSettings)
	if err != nil {
		b.Fatal(err)
	}

	segment := journal.SegmentCapOf(settings)
	settings.SpareTarget += int((int64(bursts)*benchWriters*mib + segment - 1) / segment)

	return settings
}

// benchAppenderSettings are benchSettledSettings for a run that makes one
// more write in flight beside the benchWriters of a burst, over one stream, so
// that the appender's file shares the writers' stream wherever the journal
// places it: one spare per write in flight and one for the stream's first roll.
var benchAppenderSettings = func() journal.Settings {
	s := benchSettledSettings
	s.Streams, s.SpareTarget = 1, benchWriters+2

	return s
}()

// benchBase is a fresh directory under benchDirEnv, removed when the benchmark
// ends; the benchmark skips when benchDirEnv is unset.
func benchBase(b *testing.B) string {
	b.Helper()

	root := os.Getenv(benchDirEnv)
	if root == "" {
		b.Skipf("set %s to a directory on the device under test", benchDirEnv)
	}

	dir, err := os.MkdirTemp(root, "engine-bench-")
	if err != nil {
		b.Fatalf("bench: directory under %s: %v", benchDirEnv, err)
	}

	b.Cleanup(func() {
		_ = os.RemoveAll(dir)
	})

	return dir
}

// boxOnce prints the box once per run.
var boxOnce sync.Once

// printBox prints, before the first result line, what each result is
// recorded with, as key: value lines, which benchstat reads as the
// configuration of the results below them; go test prints the CPU, the
// operating system and the architecture the same way.
func printBox(b *testing.B, dir string) {
	b.Helper()
	boxOnce.Do(func() {
		box, err := benchdir.Describe(dir)
		if err != nil {
			b.Fatalf("bench: %v", err)
		}

		box.Print(os.Stdout)
	})
}

// benchSetupDeadline bounds the creation of a composition's files: 100 000
// files take 10 to 17 s on a quiet box and passed a minute while the disk was
// busy, which is not a burst and must not fail as one.
const benchSetupDeadline = 10 * time.Minute

// settlePool waits, before a benchmark's timer starts, until the journal's
// spare pool writes nothing in the background, so the timer does not start
// while the pool is still making and conditioning the spares the composition
// asked for. It does not keep the pool idle after that: a timed write that
// takes a spare can set it to work again. B9 calls it again once its timer
// stops, so its log shows such work still running. It logs how long the wait
// took, and fails the benchmark when the pool did not settle in time.
//
// decision: composeBench does not settle the pool itself: a benchmark calls
// settlePool after its last untimed write, which can take spares and set the
// pool to work again.
func (c *bench) settlePool(b *testing.B) {
	b.Helper()

	start := time.Now()

	if err := c.poolIdle(b.Context()); err != nil {
		b.Fatalf("bench: spare pool: %v", err)
	}

	b.Logf("bench: spare pool idle after %v", time.Since(start))
}
