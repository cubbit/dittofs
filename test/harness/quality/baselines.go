package quality

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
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

// CountBaselines counts the baselines of the checkout fsys holds. Go files
// are read as the go tool reads packages: a directory named testdata, or
// whose name begins with . or _, is left out.
//
// decision: a Skip call counts only in a file that imports testing, since the
// receiver's type is unknown without type-checking, and the SMB decoder's own
// Skip is called from generated test files that don't import it. A file that
// imports testing and calls another type's Skip would be counted: none does.
func CountBaselines(fsys fs.FS) (Baselines, error) {
	var b Baselines
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); p != "." && (name == "testdata" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		return b.countGo(p, src)
	})
	if err != nil {
		return Baselines{}, err
	}
	configs, err := fs.Glob(fsys, lintConfigs)
	if err != nil {
		return Baselines{}, err
	}
	for _, name := range configs {
		n, err := exclusions(fsys, name)
		if err != nil {
			return Baselines{}, err
		}
		b.Exclusions += n
	}
	files, err := knownFiles(fsys)
	if err != nil {
		return Baselines{}, err
	}
	for _, name := range files {
		_, byStatus, err := entries(fsys, name)
		if err != nil {
			return Baselines{}, err
		}
		b.Known += byStatus["fail"]
		b.ExpectedSkips += byStatus["skip"]
	}
	// A checkout from before the quarantine list has none.
	b.Quarantined, _, err = entries(fsys, registry.QuarantinePath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Baselines{}, err
	}
	return b, nil
}

// countGo adds what one Go file holds: its //nolint comments, and the calls
// to time.Sleep in a test file and to Skip in a file that imports testing.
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
func exclusions(fsys fs.FS, name string) (int, error) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return 0, err
	}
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
// checkout's root, each once, in the order it first names them: every value
// of a known key, a suite's or an option's.
//
// decision: the registry is read as YAML, not loaded, so a week-old checkout
// whose registry this dt no longer accepts still gives its known files.
func knownFiles(fsys fs.FS) ([]string, error) {
	data, err := fs.ReadFile(fsys, registry.Path)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", registry.Path, err)
	}
	var files []string
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				if k.Value != "known" || v.Kind != yaml.ScalarNode || v.Value == "" {
					continue
				}
				if name := path.Clean(v.Value); !slices.Contains(files, name) {
					files = append(files, name)
				}
			}
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	walk(&doc)
	return files, nil
}

// entries counts the entries of a list file, a known file or the quarantine
// list, all of them and by their status: a list of mappings, read as YAML
// only, so a field this dt doesn't know still counts.
func entries(fsys fs.FS, name string) (total int, byStatus map[string]int, err error) {
	data, err := fs.ReadFile(fsys, name)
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
// it returns too. The commit's tree is read from git, so the working tree's
// changes, and files git ignores, never count.
func At(ctx context.Context, repo, ref string, t time.Time) (string, Baselines, error) {
	commit, err := CommitBefore(ctx, repo, ref, t)
	if err != nil {
		return "", Baselines{}, err
	}
	dir, err := os.MkdirTemp("", "dt-quality-")
	if err != nil {
		return "", Baselines{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := Extract(ctx, repo, commit, dir); err != nil {
		return "", Baselines{}, err
	}
	b, err := CountBaselines(os.DirFS(dir))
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

// Extract writes the Go and YAML files of commit's tree under dir, the only
// files CountBaselines reads, from git archive in the repository at repo.
func Extract(ctx context.Context, repo, commit, dir string) error {
	cmd := needs.Command(ctx, "git", "-C", repo, "archive", "--format=tar", commit)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = untar(out, dir)
	// Drain what is left, so git never blocks on a full pipe after an error.
	_, _ = io.Copy(io.Discard, out)
	if werr := cmd.Wait(); werr != nil && err == nil {
		err = fmt.Errorf("git archive %s: %w: %s", commit, werr, strings.TrimSpace(stderr.String()))
	}
	return err
}

// untar writes the regular Go and YAML files of a tar stream under dir. A
// name that would land outside dir is an error.
func untar(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		switch path.Ext(h.Name) {
		case ".go", ".yaml", ".yml":
		default:
			continue
		}
		name := path.Clean(h.Name)
		if !fs.ValidPath(name) {
			return fmt.Errorf("archive entry %q is outside the tree", h.Name)
		}
		to := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		f, err := os.Create(to)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
}
