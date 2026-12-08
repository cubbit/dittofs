package stress

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var stressSeed = flag.Uint64("stress.seed", 0, "run only this seed of each scenario instead of the fixed list")

// stressSeeds are the seeds every run of the scenarios replays.
var stressSeeds = []uint64{1, 2, 3}

// Every scenario, over a local directory, leaves the tree its model expects.
// The real filesystem is the oracle the model must agree with.
func TestScenariosOverDir(t *testing.T) {
	seeds := stressSeeds
	if *stressSeed != 0 {
		seeds = []uint64{*stressSeed}
	}
	for _, s := range Scenarios() {
		for _, seed := range seeds {
			t.Run(fmt.Sprintf("%s/seed=%d", s.Name, seed), func(t *testing.T) {
				fig, err := Run(t.Context(), s, dirClients(t.TempDir()), NewModel(), seed, Small(), NewRecorder())
				if err != nil {
					t.Fatalf("%v; rerun it with -stress.seed=%d", err, seed)
				}
				t.Logf("seed %d: %v", seed, fig)
			})
		}
	}
}

// dirClients is the small scale's clients, each a path driver over root.
func dirClients(root string) []Driver {
	ds := make([]Driver, Small().Clients)
	for i := range ds {
		ds[i] = Dir(root)
	}

	return ds
}

// A failing run names its scenario and its seed, so it can be replayed.
func TestRunNamesTheScenarioAndTheSeed(t *testing.T) {
	const seed = 42
	missing := filepath.Join(t.TempDir(), "absent")
	_, err := Run(t.Context(), Scenarios()[0], []Driver{Dir(missing)}, NewModel(), seed, Small(), NewRecorder())
	want := fmt.Sprintf("scenario tree, seed %d:", seed)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run over a missing root: error %v, want one containing %q", err, want)
	}
}

// Check finds each kind of difference a hand edit leaves after the tree
// scenario, and names where it is.
func TestCheckFindsEachDifference(t *testing.T) {
	const seed = 5
	cases := []struct {
		name string
		edit func(t *testing.T, root, file string, size int64) string // returns the text the error must hold
	}{
		{"a file a byte short", func(t *testing.T, root, file string, size int64) string {
			if err := os.Truncate(filepath.Join(root, file), size-1); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%s: size %d, the model has %d", file, size-1, size)
		}},
		{"a byte changed at a seeded offset", func(t *testing.T, root, file string, size int64) string {
			off := rand.New(rand.NewPCG(seed, 1)).Int64N(size)
			f, err := os.OpenFile(filepath.Join(root, file), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			var b [1]byte
			if _, err := f.ReadAt(b[:], off); err != nil {
				t.Fatal(err)
			}
			b[0] ^= 0xff
			if _, err := f.WriteAt(b[:], off); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%s: differs at offset %d:", file, off)
		}},
		{"an entry missing", func(t *testing.T, root, file string, _ int64) string {
			if err := os.Remove(filepath.Join(root, file)); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%s: missing, the model has it", file)
		}},
		{"an entry extra", func(t *testing.T, root, _ string, _ int64) string {
			if err := os.WriteFile(filepath.Join(root, "extra"), nil, fileMode); err != nil {
				t.Fatal(err)
			}
			return "extra: an entry the model does not have"
		}},
		{"a file that is a directory", func(t *testing.T, root, file string, _ int64) string {
			if err := os.Remove(filepath.Join(root, file)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, file), dirMode); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%s: a directory, the model has a file", file)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			m := NewModel()
			if _, err := Run(t.Context(), Scenarios()[0], []Driver{Dir(root)}, m, seed, Small(), NewRecorder()); err != nil {
				t.Fatalf("the tree scenario before the edit: %v", err)
			}
			file, size := largestFile(m)
			if size < 2 {
				t.Fatalf("seed %d wrote no file of 2 bytes or more (largest %s, %d bytes); pick another seed", seed, file, size)
			}
			want := c.edit(t, root, file, size)
			err := Check(t.Context(), Dir(root), m)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Check after the edit: error %v, want one containing %q", err, want)
			}
		})
	}
}

// largestFile is the model's largest file and its size, the first by path
// among equals.
func largestFile(m *Model) (string, int64) {
	var file string
	var size int64 = -1
	for _, p := range slices.Sorted(maps.Keys(m.nodes)) {
		if n := m.nodes[p]; !n.dir && n.size > size {
			file, size = p, n.size
		}
	}

	return file, size
}

