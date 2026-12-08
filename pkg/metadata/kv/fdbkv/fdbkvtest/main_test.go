//go:build foundationdb

package fdbkvtest

import (
	"os"
	"testing"
)

// TestMain stops the client network before the binary exits.
func TestMain(m *testing.M) { os.Exit(Main(m)) }
