package quality

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cubbit/dittofs/test/harness/needs"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// Baselines are the findings a checkout keeps on purpose, each counted where
// it is written down.
type Baselines struct {
	Nolint        int // //nolint directives in Go source
	Exclusions    int // the exclusion rules of the golangci-lint configurations
	Sleeps        int // time.Sleep calls in Go test files
	Skips         int // Skip, Skipf and SkipNow calls in Go files that import testing
	Known         int // known failures: the fail entries of the suites' known files
	ExpectedSkips int // the skip entries of the suites' known files
	Quarantined   int // the entries of the quarantine list
}

// lintConfigs matches the golangci-lint configurations at a checkout's root.
const lintConfigs = ".golangci*.y*ml"

// CountBaselines counts the baselines of the checkout fsys holds. Files are
// read as the go tool reads packages: a directory named testdata, or whose
// name begins with . or _, is left out. A nested module's files count too,
// since its findings are the repository's as much as the root module's.
func CountBaselines(fsys fs.FS) (Baselines, error) {
	c := newCounter()
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && skippedDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !counted(p) {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		return c.add(p, data)
	})
	if err != nil {
		return Baselines{}, err
	}
	return c.done()
}

// skippedDir reports whether the go tool leaves a directory of this name out.
func skippedDir(name string) bool {
	return name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

// counted reports whether the file at the slash-separated path name, from
// the checkout's root, is one the baselines are counted from: a Go or YAML
// file in no directory the go tool leaves out.
func counted(name string) bool {
	switch path.Ext(name) {
	case ".go", ".yaml", ".yml":
	default:
		return false
	}
	dirs := strings.Split(name, "/")
	return !slices.ContainsFunc(dirs[:len(dirs)-1], skippedDir)
}

// counter counts the baselines of a checkout's files, given one at a time:
// a Go file is counted as it comes, and the YAML files are kept to be read
// once every file is in, since the registry names the known files.
type counter struct {
	b    Baselines
	yaml map[string][]byte
}

func newCounter() *counter { return &counter{yaml: map[string][]byte{}} }

// add counts one file, by its slash-separated path from the checkout's root.
func (c *counter) add(name string, data []byte) error {
	if path.Ext(name) == ".go" {
		return c.b.countGo(name, data)
	}
	c.yaml[name] = data
	return nil
}

// done counts what the YAML files hold, and returns the baselines.
func (c *counter) done() (Baselines, error) {
	b := c.b
	for name, data := range c.yaml {
		if ok, _ := path.Match(lintConfigs, name); !ok {
			continue
		}
		n, err := exclusions(name, data)
		if err != nil {
			return Baselines{}, err
		}
		b.Exclusions += n
	}
	files, err := c.knownFiles()
	if err != nil {
		return Baselines{}, err
	}
	for _, name := range files {
		_, byStatus, err := c.entries(name)
		if err != nil {
			return Baselines{}, err
		}
		b.Known += byStatus["fail"]
		b.ExpectedSkips += byStatus["skip"]
	}
	// A checkout from before the quarantine list has none.
	b.Quarantined, _, err = c.entries(registry.QuarantinePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Baselines{}, err
	}
	return b, nil
}

// file is a YAML file the checkout holds, or an error that wraps
// fs.ErrNotExist.
func (c *counter) file(name string) ([]byte, error) {
	data, ok := c.yaml[name]
	if !ok {
		return nil, fmt.Errorf("%s: %w", name, fs.ErrNotExist)
	}
	return data, nil
}

// countGo adds what one Go file holds: its //nolint comments, and the calls
// to time.Sleep in a test file and to Skip in a file that imports testing.
//
// decision: a Skip call counts only in a file that imports testing, since the
// receiver's type is unknown without type-checking, and the SMB decoder's own
// Skip is called from generated test files that don't import it. A file that
// imports testing and calls another type's Skip would be counted: none does.
func (b *Baselines) countGo(name string, src []byte) error {
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, "//nolint") {
				b.Nolint++
			}
		}
	}
	timeName, testing := "", false
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		switch p {
		case "time":
			timeName = "time"
			if imp.Name != nil {
				timeName = imp.Name.Name
			}
		case "testing":
			testing = true
		}
	}
	isTest := strings.HasSuffix(name, "_test.go")
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch sel.Sel.Name {
		case "Sleep":
			if x, ok := sel.X.(*ast.Ident); ok && isTest && timeName != "" && x.Name == timeName {
				b.Sleeps++
			}
		case "Skip", "Skipf", "SkipNow":
			if testing {
				b.Skips++
			}
		}
		return true
	})
	return nil
}