// One seed gives the same calls with the same bytes, run after run, and
// another seed gives other calls, in every scenario.
func TestScenariosAreDeterministic(t *testing.T) {
	for _, s := range Scenarios() {
		t.Run(s.Name, func(t *testing.T) {
			trace := func(seed uint64) []string {
				var log []string
				d := traceDriver{d: Dir(t.TempDir()), log: &log}
				if _, err := Run(t.Context(), s, []Driver{d}, NewModel(), seed, Small(), NewRecorder()); err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				return log
			}

			a, b := trace(7), trace(7)
			for i := range max(len(a), len(b)) {
				if i >= len(a) || i >= len(b) || a[i] != b[i] {
					t.Fatalf("seed 7, call %d: first run %q, second run %q", i, at(a, i), at(b, i))
				}
			}
			if other := trace(8); slices.Equal(a, other) {
				t.Fatalf("seeds 7 and 8 made the same %d calls, want different ones", len(a))
			}
		})
	}
}

func at(log []string, i int) string {
	if i < len(log) {
		return log[i]
	}

	return "(no call)"
}

// traceDriver passes each call through to d and appends it, with a checksum
// of the bytes written, to log.
type traceDriver struct {
	d   Driver
	log *[]string
}

func (t traceDriver) add(format string, args ...any) {
	*t.log = append(*t.log, fmt.Sprintf(format, args...))
}

func (t traceDriver) Mkdir(ctx context.Context, p string) error {
	t.add("mkdir %s", p)
	return t.d.Mkdir(ctx, p)
}

func (t traceDriver) Create(ctx context.Context, p string) (File, error) {
	t.add("create %s", p)
	f, err := t.d.Create(ctx, p)
	if err != nil {
		return nil, err
	}
	return traceFile{f: f, path: p, t: t}, nil
}

func (t traceDriver) Open(ctx context.Context, p string) (File, error) {
	t.add("open %s", p)
	f, err := t.d.Open(ctx, p)
	if err != nil {
		return nil, err
	}
	return traceFile{f: f, path: p, t: t}, nil
}

func (t traceDriver) Rename(ctx context.Context, from, to string) error {
	t.add("rename %s %s", from, to)
	return t.d.Rename(ctx, from, to)
}

func (t traceDriver) Remove(ctx context.Context, p string) error {
	t.add("remove %s", p)
	return t.d.Remove(ctx, p)
}

func (t traceDriver) ReadDir(ctx context.Context, p string) ([]Entry, error) {
	t.add("readdir %s", p)
	return t.d.ReadDir(ctx, p)
}

func (t traceDriver) Stat(ctx context.Context, p string) (Entry, error) {
	t.add("stat %s", p)
	return t.d.Stat(ctx, p)
}

type traceFile struct {
	f    File
	path string
	t    traceDriver
}

func (f traceFile) WriteAt(ctx context.Context, p []byte, off int64) error {
	f.t.add("write %s off=%d len=%d crc=%08x", f.path, off, len(p), crc32.ChecksumIEEE(p))
	return f.f.WriteAt(ctx, p, off)
}

func (f traceFile) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	f.t.add("read %s off=%d len=%d", f.path, off, len(p))
	return f.f.ReadAt(ctx, p, off)
}

func (f traceFile) Truncate(ctx context.Context, size int64) error {
	f.t.add("truncate %s %d", f.path, size)
	return f.f.Truncate(ctx, size)
}

func (f traceFile) Sync(ctx context.Context) error {
	f.t.add("sync %s", f.path)
	return f.f.Sync(ctx)
}

func (f traceFile) Close(ctx context.Context) error {
	f.t.add("close %s", f.path)
	return f.f.Close(ctx)
}

