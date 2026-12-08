//go:build foundationdb

package fdbkv_test

import (
	"os"
	"testing"

	"github.com/cubbit/dittofs/pkg/metadata/kv/fdbkv/fdbkvtest"
)

// TestMain stops the client network before the binary exits, in the process
// go test starts and in each one a TLS test runs itself in again.
func TestMain(m *testing.M) { os.Exit(fdbkvtest.Main(m)) }
