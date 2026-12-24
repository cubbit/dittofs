//go:build e2e && unix

package e2e

import (
	"os"
	"testing"

	"github.com/cubbit/dittofs/test/e2e/helpers"
	"github.com/cubbit/dittofs/test/harness/registry"
)

// TestMain builds dfs and starts the one server the package's tests run
// against, serving NFS without mounting it: each test mounts the shares it
// makes. A process of the test binary a restart row starts as its locked
// writer runs only that.
func TestMain(m *testing.M) {
	if path := os.Getenv(lockedWriterEnv); path != "" {
		os.Exit(runLockedWriter(path))
	}
	os.Exit(helpers.Run(m, registry.Fixture{Server: "dfs", Profile: "memory", NFS: registry.NFS{Version: "export"}}))
}
