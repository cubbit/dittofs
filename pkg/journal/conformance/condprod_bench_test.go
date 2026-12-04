//go:build journal_conformance && journal_bench

package conformance

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/journal/journaltest"
)

// Scratch experiment, never merged: loads that price the spare conditioner,
// run as three builds picked by -cp.arm (cond, nocond, fill).

// The scratch switches. ditto-run passes its flags to the build step too,
// which refuses flags of the test binary's own, and it passes no
// environment: so the build is picked by benchmark name (BenchmarkArm_*),
// the bench directory falls back to ~/journal-bench-data, and only a local
// functional run sets DITTOFS_SCRATCH_DIV to shrink the sustained and bulk
// rows.
var cpDiv = func() int64 {
	if n, err := strconv.ParseInt(os.Getenv("DITTOFS_SCRATCH_DIV"), 10, 64); err == nil && n > 0 {
		return n
	}
	return 1
}()

func TestMain(m *testing.M) {
	if os.Getenv(benchDirEnv) == "" {
		if home, err := os.UserHomeDir(); err == nil {
			if dir := home + "/journal-bench-data"; cpIsDir(dir) {
				_ = os.Setenv(benchDirEnv, dir)
			}
		}
	}
	before, ok := cpDeviceWrites()
	code := m.Run()
	if after, ok2 := cpDeviceWrites(); ok && ok2 {
		fmt.Printf("cp-device-write-MiB: %d\n", (after-before)/2048)
	}
	os.Exit(code)
}

func cpIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// cpArm runs every scratch load and the J1 rows the question needs under one
// build, set through the switch the journal reads at open and at each make.
func cpArm(b *testing.B, arm string) {
	b.Setenv("DITTOFS_SCRATCH_ARM", arm)
	fmt.Printf("cp-arm: %q\n", arm)
	b.Run("GradeSync", BenchmarkCP_GradeSync)
	b.Run("Warm", BenchmarkCP_Warm)
	b.Run("SustainedSync", BenchmarkCP_SustainedSync)
	b.Run("BulkPlusCommits", BenchmarkCP_BulkPlusCommits)
	b.Run("LargeSequential", BenchmarkJ1_LargeSequential)
	// J1's one-stream sequential rows, the sync pattern only: a name filter
	// one level deeper would leave the rows with no sub-benchmark unreported.
	b.Run("WriteSequential", func(b *testing.B) {
		jbForEachMode(b, []string{"sync"}, func(b *testing.B, spec jbSpec) {
			jbBurst(b, jbJournalJ1(b, spec), spec)
		})
	})
}

func BenchmarkArm_cond(b *testing.B)   { cpArm(b, "cond") }
func BenchmarkArm_nocond(b *testing.B) { cpArm(b, "nocond") }
func BenchmarkArm_fill(b *testing.B)   { cpArm(b, "fill") }

// cpDeviceWrites reads the sectors written so far to the block device the
// bench directory lives on, from sysfs; false where there is none.
func cpDeviceWrites() (uint64, bool) {
	dir := os.Getenv(benchDirEnv)
	if dir == "" {
		return 0, false
	}
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return 0, false
	}
	dev := uint64(st.Dev) //nolint:unconvert // int32 on darwin
	raw, err := os.ReadFile(fmt.Sprintf("/sys/dev/block/%d:%d/stat", unix.Major(dev), unix.Minor(dev)))
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(raw))
	const writeSectors = 6 // the stat file's seventh field
	if len(f) <= writeSectors {
		return 0, false
	}
	n, err := strconv.ParseUint(f[writeSectors], 10, 64)
	return n, err == nil
}

// cpSettle waits until the bench device has written nothing for cpQuiet, so
// a timed window starts with no background zero-fill or writeback of the
// setup still running, whatever the build. It polls the device's own write
// counter; where there is none it returns at once. It reports how long it
// waited.
func cpSettle(b *testing.B) time.Duration {
	b.Helper()
	const (
		cpPoll  = 250 * time.Millisecond
		cpQuiet = 2 * time.Second
		cpMax   = 5 * time.Minute // one generous backstop
	)
	start := time.Now()
	last, ok := cpDeviceWrites()
	if !ok {
		return 0
	}
	quietSince := time.Now()
	for time.Since(start) < cpMax {
		time.Sleep(cpPoll) // polling the real condition: the device's write counter
		now, _ := cpDeviceWrites()
		if now != last {
			last, quietSince = now, time.Now()
			continue
		}
		if time.Since(quietSince) >= cpQuiet {
			return time.Since(start)
		}
	}
	b.Logf("bench: the device never went quiet within %v", cpMax)
	return time.Since(start)
}

