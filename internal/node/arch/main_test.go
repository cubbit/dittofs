// Package arch holds the node's architecture checks. They start go list, so
// they run in their own test binary: a forked child keeps the parent's open
// files until it execs, Badger's directory lock among them, which breaks the
// node's tests that close and reopen a store.
package arch

import (
	"os"
	"testing"
)

// TestMain runs the checks from internal/node, whose sources, testdata and
// module paths they name relative to it.
func TestMain(m *testing.M) {
	if err := os.Chdir(".."); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
