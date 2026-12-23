// Command ratios reads go test -bench output and checks RFC 2 §10.5's speed
// targets at every profile of carvetest.Targets, on medians, against BLAKE3
// alone in the same function. It holds them on the reference box only: it
// first reads the meta.txt that test/carver/bench.sh writes beside FILE, and
// refuses a run whose record is missing, unreadable, or names another CPU or
// other SIMD extensions, before reading a ratio. With -record it checks only
// that every benchmark ran with no allocation, on arm64, and reads no
// meta.txt. It exits non-zero naming each target missed, benchmark absent,
// allocation counted or way the box is refused.
//
//	go run ./pkg/carver/internal/carvetest/ratios [-record] FILE
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cubbit/dittofs/pkg/carver/internal/carvetest"
)

// Targets of RFC 2 §10.5, as ratios of medians, settled on the reference box,
// the only box they hold on.
//
// decision: each ratio is the median of one sub-benchmark's rate over the
// median of its sibling's, both of one function at one Target, which each pass
// runs seconds apart in one process; so a host that drifts across the run
// moves both medians alike, and its drift cancels on average, not pass by
// pass. A ratio cannot see a regression that slows BLAKE3 and Cut
// together, a backing losing its assembly path or a toolchain regression: each
// night's speed.txt in the cell's results on the host keeps the absolute rates
// for the 30 days the host's night script, dittofs-dt-night, keeps a night, and
// RFC 2 §10.5's table keeps the reference box's baseline; a
// row more than 10 % worse than that baseline is read, by hand.
const (
	k1OverBLAKE3 = 0.30 // Search's rate over BLAKE3's, in BenchmarkNextBoundary
	k2OverBLAKE3 = 0.21 // Random's rate over BLAKE3's, in BenchmarkCut
	k3OverK2     = 0.74 // Zeros' and Period64's rate over Random's, in BenchmarkCut
)

// The reference box of RFC 2 §10.5, which the targets above are settled on,
// named by the two lines of bench.sh's meta.txt that move a ratio: the CPU,
// and the SIMD extensions lukechampine.com/blake3/guts picks its path from.
// RFC 2 §10.5 quotes both lines, and a test holds the RFC to these values, so
// a new reference box changes the record and the RFC together.
//
// decision: the extensions are compared as bench.sh lists them, not reduced to
// the path guts takes, so the checker keeps no copy of guts' dispatch; a box
// that differs only in an extension guts would not use is refused too. The
// toolchain and the blake3 version are not compared, since RFC 2 §10.4
// repeats the planted run when either changes. Compare them too if a new
// toolchain or blake3 version ever moves a ratio by more than its headroom.
const (
	referenceCPU  = "AMD Ryzen 7 PRO 8700GE w/ Radeon 780M Graphics"
	referenceSIMD = "avx512f avx512vl avx2 sse4_1 ssse3"
)

// metaFile is bench.sh's record of the box, beside the run's figures.
const metaFile = "meta.txt"

func main() {
	record := flag.Bool("record", false, "check presence, allocations and goarch: arm64 only, no ratio")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: ratios [-record] FILE")
		os.Exit(2)
	}

	f, err := os.Open(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	m, goarch, err := medians(f)
	_ = f.Close()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	var failed []string
	if !*record {
		failed = box(filepath.Join(filepath.Dir(flag.Arg(0)), metaFile))
	}
	if len(failed) == 0 {
		failed = check(m, goarch, carvetest.Targets[:], *record)
	}
	for _, line := range failed {
		fmt.Println(line)
	}
	if len(failed) > 0 {
		os.Exit(1)
	}
}

// box returns one line per way the record at path fails to name the reference
// box: a record it cannot read, or a cpu or simd line absent or different. A
// line's value is what follows its first colon, trimmed; a key that repeats
// counts at its first line.
func box(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return []string{fmt.Sprintf("no record of the run's box: %v", err)}
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if _, seen := fields[k]; ok && !seen {
			fields[k] = strings.TrimSpace(v)
		}
	}

	var failed []string
	for _, f := range []struct{ key, want string }{{"cpu", referenceCPU}, {"simd", referenceSIMD}} {
		switch got, ok := fields[f.key]; {
		case !ok:
			failed = append(failed, fmt.Sprintf("not the reference box: %s has no %s line, want %q", path, f.key, f.want))
		case got != f.want:
			failed = append(failed, fmt.Sprintf("not the reference box: the run's %s is %q, want %q", f.key, got, f.want))
		}
	}
	return failed
}