// exclusions counts the exclusion rules of one golangci-lint configuration:
// its linters' exclusion rules, and the exclude-rules of the issues section
// an older configuration keeps them in.
func exclusions(name string, data []byte) (int, error) {
	var cfg struct {
		Linters struct {
			Exclusions struct {
				Rules []yaml.Node `yaml:"rules"`
			} `yaml:"exclusions"`
		} `yaml:"linters"`
		Issues struct {
			ExcludeRules []yaml.Node `yaml:"exclude-rules"`
		} `yaml:"issues"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return len(cfg.Linters.Exclusions.Rules) + len(cfg.Issues.ExcludeRules), nil
}

// knownFiles are the known files the registry names, relative to the
// checkout's root, each once, in the order of its suites' names: a suite's
// known file, then its options'.
//
// decision: the registry is read as YAML, not loaded, so a week-old checkout
// whose registry this dt no longer accepts still gives its known files.
func (c *counter) knownFiles() ([]string, error) {
	data, err := c.file(registry.Path)
	if err != nil {
		return nil, err
	}
	type entry struct {
		Known   string           `yaml:"known"`
		Options map[string]entry `yaml:"options"`
	}
	var reg struct {
		Suites map[string]entry `yaml:"suites"`
	}
	if err := yaml.Unmarshal(data, &reg); err != nil {
		return nil, fmt.Errorf("%s: %w", registry.Path, err)
	}
	var files []string
	add := func(e entry) {
		if name := path.Clean(e.Known); e.Known != "" && !slices.Contains(files, name) {
			files = append(files, name)
		}
	}
	for _, suite := range slices.Sorted(maps.Keys(reg.Suites)) {
		add(reg.Suites[suite])
		options := reg.Suites[suite].Options
		for _, option := range slices.Sorted(maps.Keys(options)) {
			add(options[option])
		}
	}
	return files, nil
}

// entries counts the entries of a list file, a known file or the quarantine
// list, all of them and by their status: a list of mappings, read as YAML
// only, so a field this dt doesn't know still counts.
func (c *counter) entries(name string) (total int, byStatus map[string]int, err error) {
	data, err := c.file(name)
	if err != nil {
		return 0, nil, err
	}
	var list []map[string]any
	if err := yaml.Unmarshal(data, &list); err != nil {
		return 0, nil, fmt.Errorf("%s: %w", name, err)
	}
	byStatus = map[string]int{}
	for _, e := range list {
		status, _ := e["status"].(string)
		byStatus[status]++
	}
	return len(list), byStatus, nil
}

// At counts the baselines of the repository at repo as they stood before t:
// at the last commit on ref's first-parent line committed before then, which
// it returns too. The commit's files are read from git, so the working
// tree's changes, and files git ignores, never count.
func At(ctx context.Context, repo, ref string, t time.Time) (string, Baselines, error) {
	commit, err := CommitBefore(ctx, repo, ref, t)
	if err != nil {
		return "", Baselines{}, err
	}
	c := newCounter()
	if err := readTree(ctx, repo, commit, c.add); err != nil {
		return "", Baselines{}, fmt.Errorf("%s: %w", commit, err)
	}
	b, err := c.done()
	if err != nil {
		return "", Baselines{}, fmt.Errorf("%s: %w", commit, err)
	}
	return commit, b, nil
}

// CommitBefore is the last commit on ref's first-parent line that was
// committed before t, as git rev-list finds it in the repository at repo.
func CommitBefore(ctx context.Context, repo, ref string, t time.Time) (string, error) {
	cmd := needs.Command(ctx, "git", "-C", repo, "rev-list", "-1", "--first-parent", "--before="+t.UTC().Format(time.RFC3339), ref, "--")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-list %s: %w: %s", ref, err, strings.TrimSpace(stderr.String()))
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("no commit on %s before %s: fetch its history", ref, t.UTC().Format(time.RFC3339))
	}
	return sha, nil
}

// readTree gives each counted file of commit's tree to add, with its path
// and its content, as git ls-tree lists them and git cat-file reads them in
// the repository at repo. A symbolic link and a submodule are not files.
//
// decision: the files are read from git's objects, not written out, so an
// old commit's tree never touches the disk.
func readTree(ctx context.Context, repo, commit string, add func(name string, data []byte) error) error {
	ls := needs.Command(ctx, "git", "-C", repo, "ls-tree", "-r", "-z", "--full-tree", commit)
	var stderr bytes.Buffer
	ls.Stderr = &stderr
	out, err := ls.Output()
	if err != nil {
		return fmt.Errorf("git ls-tree %s: %w: %s", commit, err, strings.TrimSpace(stderr.String()))
	}
	var names, objects []string
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if entry == "" {
			continue // an empty tree
		}
		// mode SP type SP object TAB path
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return fmt.Errorf("git ls-tree %s: an entry %q not read", commit, entry)
		}
		if mode := fields[0]; (mode != "100644" && mode != "100755") || !counted(name) {
			continue
		}
		names, objects = append(names, name), append(objects, fields[2])
	}
	if len(objects) == 0 {
		return nil
	}

	cat := needs.Command(ctx, "git", "-C", repo, "cat-file", "--batch")
	cat.Stdin = strings.NewReader(strings.Join(objects, "\n") + "\n")
	stderr.Reset()
	cat.Stderr = &stderr
	pipe, err := cat.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cat.Start(); err != nil {
		return err
	}
	err = readObjects(bufio.NewReader(pipe), names, objects, add)
	// Drain what is left, so git never blocks on a full pipe after an error.
	_, _ = io.Copy(io.Discard, pipe)
	if werr := cat.Wait(); werr != nil && err == nil {
		err = fmt.Errorf("git cat-file: %w: %s", werr, strings.TrimSpace(stderr.String()))
	}
	return err
}

// readObjects reads git cat-file --batch's answer for objects, in order, and
// gives each one's content to add under its name.
func readObjects(r *bufio.Reader, names, objects []string, add func(name string, data []byte) error) error {
	for i, object := range objects {
		// object SP type SP size LF content LF
		header, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("git cat-file %s (%s): %w", object, names[i], err)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != object || fields[1] != "blob" {
			return fmt.Errorf("git cat-file %s (%s): %q", object, names[i], strings.TrimSpace(header))
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size > maxBlob {
			return fmt.Errorf("git cat-file %s (%s): %q", object, names[i], strings.TrimSpace(header))
		}
		data := make([]byte, size+1)
		if _, err := io.ReadFull(r, data); err != nil {
			return fmt.Errorf("git cat-file %s (%s): %w", object, names[i], err)
		}
		if data[size] != '\n' {
			return fmt.Errorf("git cat-file %s (%s): the content doesn't end where its size says", object, names[i])
		}
		if err := add(names[i], data[:size]); err != nil {
			return err
		}
	}
	return nil
}

// maxBlob bounds the size of one file read from git: a source or YAML file
// larger than this is not one the baselines are counted from.
const maxBlob = 64 << 20
