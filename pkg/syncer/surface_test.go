package syncer_test

import (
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
// configuration of two worker counts and derived figures, and its clock. A
// change to either is a change to this list.
var frozen = map[string][]string{
	".": {
		"type ByClass[T any] struct{Demand T; Background T; Speculation T}",
		"type Detached struct{Behind uint64; FlowClosed uint64}",
		"type Flow interface{Close() error; Fetch(ctx context.Context, name remote.Name, want []remote.ChunkRange) iter.Seq2[remote.Chunk, error]; Health(d remote.Direction) error; Healthy(d remote.Direction) bool; ID() FlowID; Prefetch(ctx context.Context, name remote.Name, want []remote.ChunkRange) iter.Seq2[remote.Chunk, error]; Upload(ctx context.Context, name remote.Name, size int64, attempt func(ctx context.Context, m remote.Meter) error) error}",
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
		"type Store interface{Get(ctx context.Context, name remote.Name, want []remote.ChunkRange, m remote.Meter) iter.Seq2[remote.Chunk, error]; Health(ctx context.Context, d remote.Direction) error}",
		"type StoreID uint64",
		"type StoreStats struct{Store StoreID; Name string; WorkersBusy int; InflightBytes int64; QueueDepth ByClass[int]; Waiters ByClass[int]; QueueWait ByClass[Histogram]; Refused Refused; Transfers Outcomes; Bytes uint64; TransferDuration Histogram; FirstByte Histogram; Retries Retries; RetryBudgetExhausted uint64; ThrottleLimit int; Throttled time.Duration; Throughput int64; Joined uint64; Rehomed uint64; SpeculationPreempted uint64; Detached Detached; Healthy bool; Unhealthy time.Duration; Transitions uint64; ProbeDuration Histogram}",
		"type Syncer interface{Close() error; OpenFlow(store StoreID, background bool) (Flow, error); Register(name string, store Store, probe ProbeKey, probes Probes) (StoreID, error); Stats() Stats; Unregister(store StoreID) error}",
	},
	"pool": {
		"type Clock interface{After(d time.Duration) <-chan struct{}; Elapsed() time.Duration}",
		"type Config struct{UploadWorkers int; FetchWorkers int; Max int64; MaxDecodeLen int64; HeaderCap int64; BlockTarget int64; Clock Clock; Logger *slog.Logger}",
		"func New(cfg Config) (syncer.Syncer, error)",
	},
}

// pathOf is the import path of the syncer package in dir, relative to
// pkg/syncer.
func pathOf(dir string) string {
	return strings.TrimSuffix(archtest.Module+"pkg/syncer/"+dir, "/.")
}

// Both packages export exactly their frozen surface.
func TestSyncerExports(t *testing.T) {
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
func line(dir, prefix string) string {
	return frozen[dir][slices.IndexFunc(frozen[dir], func(l string) bool { return strings.HasPrefix(l, prefix) })]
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
// Config, and a store added to a Flow method.
func TestSyncerExportsCatchPlantedChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dir    string // the package, relative to pkg/syncer
		source func(t *testing.T) (string, []string)
		want   []string
	}{
		{"an extra export", ".", func(*testing.T) (string, []string) {
			return ".", []string{filepath.Join("testdata", "arch", "root", "errdrift.go")}
		}, []string{"extra export: var ErrDrift error"}},
		{"a missing export", ".", func(t *testing.T) (string, []string) {
			return edited(t, ".", "stats.go", "func (Histogram) Bounds()", "func (Histogram) bounds()"), nil
		}, []string{"missing export: func (Histogram).Bounds() [18]time.Duration"}},
		{"a field added to Config", "pool", func(t *testing.T) (string, []string) {
			return edited(t, "pool", "pool.go", "\tBlockTarget int64\n", "\tBlockTarget int64\n\n\tTransfers int\n"), nil
		}, []string{
			"extra export: type Config struct{UploadWorkers int; FetchWorkers int; Max int64; MaxDecodeLen int64; HeaderCap int64; BlockTarget int64; Transfers int; Clock Clock; Logger *slog.Logger}",
			"missing export: " + line("pool", "type Config "),
		}},
		{"a StoreID added to a Flow method", ".", func(t *testing.T) (string, []string) {
			return edited(t, ".", "syncer.go", "Fetch(ctx context.Context, name remote.Name", "Fetch(ctx context.Context, store StoreID, name remote.Name"), nil
		}, []string{
			"extra export: " + strings.Replace(line(".", "type Flow "), "Fetch(ctx context.Context, name", "Fetch(ctx context.Context, store StoreID, name", 1),
			"missing export: " + line(".", "type Flow "),
		}},
	} {
		dir, planted := tc.source(t)

		got, err := archtest.Exports(exportImporter, pathOf(tc.dir), dir, planted...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if bad := archtest.Violations(got, frozen[tc.dir]); !slices.Equal(bad, tc.want) {
			t.Errorf("%s: violations %q, want %q", tc.name, bad, tc.want)
		}
	}
}
