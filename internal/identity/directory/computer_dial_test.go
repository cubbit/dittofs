package directory_test

import (
	"context"
	"crypto/x509"
	"errors"
	"testing"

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
		call func(directory.Record) error
	}{
		{"ReadComputer", func(r directory.Record) error {
			_, err := directory.ReadComputer(context.Background(), r, "admin", []byte("pw"), "NAS")
			return err
		}},
		{"CreateComputer", func(r directory.Record) error {
			return directory.CreateComputer(context.Background(), r, "admin", []byte("pw"), directory.NewComputer{Name: "NAS"}, []byte("m"))
		}},
		{"ResetComputer", func(r directory.Record) error {
			return directory.ResetComputer(context.Background(), r, "admin", []byte("pw"), "NAS", []byte("m"))
		}},
		{"DisableComputer", func(r directory.Record) error {
			return directory.DisableComputer(context.Background(), r, "admin", []byte("pw"), "NAS")
		}},
		{"DeleteComputer", func(r directory.Record) error {
			return directory.DeleteComputer(context.Background(), r, "admin", []byte("pw"), "NAS")
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			addr, handshake, read := serve(t, newCert(t, ca, "dc.other.example"))
			err := tc.call(directory.Record{Address: addr, TrustRoots: ca.pem, Base: "DC=corp,DC=example"})
			var he x509.HostnameError
			if !errors.As(err, &he) {
				t.Errorf("%s to a server named for another host: err %v, want x509.HostnameError", tc.name, err)
			}
			if errors.Is(err, directory.ErrRefused) {
				t.Errorf("%s to a server named for another host: err %v, want not ErrRefused", tc.name, err)
			}
			if hs := <-handshake; hs == nil {
				t.Errorf("%s: the server's handshake succeeded, want it failed by the client", tc.name)
			}
			if <-read {
				t.Errorf("%s: the server read application bytes, want none sent", tc.name)
			}
		})
	}
}