// Overlapping writes of every fill, applied to a real file and to the model,
// read back alike: the model keeps what each overwrite leaves of the writes
// beneath it.
func TestModelOverwritesMatchTheFilesystem(t *testing.T) {
	const (
		writes   = 200
		span     = 64 << 10 // the range the writes land in
		maxWrite = 8 << 10
	)
	ctx := t.Context()
	d, m := Dir(t.TempDir()), NewModel()
	f, err := d.Create(ctx, "f")
	if err != nil {
		t.Fatal(err)
	}
	m.Create("f")
	rng := rand.New(rand.NewPCG(3, 0))
	buf := make([]byte, maxWrite)
	for range writes {
		n := 1 + rng.IntN(maxWrite)
		off := rng.Int64N(span)
		fill := Fill{Kind: FillKind(rng.IntN(int(fillKinds))), Seed: rng.Uint64()}
		fill.Bytes(buf[:n], 0)
		if err := f.WriteAt(ctx, buf[:n], off); err != nil {
			t.Fatal(err)
		}
		m.Write("f", off, int64(n), fill)
	}
	if err := f.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := Check(ctx, d, m); err != nil {
		t.Fatalf("Check after %d overlapping writes: %v", writes, err)
	}
}

// A write whose bytes the model keeps, overwritten in its middle, still
// checks back from them: the overwrite splits it and both pieces keep their
// bytes. Each write is recorded with a fill that did not make its bytes, so
// only the kept bytes check back.
func TestModelWriteDataSurvivesOverwrite(t *testing.T) {
	ctx := t.Context()
	d, m := Dir(t.TempDir()), NewModel()
	f, err := d.Create(ctx, "f")
	if err != nil {
		t.Fatal(err)
	}
	m.Create("f")
	notTheirs := Fill{Kind: FillZeros}
	whole := make([]byte, 4<<10)
	Fill{Kind: FillRandom, Seed: 7}.Bytes(whole, 0)
	if err := f.WriteAt(ctx, whole, 0); err != nil {
		t.Fatal(err)
	}
	m.WriteData("f", 0, whole, notTheirs)
	middle := make([]byte, 1<<10)
	Fill{Kind: FillRandom, Seed: 9}.Bytes(middle, 0)
	if err := f.WriteAt(ctx, middle, 1<<10); err != nil {
		t.Fatal(err)
	}
	m.WriteData("f", 1<<10, middle, notTheirs)
	if err := f.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := Check(ctx, d, m); err != nil {
		t.Fatalf("Check after a write over the middle of a kept one: %v", err)
	}
}

// A fill's bytes depend only on their distance from the write's start, so a
// write's tail made on its own equals the same bytes of the whole write.
func TestFillBytesAreOffsetStable(t *testing.T) {
	const n, cut = 1000, 333 // cut is no multiple of a word or a pattern
	for kind := range fillKinds {
		f := Fill{Kind: kind, Seed: 11}
		whole, tail := make([]byte, n), make([]byte, n-cut)
		f.Bytes(whole, 0)
		f.Bytes(tail, cut)
		if i := firstDiff(whole[cut:], tail); i >= 0 {
			t.Errorf("fill kind %d: byte %d made from offset %d is %#02x, made whole it is %#02x", kind, cut+i, cut, tail[i], whole[cut+i])
		}
	}
}

// The recorder's percentiles are nearest-rank over the calls it observed.
func TestRecorderPercentileIsNearestRank(t *testing.T) {
	cases := []struct {
		calls int
		p     int
		want  time.Duration
	}{
		{100, 99, 99 * time.Millisecond},
		{100, 50, 50 * time.Millisecond},
		{200, 99, 198 * time.Millisecond},
		{10, 99, 10 * time.Millisecond}, // rank 9.9 rounds up
		{10, 50, 5 * time.Millisecond},
		{1, 99, 1 * time.Millisecond},
		{0, 99, 0},
	}
	for _, c := range cases {
		r := NewRecorder()
		took := make([]time.Duration, c.calls)
		for i := range took {
			took[i] = time.Duration(i+1) * time.Millisecond
		}
		rand.New(rand.NewPCG(1, 0)).Shuffle(len(took), func(i, j int) { took[i], took[j] = took[j], took[i] })
		for _, d := range took {
			r.Observe(OpWrite, d, 0)
		}
		if got := r.Percentile(OpWrite, c.p); got != c.want {
			t.Errorf("p%d of %d calls taking 1ms to %dms: got %v, want %v", c.p, c.calls, c.calls, got, c.want)
		}
	}
}