// medians reads go test -bench output: each benchmark's median per unit, keyed
// "NAME UNIT" as dt's go-bench reader keys them, pooling repeated lines;
// allocs/op keeps its maximum, so an allocation in one sample of ten counts.
// It returns the goarch the headers name, joined by "," where packages differ.
//
// ponytail: repeats the parsing of the harness's go-bench reader
// (test/harness/run/gobench.go), since the harness's package is not the
// carver's to import, but not its two failure checks: a --- FAIL line, and one
// benchmark name run in two packages. bench.sh stops on a failing pass and the
// two packages' names are disjoint, so neither reaches the cell. Share the
// reader if a third copy is ever needed, or the checker is run on other files.
func medians(r io.Reader) (map[string]float64, string, error) {
	runs := map[string][]float64{}
	var arches []string
	var name string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case len(f) == 0:
			continue
		case len(f) == 2 && f[0] == "goarch:":
			if !slices.Contains(arches, f[1]) {
				arches = append(arches, f[1])
			}
			continue
		case strings.HasPrefix(f[0], "Benchmark"):
			name, f = f[0], f[1:]
		}
		// A benchmark that prints has its name and its figures on separate
		// lines: an iteration count, then value-unit pairs.
		if name == "" || len(f) < 3 || len(f)%2 == 0 {
			continue
		}
		if _, err := strconv.Atoi(f[0]); err != nil {
			continue
		}
		for i := 1; i < len(f); i += 2 {
			if v, err := strconv.ParseFloat(f[i], 64); err == nil {
				runs[name+" "+f[i+1]] = append(runs[name+" "+f[i+1]], v)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, "", err
	}

	m := make(map[string]float64, len(runs))
	for key, vs := range runs {
		slices.Sort(vs)
		switch {
		case strings.HasSuffix(key, " allocs/op"):
			m[key] = vs[len(vs)-1]
		case len(vs)%2 == 1:
			m[key] = vs[len(vs)/2]
		default:
			m[key] = (vs[len(vs)/2-1] + vs[len(vs)/2]) / 2
		}
	}
	return m, strings.Join(arches, ","), nil
}

// check returns one line per target missed, benchmark absent, allocation
// counted or allocation figure missing, at every profile of targets, by the
// names BenchmarkNextBoundary/<Target>/<Search|BLAKE3> and
// BenchmarkCut/<Target>/<Random|BLAKE3|Zeros|Period64>. record skips the
// ratios and fails a run whose headers name a goarch other than arm64.
func check(m map[string]float64, goarch string, targets []int, record bool) []string {
	var failed []string
	if record && goarch != "arm64" {
		failed = append(failed, fmt.Sprintf("the run's goarch is %q, want \"arm64\"", goarch))
	}

	for _, t := range targets {
		nb := "BenchmarkNextBoundary/" + strconv.Itoa(t) + "/"
		cut := "BenchmarkCut/" + strconv.Itoa(t) + "/"
		rate := map[string]float64{}
		for _, name := range []string{nb + "Search", nb + "BLAKE3", cut + "Random", cut + "BLAKE3", cut + "Zeros", cut + "Period64"} {
			v, ok := m[name+" MB/s"]
			if !ok {
				failed = append(failed, name+" is absent")
				continue
			}
			rate[name] = v
			// The BLAKE3 baseline's allocations are not the carver's: a
			// baseline that slows, by allocating or otherwise, is read by
			// hand from the absolute medians, as the decision above says.
			if strings.HasSuffix(name, "/BLAKE3") {
				continue
			}
			switch a, ok := m[name+" allocs/op"]; {
			case !ok:
				failed = append(failed, name+" has no allocs/op figure")
			case a > 0:
				failed = append(failed, fmt.Sprintf("%s makes %g allocs/op, want 0", name, a))
			}
		}
		if record {
			continue
		}

		for _, r := range []struct {
			k, num, den string
			min         float64
		}{
			{"K1", nb + "Search", nb + "BLAKE3", k1OverBLAKE3},
			{"K2", cut + "Random", cut + "BLAKE3", k2OverBLAKE3},
			{"K3", cut + "Zeros", cut + "Random", k3OverK2},
			{"K3", cut + "Period64", cut + "Random", k3OverK2},
		} {
			num, ok1 := rate[r.num]
			den, ok2 := rate[r.den]
			if !ok1 || !ok2 {
				continue // named absent above
			}
			if !(den > 0) {
				failed = append(failed, fmt.Sprintf("%s at Target %d: %s has no ratio to %s, whose rate is %g MB/s", r.k, t, r.num, r.den, den))
				continue
			}
			if got := num / den; !(got >= r.min) {
				failed = append(failed, fmt.Sprintf("%s at Target %d: %s is %s of %s's rate, want at least %g", r.k, t, r.num, under(got, r.min), r.den, r.min))
			}
		}
	}
	return failed
}

// roundTrip is the most significant figures a float64 needs to print and parse
// back to itself, so under's loop ends there at the latest.
const roundTrip = 17

// under prints a ratio that missed target to three significant figures, or to
// as many more as it takes to read below target, so a miss never prints as the
// target itself.
func under(got, target float64) string {
	for p := 3; ; p++ {
		s := strconv.FormatFloat(got, 'g', p, 64)
		if v, _ := strconv.ParseFloat(s, 64); v < target || p >= roundTrip {
			return s
		}
	}
}
