package deadcode

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseFindings(t *testing.T) {
	out := []byte(strings.Join([]string{
		"pkg/logger.go:12:6: unreachable func: TraceID",
		"pkg/example_test.go:20:1: unreachable func: ExampleOf",
		"root.go:3:1: unreachable func: Helper",
		"pkg/client.go:40:15: unreachable func: Client.Close",
		"",
	}, "\n"))
	got, err := parseFindings("example.com/x", out)
	if err != nil {
		t.Fatal(err)
	}
	want := map[finding]bool{
		{pkg: "example.com/x/pkg", fn: "TraceID"}:               true,
		{pkg: "example.com/x/pkg", fn: "ExampleOf", test: true}: true,
		{pkg: "example.com/x", fn: "Helper"}:                    true,
		{pkg: "example.com/x/pkg", fn: "Client.Close"}:          true,
	}
	if !mapsEqual(got, want) {
		t.Fatalf("parseFindings=%v, want %v", got, want)
	}
	if _, err := parseFindings("example.com/x", []byte("not a deadcode line")); err == nil || !strings.Contains(err.Error(), "unreadable output") {
		t.Fatalf("unreadable output err=%v", err)
	}
}

func mapsEqual(a, b map[finding]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestMerge(t *testing.T) {
	prod := finding{pkg: "example.com/x/a", fn: "Foo"}
	testOnly := finding{pkg: "example.com/x/a", fn: "DeadHelper", test: true}
	chunkA := chunkResult{
		keys:   map[finding]bool{prod: true},
		loaded: map[string]bool{"example.com/x/a": true},
		roots:  map[string]bool{"example.com/x/a": true},
	}
	chunkB := chunkResult{
		keys:   map[finding]bool{},
		loaded: map[string]bool{"example.com/x/a": true},
		roots:  map[string]bool{"example.com/x/b": true},
	}
	got, err := merge([]chunkResult{chunkA, chunkB})
	if err != nil || len(got) != 0 {
		t.Fatalf("alive: keys=%v err=%v, want none", got, err)
	}

	got, err = merge([]chunkResult{chunkA, chunkA})
	if err != nil || !slices.Equal(got, []string{"example.com/x/a\tFoo"}) {
		t.Fatalf("dead in every chunk: keys=%v err=%v", got, err)
	}

	// A finding in a _test.go file counts only against chunks whose roots
	// include the package, not chunks that load it as a dependency.
	testChunk := chunkResult{
		keys:   map[finding]bool{testOnly: true},
		loaded: map[string]bool{"example.com/x/a": true},
		roots:  map[string]bool{"example.com/x/a": true},
	}
	got, err = merge([]chunkResult{testChunk, chunkB})
	if err != nil || !slices.Equal(got, []string{"example.com/x/a\tDeadHelper"}) {
		t.Fatalf("test-only: keys=%v err=%v", got, err)
	}

	// A finding in a package no chunk loaded, and a chunk disagreeing with
	// its loaded count, both fail closed.
	unknown := chunkResult{keys: map[finding]bool{{pkg: "example.com/x/missing", fn: "X"}: true}}
	if _, err := merge([]chunkResult{unknown}); err == nil || !strings.Contains(err.Error(), "did not load") {
		t.Fatalf("need==0 err=%v", err)
	}
	loadedOne := chunkResult{
		keys:   map[finding]bool{prod: true},
		loaded: map[string]bool{"example.com/x/a": true},
		roots:  map[string]bool{},
	}
	loadedNone := chunkResult{
		keys:   map[finding]bool{prod: true},
		loaded: map[string]bool{},
		roots:  map[string]bool{},
	}
	if _, err := merge([]chunkResult{loadedOne, loadedNone}); err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("dead>need err=%v", err)
	}
}

