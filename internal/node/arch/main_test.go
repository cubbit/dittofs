// Package arch holds the node's architecture checks. They start go list, so
// they run in a test binary of their own: a child process holds a copy of
// every open file from its fork to its exec, a closed Badger directory's
// lock among them, and the node's tests close and reopen their stores.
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