// The path driver keeps the contract's error and end-of-file rules over the
// filesystem it wraps.
func TestDirKeepsTheContract(t *testing.T) {
	ctx := t.Context()
	d := Dir(t.TempDir())
	f, err := d.Create(ctx, "f")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close(ctx) }()
	if _, err := d.Create(ctx, "f"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("Create of an existing file: %v, want fs.ErrExist", err)
	}
	if _, err := d.Open(ctx, "absent"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of a missing file: %v, want fs.ErrNotExist", err)
	}

	const size = 10
	if err := f.WriteAt(ctx, make([]byte, size), 0); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		len     int
		off     int64
		wantN   int
		wantErr error
	}{
		{size, 0, size, nil},        // fills p, ending at the end: no error
		{size + 6, 0, size, io.EOF}, // runs past the end
		{1, size, 0, io.EOF},        // starts at the end
	} {
		n, err := f.ReadAt(ctx, make([]byte, c.len), c.off)
		if n != c.wantN || !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
			t.Errorf("ReadAt of %d bytes at %d: got %d, %v; want %d, %v", c.len, c.off, n, err, c.wantN, c.wantErr)
		}
	}

	if err := d.Mkdir(ctx, "dir"); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]Entry{".": {Name: ".", Dir: true}, "dir": {Name: "dir", Dir: true}, "f": {Name: "f", Size: size}} {
		if got, err := d.Stat(ctx, p); err != nil || got != want {
			t.Errorf("Stat(%q): got %+v, %v; want %+v", p, got, err, want)
		}
	}
}

// The package imports the standard library only, test files included, so a
// run through a mount needs nothing of the service it mounts.
func TestImportsStandardLibraryOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no Go file found here: %v", err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if first, _, _ := strings.Cut(p, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %q: package stress may import the standard library only", name, p)
			}
		}
	}
}

// Run checks the tree a scenario leaves: a model already holding a file the
// scenario never makes fails the run, and the error names the file, the
// scenario and the seed.
func TestRunChecksTheTree(t *testing.T) {
	const seed = 9
	m := NewModel()
	m.Create("ghost")
	_, err := Run(t.Context(), Scenarios()[0], []Driver{Dir(t.TempDir())}, m, seed, Small(), NewRecorder())
	want := fmt.Sprintf("scenario tree, seed %d: ghost: missing, the model has it", seed)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run with a model holding a file the scenario never makes: error %v, want one containing %q", err, want)
	}
}

// Check compares every byte of a file larger than one read, not only its
// first chunk.
func TestCheckReadsPastTheFirstChunk(t *testing.T) {
	const (
		size = 2*checkChunk + checkChunk/2
		off  = checkChunk + checkChunk/2 // in the second chunk
	)
	ctx := t.Context()
	root := t.TempDir()
	d, m := Dir(root), NewModel()
	fill := Fill{Kind: FillRandom, Seed: 13}
	buf := make([]byte, size)
	fill.Bytes(buf, 0)
	buf[off] ^= 0xff
	if err := os.WriteFile(filepath.Join(root, "f"), buf, fileMode); err != nil {
		t.Fatal(err)
	}
	m.Create("f")
	m.Write("f", 0, size, fill)

	err := Check(ctx, d, m)
	want := fmt.Sprintf("f: differs at offset %d:", off)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Check of a %d-byte file changed at offset %d: error %v, want one containing %q", size, off, err, want)
	}
}

// listingFault passes every call through to a real driver but rewrites each
// entry its ReadDir lists, as a listing built apart from Stat could get it
// wrong.
type listingFault struct {
	Driver
	edit func(Entry) Entry
}

func (l listingFault) ReadDir(ctx context.Context, p string) ([]Entry, error) {
	ents, err := l.Driver.ReadDir(ctx, p)
	for i := range ents {
		ents[i] = l.edit(ents[i])
	}

	return ents, err
}

// Check compares each entry a directory lists with the model, its kind and a
// file's size, even when Stat describes it right.
func TestCheckComparesTheListing(t *testing.T) {
	const wrongSize = 7
	ctx := t.Context()
	root := t.TempDir()
	d, m := Dir(root), NewModel()
	if err := d.Mkdir(ctx, "dir"); err != nil {
		t.Fatal(err)
	}
	m.Mkdir("dir")
	if err := os.WriteFile(filepath.Join(root, "f"), nil, fileMode); err != nil {
		t.Fatal(err)
	}
	m.Create("f")

	cases := []struct {
		name string
		edit func(Entry) Entry
		want string
	}{
		{"every entry listed as a directory", func(e Entry) Entry { e.Dir = true; return e }, "f: a directory, the model has a file (listed)"},
		{"every entry listed as a file", func(e Entry) Entry { e.Dir = false; return e }, "dir: a file, the model has a directory (listed)"},
		{"a file listed with a wrong size", func(e Entry) Entry {
			if !e.Dir {
				e.Size = wrongSize
			}
			return e
		}, fmt.Sprintf("f: size %d, the model has 0 (listed)", wrongSize)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Check(ctx, listingFault{Driver: d, edit: c.edit}, m)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Check with %s: error %v, want one containing %q", c.name, err, c.want)
			}
		})
	}
}

