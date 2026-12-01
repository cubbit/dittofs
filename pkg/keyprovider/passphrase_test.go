package keyprovider

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

// NewProviderWithPassphrase takes the passphrase from its caller: the key
// file loads with the passphrase given, and an empty passphrase is
// ErrPassphraseMissing.
func TestNewProviderWithPassphrase(t *testing.T) {
	t.Parallel()

	path := writeKeyFile(t, testPassphrase)

	p, err := NewProviderWithPassphrase(
		context.Background(),
		Config{Kind: KindLocal, File: path},
		testPassphrase,
	)
	if err != nil {
		t.Fatalf("NewProviderWithPassphrase: %v", err)
	}

	t.Cleanup(func() {
		_ = p.Close()
	})

	if p.CurrentMasterKeyID() == "" {
		t.Error("CurrentMasterKeyID: got the empty id, want the key file's id")
	}
}

// A failed open answers a nil provider, never the nil of the concrete type
// wrapped in the interface: a caller comparing against nil must read the
// failure.
func TestNewProviderWithPassphraseFailsWithNoProvider(t *testing.T) {
	t.Parallel()

	if p, err := NewProviderWithPassphrase(
		context.Background(),
		Config{Kind: KindLocal, File: filepath.Join(t.TempDir(), "missing.key")},
		testPassphrase,
	); err == nil || p != nil {
		t.Fatalf("NewProviderWithPassphrase of a missing file = %v, %v; want a nil provider and an error", p, err)
	}
}

func TestNewProviderWithPassphraseEmpty(t *testing.T) {
	t.Parallel()

	path := writeKeyFile(t, testPassphrase)

	if _, err := NewProviderWithPassphrase(
		context.Background(),
		Config{Kind: KindLocal, File: path},
		"",
	); !errors.Is(err, ErrPassphraseMissing) {
		t.Fatalf("empty passphrase: want ErrPassphraseMissing, got %v", err)
	}
}

// NewProvider reads the passphrase the way it always did, and the caller's
// passphrase always wins over the variable: with the variable set, an
// empty passphrase argument still refuses to load the key file. Not
// parallel: it sets the host's passphrase variable.
func TestNewProviderPassphraseSource(t *testing.T) {
	path := writeKeyFile(t, testPassphrase)

	t.Setenv(localPassphraseEnv, testPassphrase)

	p, err := NewProvider(context.Background(), Config{Kind: KindLocal, File: path})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}

	t.Cleanup(func() {
		_ = p.Close()
	})

	if _, err := NewProviderWithPassphrase(
		context.Background(), Config{Kind: KindLocal, File: path}, "",
	); !errors.Is(err, ErrPassphraseMissing) {
		t.Fatalf("empty passphrase with the variable set: want ErrPassphraseMissing, got %v", err)
	}
}
