package keyprovider

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"
)

// TestLocal_CloseWaitsForInFlightCalls guards the provider's concurrency
// contract under Close: a Wrap or Unwrap that has resolved its key is never
// sealing or decrypting over bytes Close is zeroing, so it finishes with
// that key, and Close returns only once every use has. A Close that returns
// first is the failure. A call made after Close reads no key and fails,
// rather than sealing under a key Close left known. The KMIP provider embeds
// the same KEK, so it inherits the guarantee.
func TestLocal_CloseWaitsForInFlightCalls(t *testing.T) {
	blockKey := bytes.Repeat([]byte{0x5a}, 32)

	type result struct {
		wrapped []byte
		id      string
		key     []byte
		err     error
	}
	for _, call := range []struct {
		name string
		run  func(p *localProvider, wrapped []byte, id string) result
	}{
		{"Unwrap", func(p *localProvider, wrapped []byte, id string) result {
			key, err := p.Unwrap(context.Background(), wrapped, id)
			return result{key: key, err: err}
		}},
		{"Wrap", func(p *localProvider, wrapped []byte, id string) result {
			out, kid, err := p.Wrap(context.Background(), blockKey)
			return result{wrapped: out, id: kid, err: err}
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			p, verifier := newKeyFilePair(t)
			wrapped, id, err := verifier.Wrap(context.Background(), blockKey)
			if err != nil {
				t.Fatalf("the fixture's Wrap: %v", err)
			}

			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			releaseCall := func() { once.Do(func() { close(release) }) }
			defer releaseCall()
			p.keyInUse = func() {
				close(entered)
				<-release
			}

			calls := make(chan result, 1)
			go func() { calls <- call.run(p, wrapped, id) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the call did not reach the resolved-key hook")
			}
			// The call read the hook before closing entered, so clearing it
			// here keeps it out of the calls the test makes after Close.
			p.keyInUse = nil

			closed := make(chan error, 1)
			go func() { closed <- p.Close() }()

			select {
			case err := <-closed:
				releaseCall()
				t.Fatalf("Close returned while a %s held the key, so the key was zeroed under it: %v", call.name, err)
			case <-time.After(100 * time.Millisecond):
				// bounded wait is the assertion: Close must not return while
				// the call above holds the key.
			}

			releaseCall()

			got := <-calls
			if got.err != nil {
				t.Fatalf("%s of a frame wrapped under the current key: %v", call.name, got.err)
			}
			switch call.name {
			case "Unwrap":
				if !bytes.Equal(got.key, blockKey) {
					t.Errorf("Unwrap returned %x, want %x", got.key, blockKey)
				}
			case "Wrap":
				back, err := verifier.Unwrap(context.Background(), got.wrapped, got.id)
				if err != nil || !bytes.Equal(back, blockKey) {
					t.Errorf("the key's own Unwrap of the bytes it wrapped after the pause returned %x, %v; want %x", back, err, blockKey)
				}
			}
			if err := <-closed; err != nil {
				t.Errorf("Close: %v", err)
			}

			if _, _, err := p.Wrap(context.Background(), blockKey); err == nil {
				t.Error("Wrap after Close succeeded, want an error as the provider holds no key")
			}
			if _, err := p.Unwrap(context.Background(), wrapped, id); err == nil {
				t.Error("Unwrap after Close succeeded, want an error as the provider holds no key")
			}
		})
	}
}

// newKeyFilePair opens two providers over one key file: the first is closed
// by the test under way, and the second stays open to check the bytes the
// first produced.
func newKeyFilePair(t *testing.T) (p, verifier *localProvider) {
	t.Helper()

	path := writeKeyFile(t, testPassphrase)
	open := func() *localProvider {
		lp, err := newLocalProvider(Config{Kind: KindLocal, File: path}, testPassphrase)
		if err != nil {
			t.Fatalf("newLocalProvider: %v", err)
		}
		return lp
	}
	p, verifier = open(), open()
	t.Cleanup(func() {
		_ = p.Close()
		_ = verifier.Close()
	})
	return p, verifier
}
