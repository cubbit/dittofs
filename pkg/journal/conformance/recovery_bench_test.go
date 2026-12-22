//go:build journal_conformance && journal_bench

package conformance

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// The recovery benches of RFC 1's benchmarks and RFC 28's: J6 reopens a
// journal over held bytes from catalogs and by scan at three sizes, and J9
// runs the three workloads of the section's own list over the segments
// shape. Each is manual-tier by the plan's rule: registered here, recorded
// with the device's raw figures, the filesystem and mount options and the
// sync bound (the box jbPrintBox prints), gating nothing. J7, the reseed
// after a reopen, runs on real marks beside the offload rows
// (BenchmarkJ7_Reseed).

// benchJ6BytesEnv names the bytes of one J6 journal's held content,
// overriding the scale's own: "1g", "100g", "1t" or a bare byte count. Unset
// is the scale's held size — 1 GiB at the full sizes, which the row's flop
// on the reference device raises to the 100 GiB and 1 TiB ones it carries
// the same way, 64 MiB at the nightly small sizes, which stay minutes long.
const benchJ6BytesEnv = "JOURNAL_BENCH_J6_BYTES"

// jbHeld answers the bytes one J6 journal holds, its knob read once, with
// the three sizes RFC 28 §4.3 names ready to spell.
func jbHeld(b *testing.B) int64 {
	b.Helper()

	raw, ok := os.LookupEnv(benchJ6BytesEnv)
	if !ok {
		if os.Getenv(benchScaleEnv) == "small" {
			return 64 << 20
		}
		return 1 << 30
	}
	for suf, u := range map[string]int64{"t": 1 << 40, "g": 1 << 30, "m": 1 << 20, "k": 1 << 10} {
		var v int64
		if _, err := fmt.Sscanf(raw, "%d"+suf, &v); err == nil {
			return v * u
		}
	}
	var n int64
	if _, err := fmt.Sscanf(raw, "%d", &n); err == nil && n > 0 {
		return n
	}
	b.Fatalf("bench: %s=%q, want bytes like 1g, 100g, 1t or 1073741824", benchJ6BytesEnv, raw)
	return 0
}

// jbRecoveryDir builds one J6 journal over one writer's stream: held
// bytes block by block over disjoint extents — a fill per extent, so the
// entry count is the workload's own — synced, then closed, its directory
// left ready for the timed reopen. The fills' pattern is zeros: the open
// reads no payload the reopen's index way must serve, only what the first
// read asks for, and the row times the open, not a payload read.
func jbRecoveryDir(b *testing.B, held int64, block int) string {
	b.Helper()

	dir, j, h, pool := jbOpen(b, 1)
	id := journaltest.File(0)
	p := make([]byte, block)

	for off := int64(0); off < held; off += int64(block) {
		n := min(int64(block), held-off)
		if _, _, err := jbWriteWait(b.Context(), pool, h, id, off, p[:n]); err != nil {
			b.Fatalf("bench: write at %d: %v", off, err)
		}
	}
	if _, err := h.Sync(b.Context(), id); err != nil {
		b.Fatalf("bench: sync: %v", err)
	}
	if err := h.Close(); err != nil {
		b.Fatalf("bench: share close: %v", err)
	}
	if err := j.Close(); err != nil {
		b.Fatalf("bench: journal close: %v", err)
	}
	// The journal's own directory, as jbOpen made it: the name a reopen
	// takes.
	return dir
}

