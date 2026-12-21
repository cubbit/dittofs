// Package deadcode checks the module for functions and methods no production
// entry point or test can reach, using golang.org/x/tools/cmd/deadcode.
//
// decision: chunked analysis at DefaultChunkSize, rather than one process
// over the whole module, because a single run peaks above a small host's
// memory. Boundaries move when packages are added or renamed and can in
// principle flip findings; confirm the entries and run dt deadcode --update.
// Overturned when a single-process run fits the runner's memory.
package deadcode

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

// Tags is the go vet tag list minus the tags that either change production
// code or need a library the run job lacks. Keep it in sync with the go vet
// list in test/suites.yaml minus those exclusions.
const Tags = "e2e,integration,ad_dc,kerberos,portmap_system,stress,journal_conformance,journal_model,journal_soak,journal_bench,engine_conformance,engine_soak,engine_offload,engine_bench,vfs_load,adapter_conformance,wirediff,remote_service,nfs_hotpath,syncer_fairness"

// Version is the pinned x/tools/cmd/deadcode release.
const Version = "v0.54.0"

// DefaultChunkSize is the number of packages one deadcode process analyses.
const DefaultChunkSize = 20

// BaselinePath is the baseline relative to the repository root.
const BaselinePath = "test/deadcode/baseline.txt"

const baselineHeader = "# Dead code unreachable from every production entry point and test on the default production build\n" +
	"# plus test tags (foundationdb, journal_plant_* and race excluded).\n" +
	"# Keyed by import path and function name; regenerate with dt deadcode --update.\n"

// minShrinkPercent is the lowest percentage of existing baseline entries an
// update may keep without ALLOW_SHRINK=1.
const minShrinkPercent = 80

// Options controls a run.
type Options struct {
	Update      bool
	AllowEmpty  bool
	AllowShrink bool
	ChunkSize   int
	GOOS        string
}

type finding struct {
	pkg  string
	fn   string
	test bool
}

type chunkResult struct {
	keys   map[finding]bool
	loaded map[string]bool
	roots  map[string]bool
}

var outputLine = regexp.MustCompile(`^([^:]+):([0-9]+):([0-9]+): unreachable func: (.+)$`)

// Run checks or updates the baseline, writing its report to out and errOut.
// It returns the process exit code: 0 clean, 1 findings or guard refusal, 2
// tool or input failure.
func Run(ctx context.Context, root string, out, errOut io.Writer, opts Options) (int, error) {
	if opts.ChunkSize == 0 {
		opts.ChunkSize = DefaultChunkSize
	}
	if opts.ChunkSize < 0 {
		_, _ = fmt.Fprintf(errOut, "chunk size must be a positive integer, got %d\n", opts.ChunkSize)
		return 2, nil
	}
	goos := cmp.Or(opts.GOOS, os.Getenv("GOOS"), runtime.GOOS)
	if goos != "linux" {
		_, _ = fmt.Fprintf(errOut, "the baseline is the Linux build's; run this under dtc or a Linux container (GOOS=%s)\n", goos)
		return 1, nil
	}

	baseline := filepath.Join(root, BaselinePath)
	existing, err := readBaseline(baseline)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		_, _ = fmt.Fprintln(errOut, err)
		return 2, nil
	}
	if !opts.Update && missing {
		_, _ = fmt.Fprintf(errOut, "deadcode: %s is missing; run dt deadcode --update\n", BaselinePath)
		return 2, nil
	}

	module, err := goListModule(ctx, root)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2, nil
	}
	packages, err := goList(ctx, root, []string{"-tags=" + Tags, "./..."})
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2, nil
	}
	if len(packages) == 0 {
		_, _ = fmt.Fprintln(errOut, "deadcode: go list returned no packages")
		return 2, nil
	}
	roots, err := goListRoots(ctx, root)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2, nil
	}
	chunks := splitChunks(packages, roots, opts.ChunkSize)

	results := make([]chunkResult, 0, len(chunks))
	for _, chunk := range chunks {
		res, err := analyseChunk(ctx, root, module, chunk)
		if err != nil {
			_, _ = fmt.Fprintln(errOut, err)
			return 2, nil
		}
		results = append(results, res)
	}
	keys, err := merge(results)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 2, nil
	}

	if opts.Update {
		if msg := updateGuard(keys, existing, opts.AllowEmpty, opts.AllowShrink); msg != "" {
			_, _ = fmt.Fprintln(errOut, msg)
			return 1, nil
		}
		tmp := baseline + ".tmp"
		if err := os.WriteFile(tmp, renderBaseline(keys), 0o644); err != nil {
			_, _ = fmt.Fprintln(errOut, err)
			return 2, nil
		}
		if err := os.Rename(tmp, baseline); err != nil {
			_, _ = fmt.Fprintln(errOut, err)
			return 2, nil
		}
		_, _ = fmt.Fprintf(out, "deadcode: wrote %d baseline entries\n", len(keys))
		return 0, nil
	}

	return reportComparison(keys, existing, out, errOut), nil
}

