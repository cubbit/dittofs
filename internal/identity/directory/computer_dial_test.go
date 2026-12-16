package directory_test

import (
	"context"
	"crypto/x509"
	"errors"
	"testing"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
)

// Every computer-account call verifies the server before a bind: a
// certificate signed by the record's trust roots but naming another host is
// refused at the TLS handshake, not as a directory refusal, and the server
// reads no application byte, so neither a bind password nor unicodePwd goes
// out.
func TestComputerCallsSendNothingToAnUnverifiedServer(t *testing.T) {
	ca := newCert(t, nil)
	calls := []struct {
		name string
		call func(context.Context, directory.Record) error
	}{
		{"ReadComputer", func(ctx context.Context, r directory.Record) error {
			_, err := directory.ReadComputer(ctx, r, "admin", []byte("pw"), "NAS")
			return err
		}},
		{"CreateComputer", func(ctx context.Context, r directory.Record) error {
			return directory.CreateComputer(ctx, r, "admin", []byte("pw"), directory.NewComputer{Name: "NAS"}, []byte("m"))
		}},
		{"ResetComputer", func(ctx context.Context, r directory.Record) error {
			return directory.ResetComputer(ctx, r, "admin", []byte("pw"), "NAS", []byte("m"))
		}},
		{"DisableComputer", func(ctx context.Context, r directory.Record) error {
			return directory.DisableComputer(ctx, r, "admin", []byte("pw"), "NAS")
		}},
		{"DeleteComputer", func(ctx context.Context, r directory.Record) error {
			return directory.DeleteComputer(ctx, r, "admin", []byte("pw"), "NAS")
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			addr, handshake, read := serve(t, newCert(t, ca, "dc.other.example"))
			err := tc.call(ctx, directory.Record{Address: addr, TrustRoots: ca.pem, Base: "DC=corp,DC=example"})
			var he x509.HostnameError
			if !errors.As(err, &he) {
				t.Fatalf("%s to a server named for another host: err %v, want x509.HostnameError", tc.name, err)
			}
			if errors.Is(err, directory.ErrRefused) {
				t.Fatalf("%s to a server named for another host: err %v, want not ErrRefused", tc.name, err)
			}
			select {
			case hs := <-handshake:
				if hs == nil {
					t.Errorf("%s: the server's handshake succeeded, want it failed by the client", tc.name)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("%s: the server's handshake did not end within 10s", tc.name)
			}
			select {
			case any := <-read:
				if any {
					t.Errorf("%s: the server read application bytes, want none sent", tc.name)
				}
			case <-time.After(10 * time.Second):
				t.Errorf("%s: the server read did not end within 10s", tc.name)
			}
		})
	}
}