// jbReopen answers how long one reopen of dir took, the same call the
// production open makes with the same defaults, with the reopened journal's
// spare pool wait. The identity is read back untimed from the format file the
// shape's Init wrote — the figure a caller that reopens records, which a zero
// expect cannot stand in for: the open refuses one, whoever calls it.
func jbReopen(b *testing.B, dir string) (time.Duration, *journal.Journal, journaltest.SparesWait) {
	b.Helper()

	jbPrintBox(b, dir)
	id, _, ferr := journal.ReadFormat(b.Context(), dir)
	if ferr != nil {
		b.Fatalf("bench: read the format: %v", ferr)
	}
	var pool journaltest.SparesWait
	opts := []journal.Option{
		journal.WithClock(jbClock{origin: time.Now()}),
		journaltest.WithSparesReady(&pool),
	}
	start := time.Now()
	j, oerr := journal.Open(b.Context(), dir, journal.Version{}, id, nil, opts...)
	took := time.Since(start)
	if oerr != nil {
		b.Fatalf("bench: reopen: %v", oerr)
	}
	b.Cleanup(func() { _ = j.Close() })
	if err := j.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		b.Fatalf("bench: version limit: %v", err)
	}
	return took, j, pool
}

// BenchmarkJ6_ReopenFromCatalogs times the reopen of a clean journal that
// holds the row's bytes, its named segments answering by catalog — the
// journal's default recovery, whose proposed target at 1 TiB is a first read
// within 30 s (RFC 28 §4.3). The first read past the open is timed and
// reported beside it, so the row records both figures the target reads.
//
// The share open and first read follow the reopen before the spare pool's
// post-reopen wait, matching a restarted node that serves a read while the
// pool conditions; first-read-ms therefore includes any pool-conditioning
// contention. The wait runs with the timer stopped so the next iteration
// starts with the pool idle.
//
// decision: the rollout raises the one held size the scale names via
// JOURNAL_BENCH_J6_BYTES (1 GiB, 100 GiB, 1 TiB) rather than one body that
// writes every size in turn: one 1 TiB journal is already an hours-long
// write whose reopen the row times, and the manual run on the reference
// device chooses each size the box has room for. The shape pass re-reads
// everything it has just written, so at 1 GiB and 100 GiB the reopen
// serves from the page cache and its figure is a cache-warm one — the
// row's own fold note says the same of the pass; only the 1 TiB figure and
// a box run that first evicts it or the row's own words size a cold
// reopen's first read.
//
// decision: the rows run over the bench harness's own segment cap
// (journaltest.SegmentCap, 256 MiB), not the fixture's 1 MiB, so their
// figures are comparable only against other runs of the same harness, never
// against a conformance-cell figure or a smaller-cap run; the reopen-ms of
// two index-ways compares only at one and the same held size (the reopen's
// work grows with the entries, not the bytes alone).
func BenchmarkJ6_ReopenFromCatalogs(b *testing.B) {
	sc := jbSizes(b)
	held := jbHeld(b)
	block := jbWritenBlock(b, sc)

	b.SetBytes(held)
	dirs := make([]string, b.N)
	for i := range b.N {
		dirs[i] = jbRecoveryDir(b, held, block)
	}
	b.ResetTimer()
	for i := range b.N {
		took, j, pool := jbReopen(b, dirs[i])
		b.ReportMetric(float64(took.Microseconds())/1e3, "reopen-ms")
		h, err := j.Share(journaltest.Tag(0), 0, journal.Version{})
		if err != nil {
			b.Fatalf("bench: share: %v", err)
		}
		p := make([]byte, 64<<10)
		readStart := time.Now()
		if _, _, _, _, err := h.ReadAt(b.Context(), journaltest.File(0), 0, p); err != nil {
			b.Fatalf("bench: first read: %v", err)
		}
		if i == 0 {
			b.ReportMetric(float64(time.Since(readStart).Microseconds())/1e3, "first-read-ms")
		}
		// The first read above already overlapped any pool conditioning; this
		// wait only ensures the next iteration reopens with the pool idle.
		b.StopTimer()
		jbWaitPoolIdle(b, pool)
		b.StartTimer()
	}
}

