package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// targets is a short profile list, so each case's expected lines stay few.
var targets = []int{65536, 262144}

// base is each sub-benchmark's rate in MB/s with every target met: K1 at
// 15 × BLAKE3, K2 at 0.95, K3 at about 0.79 of K2.
var base = map[string]float64{
	"BenchmarkNextBoundary/%d/Search": 30000,
	"BenchmarkNextBoundary/%d/BLAKE3": 2000,
	"BenchmarkCut/%d/Random":          1900,
	"BenchmarkCut/%d/BLAKE3":          2000,
	"BenchmarkCut/%d/Zeros":           1500,
	"BenchmarkCut/%d/Period64":        1500,
}

// sample is one line's figures: its rate, and its allocs/op field, which
// "-" leaves out of the line.
type sample struct {
	mbps   float64
	allocs string
}

// bench writes ten passes of go test -bench output as bench.sh appends them,
// each pass two packages with their headers, every sub-benchmark of base at
// every Target; edit changes a line's figures, or drops it by returning false.
func bench(goarch string, edit func(pass int, name string, s *sample) bool) string {
	var b strings.Builder
	for pass := range 10 {
		for _, fn := range []string{"BenchmarkNextBoundary", "BenchmarkCut"} {
			fmt.Fprintf(&b, "goos: linux\ngoarch: %s\npkg: example/%s\ncpu: some CPU\n", goarch, fn)
			for _, t := range targets {
				for _, kind := range []string{"Search", "Random", "BLAKE3", "Zeros", "Period64"} {
					pattern := fn + "/%d/" + kind
					rate, ok := base[pattern]
					if !ok {
						continue
					}
					name := fmt.Sprintf(pattern, t)
					s := sample{mbps: rate, allocs: "0"}
					if edit != nil && !edit(pass, name, &s) {
						continue
					}
					fmt.Fprintf(&b, "%s \t       1\t  2000000 ns/op\t%.2f MB/s\t       0 B/op", name, s.mbps)
					if s.allocs != "-" {
						fmt.Fprintf(&b, "\t       %s allocs/op", s.allocs)
					}
					b.WriteString("\n")
				}
			}
			b.WriteString("PASS\nok  \texample\t1.0s\n")
		}
	}
	return b.String()
}