// Timed records every call it passes through, on the driver and on each file
// it opens, and the bytes written and read.
func TestTimedRecordsEveryCall(t *testing.T) {
	const n = 10
	ctx := t.Context()
	rec := NewRecorder()
	d := Timed(Dir(t.TempDir()), rec)
	if err := d.Mkdir(ctx, "dir"); err != nil {
		t.Fatal(err)
	}
	f, err := d.Create(ctx, "f")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteAt(ctx, make([]byte, n), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if f, err = d.Open(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadAt(ctx, make([]byte, n), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Stat(ctx, "f"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ReadDir(ctx, "."); err != nil {
		t.Fatal(err)
	}
	if err := d.Rename(ctx, "f", "g"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, "g"); err != nil {
		t.Fatal(err)
	}

	fig := rec.Figures(time.Second)
	calls := map[Op]int{}
	for _, o := range fig.Ops {
		calls[o.Op] = o.Calls
	}
	want := map[Op]int{
		OpMkdir: 1, OpCreate: 1, OpOpen: 1, OpRename: 1, OpRemove: 1, OpReadDir: 1, OpStat: 1,
		OpWrite: 1, OpRead: 1, OpTruncate: 1, OpSync: 1, OpClose: 2,
	}
	if !maps.Equal(calls, want) {
		t.Errorf("calls recorded: got %v, want %v", calls, want)
	}
	if fig.Bytes != 2*n {
		t.Errorf("bytes recorded: got %d, want %d, one write and one read of %d", fig.Bytes, 2*n, n)
	}
}

// A pattern fill's byte at distance i from the write's start is the seeded
// hash of i modulo the period, from any offset and any length, across period
// boundaries.
func TestPatternFillRepeatsItsPeriod(t *testing.T) {
	const maxLen = 4 * maxPatternLen
	for _, seed := range []uint64{0, 1, 2, 31, maxPatternLen - 1, maxPatternLen, 1<<63 + 5} {
		period := int64(1 + seed%maxPatternLen)
		for _, off := range []int64{0, 1, period - 1, period, 3*period + 2} {
			for _, n := range []int{0, 1, int(period) - 1, int(period), int(period) + 1, maxLen} {
				p := make([]byte, n)
				Fill{Kind: FillPattern, Seed: seed}.Bytes(p, off)
				for i, b := range p {
					if want := byte(splitMix(seed + uint64((off+int64(i))%period))); b != want {
						t.Fatalf("seed %d, period %d, %d bytes from offset %d: byte %d is %#02x, want %#02x", seed, period, n, off, i, b, want)
					}
				}
			}
		}
	}
}

// The peak heap a run reports is never below the live heap after it, even
// when no call was sampled.
func TestFiguresPeakHeapIsAtLeastLive(t *testing.T) {
	fig := NewRecorder().Figures(time.Second)
	if fig.PeakHeap < fig.LiveHeap {
		t.Fatalf("PeakHeap %d B, LiveHeap %d B: want the peak at least the live heap", fig.PeakHeap, fig.LiveHeap)
	}
}

// errCreateFault is the error createFault answers.
var errCreateFault = errors.New("create refused on cue")

// createFault passes every call through to a real driver but refuses every
// Create.
type createFault struct{ Driver }

func (createFault) Create(context.Context, string) (File, error) { return nil, errCreateFault }

// A client of the clients scenario that fails is named in the run's error,
// beside the scenario and the seed.
func TestClientsNameTheClientThatFailed(t *testing.T) {
	const seed, failing = 4, 2
	ds := dirClients(t.TempDir())
	ds[failing] = createFault{ds[failing]}
	var clients Scenario
	for _, s := range Scenarios() {
		if s.Name == "clients" {
			clients = s
		}
	}
	_, err := Run(t.Context(), clients, ds, NewModel(), seed, Small(), NewRecorder())
	want := fmt.Sprintf("scenario clients, seed %d: client %d: create", seed, failing)
	if err == nil || !strings.Contains(err.Error(), want) || !errors.Is(err, errCreateFault) {
		t.Fatalf("clients with client %d refused every create: error %v, want one containing %q", failing, err, want)
	}
}

// losingRestart is Dir whose Restart loses the file at lost, as a server
// that kept everything but it would answer after a restart.
type losingRestart struct {
	Driver
	root, lost string
}

func (l losingRestart) Restart(context.Context) error {
	return os.Remove(filepath.Join(l.root, filepath.FromSlash(l.lost)))
}

// The restart scenario restarts a Restarter after the tree is built and
// checks what the server kept: a file the restart loses fails the run.
func TestRestartChecksWhatTheRestartKept(t *testing.T) {
	const seed, lost = 1, "overwrite"
	root := t.TempDir()
	d := losingRestart{Driver: Dir(root), root: root, lost: lost}
	_, err := Run(t.Context(), scenario(t, "restart"), []Driver{d}, NewModel(), seed, Small(), NewRecorder())
	want := lost + ": missing, the model has it"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("restart over a server that loses %s: error %v, want one containing %q", lost, err, want)
	}
}

// scenario is the scenario called name.
func scenario(t *testing.T, name string) Scenario {
	t.Helper()
	for _, s := range Scenarios() {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no scenario %q", name)
	return Scenario{}
}

// bufferFault passes every call through to a real driver, but wraps each file
// it opens with wrap, which misuses the buffer a write hands it as a broken
// write path could.
type bufferFault struct {
	Driver
	wrap func(File) File
}

func (b bufferFault) Create(ctx context.Context, p string) (File, error) {
	f, err := b.Driver.Create(ctx, p)
	if err != nil {
		return nil, err
	}

	return b.wrap(f), nil
}

func (b bufferFault) Open(ctx context.Context, p string) (File, error) {
	f, err := b.Driver.Open(ctx, p)
	if err != nil {
		return nil, err
	}

	return b.wrap(f), nil
}

// scribbled is the byte scribbleFile writes into the caller's buffer.
const scribbled = 0xab

// scribbleFile sets the first byte of the caller's buffer, then writes it.
type scribbleFile struct{ File }

func (s scribbleFile) WriteAt(ctx context.Context, p []byte, off int64) error {
	p[0] = scribbled
	return s.File.WriteAt(ctx, p, off)
}

// lagFile keeps the caller's buffer without copying it and writes it at the
// next call, as a write-back cache that does not copy would.
type lagFile struct {
	File
	held    []byte
	heldOff int64
}

func (l *lagFile) flush(ctx context.Context) error {
	if l.held == nil {
		return nil
	}
	err := l.File.WriteAt(ctx, l.held, l.heldOff)
	l.held = nil

	return err
}

func (l *lagFile) WriteAt(ctx context.Context, p []byte, off int64) error {
	err := l.flush(ctx)
	l.held, l.heldOff = p, off

	return err
}

func (l *lagFile) Sync(ctx context.Context) error {
	return errors.Join(l.flush(ctx), l.File.Sync(ctx))
}

func (l *lagFile) Close(ctx context.Context) error {
	return errors.Join(l.flush(ctx), l.File.Close(ctx))
}

// The large scenario checks the bytes it meant to write, not the buffer it
// handed the system: a write path that changes or keeps the caller's buffer
// fails the run.
func TestLargeChecksTheBytesItMeant(t *testing.T) {
	const seed, want = 1, "large/f0: differs at offset"
	for _, tc := range []struct {
		name string
		wrap func(File) File
	}{
		{"changes the buffer", func(f File) File { return scribbleFile{f} }},
		{"keeps the buffer", func(f File) File { return &lagFile{File: f} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := bufferFault{Driver: Dir(t.TempDir()), wrap: tc.wrap}
			_, err := Run(t.Context(), scenario(t, "large"), []Driver{d}, NewModel(), seed, Small(), NewRecorder())
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("large over a write path that %s: error %v, want one containing %q", tc.name, err, want)
			}
		})
	}
}