// BenchmarkJ6_ReopenByScan times the same reopen with every sealed
// segment demoted to a scan: the last byte of each sealed trailer flipped
// before the reopen, the edit from outside no rule of the journal saw — a
// footer that does not verify is only no footer (the rule
// TestRFC28C_TrailerTorn pins), so the open reads every segment's records
// by walk, reports no damage and serves them all. The active segment every
// open scans anyway, so after the flips nothing is left to read by catalog,
// which the recovery stats the row asserts confirm: the whole journal reads
// by scan, the J6 by-scan way, against the catalog row's whole-journal read.
func BenchmarkJ6_ReopenByScan(b *testing.B) {
	sc := jbSizes(b)
	held := jbHeld(b)
	block := jbWritenBlock(b, sc)

	b.SetBytes(held)
	dirs := make([]string, b.N)
	for i := range b.N {
		dirs[i] = jbRecoveryDir(b, held, block)
	}
	b.ResetTimer()
	for i := range b.N {
		b.StopTimer()
		jbTornTrailers(b, dirs[i])
		// The reopen alone is the timed region, the flips untimed, so the
		// row's reopen-ms compares with the catalog leg's at the same
		// size; the demotion asserts are the open's own recovery stats,
		// read untimed.
		b.StartTimer()
		took, j, pool := jbReopen(b, dirs[i])
		b.StopTimer()
		jbWaitPoolIdle(b, pool)
		st := j.Stats().Recovery
		if st.CatalogSegments != 0 {
			b.Fatalf("bench: %d segments read by catalog, want 0: every sealed trailer is torn", st.CatalogSegments)
		}
		if st.ScannedSegments < 2 {
			b.Fatalf("bench: %d segments scanned, want at least the sealed set beside the active one, so the flip demoted what a catalog would answer", st.ScannedSegments)
		}
		b.ReportMetric(float64(took.Microseconds())/1e3, "reopen-ms")
	}
	b.StopTimer()
}

// jbTornTrailers flips the last byte of every sealed segment's trailer in
// dir, through the plain filesystem — the edit from outside the journal.
// Each trailer's checksum fails, each footer answers as no footer, and the
// reopen scans every segment. The newest .seg is the active stream's, whose
// trailer is a spare's zeros — no seal wrote one — and whose bytes the
// open scans whatever the row does, so it stays untouched.
func jbTornTrailers(b *testing.B, dir string) {
	b.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		b.Fatalf("bench: list %s: %v", dir, err)
	}
	var segs []string
	for _, e := range entries {
		if name := e.Name(); filepath.Ext(name) == ".seg" {
			segs = append(segs, name)
		}
	}
	if len(segs) < 2 {
		b.Fatalf("bench: %s holds %d segments, want the active one and at least one sealed beside it", dir, len(segs))
	}
	slices.Sort(segs)
	for _, name := range segs[:len(segs)-1] { // all but the newest: the active segment's
		path := filepath.Join(dir, name)
		st, err := os.Stat(path)
		if err != nil {
			b.Fatalf("bench: stat %s: %v", path, err)
		}
		if st.Size() == 0 {
			continue // a shape whose first segment never sealed: nothing to flip
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			b.Fatalf("bench: open %s: %v", path, err)
		}
		var one [1]byte
		if _, err := f.ReadAt(one[:], st.Size()-1); err != nil {
			b.Fatalf("bench: read the trailer's last byte: %v", err)
		}
		if _, err := f.WriteAt([]byte{one[0] ^ 0xff}, st.Size()-1); err != nil {
			b.Fatalf("bench: flip the trailer's last byte: %v", err)
		}
		if err := f.Close(); err != nil {
			b.Fatalf("bench: close %s: %v", path, err)
		}
	}
}

// jbWritenBlock answers the largest block the scale writes, the recovery
// shape's own: one journal of whole blocks, its extents merged as few as the
// boundaries let.
func jbWritenBlock(b *testing.B, sc jbScale) int {
	b.Helper()

	for i := len(jbBlocks) - 1; i >= 0; i-- {
		if slices.Contains(sc.blocks, jbBlocks[i].name) {
			return jbBlocks[i].bytes
		}
	}
	b.Fatalf("bench: the scale names no block")
	return 0
}