// Markers that begin reportComparison's two finding sections. The score
// classifier parses them, so the writer and reader share these strings.
const (
	MarkerNewFindings   = "deadcode: new finding(s) not in "
	MarkerStaleBaseline = "deadcode: stale baseline entry/entries in "
)

// reportComparison writes the baseline diff report and returns the check's exit
// code: 1 when any finding is new or stale, 0 when they match.
func reportComparison(keys, existing []string, out, errOut io.Writer) int {
	added, stale := compare(keys, existing)
	if len(added) > 0 || len(stale) > 0 {
		if len(added) > 0 {
			_, _ = fmt.Fprintf(out, "%s%s:\n", MarkerNewFindings, BaselinePath)
			for _, k := range added {
				_, _ = fmt.Fprintln(out, strings.ReplaceAll(k, "\t", " "))
			}
		}
		if len(stale) > 0 {
			_, _ = fmt.Fprintf(out, "%s%s:\n", MarkerStaleBaseline, BaselinePath)
			for _, k := range stale {
				_, _ = fmt.Fprintln(out, strings.ReplaceAll(k, "\t", " "))
			}
		}
		_, _ = fmt.Fprintf(errOut, "deadcode: wire or delete new findings; run dt deadcode --update only for stale entries\n")
		return 1
	}
	_, _ = fmt.Fprintf(out, "deadcode: ok (%d findings match baseline)\n", len(keys))
	return 0
}

// Classify counts the new findings and stale baseline entries in a deadcode
// report log. A retried attempt's later report replaces the earlier attempt's
// counts.
func Classify(log []byte) (added, stale int) {
	const none, newSection, staleSection = 0, 1, 2
	section, last := none, none
	fresh := true
	for _, raw := range strings.Split(string(log), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.Contains(line, "deadcode: wire or delete new findings"):
			section, fresh = none, true
		case strings.HasPrefix(line, "deadcode: ok "):
			added, stale = 0, 0
			section, last, fresh = none, none, true
		case strings.Contains(line, MarkerNewFindings):
			if fresh || newSection <= last {
				added, stale = 0, 0
			}
			fresh = false
			last = newSection
			added = 0
			section = newSection
		case strings.Contains(line, MarkerStaleBaseline):
			if fresh || staleSection <= last {
				added, stale = 0, 0
			}
			fresh = false
			last = staleSection
			stale = 0
			section = staleSection
		case strings.HasPrefix(line, "deadcode: "):
			section = none
		case section == newSection && line != "":
			added++
		case section == staleSection && line != "":
			stale++
		}
	}
	return added, stale
}

// parseFindings turns one deadcode output into findings keyed by package,
// function and whether the function is in a _test.go file.
func parseFindings(module string, out []byte) (map[finding]bool, error) {
	keys := map[finding]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		m := outputLine.FindStringSubmatch(line)
		if m == nil {
			return nil, fmt.Errorf("deadcode: unreadable output: %s", line)
		}
		file := m[1]
		dir := filepath.ToSlash(filepath.Dir(file))
		pkg := module
		if dir != "." && dir != "" {
			pkg += "/" + dir
		}
		keys[finding{pkg: pkg, fn: m[4], test: strings.HasSuffix(file, "_test.go")}] = true
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

// merge keeps a finding only when every chunk that loaded its package reported
// it; a _test.go finding counts only chunks whose roots include the package.
func merge(chunks []chunkResult) ([]string, error) {
	loadedCount := map[string]int{}
	rootCount := map[string]int{}
	deadCount := map[finding]int{}
	for _, res := range chunks {
		for pkg := range res.loaded {
			loadedCount[pkg]++
		}
		for pkg := range res.roots {
			rootCount[pkg]++
		}
		for key := range res.keys {
			deadCount[key]++
		}
	}
	seen := map[string]bool{}
	var keys []string
	for key, dead := range deadCount {
		need := loadedCount[key.pkg]
		if key.test {
			need = rootCount[key.pkg]
		}
		if need == 0 {
			return nil, fmt.Errorf("deadcode: reported a finding in %s, which go list -deps did not load", key.pkg)
		}
		if dead > need {
			return nil, fmt.Errorf("deadcode: chunk results disagree (%d > %d) on %s %s", dead, need, key.pkg, key.fn)
		}
		if dead == need {
			line := key.pkg + "\t" + key.fn
			if !seen[line] {
				seen[line] = true
				keys = append(keys, line)
			}
		}
	}
	slices.Sort(keys)
	return keys, nil
}

// compare returns the keys absent from the baseline and the baseline entries
// absent from the keys.
func compare(keys, baseline []string) (added, stale []string) {
	keySet := map[string]bool{}
	for _, k := range keys {
		keySet[k] = true
	}
	baseSet := map[string]bool{}
	for _, k := range baseline {
		baseSet[k] = true
	}
	for _, k := range keys {
		if !baseSet[k] {
			added = append(added, k)
		}
	}
	for _, k := range baseline {
		if !keySet[k] {
			stale = append(stale, k)
		}
	}
	slices.Sort(added)
	slices.Sort(stale)
	return added, stale
}

// updateGuard returns the refusal message for an unsafe baseline update, or "".
func updateGuard(keys, existing []string, allowEmpty, allowShrink bool) string {
	if len(keys) == 0 && !allowEmpty {
		return "refusing to write an empty baseline; set ALLOW_EMPTY=1 if the tree really has no dead code"
	}
	if len(existing) > 0 && len(keys)*100 < len(existing)*minShrinkPercent && !allowShrink {
		return fmt.Sprintf("refusing to shrink the baseline from %d to %d entries; set ALLOW_SHRINK=1 to override", len(existing), len(keys))
	}
	return ""
}

// renderBaseline formats the header and sorted keys as a baseline file.
func renderBaseline(keys []string) []byte {
	var b bytes.Buffer
	b.WriteString(baselineHeader)
	for _, line := range keys {
		b.WriteString(line + "\n")
	}
	return b.Bytes()
}

// childEnv is the short environment the go commands see: no GOFLAGS,
// GOWORK, GOARCH or GOOS from the caller, and a fixed memory bound.
func childEnv() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "GOROOT", "GOPATH", "GOCACHE", "GOMODCACHE", "GOPROXY", "GOSUMDB", "GONOSUMDB", "GONOPROXY", "GOINSECURE", "GOPRIVATE", "GOTOOLCHAIN", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR", "CC", "CGO_ENABLED"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return append(env, "GOOS=linux", "GOGC=50", "GOWORK=off", "GOENV=off")
}

