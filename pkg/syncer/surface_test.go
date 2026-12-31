package syncer_test

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/internal/archtest"
)

// exportImporter reads each import from compiled export data; the package
// under test is always parsed from its files, the planted ones included.
var exportImporter = archtest.ExportImporter("./...")

// frozen is each syncer package's exported surface as the interface review
// agreed it (RFC 3 §1.3, §2.12): the root's contract in the remote tier's
// types, with Register taking Probes, no Flow method taking a store or a key,
// Fetch and Prefetch apart and every stream an iter.Seq2, and no error value
// or method that lands with its first caller; and pool's constructor, its
// configuration of two worker counts and derived figures, and its clock;
// pool's scheduler, only what the epic's deliverable names for pool; and
// the Group A suite's frame, which exports no store. A change to any is a
// change to this list.
var frozen = map[string][]string{
	".": {
		"type ByClass[T any] struct{Demand T; Background T; Speculation T}",
		"type Detached struct{Behind uint64; FlowClosed uint64}",
		"type Flow interface{Close() error; Fetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error]; Health(d remote.Direction) error; Healthy(d remote.Direction) bool; ID() FlowID; Prefetch(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census) iter.Seq2[remote.Chunk, error]; Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error}",
		"type FlowID uint64",
		"type FlowStats struct{Flow FlowID; Store StoreID; QueueDepth ByClass[int]; Waiters ByClass[int]}",
		"type Half struct{Workers int; DetachedBuffers int; Stores []StoreStats; Flows []FlowStats}",
		"type Histogram struct{Counts [19]uint64; Sum time.Duration}",
		"func (Histogram).Bounds() [18]time.Duration",
		"type Outcomes struct{OK uint64; Failed uint64; Unknown uint64}",
		"type ProbeKey [32]byte",
		"type Probes struct{PutProbe bool; GetProbe bool}",
		"type Refused struct{Unhealthy uint64; QueueFull uint64; WaitersFull uint64; Displaced uint64; Evicted uint64; Closed uint64}",
		"type Retries struct{Transient uint64; Throttled uint64; SlowTail uint64; Verify uint64; Floor uint64; Stalled uint64; Trickle uint64}",
		"type Stats struct{Upload Half; Fetch Half}",
		"type Store interface{Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, census remote.Census, m remote.Meter) iter.Seq2[remote.Chunk, error]; Health(ctx context.Context, d remote.Direction) error}",
		"type StoreID uint64",
		"type StoreStats struct{Store StoreID; Name string; WorkersBusy int; InflightBytes int64; QueueDepth ByClass[int]; Waiters ByClass[int]; QueueWait ByClass[Histogram]; Refused Refused; Transfers Outcomes; Bytes uint64; TransferDuration Histogram; FirstByte Histogram; Retries Retries; RetryBudgetExhausted uint64; ThrottleLimit int; Throttled time.Duration; Throughput int64; Joined uint64; Rehomed uint64; SpeculationPreempted uint64; Detached Detached; Healthy bool; Unhealthy time.Duration; Transitions uint64; ProbeDuration Histogram}",
		"type Syncer interface{Close() error; OpenFlow(store StoreID, background bool) (Flow, error); Register(name string, store Store, probe ProbeKey, probes Probes) (StoreID, error); Stats() Stats; Unregister(store StoreID) error}",
	},
	"pool": {
		"type Clock interface{After(d time.Duration) <-chan struct{}; Elapsed() time.Duration}",
		"type Config struct{UploadWorkers int; FetchWorkers int; Max int64; MaxDecodeLen int64; HeaderCap int64; BlockTarget int64; MaxChunks int; Clock Clock; Logger *slog.Logger}",
		"func LargestBlock(c Config) (int64, error)",
		"func CheckWorkers(n int) error",
		"func New(cfg Config) (syncer.Syncer, error)",
		"func PutLimit(c Config) (int64, error)",
	},
	"pool/internal/sched": {
		"const Demand Class = 0",
		"const Background Class = 1",
		"const Speculation Class = 2",
		"const None Reason = 0",
		"const QueueFull Reason = 1",
		"const WaitersFull Reason = 2",
		"const Displaced Reason = 3",
		"const Evicted Reason = 4",
		"const Closed Reason = 5",
		"const NumReasons Reason = 6",
		"func (*Sched).Add(e *Entry) (victims []*Entry, err error)",
		"func (*Sched).AddFlow(st StoreKey, f FlowKey)",
		"func (*Sched).AddStore(st StoreKey, rate int64)",
		"func (*Sched).CloseFlow(f FlowKey) []*Entry",
		"func (*Sched).Credit(f FlowKey, c Class) time.Duration",
		"func (*Sched).Done(e *Entry, held time.Duration)",
		"func (*Sched).Has(st StoreKey) bool",
		"func (*Sched).Join(f FlowKey, c Class, to *Entry) error",
		"func (*Sched).Leave(f FlowKey, c Class)",
		"func (*Sched).Next() *Entry",
		"func (*Sched).Parked(f FlowKey, c Class) bool",
		"func (*Sched).Promote(e *Entry)",
		"func (*Sched).Quantum(c Class) int64",
		"func (*Sched).Recover(st StoreKey) (limit int)",
		"func (*Sched).Rehome(e *Entry, f FlowKey)",
		"func (*Sched).Release(e *Entry)",
		"func (*Sched).Remove(e *Entry) (queued bool)",
		"func (*Sched).RemoveStore(st StoreKey)",
		"func (*Sched).Requeue(e *Entry)",
		"func (*Sched).Return(e *Entry, f FlowKey)",
		"func (*Sched).SetRate(st StoreKey, rate int64)",
		"func (*Sched).Throttle(e *Entry) (limit int)",
		"func (*Entry).Busy() bool",
		"func (*Entry).Converted() bool",
		"func (*Entry).Charge() time.Duration",
		"func (Reason).Error() string",
		"func New(c Config) *Sched",
		"type Class uint8",
		"type Config struct{Pool int; Cap int; QueueLen int; Waiters int; MaxBlock int64}",
		"type Entry struct{Flow FlowKey; Class Class; Size int64; Past bool; Refused Reason}",
		"type FlowKey uint64",
		"type Reason uint8",
		"type Sched struct{}",
		"type StoreKey uint64",
	},
	"syncertest": {
		"const End int64 = -1",
		"func (Mode).Sum(own remote.Checksum) remote.Checksum",
		"func Run(t *testing.T, open Opener, run func(*testing.T, func(*testing.T)))",
		"type Env struct{Syncer syncer.Syncer; Store syncer.Store; Remote remote.Store; NewPut func(src iter.Seq2[remote.Chunk, error]) Put; Chunk func(plain []byte) remote.Chunk; Wait func(done <-chan struct{}); Settle func(); MaxChunk int; BlockTarget int64; Faults Faults}",
		"type Faults struct{Fail func(d remote.Direction, err error, times int) (undo func(), ok bool); Lose func(times int) (undo func(), ok bool); Cut func(d remote.Direction, after int64, times int) (undo func(), ok bool); Flip func(off int64, times int) (undo func(), ok bool); Hold func(d remote.Direction, at int64, times int) (release func(), ok bool); Link func(perCall time.Duration, perByte time.Duration) (undo func(), ok bool); Drop func(times int) (undo func(), ok bool)}",
		"type Mode struct{Checksum remote.Checksum; PickChecksum bool; Encrypt bool}",
		"type Opener func(t *testing.T, m Mode) (e Env, ok bool)",
		"type Put struct{Name remote.Name; Attempt func(ctx context.Context, m remote.Meter) error; Stored func() []remote.ChunkRange; Census func() remote.Census}",
	},
}