// The J9 workloads of RFC 28 §2.6, over the segments shape each: COMMIT
// latency — one small file written then synced, the client's commit — whose
// median and p99 its row reports; the large sequential stream, J1's own
// large-file row holding the §9.6 shape (BenchmarkJ1_LargeSequential, its
// JOURNAL_BENCH_LARGE_BYTES spelling the size); and the random in-place
// overwrite leg over one long-lived file, the row at the foot below.
// Comparison with a staging-file shape is the row's gate (§2.6) and has no
// second shape to run yet: nothing builds it, so the rows measure the
// segments shape alone until one is proposed for measurement.

// benchJ9FilesEnv names the count of one J9 small-file commit leg's files
// per iteration, its small-file throughput the row reports beside the
// latency. Unset is the scale's own count.
const benchJ9FilesEnv = "JOURNAL_BENCH_J9_FILES"

func jbJ9Files(b *testing.B) int {
	b.Helper()

	if v := os.Getenv(benchJ9FilesEnv); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			return n
		}
		b.Fatalf("bench: %s=%q, want a count of 1 or more", benchJ9FilesEnv, v)
	}
	if os.Getenv(benchScaleEnv) == "small" {
		return 1_000
	}
	return 10_000
}

// BenchmarkJ9_SmallFileCommit writes one small file per commit and syncs it,
// reporting the commit latency's median and p99 and the files per second its
// run carried — the §2.6 workload a client's COMMIT makes of the journal.
// One write of 4 KiB per file, one sync per file, no two files sharing a
// FileID: the commit's latency is the write's and the sync's together, the
// group commit's the row's other halves own.
func BenchmarkJ9_SmallFileCommit(b *testing.B) {
	_, _, h, pool := jbOpen(b, 1)

	files := jbJ9Files(b)
	size := 4096
	p := make([]byte, size)
	commits := make([]time.Duration, 0, files*b.N)
	// Each file's ID made before the timer: the timed loop's write and sync
	// name one file per commit, and journaltest.File formats a string on
	// every call, a cost no raw twin of the row carries.
	ids := make([]journal.FileID, files)
	for i := range ids {
		ids[i] = journaltest.File(i)
	}

	var parked time.Duration
	var waits int64
	b.SetBytes(int64(files * size))
	b.ResetTimer()
	for range b.N {
		for i := range files {
			id := ids[i]
			start := time.Now()
			park, waitCount, err := jbWriteWait(b.Context(), pool, h, id, 0, p)
			if err != nil {
				b.Fatalf("bench: write file %d: %v", i, err)
			}
			if _, err := h.Sync(b.Context(), id); err != nil {
				b.Fatalf("bench: sync file %d: %v", i, err)
			}
			commits = append(commits, time.Since(start))
			parked += park
			waits += waitCount
		}
	}
	b.StopTimer()

	jbReportP99(b, [][]time.Duration{commits}, "p99-commit-µs")
	slices.Sort(commits)
	b.ReportMetric(float64(commits[len(commits)/2].Microseconds())/1e3, "median-commit-ms")
	b.ReportMetric(float64(files)*float64(b.N)/b.Elapsed().Seconds(), "files-per-sec")
	b.ReportMetric(float64(parked.Microseconds())/1e3/float64(b.N), "spare-wait-ms/iter")
	b.ReportMetric(float64(waits)/float64(b.N), "spare-waits/iter")
}

