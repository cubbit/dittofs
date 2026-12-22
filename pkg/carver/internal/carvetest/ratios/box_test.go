package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/cubbit/dittofs/pkg/carver/internal/carvetest"
)

// asRatios, set to 1 in a child's environment, runs this test binary as
// ratios, so a test runs the command the cell runs, exit status included.
const asRatios = "RATIOS_TEST_AS_RATIOS"

func TestMain(m *testing.M) {
	if os.Getenv(asRatios) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// ratios runs the command over speed, with -record when record is set, and
// returns what it printed on stdout and its exit status.
func ratios(t *testing.T, speed string, record bool) (string, int) {
	t.Helper()
	args := []string{speed}
	if record {
		args = append([]string{"-record"}, args...)
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), asRatios+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(out), 0
	case errors.As(err, &exit):
		return string(out), exit.ExitCode()
	}
	t.Fatalf("running ratios: %v; stderr %q", err, stderr.String())
	return "", 0
}

// The checker holds RFC 2 §10.5's targets on the reference box alone. Over
// the meta.txt bench.sh wrote on that box it checks the ratios; it refuses,
// before any ratio, a record naming another CPU or other SIMD extensions, a
// record with its cpu line missing, and a record it cannot read. -record
// reads no record.
func TestReferenceBox(t *testing.T) {
	ref, err := os.ReadFile(filepath.Join("testdata", "meta.txt"))
	if err != nil {
		t.Fatal(err)
	}
	reference := func(t *testing.T, path string) { write(t, path, ref) }
	// replaced writes the reference record with its line old replaced by
	// line, or dropped with its newline when line is empty.
	replaced := func(old, line string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			if !bytes.Contains(ref, []byte(old+"\n")) {
				t.Fatalf("testdata/meta.txt has no line %q", old)
			}
			if line != "" {
				line += "\n"
			}
			write(t, path, bytes.Replace(ref, []byte(old+"\n"), []byte(line), 1))
		}
	}
	const (
		cpu  = "cpu: AMD Ryzen 7 PRO 8700GE w/ Radeon 780M Graphics"
		simd = "simd: avx512f avx512vl avx2 sse4_1 ssse3"
		epyc = "cpu: AMD EPYC 7543 32-Core Processor"

		k1Line   = "K1 at Target 65536: BenchmarkNextBoundary/65536/Search is 0.29 of BenchmarkNextBoundary/65536/BLAKE3's rate, want at least 0.3\n"
		epycLine = `not the reference box: the run's cpu is "AMD EPYC 7543 32-Core Processor", want "AMD Ryzen 7 PRO 8700GE w/ Radeon 780M Graphics"` + "\n"
	)
	// k1Miss puts K1 at 0.29 × BLAKE3 at 64 KiB.
	k1Miss := set("BenchmarkNextBoundary/65536/Search", 580)

	for _, tc := range []struct {
		name   string
		goarch string
		record bool
		edit   func(pass int, name string, s *sample) bool
		// meta writes the record at its path; nil writes none.
		meta func(t *testing.T, path string)
		// want is what the command prints, given the record's path; nil
		// wants nothing printed and exit status 0, else 1.
		want func(path string) string
	}{
		{name: "the reference box", goarch: "amd64", meta: reference},
		{
			name: "the reference box, K1 missed", goarch: "amd64", edit: k1Miss, meta: reference,
			want: prints(k1Line),
		},
		{
			name: "another CPU", goarch: "amd64", meta: replaced(cpu, epyc),
			want: prints(epycLine),
		},
		{
			name: "another CPU, K1 missed", goarch: "amd64", edit: k1Miss, meta: replaced(cpu, epyc),
			want: prints(epycLine),
		},
		{
			name: "AVX2, no AVX-512", goarch: "amd64", meta: replaced(simd, "simd: avx2 sse4_1 ssse3"),
			want: prints(`not the reference box: the run's simd is "avx2 sse4_1 ssse3", want "avx512f avx512vl avx2 sse4_1 ssse3"` + "\n"),
		},
		{
			name: "no cpu line", goarch: "amd64", meta: replaced(cpu, ""),
			want: func(path string) string {
				return fmt.Sprintf("not the reference box: %s has no cpu line, want %q\n", path, "AMD Ryzen 7 PRO 8700GE w/ Radeon 780M Graphics")
			},
		},
		{name: "no meta.txt", goarch: "amd64", want: unread},
		{
			name: "a meta.txt that cannot be read", goarch: "amd64",
			meta: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: unread,
		},
		{name: "-record with no meta.txt", goarch: "arm64", record: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			speed := filepath.Join(dir, "speed.txt")
			write(t, speed, []byte(bench(tc.goarch, carvetest.Targets[:], tc.edit)))
			path := filepath.Join(dir, "meta.txt")
			if tc.meta != nil {
				tc.meta(t, path)
			}
			want, wantExit := "", 0
			if tc.want != nil {
				want, wantExit = tc.want(path), 1
			}

			out, exit := ratios(t, speed, tc.record)
			if out != want {
				t.Errorf("output: got %q, want %q", out, want)
			}
			if exit != wantExit {
				t.Errorf("exit status: got %d, want %d", exit, wantExit)
			}
		})
	}
}

// prints returns a want that is s, whatever the record's path.
func prints(s string) func(string) string {
	return func(string) string { return s }
}

// unread is what the command prints for a record it cannot read: the error
// reading it gives here.
func unread(path string) string {
	_, err := os.ReadFile(path)
	return fmt.Sprintf("no record of the run's box: %v\n", err)
}

// write writes b at path.
func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