func runGo(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = root
	cmd.Env = childEnv()
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("go %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func goListModule(ctx context.Context, root string) (string, error) {
	out, err := runGo(ctx, root, "list", "-m")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func goList(ctx context.Context, root string, args []string) ([]string, error) {
	out, err := runGo(ctx, root, append([]string{"list"}, args...)...)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			set[line] = true
		}
	}
	return slices.Sorted(maps.Keys(set)), nil
}

func goListRoots(ctx context.Context, root string) (map[string]bool, error) {
	out, err := runGo(ctx, root, "list", "-tags="+Tags, "-f", `{{.ImportPath}} {{if or (eq .Name "main") .TestGoFiles .XTestGoFiles}}1{{else}}0{{end}}`, "./...")
	if err != nil {
		return nil, err
	}
	roots := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[1] == "1" {
			roots[f[0]] = true
		}
	}
	return roots, sc.Err()
}

func splitChunks(packages []string, roots map[string]bool, size int) [][]string {
	var chunks [][]string
	var cur []string
	hasRoot := false
	for _, p := range packages {
		cur = append(cur, p)
		if roots[p] {
			hasRoot = true
		}
		if len(cur) >= size && hasRoot {
			chunks = append(chunks, cur)
			cur = nil
			hasRoot = false
		}
	}
	if len(cur) > 0 {
		if hasRoot || len(chunks) == 0 {
			chunks = append(chunks, cur)
		} else {
			chunks[len(chunks)-1] = append(chunks[len(chunks)-1], cur...)
		}
	}
	return chunks
}

func analyseChunk(ctx context.Context, root, module string, chunk []string) (chunkResult, error) {
	args := []string{"run", "golang.org/x/tools/cmd/deadcode@" + Version, "-test", "-tags=" + Tags}
	args = append(args, chunk...)
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = root
	cmd.Env = childEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return chunkResult{}, fmt.Errorf("deadcode on %d packages failed: %w: %s", len(chunk), err, strings.TrimSpace(stderr.String()))
	}
	res := chunkResult{keys: map[finding]bool{}, loaded: map[string]bool{}, roots: map[string]bool{}}
	for _, p := range chunk {
		res.roots[p] = true
	}
	deps, err := goListDeps(ctx, root, chunk)
	if err != nil {
		return chunkResult{}, err
	}
	for _, p := range deps {
		res.loaded[p] = true
	}
	keys, err := parseFindings(module, stdout.Bytes())
	if err != nil {
		return chunkResult{}, err
	}
	res.keys = keys
	return res, nil
}

func goListDeps(ctx context.Context, root string, chunk []string) ([]string, error) {
	args := append([]string{"list", "-tags=" + Tags, "-deps", "-test", "-f", "{{.ImportPath}}"}, chunk...)
	out, err := runGo(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			set[f[0]] = true
		}
	}
	return slices.Sorted(maps.Keys(set)), nil
}

func readBaseline(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		set[trimmed] = true
	}
	return slices.Sorted(maps.Keys(set)), nil
}
