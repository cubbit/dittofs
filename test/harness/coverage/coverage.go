// Package coverage reads and merges Go coverage profiles, and summarises
// them by the component cards codecov.yml declares. It is the harness's own
// view of a run's coverage, so a scheduled run can report a total without a
// third party's API, and merge per-command profiles before one upload.
package coverage

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// block is one coverable region of a file, as a profile names it.
type block struct {
	File      string
	StartLine int
	StartCol  int
	EndLine   int
	EndCol    int
	Stmts     int
	Count     int
}

func (b block) key() string {
	return fmt.Sprintf("%s:%d.%d,%d.%d %d", b.File, b.StartLine, b.StartCol, b.EndLine, b.EndCol, b.Stmts)
}

// Profile is one or more Go coverage profiles, unioned by block. Mode is
// the profile's mode, which every merged profile must share: set, count or
// atomic.
type Profile struct {
	Mode   string
	blocks map[string]block
}

const (
	// modulePrefix is the import path a profile names files under. The
	// summary is for this module's profile; another module's is not scored.
	modulePrefix = "github.com/cubbit/dittofs/"
	// maxBlocks bounds a profile's block count: whole-tree weekly profiles
	// hold far fewer, and an artifact cannot exhaust the publish job.
	maxBlocks = 1_000_000
	// maxStmts bounds one block's statement count, so a total cannot overflow.
	maxStmts = 1 << 30
	// MaxProfileBytes bounds one downloaded profile in `dt coverage merge`:
	// the run's own command profiles can exceed it, and Read does not cap them.
	MaxProfileBytes = 1 << 30
)

// Read parses one Go coverage profile. It does not cap the input's bytes:
// the block cap bounds memory, and the cell's own profile can be larger than
// 1 GiB because -coverpkg lists every block once per test binary.
func Read(r io.Reader) (Profile, error) {
	return read(r, 0)
}

// ReadLimited parses a profile no larger than limit bytes, for an input that
// crossed a process boundary. It is the command's own artifact guard.
func ReadLimited(r io.Reader, limit int64) (Profile, error) {
	if limit <= 0 {
		return Profile{}, fmt.Errorf("read limit must be positive: %d", limit)
	}
	return read(r, limit)
}

func read(r io.Reader, limit int64) (Profile, error) {
	p := Profile{blocks: map[string]block{}}
	var lr *io.LimitedReader
	src := r
	if limit > 0 {
		lr = &io.LimitedReader{R: r, N: limit + 1}
		src = lr
	}
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	line := 0
	for sc.Scan() {
		if lr != nil && lr.N <= 0 {
			return Profile{}, fmt.Errorf("profile is larger than %d bytes", limit)
		}
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "mode: ") {
			mode := strings.TrimPrefix(text, "mode: ")
			switch mode {
			case "set", "count", "atomic":
			default:
				return Profile{}, fmt.Errorf("line %d: mode %q is not set, count or atomic", line, mode)
			}
			if p.Mode == "" {
				p.Mode = mode
				continue
			}
			if p.Mode != mode {
				return Profile{}, fmt.Errorf("line %d: mode %q, profile is %q", line, mode, p.Mode)
			}
			continue
		}
		if p.Mode == "" {
			return Profile{}, fmt.Errorf("line %d: %q before the mode line", line, text)
		}
		b, err := parseBlock(text)
		if err != nil {
			return Profile{}, fmt.Errorf("line %d: %w", line, err)
		}
		if old, ok := p.blocks[b.key()]; ok {
			old.Count = saturatingAdd(old.Count, b.Count)
			if p.Mode == "set" && old.Count > 1 {
				old.Count = 1
			}
			p.blocks[b.key()] = old
		} else {
			if p.Mode == "set" && b.Count > 1 {
				b.Count = 1
			}
			p.blocks[b.key()] = b
		}
		if len(p.blocks) > maxBlocks {
			return Profile{}, fmt.Errorf("more than %d blocks", maxBlocks)
		}
	}
	if err := sc.Err(); err != nil {
		return Profile{}, err
	}
	if lr != nil && lr.N <= 0 {
		return Profile{}, fmt.Errorf("profile is larger than %d bytes", limit)
	}
	if p.Mode == "" {
		return Profile{}, fmt.Errorf("no mode line")
	}
	if len(p.blocks) == 0 {
		return Profile{}, fmt.Errorf("no coverage blocks: the command wrote a mode line only, as a build failure does")
	}
	return p, nil
}