// pathOf is the import path of the syncer package in dir, relative to
// pkg/syncer.
func pathOf(dir string) string {
	return strings.TrimSuffix(archtest.Module+"pkg/syncer/"+dir, "/.")
}

// Each package exports exactly its frozen surface, and every package the
// import rule names has one.
func TestSyncerExports(t *testing.T) {
	for _, r := range table {
		dir := cmp.Or(strings.TrimPrefix(strings.TrimPrefix(r.Pkg, "pkg/syncer"), "/"), ".")
		if _, ok := frozen[dir]; !ok {
			t.Errorf("%s has an import row and no frozen surface", r.Pkg)
		}
	}

	for dir, want := range frozen {
		got, err := archtest.Exports(exportImporter, pathOf(dir), dir)
		if err != nil {
			t.Fatalf("%s: %v", dir, err)
		}

		if bad := archtest.Violations(got, want); bad != nil {
			t.Errorf("%s: violations %q, want none", dir, bad)
		}
	}
}

// line is the frozen line of dir that starts with prefix.
func line(t *testing.T, dir, prefix string) string {
	t.Helper()

	i := slices.IndexFunc(frozen[dir], func(l string) bool { return strings.HasPrefix(l, prefix) })
	if i < 0 {
		t.Fatalf("no frozen line of %s starts with %q", dir, prefix)
	}

	return frozen[dir][i]
}

