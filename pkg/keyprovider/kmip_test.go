package keyprovider

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gemalto/kmip-go/kmip14"

	"github.com/cubbit/dittofs/internal/kmip"
	"github.com/cubbit/dittofs/internal/prof"
)

// TestKMIP_ConfigValidation runs without a live KMIP server — it
// exercises the up-front config checks in newKMIPProvider that have to
// fail fast before any network I/O.
func TestKMIP_ConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"missing endpoint", Config{Kind: KindKMIP, KeyUID: "x", ClientCert: "/a", ClientKey: "/b"}},
		{"missing key_uid", Config{Kind: KindKMIP, Endpoint: "host:5696", ClientCert: "/a", ClientKey: "/b"}},
		{"missing client cert", Config{Kind: KindKMIP, Endpoint: "host:5696", KeyUID: "x", ClientKey: "/b"}},
		{"missing client key", Config{Kind: KindKMIP, Endpoint: "host:5696", KeyUID: "x", ClientCert: "/a"}},
		{"missing server CA", Config{Kind: KindKMIP, Endpoint: "host:5696", KeyUID: "x", ClientCert: "/a", ClientKey: "/b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newKMIPProvider(context.Background(), tc.cfg)
			if !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("got %v, want ErrInvalidConfig", err)
			}
			if tc.name == "missing server CA" && !strings.Contains(err.Error(), "server_ca") {
				t.Fatalf("newKMIPProvider with no server CA: error %v, want one naming server_ca", err)
			}
		})
	}
}

// The state decisions over every KMIP state: the current key is refused
// unless Active, and a retired key only when its material is destroyed, so a
// Compromised or Deactivated retired key still reads the blocks under it.
func TestKMIP_StateDecisions(t *testing.T) {
	prof.Watch(t, prof.Options{})
	for _, tc := range []struct {
		state                          kmip14.State
		currentRefused, retiredRefused bool
	}{
		{kmip14.StatePreActive, true, false},
		{kmip14.StateActive, false, false},
		{kmip14.StateDeactivated, true, false},
		{kmip14.StateCompromised, true, false},
		{kmip14.StateDestroyed, true, true},
		{kmip14.StateDestroyedCompromised, true, true},
		{kmip14.State(0x99), true, false},
	} {
		t.Run(tc.state.String(), func(t *testing.T) {
			for _, d := range []struct {
				name    string
				err     error
				refused bool
			}{
				{"current", currentKeyStateErr("uid-1", tc.state, nil), tc.currentRefused},
				{"retired", retiredKeyStateErr("uid-1", tc.state), tc.retiredRefused},
			} {
				if got := d.err != nil; got != d.refused {
					t.Fatalf("%s key in state %s: refused = %v (%v), want %v", d.name, tc.state, got, d.err, d.refused)
				}
				if d.err == nil {
					continue
				}
				if !errors.Is(d.err, ErrKeyStateUnusable) {
					t.Fatalf("%s key in state %s: error %v, want ErrKeyStateUnusable", d.name, tc.state, d.err)
				}
				if !strings.Contains(d.err.Error(), tc.state.String()) || !strings.Contains(d.err.Error(), "uid-1") {
					t.Fatalf("%s key: error %q should name the state %q and the uid", d.name, d.err, tc.state)
				}
			}
		})
	}
}

// A current key whose state read fails as a configuration error, such as an
// answer under another UID, is refused as one; any other failure is not.
func TestCurrentKeyStateReadErr(t *testing.T) {
	prof.Watch(t, prof.Options{})
	replyUID := fmt.Errorf("%w: GetAttributes response of key %s names UID %q", kmip.ErrReplyUID, "uid-1", "UID-1")
	if err := currentKeyStateErr("uid-1", 0, replyUID); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, kmip.ErrReplyUID) {
		t.Fatalf("currentKeyStateErr with a state answered under another UID = %v, want ErrInvalidConfig wrapping ErrReplyUID", err)
	}
	dial := errors.New("kmip: dial 127.0.0.1:1: connection refused")
	if err := currentKeyStateErr("uid-1", kmip14.StateActive, dial); errors.Is(err, ErrInvalidConfig) || !errors.Is(err, dial) {
		t.Fatalf("currentKeyStateErr with a failed dial = %v, want the dial failure, not ErrInvalidConfig", err)
	}
}

// A server CA file that holds no certificate is refused, not taken for the
// system roots, and a client certificate that does not load is refused, each
// naming what failed.
func TestBuildKMIPTLSConfig(t *testing.T) {
	prof.Watch(t, prof.Options{})
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	cert, key := writeClientCert(t, dir)
	if _, err := buildKMIPTLSConfig(Config{ClientCert: cert, ClientKey: key, ServerCA: cert}); err != nil {
		t.Fatalf("buildKMIPTLSConfig of a valid certificate: %v", err)
	}
	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"missing client cert", Config{ClientCert: filepath.Join(dir, "none"), ClientKey: empty}, "load kmip client cert"},
		{"missing client key", Config{ClientCert: cert, ClientKey: filepath.Join(dir, "none")}, "read kmip client key"},
		{"missing server CA", Config{ClientCert: empty, ClientKey: empty, ServerCA: filepath.Join(dir, "none")}, "read kmip server CA"},
		{"empty server CA", Config{ClientCert: cert, ClientKey: key, ServerCA: empty}, "kmip: server CA has no PEM certs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildKMIPTLSConfig(tc.cfg)
			if err == nil || !strings.HasPrefix(err.Error(), "keyprovider: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("buildKMIPTLSConfig: error %v, want one starting keyprovider: and naming %q", err, tc.want)
			}
		})
	}
}

