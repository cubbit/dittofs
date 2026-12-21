//go:build journal_conformance && journal_bench

package conformance

import (
	"context"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
	"github.com/cubbit/dittofs/pkg/journal/journaltest/staging"
)

// The staging-file rows of J9 (RFC 28 §2.6, shape B). Each row mirrors its
// segments counterpart over the staging candidate in
// pkg/journal/journaltest/staging, on the same bench root and scale: the small
// file commit, the large sequential stream, the random in-place overwrite
// leg, the reopen after held bytes (the J6 leg), and the space amplification
// under an eviction-heavy load (the J8 leg). The segments side is the
// existing BenchmarkJ9_SmallFileCommit, BenchmarkJ1_LargeSequential,
// BenchmarkJ9_RandomOverwrites, BenchmarkJ6_ReopenFromCatalogs and
// BenchmarkJ8_RepackAmplification.
//
// decision: the staging rows create a real directory through the same
// platform storage as the journal and refuse a RAM-backed filesystem through
// jbBase, so their figures compare only with rows run on the same device.

var jbStagingInstall = journal.InstallationID{'j', 'b', 's', 't', 'a', 'g'}

func jbStagingSettings(maxBytes int64, set func(*staging.Settings)) staging.Settings {
	s := staging.Settings{
		Identity:     journal.JournalID{'j', 'b', 's', 't', 'a', 'g'},
		Installation: jbStagingInstall,
		MaxBytes:     maxBytes,
	}
	if set != nil {
		set(&s)
	}
	return s
}

func jbStagingInit(b *testing.B, dir string, s staging.Settings) {
	b.Helper()
	if err := staging.InitDir(b.Context(), dir, s); err != nil {
		b.Fatalf("bench: staging init: %v", err)
	}
}

func jbStagingOpen(b *testing.B, dir string, s staging.Settings) (*staging.Store, *staging.Handle) {
	b.Helper()
	st, err := staging.OpenDir(b.Context(), dir, s)
	if err != nil {
		b.Fatalf("bench: staging open: %v", err)
	}
	if err := st.SetVersionLimit(journal.Version{Counter: 1 << 62}); err != nil {
		b.Fatalf("bench: staging version limit: %v", err)
	}
	h, err := st.Share(journal.ShareTag(1), 0, journal.Version{})
	if err != nil {
		b.Fatalf("bench: staging share: %v", err)
	}
	return st, h
}

func jbStagingDir(b *testing.B, name string) (string, staging.Settings) {
	b.Helper()
	dir := filepath.Join(jbBase(b), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		b.Fatalf("bench: staging directory: %v", err)
	}
	return dir, jbStagingSettings(0, nil)
}

// BenchmarkJ9_SmallFileCommitStaging is the §2.6 small-file commit workload
// over the staging-file shape: one 4 KiB file written and synced per commit.
func BenchmarkJ9_SmallFileCommitStaging(b *testing.B) {
	dir, s := jbStagingDir(b, "staging")
	jbStagingInit(b, dir, s)
	st, h := jbStagingOpen(b, dir, s)
	b.Cleanup(func() { _ = st.Close() })

	files := jbJ9Files(b)
	const size = 4096
	p := make([]byte, size)
	commits := make([]time.Duration, 0, files*b.N)
	ids := make([]journal.FileID, files)
	for i := range ids {
		ids[i] = journaltest.File(i)
	}
	b.SetBytes(int64(files * size))
	b.ResetTimer()
	for range b.N {
		for i := range files {
			id := ids[i]
			start := time.Now()
			if _, err := h.WriteAt(b.Context(), id, 0, p, 0); err != nil {
				b.Fatalf("bench: write file %d: %v", i, err)
			}
			if _, err := h.Sync(b.Context(), id); err != nil {
				b.Fatalf("bench: sync file %d: %v", i, err)
			}
			commits = append(commits, time.Since(start))
		}
	}
	b.StopTimer()
	jbReportP99(b, [][]time.Duration{commits}, "p99-commit-µs")
	slices.Sort(commits)
	b.ReportMetric(float64(commits[len(commits)/2].Microseconds())/1e3, "median-commit-ms")
	b.ReportMetric(float64(files)*float64(b.N)/b.Elapsed().Seconds(), "files-per-sec")
}

// stagingSink adapts a staging handle to jbSink for the shared large-row body.
type stagingSink struct {
	h  *staging.Handle
	id journal.FileID
}

func (s stagingSink) write(_ int, off int64, p []byte) (time.Duration, error) {
	start := time.Now()
	_, err := s.h.WriteAt(context.Background(), s.id, off, p, 0)
	return time.Since(start), err
}

func (s stagingSink) sync(_ int) error {
	_, err := s.h.Sync(context.Background(), s.id)
	return err
}

// BenchmarkJ9_LargeSequentialStaging is J9's large sequential stream over the
// staging-file shape: one file, scale-sized blocks, one sync at the end,
// with the J1 large-row metrics.
func BenchmarkJ9_LargeSequentialStaging(b *testing.B) {
	dir, s := jbStagingDir(b, "staging")
	jbStagingInit(b, dir, s)
	st, h := jbStagingOpen(b, dir, s)
	b.Cleanup(func() { _ = st.Close() })
	jbLarge(b, stagingSink{h: h, id: journaltest.File(0)}, jbSizes(b).scalingBlock, jbLargeStream(b))
}