// edited copies dir's non-test .go files into a new directory, with file's
// old replaced by new, and returns the directory. The edit must apply, so a
// change to the real file cannot leave the planted violation unplanted.
func edited(t *testing.T, dir, file, old, new string) string {
	t.Helper()

	out := t.TempDir()

	paths, err := archtest.GoFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		if filepath.Base(p) == file {
			if !strings.Contains(string(b), old) {
				t.Fatalf("%s holds no %q to edit", p, old)
			}

			b = []byte(strings.Replace(string(b), old, new, 1))
		}

		if err := os.WriteFile(filepath.Join(out, filepath.Base(p)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return out
}

// Each planted change to the surface is reported by name: an error value the
// first release defers, an exported declaration gone, a field added to
// Config, and a store added to a Flow method. The planted file joins the
// package; an edit changes a copy of one of its files.
func TestSyncerExportsCatchPlantedChanges(t *testing.T) {
	flow := func(t *testing.T) string { return line(t, ".", "type Flow ") }
	config := func(t *testing.T) string { return line(t, "pool", "type Config ") }

	for _, tc := range []struct {
		name           string
		dir            string // the package, relative to pkg/syncer
		planted        string // a file of testdata/arch/root joined to the package
		file, old, new string // an edit to a copy of the package
		want           func(t *testing.T) []string
	}{
		{name: "an extra export", dir: ".", planted: "errdrift.go", want: func(*testing.T) []string {
			return []string{"extra export: var ErrDrift error"}
		}},
		{name: "a missing export", dir: ".", file: "stats.go", old: "func (Histogram) Bounds()", new: "func (Histogram) bounds()", want: func(*testing.T) []string {
			return []string{"missing export: func (Histogram).Bounds() [18]time.Duration"}
		}},
		{name: "a field added to Config", dir: "pool", file: "pool.go", old: "\tBlockTarget int64\n", new: "\tBlockTarget int64\n\n\tTransfers int\n", want: func(t *testing.T) []string {
			return []string{"extra export: " + strings.Replace(config(t), "BlockTarget int64;", "BlockTarget int64; Transfers int;", 1), "missing export: " + config(t)}
		}},
		{name: "a StoreID added to a Flow method", dir: ".", file: "syncer.go", old: "Fetch(ctx context.Context, name remote.Name", new: "Fetch(ctx context.Context, store StoreID, name remote.Name", want: func(t *testing.T) []string {
			return []string{"extra export: " + strings.Replace(flow(t), "Fetch(ctx context.Context, name", "Fetch(ctx context.Context, store StoreID, name", 1), "missing export: " + flow(t)}
		}},
	} {
		dir := tc.dir

		var planted []string
		if tc.planted != "" {
			planted = []string{filepath.Join("testdata", "arch", "root", tc.planted)}
		} else {
			dir = edited(t, tc.dir, tc.file, tc.old, tc.new)
		}

		got, err := archtest.Exports(exportImporter, pathOf(tc.dir), dir, planted...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if want := tc.want(t); !slices.Equal(archtest.Violations(got, frozen[tc.dir]), want) {
			t.Errorf("%s: violations %q, want %q", tc.name, archtest.Violations(got, frozen[tc.dir]), want)
		}
	}
}
