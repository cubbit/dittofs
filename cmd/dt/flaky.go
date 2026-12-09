package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
		Short: "List the lines of Go tests that look like a flaky shape, as FILE:LINE: SCENARIO: why, the scenarios of docs/internals/testing-flaky.md; with no PATH, the test files the branch adds or changes since --base. Suspects to read, not verdicts: exit 0 either way",
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := testFiles(args, base)
			if err != nil {
				return err
			}
			n := 0
			for _, f := range files {
				src, err := os.ReadFile(f)
				if err != nil {
					return err
				}
				hits, err := flaky.Scan(f, src)
				if err != nil {
					return err
				}
				for _, h := range hits {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s:%d: %s: %s\n", f, h.Line, h.Scenario, h.Why)
				}
				n += len(hits)
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%d suspects in %d test files\n", n, len(files))
			return nil
		},
	}
	cmd.Flags().StringVar(&base, "base", "origin/develop", "with no PATH, scan the test files changed since the merge base with REF")
	return cmd
}

// testFiles lists the Go test files under each path, a file or a directory
// walked whole except testdata and hidden directories; with no path, the
// test files the branch adds or changes since base, as full paths.
func testFiles(paths []string, base string) ([]string, error) {
	isTest := func(p string) bool { return strings.HasSuffix(p, "_test.go") }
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
			full := filepath.Join(root, p)
			if _, err := os.Stat(full); isTest(p) && err == nil { // a deleted file has nothing to scan
				files = append(files, full)
			}
		}
		return files, nil
	}
	var files []string
	for _, p := range paths {
		err := filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && path != p && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".")):
				return filepath.SkipDir
			case !d.IsDir() && isTest(path):
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}