func TestCompare(t *testing.T) {
	keys := []string{"p\tA", "p\tB"}
	base := []string{"p\tA", "p\tB"}
	added, stale := compare(keys, base)
	if len(added) != 0 || len(stale) != 0 {
		t.Fatalf("match: added=%v stale=%v", added, stale)
	}
	added, stale = compare([]string{"p\tA", "p\tNew"}, []string{"p\tA"})
	if !slices.Equal(added, []string{"p\tNew"}) || len(stale) != 0 {
		t.Fatalf("new: added=%v stale=%v", added, stale)
	}
	// Stale only: no new finding, one baseline entry gone.
	added, stale = compare([]string{"p\tA"}, base)
	if len(added) != 0 || !slices.Equal(stale, []string{"p\tB"}) {
		t.Fatalf("stale only: added=%v stale=%v", added, stale)
	}
}

func TestClassifyReport(t *testing.T) {
	render := func(keys, base []string) []byte {
		var out, errOut bytes.Buffer
		reportComparison(keys, base, &out, &errOut)
		return append(out.Bytes(), errOut.Bytes()...)
	}
	cases := []struct {
		name       string
		log        []byte
		add, stale int
	}{
		{"ok", render([]string{"p\tA"}, []string{"p\tA"}), 0, 0},
		{"new", render([]string{"p\tA", "p\tB", "p\tC"}, []string{"p\tA"}), 2, 0},
		{"stale", render([]string{"p\tA"}, []string{"p\tA", "p\tB"}), 0, 1},
		{"both", render([]string{"p\tA", "p\tB"}, []string{"p\tA", "p\tC", "p\tD"}), 1, 2},
		{"retry keeps the later report", append(render([]string{"p\tA", "p\tB"}, []string{"p\tA"}), render([]string{"p\tA"}, []string{"p\tA", "p\tB", "p\tC"})...), 0, 2},
		{"retry passing clears findings", append(render([]string{"p\tA", "p\tB"}, []string{"p\tA"}), render([]string{"p\tA"}, []string{"p\tA"})...), 0, 0},
	}
	for _, tc := range cases {
		add, stale := Classify(tc.log)
		if add != tc.add || stale != tc.stale {
			t.Errorf("%s: Classify = (%d, %d), want (%d, %d)\n%s", tc.name, add, stale, tc.add, tc.stale, tc.log)
		}
	}
}

