// Package s3fault is test support for the S3 store: LocalStack over HTTPS
// (RFC 4 §7.2, §7.4).
package s3fault

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"
)

// LocalStack returns LocalStack's HTTPS endpoint, from
// LOCALSTACK_HTTPS_ENDPOINT, and a function returning a fresh transport for
// it. Each transport verifies every connection against a pool holding only the
// certificate the endpoint served, and dials only the loopback address that
// served it: the endpoint's name is resolved once, here, never again.
//
// decision: the pin holds only for transports built here. The S3 store's own
// client dials the endpoint's name itself, trusting the pool alone, so a test
// that hands it the pool gets no pin; pinning it needs a dial its Deps take.
//
// decision: with the variable unset it skips only outside CI. When CI is set
// it fails, so a cell that lost its LocalStack can't stay green with every
// test that needs it skipped. A root cell's sudo passes no CI, so this holds
// only for a suite that doesn't run as root, as integration doesn't.
func LocalStack(tb testing.TB) (endpoint string, transport func() *http.Transport) {
	tb.Helper()
	endpoint = os.Getenv("LOCALSTACK_HTTPS_ENDPOINT")
	if endpoint == "" {
		const why = "LOCALSTACK_HTTPS_ENDPOINT isn't set: run it under dt run integration, or set it, to https://localhost.localstack.cloud:4566 for dt services up localstack"
		if os.Getenv("CI") != "" {
			tb.Fatal(why)
		}
		tb.Skip(why)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		tb.Fatalf("LOCALSTACK_HTTPS_ENDPOINT %q isn't an https URL", endpoint)
	}
	// decision: this one handshake records the served certificate without
	// verifying it, since it is what every later connection verifies
	// against. Trusting it on first use is sound only on loopback, so any
	// other peer is refused; LocalStack's certificate changes per container
	// (downloaded, or self-signed when the download fails), so nothing can
	// pin it ahead.
	addr := dialAddress(u)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr,
		&tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: true})
	if err != nil {
		tb.Fatalf("reading LocalStack's certificate at %s: %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	if peer, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || !peer.IP.IsLoopback() {
		tb.Fatalf("LOCALSTACK_HTTPS_ENDPOINT %s reached %v, not loopback, whose certificate isn't trusted on first use", endpoint, conn.RemoteAddr())
	}
	// A completed handshake always carries the server's certificate.
	leaf := conn.ConnectionState().PeerCertificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	dial := pinnedDial(addr, conn.RemoteAddr().String())
	return endpoint, func() *http.Transport {
		return &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: dial}
	}
}

// pinnedDial dials peer for addr, and refuses any other address, so a client
// reaches only the address addr resolved to once, whatever a later resolution
// of its name answers.
func pinnedDial(addr, peer string) func(ctx context.Context, network, a string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	return func(ctx context.Context, network, a string) (net.Conn, error) {
		if a != addr {
			return nil, fmt.Errorf("s3fault: a dial of %s, want only LocalStack's %s", a, addr)
		}
		return d.DialContext(ctx, network, peer)
	}
}

// dialAddress is an https URL's host and port, 443 when it names none.
func dialAddress(u *url.URL) string {
	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "443"))
}