// cpOpen opens a journal of streams streams with writers writers placed as
// jbJournalOver places them, takes each stream's first segment with an
// untimed probe write and Sync per file, waits for the pool's refill and then
// for the device to go quiet.
func cpOpen(b *testing.B, streams, writers int) (jbJournal, cpWindow) {
	b.Helper()
	_, j, h, pool := jbOpen(b, streams)
	s := jbJournal{b: b, h: h, pool: pool, refused: new(atomic.Int64)}
	s.files = journaltest.FilesOver(writers, streams)
	p := make([]byte, 4<<10)
	for w := range writers {
		if _, err := s.write(w, jbProbeOff, p); err != nil {
			b.Fatalf("bench: probe writer %d's file: %v", w, err)
		}
		if err := s.sync(w); err != nil {
			b.Fatalf("bench: sync writer %d's probe: %v", w, err)
		}
	}
	if err := s.pool.WaitSpares(b.Context()); err != nil {
		b.Fatalf("bench: the pool's refill behind the first takes: %v", err)
	}
	settled := cpSettle(b)
	return s, cpWindow{j: j, settled: settled}
}

// cpWindow measures the timed window: the device bytes written inside it and
// the scratch counters' movement across it.
type cpWindow struct {
	j       *journal.Journal
	settled time.Duration
	dev     uint64
	devOK   bool
	before  map[string]int64
}

// start marks the window's start, just before the timer.
func (w cpWindow) start() cpWindow {
	w.dev, w.devOK = cpDeviceWrites()
	w.before = w.j.ScratchCounters()
	return w
}

func (w cpWindow) report(b *testing.B) {
	b.Helper()
	if after, ok := cpDeviceWrites(); w.devOK && ok {
		b.ReportMetric(float64((after-w.dev)/2048), "dev-write-MiB")
	}
	b.ReportMetric(w.settled.Seconds(), "settle-s")
	// What the setup did before the window: the grades the probes' takes got.
	for _, k := range []string{"takes-conditioned", "takes-allocated", "made-filled", "made-allocated"} {
		b.ReportMetric(float64(w.before[k]), "pre-"+k)
	}
	after := w.j.ScratchCounters()
	for k, v := range after {
		if k == "segments" {
			b.ReportMetric(float64(v), "c-segments-end")
			continue
		}
		b.ReportMetric(float64(v-w.before[k]), "c-"+k)
	}
}

// cpSample is one synced write: when it started, from the row's start, and how
// long write+Sync took.
type cpSample struct{ at, took time.Duration }

func cpReport(b *testing.B, all [][]cpSample, prefix string, split time.Duration) {
	b.Helper()
	var whole, early, late []time.Duration
	for _, s := range slices.Concat(all...) {
		whole = append(whole, s.took)
		if s.at < split {
			early = append(early, s.took)
		} else {
			late = append(late, s.took)
		}
	}
	q := func(d []time.Duration, pct int) float64 {
		if len(d) == 0 {
			return 0
		}
		slices.Sort(d)
		r := (pct*len(d) + 99) / 100
		return float64(d[max(r, 1)-1]) / float64(time.Microsecond)
	}
	b.ReportMetric(q(whole, 50), prefix+"p50-µs")
	b.ReportMetric(q(whole, 99), prefix+"p99-µs")
	b.ReportMetric(q(early, 99), prefix+"p99-early-µs")
	b.ReportMetric(q(late, 99), prefix+"p99-late-µs")
	b.ReportMetric(float64(len(whole)), prefix+"ops")
}

// BenchmarkCP_GradeSync prices one Sync into a segment by its grade on a
// quiet device: one stream, one writer, write+Sync in a loop into the
// stream's first segment, which the probe took from the open's stock —
// conditioned in the cond and fill builds, allocated in nocond. Nothing
// rolls and nothing runs in the background.
func BenchmarkCP_GradeSync(b *testing.B) {
	for _, c := range []struct {
		name  string
		block int
		total int64
	}{{"4k", 4 << 10, 16 << 20}, {"64k", 64 << 10, 64 << 20}} {
		b.Run(c.name, func(b *testing.B) {
			s, win := cpOpen(b, 1, 1)
			b.SetBytes(c.total)
			var all []cpSample
			win = win.start()
			b.ResetTimer()
			for iter := range b.N {
				start := time.Now()
				p := make([]byte, c.block)
				for off := int64(0); off < c.total; off += int64(c.block) {
					t0 := time.Now()
					if _, err := s.write(0, int64(iter)<<36+off, p); err != nil {
						b.Fatalf("bench: write: %v", err)
					}
					if err := s.sync(0); err != nil {
						b.Fatalf("bench: sync: %v", err)
					}
					all = append(all, cpSample{at: t0.Sub(start), took: time.Since(t0)})
				}
			}
			b.StopTimer()
			win.report(b)
			cpReport(b, [][]cpSample{all}, "sync-write-", time.Second)
		})
	}
}