func TestReportComparisonStaleOnlyFails(t *testing.T) {
	var out, errOut bytes.Buffer
	code := reportComparison([]string{"p\tA"}, []string{"p\tA", "p\tB"}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "stale baseline") || strings.Contains(out.String(), "new finding") {
		t.Fatalf("stale-only: code=%d out=%q errOut=%q", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = reportComparison([]string{"p\tA", "p\tNew"}, []string{"p\tA"}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "new finding") || !strings.Contains(out.String(), "p New") {
		t.Fatalf("new-only: code=%d out=%q errOut=%q", code, out.String(), errOut.String())
	}
}

func TestUpdateGuard(t *testing.T) {
	if msg := updateGuard(nil, []string{"p\tA"}, false, false); !strings.Contains(msg, "empty baseline") {
		t.Fatalf("empty guard=%q", msg)
	}
	existing := []string{"p\tA", "p\tB", "p\tC", "p\tD", "p\tE"}
	if msg := updateGuard([]string{"p\tA"}, existing, false, false); !strings.Contains(msg, "refusing to shrink") {
		t.Fatalf("shrink guard=%q", msg)
	}
	if msg := updateGuard([]string{"p\tA"}, existing, false, true); msg != "" {
		t.Fatalf("allow shrink=%q", msg)
	}
	if msg := updateGuard(nil, existing, true, false); !strings.Contains(msg, "refusing to shrink") {
		t.Fatalf("empty still needs allow shrink=%q", msg)
	}
	if msg := updateGuard(nil, existing, true, true); msg != "" {
		t.Fatalf("allow empty and shrink=%q", msg)
	}
	// Exactly 80% kept is allowed.
	four := []string{"p\tA", "p\tB", "p\tC", "p\tD"}
	if msg := updateGuard(four, existing, false, false); msg != "" {
		t.Fatalf("80%% kept=%q", msg)
	}
}

func TestReadAndRenderBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.txt")
	data := renderBaseline([]string{"p\tA", "p\tB"})
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readBaseline(path)
	if err != nil || !slices.Equal(got, []string{"p\tA", "p\tB"}) {
		t.Fatalf("readBaseline=%v err=%v", got, err)
	}
	// CRLF and trailing spaces are trimmed.
	data = []byte(baselineHeader + " p\tA \r\n# comment\r\n\r\np\tB\r\n")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = readBaseline(path)
	if err != nil || !slices.Equal(got, []string{"p\tA", "p\tB"}) {
		t.Fatalf("trimmed readBaseline=%v err=%v", got, err)
	}
	if _, err := readBaseline(filepath.Join(t.TempDir(), "missing")); !os.IsNotExist(err) {
		t.Fatalf("missing err=%v", err)
	}
}

func TestSplitChunksAlwaysHasARoot(t *testing.T) {
	roots := map[string]bool{"b": true}
	got := splitChunks([]string{"a", "b", "c"}, roots, 2)
	if len(got) != 1 || strings.Join(got[0], ",") != "a,b,c" {
		t.Fatalf("rootless tail: chunks=%v", got)
	}
	got = splitChunks([]string{"a", "b", "c", "d"}, map[string]bool{"a": true, "c": true}, 2)
	if len(got) != 2 || strings.Join(got[0], ",") != "a,b" || strings.Join(got[1], ",") != "c,d" {
		t.Fatalf("two chunks: chunks=%v", got)
	}
	// Grows past size until a root appears.
	got = splitChunks([]string{"a", "b", "c"}, map[string]bool{"c": true}, 2)
	if len(got) != 1 || strings.Join(got[0], ",") != "a,b,c" {
		t.Fatalf("waits for root: chunks=%v", got)
	}
}

func TestRunPreflight(t *testing.T) {
	var out, errOut bytes.Buffer
	code, err := Run(context.Background(), t.TempDir(), &out, &errOut, Options{GOOS: "darwin"})
	if err != nil || code != 1 || !strings.Contains(errOut.String(), "baseline is the Linux build's") {
		t.Fatalf("non-linux: code=%d err=%v errOut=%q", code, err, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code, err = Run(context.Background(), t.TempDir(), &out, &errOut, Options{GOOS: "linux", ChunkSize: -1})
	if err != nil || code != 2 || !strings.Contains(errOut.String(), "positive integer") {
		t.Fatalf("chunk size: code=%d err=%v errOut=%q", code, err, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code, err = Run(context.Background(), t.TempDir(), &out, &errOut, Options{GOOS: "linux"})
	if err != nil || code != 2 || !strings.Contains(errOut.String(), "is missing") {
		t.Fatalf("missing baseline: code=%d err=%v errOut=%q", code, err, errOut.String())
	}
}

// TestTagsMatchVetList keeps Tags equal to lint-go's go vet tag list minus the
// documented exclusions.
func TestTagsMatchVetList(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "test", "suites.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var vet string
	for _, line := range strings.Split(string(data), "\n") {
		if i := strings.Index(line, "- go vet -tags="); i >= 0 {
			rest := line[i+len("- go vet -tags="):]
			vet, _, _ = strings.Cut(rest, " ")
			break
		}
	}
	if vet == "" {
		t.Fatal("no go vet -tags line in test/suites.yaml")
	}
	excluded := map[string]bool{"foundationdb": true, "journal_plant_split": true, "journal_plant_truncate": true, "journal_plant_release": true, "journal_plant_fuzz": true}
	var want []string
	for _, tag := range strings.Split(vet, ",") {
		if !excluded[tag] {
			want = append(want, tag)
		}
	}
	got := strings.Split(Tags, ",")
	if !slices.Equal(got, want) {
		t.Fatalf("Tags=%v, want %v", got, want)
	}
}