var blockLine = regexp.MustCompile(`^(.*):(\d+)\.(\d+),(\d+)\.(\d+) (\d+) (\d+)$`)

func parseBlock(text string) (block, error) {
	m := blockLine.FindStringSubmatch(text)
	if m == nil {
		return block{}, fmt.Errorf("not a coverage block: %q", text)
	}
	var b block
	b.File = m[1]
	for i, dst := range []*int{&b.StartLine, &b.StartCol, &b.EndLine, &b.EndCol, &b.Stmts, &b.Count} {
		if _, err := fmt.Sscanf(m[i+2], "%d", dst); err != nil {
			return block{}, fmt.Errorf("not a coverage block: %q", text)
		}
	}
	if b.Stmts < 0 || b.Stmts > maxStmts || b.Count < 0 {
		return block{}, fmt.Errorf("negative or oversized count: %q", text)
	}
	if b.File == "" || strings.ContainsAny(b.File, "\\\x00") || slices.Contains(strings.Split(b.File, "/"), "..") ||
		strings.IndexFunc(b.File, func(r rune) bool { return r != ' ' && (unicode.IsControl(r) || unicode.IsSpace(r)) }) >= 0 {
		return block{}, fmt.Errorf("unsafe file name: %q", b.File)
	}
	return b, nil
}

// Merge unions profiles into one. Every profile must share a mode; blocks
// present in more than one keep the sum of their counts, which for set-mode
// counts is still covered or not.
func Merge(profiles ...Profile) (Profile, error) {
	merged := Profile{blocks: map[string]block{}}
	for _, p := range profiles {
		var err error
		if merged, err = merged.Add(p); err != nil {
			return Profile{}, err
		}
	}
	if merged.Mode == "" {
		return Profile{}, fmt.Errorf("merge: no profiles")
	}
	return merged, nil
}

// Add unions p into the profile, so a caller can fold a large set of
// profiles without holding them all in memory at once.
func (p Profile) Add(q Profile) (Profile, error) {
	if p.blocks == nil {
		p.blocks = map[string]block{}
	}
	if q.Mode == "" {
		return Profile{}, fmt.Errorf("merge: a profile has no mode")
	}
	if p.Mode == "" {
		p.Mode = q.Mode
	} else if p.Mode != q.Mode {
		return Profile{}, fmt.Errorf("merge: profiles mix modes %q and %q", p.Mode, q.Mode)
	}
	for k, b := range q.blocks {
		if q.Mode == "set" && b.Count > 1 {
			b.Count = 1
		}
		if old, ok := p.blocks[k]; ok {
			old.Count = saturatingAdd(old.Count, b.Count)
			if p.Mode == "set" && old.Count > 1 {
				old.Count = 1
			}
			p.blocks[k] = old
			continue
		}
		p.blocks[k] = b
	}
	if len(p.blocks) > maxBlocks {
		return Profile{}, fmt.Errorf("merge: more than %d blocks", maxBlocks)
	}
	return p, nil
}

func saturatingAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// Write writes the profile in Go's coverprofile format, blocks ordered by
// their key's string form, so the same input writes the same bytes.
func (p Profile) Write(w io.Writer) error {
	if p.Mode == "" {
		return fmt.Errorf("write: profile has no mode")
	}
	if _, err := fmt.Fprintf(w, "mode: %s\n", p.Mode); err != nil {
		return err
	}
	keys := make([]string, 0, len(p.blocks))
	for k := range p.blocks {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b := p.blocks[k]
		if _, err := fmt.Fprintf(w, "%s:%d.%d,%d.%d %d %d\n", b.File, b.StartLine, b.StartCol, b.EndLine, b.EndCol, b.Stmts, b.Count); err != nil {
			return err
		}
	}
	return nil
}

