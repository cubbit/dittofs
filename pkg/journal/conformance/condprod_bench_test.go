//go:build journal_conformance && journal_bench

package conformance

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Scratch experiment, not for merge: production-shaped loads to price the
// background conditioner against client syncs.

// cpSample is one synced write: when it started, from the row's start, and how
// long write+Sync took.
type cpSample struct{ at, took time.Duration }

// cpSplit is where the report splits the start-of-traffic transient from the
// rest.
const cpSplit = 10 * time.Second

func cpReport(b *testing.B, all [][]cpSample, prefix string) {
	b.Helper()
	var whole, early, late []time.Duration
	for _, s := range slices.Concat(all...) {
		whole = append(whole, s.took)
		if s.at < cpSplit {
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
	b.ReportMetric(q(early, 99), prefix+"p99-first10s-µs")
	b.ReportMetric(q(late, 99), prefix+"p99-after10s-µs")
	b.ReportMetric(float64(len(whole)), prefix+"ops")
}

// BenchmarkCP_SustainedSync: 16 writers, one per stream, each writing its
// own file sequentially with a Sync after every write, long enough that every
// stream rolls: a COMMIT-heavy NFS load past its first minute.
func BenchmarkCP_SustainedSync(b *testing.B) {
	for _, c := range []struct {
		name      string
		block     int
		perWriter int64
	}{{"64k", 64 << 10, 128 << 20}, {"256k", 256 << 10, 512 << 20}} {
		b.Run(c.name, func(b *testing.B) {
			const streams = 16
			s := jbJournalOver(b, streams, streams)
			b.SetBytes(c.perWriter * streams)
			all := make([][]cpSample, streams)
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
			cpReport(b, all, "sync-write-")
		})
	}
}

// BenchmarkCP_BulkPlusCommits: one bulk writer streams 8 GiB in 1 MiB writes
// on stream 0 with no Sync until its end, rolling every segment cap, while 15
// writers on the other streams each write 4 KiB and Sync in a loop: an ingest
// beside interactive COMMITs. The small writers' latency is the measure; the
// bulk's MB/s is the row's.
func BenchmarkCP_BulkPlusCommits(b *testing.B) {
	const (
		streams = 16
		bulk    = int64(8 << 30)
	)
	s := jbJournalOver(b, streams, streams)
	b.SetBytes(bulk)
	all := make([][]cpSample, streams)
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
	cpReport(b, all, "commit-")
}

// The scratch switches, as test flags because the queue passes no
// environment: -cp.arm picks the build (cond, nocond or fill) and
// -cp.benchdir stands in for the bench directory's variable.
var (
	cpArm      = flag.String("cp.arm", "", "scratch: cond, nocond or fill")
	cpBenchDir = flag.String("cp.benchdir", "", "scratch: the bench directory")
)

func TestMain(m *testing.M) {
	flag.Parse()
	if *cpArm != "" {
		_ = os.Setenv("DITTOFS_SCRATCH_ARM", *cpArm)
	}
	if *cpBenchDir != "" {
		_ = os.Setenv(benchDirEnv, *cpBenchDir)
	}
	fmt.Printf("cp-arm: %q\n", os.Getenv("DITTOFS_SCRATCH_ARM"))
	before, ok := cpDeviceWrites()
	code := m.Run()
	if after, ok2 := cpDeviceWrites(); ok && ok2 {
		fmt.Printf("cp-device-write-MiB: %d\n", (after-before)/2048)
	}
	os.Exit(code)
}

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
