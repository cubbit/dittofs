package identitytest

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cubbit/dittofs/pkg/keyprovider"
)

const keyPassphrase = "identitytest's key file"

var weakKeyFile = sync.OnceValues(func() ([]byte, error) { return keyprovider.GenerateWeakKeyFile(keyPassphrase) })

// KeyProvider is the real key-file provider over a weak key file, one for the
// whole test binary, that a test seals a password's NT hash under. It is closed
// when the test ends.
func KeyProvider(t testing.TB) keyprovider.KeyProvider {
	t.Helper()
	b, err := weakKeyFile()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "protocol.key")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := keyprovider.NewProviderWithPassphrase(context.Background(), keyprovider.Config{Kind: keyprovider.KindLocal, File: path}, keyPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}