// BenchmarkJ9_RandomOverwritesStaging is J9's third workload over the
// staging-file shape: 64 random 64 KiB overwrites in one long-lived file, then
// the whole span read cold, block by block.
func BenchmarkJ9_RandomOverwritesStaging(b *testing.B) {
	dir, s := jbStagingDir(b, "staging")
	jbStagingInit(b, dir, s)
	st, h := jbStagingOpen(b, dir, s)
	b.Cleanup(func() { _ = st.Close() })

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
	p := make([]byte, block)
	for off := int64(0); off < span; off += block {
		if _, err := h.WriteAt(b.Context(), id, off, p, 0); err != nil {
			b.Fatalf("bench: the create write at %d: %v", off, err)
		}
	}
	if _, err := h.Sync(b.Context(), id); err != nil {
		b.Fatalf("bench: the create sync: %v", err)
	}
	b.StartTimer()

	rng := rand.New(rand.NewPCG(0, 7))
	b.SetBytes(64 * block)
	overwrites := make([]time.Duration, 0, 64*b.N)
	coldReads := make([]time.Duration, 0, b.N)
	readback := make([]byte, block)
	b.ResetTimer()
	for range b.N {
		for range 64 {
			off := int64(rng.IntN(int(span/block))) * block
			start := time.Now()
			if _, err := h.WriteAt(b.Context(), id, off, p, 0); err != nil {
				b.Fatalf("bench: the overwrite at %d: %v", off, err)
			}
			overwrites = append(overwrites, time.Since(start))
		}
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
}

// BenchmarkJ9_ReopenStaging is the J6 recovery leg over the staging-file
// shape: reopen after the scale's held bytes, written block by block and
// synced, reporting the reopen time and the slice count it rebuilt.
func BenchmarkJ9_ReopenStaging(b *testing.B) {
	sc := jbSizes(b)
	held := jbHeld(b)
	block := jbWritenBlock(b, sc)
	dirs := make([]string, b.N)
	settings := make([]staging.Settings, b.N)
	for i := range b.N {
		dir, s := jbStagingDir(b, "staging-reopen")
		dirs[i], settings[i] = dir, s
		jbStagingInit(b, dir, s)
		st, h := jbStagingOpen(b, dir, s)
		id := journaltest.File(0)
		p := make([]byte, block)
		for off := int64(0); off < held; off += int64(block) {
			n := int(min(int64(block), held-off))
			if _, err := h.WriteAt(b.Context(), id, off, p[:n], 0); err != nil {
				b.Fatalf("bench: staging write at %d: %v", off, err)
			}
		}
		if _, err := h.Sync(b.Context(), id); err != nil {
			b.Fatalf("bench: staging sync: %v", err)
		}
		if err := st.Close(); err != nil {
			b.Fatalf("bench: staging close: %v", err)
		}
	}
	b.SetBytes(held)
	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		st, err := staging.OpenDir(b.Context(), dirs[i], settings[i])
		took := time.Since(start)
		if err != nil {
			b.Fatalf("bench: staging reopen: %v", err)
		}
		stt := st.Stats()
		b.ReportMetric(float64(took.Microseconds())/1e3, "reopen-ms")
		b.ReportMetric(float64(stt.Slices), "slices")
		_ = st.Close()
	}
}

// BenchmarkJ9_SpaceAmplificationStaging is the J8 leg over the staging-file
// shape: a steady-state eviction-heavy loop writes blocks and releases old
// chunks, then reports local slice bytes allocated per payload byte held.
func BenchmarkJ9_SpaceAmplificationStaging(b *testing.B) {
	dir, s := jbStagingDir(b, "staging-space")
	jbStagingInit(b, dir, s)
	st, h := jbStagingOpen(b, dir, s)
	b.Cleanup(func() { _ = st.Close() })

	const block = 64 << 10
	chunk := int64(1 << 20) // 16 blocks a chunk
	warm := 4
	burst := 8
	if os.Getenv(benchScaleEnv) == "full" {
		chunk = 4 << 20
		warm = 4
		burst = 32
	}
	blocksPerChunk := int(chunk / block)
	id := journaltest.File(0)
	p := make([]byte, block)
	nextOff := int64(0)
	oldest := int64(0)
	writeChunk := func() {
		for range blocksPerChunk {
			if _, err := h.WriteAt(b.Context(), id, nextOff, p, 0); err != nil {
				b.Fatalf("bench: write at %d: %v", nextOff, err)
			}
			nextOff += block
		}
		if _, err := h.Sync(b.Context(), id); err != nil {
			b.Fatalf("bench: sync chunk: %v", err)
		}
	}
	releaseChunk := func() {
		ext := journal.Extent{Off: oldest, Len: chunk}
		if err := h.MarkOffloaded(b.Context(), id, []journal.Extent{ext}, journal.Version{Counter: 1}, journal.Version{Counter: 1}); err != nil {
			b.Fatalf("bench: mark offloaded: %v", err)
		}
		if err := h.Release(b.Context(), id, []journal.Extent{ext}); err != nil {
			b.Fatalf("bench: release: %v", err)
		}
		oldest += chunk
	}
	for range warm {
		writeChunk()
	}
	b.SetBytes(chunk * int64(burst))
	b.ResetTimer()
	for range b.N {
		for range burst {
			writeChunk()
			releaseChunk()
		}
	}
	b.StopTimer()
	stats := st.Stats()
	if stats.HeldBytes <= 0 {
		b.Fatalf("bench: steady state holds no bytes")
	}
	b.ReportMetric(float64(stats.AllocatedBytes+stats.HeaderBytes)/float64(stats.HeldBytes), "allocated-per-held")
	b.ReportMetric(float64(stats.HeldBytes), "held-bytes")
	b.ReportMetric(float64(stats.Slices), "slices")
}
