package bootstrap

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The configuration guide documents every key of the table, each in a row
// of its own whose first cell is the whole key in backquotes, a role's keys
// written keys.<role>. as RFC 13 Appendix C writes them. A key named only in
// prose, or as a suffix of another key's row, does not count.
func TestGuideDocumentsEveryKey(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile("../../docs/guide/configuration.md")
	if err != nil {
		t.Fatal(err)
	}

	rows := map[string]bool{}

	for line := range strings.SplitSeq(string(data), "\n") {
		cell, _, ok := strings.Cut(strings.TrimPrefix(line, "| "), " |")
		if ok && strings.HasPrefix(line, "| `") {
			rows[cell] = true
		}
	}

	seen := map[string]bool{}

	for _, s := range keySpecs {
		key := strings.Replace(s.key, "keys.protocol.", "keys.<role>.", 1)
		key = strings.Replace(key, "keys.storage.", "keys.<role>.", 1)

		if !rows["`"+key+"`"] && !seen[key] {
			t.Errorf("docs/guide/configuration.md: no table row for `%s`", key)
		}

		seen[key] = true
	}
}

// Every bootstrap the README and the guides show with a keys block names both
// wrapping keys in it: one that leaves a role out is a file dfs init and dfs
// start refuse. An example with no keys block is not checked.
func TestGuideBootstrapsNameBothKeys(t *testing.T) {
	t.Parallel()

	pages, err := filepath.Glob("../../docs/guide/*.md")
	if err != nil {
		t.Fatal(err)
	}

	shown := 0

	for _, page := range append(pages, "../../README.md") {
		data, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}

		// The odd parts of a page cut at its fences are its code blocks.
		for i, block := range strings.Split(string(data), "```") {
			lines := strings.Fields(block)
			if i%2 == 0 || !slices.Contains(lines, "keys:") {
				continue
			}

			shown++

			for _, role := range []string{"storage:", "protocol:"} {
				if !slices.Contains(lines, role) {
					t.Errorf("%s: a bootstrap names keys without %s\n%s", page, role, block)
				}
			}
		}
	}

	if shown == 0 {
		t.Error("no bootstrap naming keys found in the README and the guides")
	}
}

// The compose stack's bootstrap names both wrapping keys, two different
// files dfs init creates.
func TestComposeBootstrapNamesBothKeys(t *testing.T) {
	t.Parallel()

	b, err := Load("../../docker/config.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := b.ValidateKeys(true); err != nil {
		t.Errorf("docker/config.yaml: %v", err)
	}
}