// set returns an edit that gives name the rate mbps in every pass.
func set(name string, mbps float64) func(int, string, *sample) bool {
	return func(_ int, n string, s *sample) bool {
		if n == name {
			s.mbps = mbps
		}
		return true
	}
}

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		goarch string
		record bool
		edit   func(pass int, name string, s *sample) bool
		want   []string
	}{
		{name: "every target met", goarch: "amd64"},
		{
			name: "K1 at 9.9 × BLAKE3 at one Target", goarch: "amd64",
			edit: set("BenchmarkNextBoundary/262144/Search", 19800),
			want: []string{"K1 at Target 262144: BenchmarkNextBoundary/262144/Search is 9.9 of BenchmarkNextBoundary/262144/BLAKE3's rate, want at least 10"},
		},
		{
			name: "K2 at 0.89", goarch: "amd64",
			edit: set("BenchmarkCut/65536/Random", 1780),
			want: []string{"K2 at Target 65536: BenchmarkCut/65536/Random is 0.89 of BenchmarkCut/65536/BLAKE3's rate, want at least 0.9"},
		},
		{
			name: "Period64 at 0.49 of Random", goarch: "amd64",
			edit: set("BenchmarkCut/65536/Period64", 931),
			want: []string{"K3 at Target 65536: BenchmarkCut/65536/Period64 is 0.49 of BenchmarkCut/65536/Random's rate, want at least 0.5"},
		},
		{
			name: "Zeros at 0.49 of Random", goarch: "amd64",
			edit: set("BenchmarkCut/262144/Zeros", 931),
			want: []string{"K3 at Target 262144: BenchmarkCut/262144/Zeros is 0.49 of BenchmarkCut/262144/Random's rate, want at least 0.5"},
		},
		{
			name: "K1 exactly at its target", goarch: "amd64",
			edit: set("BenchmarkNextBoundary/65536/Search", 20000),
		},
		{
			// The median, 21000, is 10.5 × BLAKE3; the mean, about 18910, is
			// under 9.5 ×.
			name: "one sample of ten far below the rest", goarch: "amd64",
			edit: func(pass int, n string, s *sample) bool {
				if n == "BenchmarkNextBoundary/65536/Search" {
					s.mbps = 21000
					if pass == 3 {
						s.mbps = 100
					}
				}
				return true
			},
		},
		{
			name: "a Target with no BLAKE3 line", goarch: "amd64",
			edit: func(_ int, n string, _ *sample) bool { return n != "BenchmarkCut/262144/BLAKE3" },
			want: []string{"BenchmarkCut/262144/BLAKE3 is absent"},
		},
		{
			name: "a profile missing", goarch: "amd64",
			edit: func(_ int, n string, _ *sample) bool { return !strings.Contains(n, "/65536/") },
			want: []string{
				"BenchmarkNextBoundary/65536/Search is absent",
				"BenchmarkNextBoundary/65536/BLAKE3 is absent",
				"BenchmarkCut/65536/Random is absent",
				"BenchmarkCut/65536/BLAKE3 is absent",
				"BenchmarkCut/65536/Zeros is absent",
				"BenchmarkCut/65536/Period64 is absent",
			},
		},
		{
			name: "an allocation in one sample of ten", goarch: "amd64",
			edit: func(pass int, n string, s *sample) bool {
				if pass == 7 && n == "BenchmarkCut/65536/Zeros" {
					s.allocs = "1"
				}
				return true
			},
			want: []string{"BenchmarkCut/65536/Zeros makes 1 allocs/op, want 0"},
		},
		{
			name: "an allocation in every sample", goarch: "amd64",
			edit: func(_ int, n string, s *sample) bool {
				if n == "BenchmarkNextBoundary/262144/Search" {
					s.allocs = "2"
				}
				return true
			},
			want: []string{"BenchmarkNextBoundary/262144/Search makes 2 allocs/op, want 0"},
		},
		{
			name: "a BLAKE3 baseline that allocates, or has no allocs/op", goarch: "amd64",
			edit: func(_ int, n string, s *sample) bool {
				switch n {
				case "BenchmarkNextBoundary/65536/BLAKE3":
					s.allocs = "3"
				case "BenchmarkCut/262144/BLAKE3":
					s.allocs = "-"
				}
				return true
			},
		},
		{
			name: "a K line with no allocs/op", goarch: "amd64",
			edit: func(_ int, n string, s *sample) bool {
				if n == "BenchmarkCut/262144/Random" {
					s.allocs = "-"
				}
				return true
			},
			want: []string{"BenchmarkCut/262144/Random has no allocs/op figure"},
		},
		{
			name: "record passes ratios below target", goarch: "arm64", record: true,
			edit: set("BenchmarkNextBoundary/65536/Search", 1000),
		},
		{
			name: "record still fails a missing line", goarch: "arm64", record: true,
			edit: func(_ int, n string, _ *sample) bool { return n != "BenchmarkCut/65536/Zeros" },
			want: []string{"BenchmarkCut/65536/Zeros is absent"},
		},
		{
			name: "record fails an amd64 run", goarch: "amd64", record: true,
			want: []string{`the run's goarch is "amd64", want "arm64"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, goarch, err := medians(strings.NewReader(bench(tc.goarch, tc.edit)))
			if err != nil {
				t.Fatalf("medians: %v", err)
			}
			if got := check(m, goarch, targets, tc.record); !slices.Equal(got, tc.want) {
				t.Errorf("check: got %q, want %q", got, tc.want)
			}
		})
	}
}

// A benchmark that prints has its figures on the line after its name, and
// medians pools them under that name; an even count takes the mean of the
// middle two and an odd one the middle; header and summary lines hold no
// figure.
func TestMedians(t *testing.T) {
	text := "goos: linux\ngoarch: amd64\npkg: example\ncpu: some CPU\n" +
		"BenchmarkA/1/Search\nsome output\n       1\t  100 ns/op\t 10.00 MB/s\t 0 allocs/op\n" +
		"BenchmarkA/1/Search \t 1\t 100 ns/op\t 30.00 MB/s\t 0 allocs/op\n" +
		"BenchmarkB \t 1\t 1 ns/op\nBenchmarkB \t 1\t 50 ns/op\nBenchmarkB \t 1\t 2 ns/op\n" +
		"PASS\nok  \texample\t1.0s\n"

	m, goarch, err := medians(strings.NewReader(text))
	if err != nil {
		t.Fatalf("medians: %v", err)
	}
	if goarch != "amd64" {
		t.Errorf("goarch: got %q, want amd64", goarch)
	}
	want := map[string]float64{
		"BenchmarkA/1/Search ns/op":     100,
		"BenchmarkA/1/Search MB/s":      20,
		"BenchmarkA/1/Search allocs/op": 0,
		"BenchmarkB ns/op":              2,
	}
	if len(m) != len(want) {
		t.Errorf("medians: got %v, want %v", m, want)
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("medians[%q]: got %v, want %v", k, m[k], v)
		}
	}
}