// writeClientCert writes a self-signed ECDSA certificate and its key under
// dir and returns their paths.
func writeClientCert(t *testing.T, dir string) (certPath, keyPath string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPath, keyPath = filepath.Join(dir, "client-cert.pem"), filepath.Join(dir, "client-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

// A Get that fails on the key's length is a configuration error, as before
// the transport moved; any other failure is not, and both keep this
// package's prefix or sentinel.
func TestKMIPKeyErr(t *testing.T) {
	prof.Watch(t, prof.Options{})
	length := fmt.Errorf("%w: key %q has unexpected length 16", kmip.ErrKeyShape, "uid-1")
	if err := kmipKeyErr(length); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, kmip.ErrKeyShape) {
		t.Fatalf("kmipKeyErr(wrong length) = %v, want ErrInvalidConfig wrapping ErrKeyShape", err)
	}
	uid := fmt.Errorf("%w: GetAttributes response of key %s names UID %q", kmip.ErrReplyUID, "uid-1", "UID-1")
	if err := kmipKeyErr(uid); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, kmip.ErrReplyUID) {
		t.Fatalf("kmipKeyErr(reply naming another UID) = %v, want ErrInvalidConfig wrapping ErrReplyUID", err)
	}
	other := errors.New("kmip: dial 127.0.0.1:1: connection refused")
	err := kmipKeyErr(other)
	if errors.Is(err, ErrInvalidConfig) || !errors.Is(err, other) || !strings.HasPrefix(err.Error(), "keyprovider: ") {
		t.Fatalf("kmipKeyErr(dial failure) = %v, want the failure under keyprovider:, not ErrInvalidConfig", err)
	}
}

// The retired key's decision over its state and its Get: a destroyed key is
// refused for its state whatever the Get returned, and its material is
// zeroed; a key of the wrong length is a configuration error; any other
// state loads the key.
func TestRetiredKMIPKey(t *testing.T) {
	prof.Watch(t, prof.Options{})
	length := fmt.Errorf("%w: key %q has unexpected length 16", kmip.ErrKeyShape, "uid-1")
	replyUID := fmt.Errorf("%w: GetAttributes response of key %s names UID %q", kmip.ErrReplyUID, "uid-1", "UID-1")
	for _, tc := range []struct {
		name     string
		state    kmip14.State
		stateErr error
		getErr   error
		wantErr  error
	}{
		{"destroyed", kmip14.StateDestroyed, nil, nil, ErrKeyStateUnusable},
		{"destroyed compromised", kmip14.StateDestroyedCompromised, nil, nil, ErrKeyStateUnusable},
		{"wrong length", kmip14.StateActive, nil, length, ErrInvalidConfig},
		{"state answered under another UID", 0, replyUID, nil, ErrInvalidConfig},
		{"compromised", kmip14.StateCompromised, nil, nil, nil},
		{"deactivated", kmip14.StateDeactivated, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := []byte{0xA7, 0xA7}
			if tc.stateErr != nil {
				key = nil
			}
			got, err := retiredKMIPKey("uid-1", tc.state, tc.stateErr, key, tc.getErr)
			if tc.wantErr == nil {
				if err != nil || !bytes.Equal(got, []byte{0xA7, 0xA7}) {
					t.Fatalf("retiredKMIPKey in state %s: got %x, %v; want the key", tc.state, got, err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) || got != nil {
				t.Fatalf("retiredKMIPKey in state %s: got %x, %v; want no key and %v", tc.state, got, err, tc.wantErr)
			}
			if tc.stateErr == nil && tc.getErr == nil && !bytes.Equal(key, []byte{0, 0}) {
				t.Fatalf("retiredKMIPKey in state %s left the refused key's material %x, want it zeroed", tc.state, key)
			}
		})
	}
}

// The configured TimeoutMS bounds the provider's call to the server: against
// a server that accepts and never answers, construction fails after the
// timeout and well before the transport's five-second default.
func TestKMIP_TimeoutMSReachesTransport(t *testing.T) {
	prof.Watch(t, prof.Options{})
	cert, key := writeClientCert(t, t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			go func() { _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		<-done
	})

	const timeout = 300 * time.Millisecond
	start := time.Now()
	_, err = newKMIPProvider(context.Background(), Config{
		Kind: KindKMIP, Endpoint: ln.Addr().String(), KeyUID: "uid-1",
		ClientCert: cert, ClientKey: key, ServerCA: cert, TimeoutMS: int(timeout / time.Millisecond),
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("newKMIPProvider against a silent server: nil error")
	}
	// A bounded wait is the assertion here: no clock reaches the dialer. The
	// call cannot end before its deadline, and the default would hold it 5s.
	if elapsed < timeout || elapsed >= 4*time.Second {
		t.Fatalf("newKMIPProvider against a silent server took %s, want about the %s TimeoutMS", elapsed, timeout)
	}
}
