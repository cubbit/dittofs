package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cubbit/dittofs/test/harness/flaky"
)

func newFlaky() *cobra.Command {
	cmd := &cobra.Command{Use: "flaky", Short: "Find the shapes that make a test flaky"}
	cmd.AddCommand(newFlakyScan())
	return cmd
}

func newFlakyScan() *cobra.Command {
	var base string
	cmd := &cobra.Command{
		Use:   "scan [PATH...] [--base REF]",
		Short: "List the lines of Go tests that look like a flaky shape, as FILE:LINE: SCENARIO: why, the scenarios of docs/internals/testing-flaky.md; with no PATH, the test files the branch adds or changes since --base. Suspects to read, not verdicts: exit 0 when every file was scanned, whether or not there are hits",
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := testFiles(cmd.ErrOrStderr(), args, base)
			if err != nil {
				return err
			}
			n, bad := 0, 0
			for _, f := range files {
				src, err := os.ReadFile(f)
				if err != nil {
					return err
				}
				hits, err := flaky.Scan(f, src)
				if err != nil {
					// Go on: one file that does not parse hides no other file's suspects.
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "dt: %v\n", err)
					bad++
					continue
				}
				for _, h := range hits {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s:%d: %s: %s\n", f, h.Line, h.Scenario, h.Why)
				}
				n += len(hits)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%d suspects in %d test files\n", n, len(files)-bad)
			if bad > 0 {
				return fmt.Errorf("%d test files did not parse", bad)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&base, "base", "origin/develop", "with no PATH, scan the test files changed since the merge base with REF")
	return cmd
}

// testFiles lists the Go test files under each path, a file or a directory
// walked whole except testdata and hidden directories; with no path, the
// test files the branch adds or changes since base, as full paths, under the
// same exceptions. Only regular files count: a link to a pipe or a device
// would hang the read. A warning on warn says when the working tree holds
// test changes that are not committed, which a scan with no path does not
// read.
func testFiles(warn io.Writer, paths []string, base string) ([]string, error) {
	isTest := func(p string) bool { return strings.HasSuffix(p, "_test.go") }
	hidden := func(name string) bool { return name == "testdata" || strings.HasPrefix(name, ".") }
	// regular says whether p, after links, is a file that can be read; a
	// missing one (a deleted file, a dangling link) has nothing to scan.
	regular := func(p string) (bool, error) {
		st, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return st.Mode().IsRegular(), nil
	}
	if len(paths) == 0 {
		root, err := repoRoot()
		if err != nil {
			return nil, err
		}
		changed, err := changedFiles(root, base)
		if err != nil {
			return nil, err
		}
		var files []string
		for _, p := range changed {
			dir := strings.Split(filepath.ToSlash(filepath.Dir(p)), "/")
			if !isTest(p) || slices.ContainsFunc(dir, func(c string) bool { return c != "." && hidden(c) }) {
				continue
			}
			full := filepath.Join(root, p)
			ok, err := regular(full)
			if err != nil {
				return nil, err
			}
			if ok {
				files = append(files, full)
			}
		}
		if out, err := exec.Command("git", "-C", root, "status", "--porcelain", "--", "*_test.go").Output(); err == nil && len(out) > 0 {
			_, _ = fmt.Fprintln(warn, "dt: test files with changes that are not committed are not scanned: commit them first")
		}
		return files, nil
	}
	var files []string
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			if !isTest(p) {
				return nil, fmt.Errorf("%s is not a _test.go file", p)
			}
			ok, err := regular(p)
			if err != nil {
				return nil, err
			}
			if ok {
				files = append(files, p)
			}
			continue
		}
		// A trailing separator makes the walk follow a folder that is a link.
		root := filepath.Clean(p) + string(filepath.Separator)
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != root && hidden(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !isTest(path) {
				return nil
			}
			ok, err := regular(path)
			if ok {
				files = append(files, path)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}