// BenchmarkJ9_RandomOverwrites is the third of the workloads the shape
// gate measures, over the segments shape: random in-place overwrites
// inside one large file behind one long-lived handle, THEN READ COLD —
// the two legs its row of the shape-gate table names, each reported on
// its own: the overwrites first, one writer stream of 64 KiB blocks
// drawn anywhere in the file's created span, their per-call latency at
// the median and p99; then, once per iteration, the whole file read
// back block by block, its cold-read latency the row's second leg. The
// span is the scale's own large-stream figure — 512 MiB at the small
// sizes, 30 GiB at the full — and JOURNAL_BENCH_J9_OVERWRITE_BYTES (a
// 64 KiB multiple) spells a bigger one the way the other rows' knobs do;
// a span past several segment caps is what exercises the roll the
// workload shapes. The bytes SetBytes names are the overwrites' own — 64
// calls of one block — not the whole span, which the create pass wrote
// untimed.
func BenchmarkJ9_RandomOverwrites(b *testing.B) {
	_, _, h, pool := jbOpen(b, 16)

	const block = 64 << 10
	span := jbSizes(b).largeStream
	if v := os.Getenv(benchJ9SpanEnv); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n%(64<<10) != 0 {
			b.Fatalf("bench: %s=%q, want a 64 KiB-multiple byte count", benchJ9SpanEnv, v)
		}
		span = n
	}
	id := journaltest.File(0)

	b.StopTimer()
	// The created span, written and synced untimed: the timed legs
	// rewrite and read it, the steady state the workload measures.
	p := make([]byte, block)
	for off := int64(0); off < span; off += block {
		if _, _, err := jbWriteWait(b.Context(), pool, h, id, off, p); err != nil {
			b.Fatalf("bench: the file's create write at %d: %v", off, err)
		}
	}
	if _, err := h.Sync(b.Context(), id); err != nil {
		b.Fatalf("bench: the file's create sync: %v", err)
	}
	jbWaitPoolIdle(b, pool)
	b.StartTimer()

	rng := rand.New(rand.NewPCG(0, 7))
	b.SetBytes(64 * block)
	overwrites := make([]time.Duration, 0, 64*b.N)
	coldReads := make([]time.Duration, 0, b.N)
	readback := make([]byte, block)
	var parked time.Duration
	var waits int64
	b.ResetTimer()
	for range b.N {
		for range 64 {
			off := int64(rng.IntN(int(span/block))) * block
			start := time.Now()
			park, waitCount, err := jbWriteWait(b.Context(), pool, h, id, off, p)
			if err != nil {
				b.Fatalf("bench: the overwrite at %d: %v", off, err)
			}
			overwrites = append(overwrites, time.Since(start))
			parked += park
			waits += waitCount
		}
		// The cold read: the whole file read back block by block after
		// its overwrites, one whole-span pass per iteration — the second
		// leg the workload's own row names, timed on its own beside the
		// benchmark's own clock, so ns/op and the overwrite MB/s describe
		// the overwrites alone and the read carries its own metrics. A
		// warm cache serves most of it at the small sizes, exactly as
		// the J6 row's caveat says of its own reopen; a box run that
		// wants the cold figure evicts the file first.
		b.StopTimer()
		start := time.Now()
		for off := int64(0); off < span; off += block {
			if _, _, _, _, err := h.ReadAt(b.Context(), id, off, readback); err != nil {
				b.Fatalf("bench: the cold read at %d: %v", off, err)
			}
		}
		coldReads = append(coldReads, time.Since(start))
		b.StartTimer()
	}
	b.StopTimer()

	jbReportP99(b, [][]time.Duration{overwrites}, "p99-overwrite-µs")
	slices.Sort(overwrites)
	b.ReportMetric(float64(overwrites[len(overwrites)/2].Microseconds())/1e3, "median-overwrite-ms")
	slices.Sort(coldReads)
	b.ReportMetric(float64(coldReads[len(coldReads)/2].Microseconds())/1e3, "median-coldread-ms")
	jbReportP99(b, [][]time.Duration{coldReads}, "p99-coldread-µs")
	b.ReportMetric(float64(parked.Microseconds())/1e3/float64(b.N), "spare-wait-ms/iter")
	b.ReportMetric(float64(waits)/float64(b.N), "spare-waits/iter")
}

// benchJ9SpanEnv names the span of one J9 overwrite leg, in bytes: a 64 KiB
// multiple. Unset is the scale's own large-stream figure.
const benchJ9SpanEnv = "JOURNAL_BENCH_J9_OVERWRITE_BYTES"