// BenchmarkCP_Warm: 16 writers, one per stream, each overwriting its own
// 32 MiB region again and again with 256 KiB write+Sync, 1 GiB each: every
// stream rolls several times over segments whose records the overwrites have
// made dead, so reclamation, retirement and recycling can run — a journal
// past its first lap. The counters say whether they did.
func BenchmarkCP_Warm(b *testing.B) {
	const (
		streams   = 16
		block     = 256 << 10
		region    = int64(32 << 20)
		perWriter = int64(1 << 30)
	)
	s, win := cpOpen(b, streams, streams)
	b.SetBytes(perWriter * streams)
	all := make([][]cpSample, streams)
	var dur time.Duration
	win = win.start()
	b.ResetTimer()
	for range b.N {
		start := time.Now()
		jbParallel(b, streams, func(w int) error {
			p := make([]byte, block)
			for n := int64(0); n < perWriter; n += block {
				t0 := time.Now()
				if _, _, _, _, err := s.writeAll(w, n%region, p); err != nil {
					return err
				}
				if err := s.sync(w); err != nil {
					return err
				}
				all[w] = append(all[w], cpSample{at: t0.Sub(start), took: time.Since(t0)})
			}
			return nil
		})
		dur = time.Since(start)
	}
	b.StopTimer()
	win.report(b)
	cpReport(b, all, "sync-write-", dur/2)
}

// BenchmarkCP_SustainedSync: 16 writers, one per stream, each writing its own
// file sequentially with a Sync after every write. At 64k (128 MiB each) no
// stream rolls; at 256k (512 MiB each) every stream rolls about twice.
func BenchmarkCP_SustainedSync(b *testing.B) {
	for _, c := range []struct {
		name      string
		block     int
		perWriter int64
	}{{"64k", 64 << 10, 128 << 20}, {"256k", 256 << 10, 512 << 20}} {
		b.Run(c.name, func(b *testing.B) {
			const streams = 16
			s, win := cpOpen(b, streams, streams)
			c.perWriter /= cpDiv
			b.SetBytes(c.perWriter * streams)
			all := make([][]cpSample, streams)
			win = win.start()
			b.ResetTimer()
			for iter := range b.N {
				start := time.Now()
				jbParallel(b, streams, func(w int) error {
					p := make([]byte, c.block)
					for off := int64(0); off < c.perWriter; off += int64(c.block) {
						t0 := time.Now()
						if _, _, _, _, err := s.writeAll(w, int64(iter)<<36+off, p); err != nil {
							return err
						}
						if err := s.sync(w); err != nil {
							return err
						}
						all[w] = append(all[w], cpSample{at: t0.Sub(start), took: time.Since(t0)})
					}
					return nil
				})
			}
			b.StopTimer()
			win.report(b)
			cpReport(b, all, "sync-write-", 10*time.Second)
		})
	}
}

// BenchmarkCP_BulkPlusCommits: one bulk writer streams 8 GiB in 1 MiB writes
// on stream 0 with no Sync until its end, rolling every segment cap, while 15
// writers on the other streams each write 4 KiB and Sync in a loop.
func BenchmarkCP_BulkPlusCommits(b *testing.B) {
	const streams = 16
	bulk := int64(8<<30) / cpDiv
	s, win := cpOpen(b, streams, streams)
	b.SetBytes(bulk)
	all := make([][]cpSample, streams)
	win = win.start()
	b.ResetTimer()
	for iter := range b.N {
		var done atomic.Bool
		start := time.Now()
		jbParallel(b, streams, func(w int) error {
			if w == 0 {
				defer done.Store(true)
				p := make([]byte, 1<<20)
				for off := int64(0); off < bulk; off += int64(len(p)) {
					if _, _, _, _, err := s.writeAll(0, int64(iter)<<36+off, p); err != nil {
						return err
					}
				}
				return s.sync(0)
			}
			p := make([]byte, 4<<10)
			for off := int64(0); !done.Load(); off += int64(len(p)) {
				t0 := time.Now()
				if _, _, _, _, err := s.writeAll(w, int64(iter)<<36+off, p); err != nil {
					return err
				}
				if err := s.sync(w); err != nil {
					return err
				}
				all[w] = append(all[w], cpSample{at: t0.Sub(start), took: time.Since(t0)})
			}
			return nil
		})
	}
	b.StopTimer()
	win.report(b)
	cpReport(b, all, "commit-", 10*time.Second)
}