// Statements is the profile's statement coverage: statements covered over
// statements total.
func (p Profile) Statements() (covered, total int) {
	return p.statements(nil)
}

// StatementsIgnoring is the same total with each path matching one of the
// patterns left out, as codecov.yml's ignore list scopes the cards.
func (p Profile) StatementsIgnoring(patterns []string) (covered, total int) {
	return p.statements(patterns)
}

func (p Profile) statements(ignore []string) (covered, total int) {
	for _, b := range p.blocks {
		name := strings.TrimPrefix(b.File, modulePrefix)
		if len(ignore) > 0 && matchesAny(name, ignore) {
			continue
		}
		total += b.Stmts
		if b.Count > 0 {
			covered += b.Stmts
		}
	}
	return covered, total
}

// Component is one card of codecov.yml's component_management.
type Component struct {
	ID          string   `yaml:"component_id"`
	Name        string   `yaml:"name"`
	Paths       []string `yaml:"paths"`
	FlagRegexes []string `yaml:"flag_regexes"`
}

// Config is the parts of codecov.yml the summary reads.
type Config struct {
	Ignore     []string
	Components []Component
}

type rawConfig struct {
	Ignore          []string `yaml:"ignore"`
	ComponentManage struct {
		Individual []Component `yaml:"individual_components"`
	} `yaml:"component_management"`
}

// ParseConfig reads codecov.yml's component cards and ignore list.
func ParseConfig(r io.Reader) (Config, error) {
	var raw rawConfig
	dec := yaml.NewDecoder(r)
	if err := dec.Decode(&raw); err != nil && err != io.EOF {
		return Config{}, err
	}
	return Config{Ignore: raw.Ignore, Components: raw.ComponentManage.Individual}, nil
}

// Stat is one component's statement coverage.
type Stat struct {
	Component Component
	Name      string
	Covered   int
	Total     int
}

// Summarize reports every component's statement coverage, with the paths on
// the ignore list left out of every card.
func (p Profile) Summarize(cfg Config) []Stat {
	stats := make([]Stat, len(cfg.Components))
	for i, c := range cfg.Components {
		stats[i].Component = c
		stats[i].Name = c.Name
	}
	for _, b := range p.blocks {
		name := strings.TrimPrefix(b.File, modulePrefix)
		if ignored(name, cfg.Ignore) {
			continue
		}
		for i := range stats {
			if matchesAny(name, stats[i].Component.Paths) {
				stats[i].Total += b.Stmts
				if b.Count > 0 {
					stats[i].Covered += b.Stmts
				}
			}
		}
	}
	return stats
}

func ignored(name string, patterns []string) bool {
	return matchesAny(name, patterns)
}

func matchesAny(name string, patterns []string) bool {
	for _, pat := range patterns {
		if matchPath(name, pat) {
			return true
		}
	}
	return false
}

// matchPath matches a repository-relative file against the forms the
// configuration uses: a directory tree ("pkg/engine/**"), a single directory
// name glob at any depth ("**/*test/**"), a filename glob anywhere
// ("**/*.pb.go", "**/zz_generated*"), or a plain glob.
func matchPath(name, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	switch {
	case strings.HasPrefix(pattern, "**/") && strings.HasSuffix(pattern, "/**"):
		seg := strings.TrimSuffix(strings.TrimPrefix(pattern, "**/"), "/**")
		first := true
		for dir := range strings.SplitSeq(path.Dir(name), "/") {
			if first {
				first = false
				continue
			}
			if ok, err := path.Match(seg, dir); err == nil && ok {
				return true
			}
		}
		return false
	case strings.HasSuffix(pattern, "/**"):
		return strings.HasPrefix(name, strings.TrimSuffix(pattern, "/**")+"/")
	case strings.HasPrefix(pattern, "**/"):
		ok, err := path.Match(strings.TrimPrefix(pattern, "**/"), path.Base(name))
		return err == nil && ok
	default:
		ok, err := path.Match(pattern, name)
		return err == nil && ok
	}
}
