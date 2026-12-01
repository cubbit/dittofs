package tlsconfig

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testCert is a generated certificate + key pair (PEM) plus the parsed cert.
type testCert struct {
	certPEM []byte
	keyPEM  []byte
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
}

// generateCert mints a self-signed ECDSA certificate. parent==nil self-signs;
// isCA makes it able to sign others (used as the client-CA in mTLS tests).
func generateCert(t *testing.T, commonName string, isCA bool, parent *testCert) testCert {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{commonName},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	if isCA {
		tmpl.IsCA = true
		tmpl.KeyUsage |= x509.KeyUsageCertSign
	}
	signerCert, signerKey := tmpl, key
	if parent != nil {
		signerCert, signerKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signerCert, &key.PublicKey, signerKey)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return testCert{certPEM: certPEM, keyPEM: keyPEM, cert: parsed, key: key}
}

// writeCertFiles writes cert + key to dir and returns their paths.
func writeCertFiles(t *testing.T, dir string, c testCert) (certPath, keyPath string) {
	t.Helper()
	certPath = filepath.Join(dir, "tls.crt")
	keyPath = filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certPath, c.certPEM, 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyPath, c.keyPEM, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	return certPath, keyPath
}

func TestConfig_Validate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{"unset is valid (plaintext)", Config{}, false},
		{"cert+key valid", Config{CertFile: "c", KeyFile: "k"}, false},
		{"cert without key fails", Config{CertFile: "c"}, true},
		{"key without cert fails", Config{KeyFile: "k"}, true},
		{"client_ca without cert/key fails", Config{ClientCA: "ca"}, true},
		{"client_ca with cert+key valid", Config{CertFile: "c", KeyFile: "k", ClientCA: "ca"}, false},
		{"bad min_version fails", Config{CertFile: "c", KeyFile: "k", MinVersion: "1.1"}, true},
		{"min_version 1.2 valid", Config{CertFile: "c", KeyFile: "k", MinVersion: "1.2"}, false},
		{"min_version 1.3 valid", Config{CertFile: "c", KeyFile: "k", MinVersion: "1.3"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestParseMinVersion(t *testing.T) {
	if v, err := ParseMinVersion("1.2"); err != nil || v != tls.VersionTLS12 {
		t.Fatalf("1.2 → (%d, %v), want (%d, nil)", v, err, tls.VersionTLS12)
	}
	if v, err := ParseMinVersion("1.3"); err != nil || v != tls.VersionTLS13 {
		t.Fatalf("1.3 → (%d, %v), want (%d, nil)", v, err, tls.VersionTLS13)
	}
	if _, err := ParseMinVersion("1.1"); err == nil {
		t.Fatal("expected error for 1.1")
	}
}

func TestServerConfig(t *testing.T) {
	// Disabled → nil, no error.
	cfg, err := ServerConfig(Config{}, nil, nil)
	if err != nil || cfg != nil {
		t.Fatalf("disabled ServerConfig = (%v, %v), want (nil, nil)", cfg, err)
	}

	dir := t.TempDir()
	server := generateCert(t, "localhost", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, server)

	// Enabled, no client CA → no client auth.
	cfg, err = ServerConfig(
		Config{CertFile: certPath, KeyFile: keyPath, MinVersion: "1.3"},
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("ServerConfig: %v", err)
	}
	if cfg == nil || cfg.GetCertificate == nil {
		t.Fatal("expected non-nil config with GetCertificate set")
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Errorf("MinVersion = %d, want %d", cfg.MinVersion, tls.VersionTLS13)
	}
	if cfg.ClientAuth != tls.NoClientCert {
		t.Errorf("ClientAuth = %d, want NoClientCert", cfg.ClientAuth)
	}

	// With a client CA → require + verify client cert (mTLS).
	ca := generateCert(t, "test-ca", true, nil)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, ca.certPEM, 0o600); err != nil {
		t.Fatalf("write ca: %v", err)
	}
	cfg, err = ServerConfig(
		Config{CertFile: certPath, KeyFile: keyPath, ClientCA: caPath},
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("ServerConfig mTLS: %v", err)
	}
	if cfg.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Errorf("ClientAuth = %d, want RequireAndVerifyClientCert", cfg.ClientAuth)
	}
	if cfg.ClientCAs == nil {
		t.Error("expected ClientCAs pool to be set")
	}

	// Missing cert files → fail fast.
	if _, err := ServerConfig(Config{CertFile: "/nonexistent/c", KeyFile: "/nonexistent/k"}, nil, nil); err == nil {
		t.Fatal("expected error for missing cert files")
	}

	// Inconsistent partial config must error loudly, not silently fall back to
	// nil (plaintext) via Enabled()==false.
	if _, err := ServerConfig(Config{CertFile: "/c"}, nil, nil); err == nil {
		t.Fatal("expected error for cert_file without key_file, got nil (silent plaintext fallback)")
	}
}

func TestCertReloader_HotSwap(t *testing.T) {
	dir := t.TempDir()
	first := generateCert(t, "first.example", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, first)

	reloader, err := NewCertReloader(certPath, keyPath, nil, nil)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	got, err := reloader.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	leaf, _ := x509.ParseCertificate(got.Certificate[0])
	if leaf.Subject.CommonName != "first.example" {
		t.Fatalf("initial cert CN = %q, want first.example", leaf.Subject.CommonName)
	}

	// Rotate the files on disk. Force a later mtime so the change is detected
	// even on coarse-grained filesystem timestamps.
	second := generateCert(t, "second.example", false, nil)
	if err := os.WriteFile(certPath, second.certPEM, 0o600); err != nil {
		t.Fatalf("rewrite cert: %v", err)
	}
	if err := os.WriteFile(keyPath, second.keyPEM, 0o600); err != nil {
		t.Fatalf("rewrite key: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath, future, future)
	_ = os.Chtimes(keyPath, future, future)

	got2, err := reloader.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate after rotation: %v", err)
	}
	leaf2, _ := x509.ParseCertificate(got2.Certificate[0])
	if leaf2.Subject.CommonName != "second.example" {
		t.Fatalf("after rotation cert CN = %q, want second.example", leaf2.Subject.CommonName)
	}
}

// manualClock is the injected time the reloaders space their reparse attempts
// of a failing file on; AdvanceBy moves it.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

// newManualClock answers a clock far enough in the past that a reloader's
// first attempt is always due.
func newManualClock() *manualClock {
	return &manualClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

// Now answers the time the clock holds.
func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

// AdvanceBy moves the clock the reloaders read.
func (c *manualClock) AdvanceBy(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

// errorCounter counts the records a logger above it wrote at Error, so a test
// asserts how many failing reloads were reported without reading any log
// output.
type errorCounter struct {
	mu sync.Mutex
	n  int
}

// Enabled answers true, so the logger above passes every record through.
func (c *errorCounter) Enabled(context.Context, slog.Level) bool {
	return true
}

// Handle counts the record when it was written at Error.
func (c *errorCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelError {
		c.mu.Lock()
		c.n++
		c.mu.Unlock()
	}

	return nil
}

// WithAttrs answers the counter itself, as a sink keeps no state per call.
func (c *errorCounter) WithAttrs([]slog.Attr) slog.Handler {
	return c
}

// WithGroup answers the counter itself, as a sink keeps no groups.
func (c *errorCounter) WithGroup(string) slog.Handler {
	return c
}

// errors answers how many Error records the logger above wrote.
func (c *errorCounter) errors() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.n
}

// poolOf answers the pool the certificate's PEM builds, so a test compares
// the pool a configuration hands a handshake with the one the file holds.
func poolOf(t *testing.T, c testCert) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(c.certPEM) {
		t.Fatalf("the generated certificate %s does not parse as a pool", c.cert.Subject.CommonName)
	}

	return pool
}

// leafCN answers the common name of the certificate the pair holds, so a test
// names which pair is serving.
func leafCN(t *testing.T, cert *tls.Certificate) string {
	t.Helper()
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("parse the serving certificate: %v", err)
	}

	return leaf.Subject.CommonName
}

// A pair replaced by a file that does not parse keeps the last good
// certificate serving behind one Error line, and a finished pair written back
// with the modification times the failed parse sampled, the certificate's and
// the key's, still loads: the failure records no modification time, so the
// reparse the second of the injected clock allows reads the finished pair even
// though its ticks did not advance.
func TestABrokenPairKeepsTheLastGoodCertificate(t *testing.T) {
	dir := t.TempDir()
	first := generateCert(t, "first.example", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, first)

	clk := newManualClock()
	count := &errorCounter{}
	r, err := NewCertReloader(certPath, keyPath, slog.New(count), clk)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	// A certificate whose key stays the first pair's does not parse.
	other := generateCert(t, "mismatched.example", false, nil)
	if err := os.WriteFile(certPath, other.certPEM, 0o600); err != nil {
		t.Fatalf("write the mismatched certificate: %v", err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath, later, later)
	// The tick the failed parse is about to sample on the key, kept so the
	// finished pair can come back with every tick the failure saw: a reload
	// that recorded the times of a failed parse would then find nothing
	// changed and never read the finished pair, the cp -p shape of the row.
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat the key the failed parse samples: %v", err)
	}
	keyTick := keyInfo.ModTime()

	cert, err := r.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate behind the broken pair: %v", err)
	}
	if cn := leafCN(t, cert); cn != "first.example" {
		t.Errorf("the broken pair serves %q, want the last good first.example", cn)
	}
	if count.errors() != 1 {
		t.Errorf("the broken pair logged %d Error lines, want 1", count.errors())
	}

	// The finished pair comes back with the ticks the failed parse sampled,
	// so nothing the failure saw moved.
	second := generateCert(t, "second.example", false, nil)
	if err := os.WriteFile(certPath, second.certPEM, 0o600); err != nil {
		t.Fatalf("write the finished certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, second.keyPEM, 0o600); err != nil {
		t.Fatalf("write the finished key: %v", err)
	}
	_ = os.Chtimes(certPath, later, later)
	_ = os.Chtimes(keyPath, keyTick, keyTick)
	clk.AdvanceBy(1100 * time.Millisecond)

	cert, err = r.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate behind the finished pair: %v", err)
	}
	if cn := leafCN(t, cert); cn != "second.example" {
		t.Errorf("after the good replacement the pair serves %q, want second.example", cn)
	}
	if count.errors() != 1 {
		t.Errorf("the finished pair logged %d Error lines in all, want 1", count.errors())
	}
}

// A pair that recovers after a deletion reports a second deletion: the
// recovery clears what was logged, so the node never serves the last good
// certificate silently behind a failure of the same modification times.
func TestAPairThatRecoveredReportsItsNextDeletion(t *testing.T) {
	dir := t.TempDir()
	first := generateCert(t, "first.example", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, first)

	clk := newManualClock()
	count := &errorCounter{}
	r, err := NewCertReloader(certPath, keyPath, slog.New(count), clk)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	serve := func() {
		t.Helper()
		clk.AdvanceBy(1100 * time.Millisecond)
		if _, err := r.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
			t.Fatalf("GetCertificate: %v", err)
		}
	}

	if err := os.Remove(certPath); err != nil {
		t.Fatalf("remove the certificate: %v", err)
	}
	serve()
	if count.errors() != 1 {
		t.Fatalf("the first deletion logged %d Error lines, want 1", count.errors())
	}

	second := generateCert(t, "second.example", false, nil)
	if err := os.WriteFile(certPath, second.certPEM, 0o600); err != nil {
		t.Fatalf("write the replacement certificate: %v", err)
	}
	if err := os.WriteFile(keyPath, second.keyPEM, 0o600); err != nil {
		t.Fatalf("write the replacement key: %v", err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath, later, later)
	_ = os.Chtimes(keyPath, later, later)
	serve()
	if count.errors() != 1 {
		t.Fatalf("the recovery logged %d Error lines in all, want 1", count.errors())
	}

	if err := os.Remove(certPath); err != nil {
		t.Fatalf("remove the certificate again: %v", err)
	}
	serve()
	if count.errors() != 2 {
		t.Errorf("the second deletion made %d Error lines in all, want 2", count.errors())
	}
}

// A client CA bundle that recovers after a deletion reports its next one, as
// the pair does.
func TestACABundleThatRecoveredReportsItsNextDeletion(t *testing.T) {
	dir := t.TempDir()
	server := generateCert(t, "localhost", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, server)
	ca1 := generateCert(t, "ca-one", true, nil)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, ca1.certPEM, 0o600); err != nil {
		t.Fatalf("write the client CA: %v", err)
	}

	clk := newManualClock()
	count := &errorCounter{}
	cfg, err := ServerConfig(
		Config{CertFile: certPath, KeyFile: keyPath, ClientCA: caPath}, slog.New(count), clk,
	)
	if err != nil {
		t.Fatalf("ServerConfig: %v", err)
	}
	serve := func() {
		t.Helper()
		clk.AdvanceBy(1100 * time.Millisecond)
		if _, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{}); err != nil {
			t.Fatalf("GetConfigForClient: %v", err)
		}
	}

	if err := os.Remove(caPath); err != nil {
		t.Fatalf("remove the client CA: %v", err)
	}
	serve()
	if count.errors() != 1 {
		t.Fatalf("the first deletion logged %d Error lines, want 1", count.errors())
	}

	ca2 := generateCert(t, "ca-two", true, nil)
	if err := os.WriteFile(caPath, ca2.certPEM, 0o600); err != nil {
		t.Fatalf("write the replacement client CA: %v", err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(caPath, later, later)
	serve()
	if count.errors() != 1 {
		t.Fatalf("the recovery logged %d Error lines in all, want 1", count.errors())
	}

	if err := os.Remove(caPath); err != nil {
		t.Fatalf("remove the client CA again: %v", err)
	}
	serve()
	if count.errors() != 2 {
		t.Errorf("the second deletion made %d Error lines in all, want 2", count.errors())
	}
}

// A failing pair is reparsed at most once a second, and its failure is
// reported once per modification time, so a truncated file a platform is
// mid-copy into burns no parse on every handshake and logs no line on each.
func TestAFailingPairIsParsedAtMostOnceASecond(t *testing.T) {
	dir := t.TempDir()
	good := generateCert(t, "good.example", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, good)

	clk := newManualClock()
	count := &errorCounter{}
	r, err := NewCertReloader(certPath, keyPath, slog.New(count), clk)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	// The first broken pair reports itself once.
	mismatched := generateCert(t, "mismatched.example", false, nil)
	if err := os.WriteFile(certPath, mismatched.certPEM, 0o600); err != nil {
		t.Fatalf("write the broken certificate: %v", err)
	}
	first := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath, first, first)

	if _, err := r.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
		t.Fatalf("GetCertificate behind the broken pair: %v", err)
	}
	if count.errors() != 1 {
		t.Fatalf("the broken pair logged %d Error lines, want 1", count.errors())
	}

	// A second broken pair, at a different modification time within the same
	// second, is held back by the once-a-second cap: it is not parsed yet, so
	// its failure is not reported.
	other := generateCert(t, "mismatched-twice.example", false, nil)
	if err := os.WriteFile(certPath, other.certPEM, 0o600); err != nil {
		t.Fatalf("write the second broken certificate: %v", err)
	}
	second := first.Add(time.Second)
	_ = os.Chtimes(certPath, second, second)

	if _, err := r.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
		t.Fatalf("GetCertificate behind the held-back pair: %v", err)
	}
	if count.errors() != 1 {
		t.Errorf(
			"within the second the held-back pair logged %d Error lines, want 1",
			count.errors(),
		)
	}

	// Once the second is over, the second broken pair is parsed and reported,
	// its own modification time a new one.
	clk.AdvanceBy(1100 * time.Millisecond)

	if _, err := r.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
		t.Fatalf("GetCertificate after the second: %v", err)
	}
	if count.errors() != 2 {
		t.Errorf("after the second the reparse logged %d Error lines, want 2", count.errors())
	}

	cert, err := r.GetCertificate(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetCertificate behind the broken pairs: %v", err)
	}
	if cn := leafCN(t, cert); cn != "good.example" {
		t.Errorf("the broken pairs serve %q, want the last good good.example", cn)
	}
}

// The CA reloader hands each handshake the pool the CA file currently holds:
// a replacement applies afterwards, one copied with an older modification
// time loads the same, and a deletion keeps the last good pool behind one
// Error line.
func TestTheCAReloaderServesTheLastGoodPool(t *testing.T) {
	dir := t.TempDir()
	server := generateCert(t, "localhost", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, server)

	ca1 := generateCert(t, "ca-one", true, nil)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, ca1.certPEM, 0o600); err != nil {
		t.Fatalf("write the client CA: %v", err)
	}

	clk := newManualClock()
	count := &errorCounter{}
	cfg, err := ServerConfig(
		Config{CertFile: certPath, KeyFile: keyPath, ClientCA: caPath},
		slog.New(count),
		clk,
	)
	if err != nil {
		t.Fatalf("ServerConfig: %v", err)
	}
	if cfg.GetConfigForClient == nil {
		t.Fatal("a client CA set no GetConfigForClient, so no handshake takes the current pool")
	}

	forClient := func(t *testing.T) *x509.CertPool {
		t.Helper()
		c, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{})
		if err != nil {
			t.Fatalf("GetConfigForClient: %v", err)
		}

		return c.ClientCAs
	}

	if pool := forClient(t); !pool.Equal(poolOf(t, ca1)) {
		t.Error("the first handshake's pool is not the file's first CA")
	}

	// A replacement at the path applies to handshakes begun afterwards.
	ca2 := generateCert(t, "ca-two", true, nil)
	if err := os.WriteFile(caPath, ca2.certPEM, 0o600); err != nil {
		t.Fatalf("write the second client CA: %v", err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(caPath, later, later)
	clk.AdvanceBy(1100 * time.Millisecond)

	if pool := forClient(t); !pool.Equal(poolOf(t, ca2)) {
		t.Error("the handshake after the replacement takes the first CA, not the second")
	}

	// A copy made with an older modification time still loads.
	ca3 := generateCert(t, "ca-three", true, nil)
	if err := os.WriteFile(caPath, ca3.certPEM, 0o600); err != nil {
		t.Fatalf("write the third client CA: %v", err)
	}
	older := later.Add(-time.Hour)
	_ = os.Chtimes(caPath, older, older)
	clk.AdvanceBy(1100 * time.Millisecond)

	if pool := forClient(t); !pool.Equal(poolOf(t, ca3)) {
		t.Error("the handshake after the older copy takes the second CA, not the third")
	}

	// A deletion keeps the last good pool behind one Error line.
	if err := os.Remove(caPath); err != nil {
		t.Fatalf("remove the client CA: %v", err)
	}
	clk.AdvanceBy(1100 * time.Millisecond)

	if pool := forClient(t); !pool.Equal(poolOf(t, ca3)) {
		t.Error("the handshake behind the deleted file lost the last good pool")
	}
	if count.errors() != 1 {
		t.Errorf("the deleted file logged %d Error lines, want 1", count.errors())
	}

	// The cap holds the deletion's reparse back, so no further line is logged.
	if pool := forClient(t); !pool.Equal(poolOf(t, ca3)) {
		t.Error("the handshake behind the deleted file lost the last good pool")
	}
	if count.errors() != 1 {
		t.Errorf("within the second the deleted file logged %d Error lines, want 1", count.errors())
	}
}

// The configuration GetConfigForClient hands a handshake is a clone of the
// base: it keeps the floor and the protocols the caller set on the base and
// carries the pool the CA file currently holds.
func TestGetConfigForClientClonesTheBaseWithItsFloor(t *testing.T) {
	dir := t.TempDir()
	server := generateCert(t, "localhost", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, server)

	ca1 := generateCert(t, "ca-one", true, nil)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, ca1.certPEM, 0o600); err != nil {
		t.Fatalf("write the client CA: %v", err)
	}

	cfg, err := ServerConfig(
		Config{CertFile: certPath, KeyFile: keyPath, ClientCA: caPath, MinVersion: "1.3"},
		nil,
		newManualClock(),
	)
	if err != nil {
		t.Fatalf("ServerConfig: %v", err)
	}
	// The TLS holder sets its own protocols on the configuration it keeps.
	cfg.NextProtos = []string{"sunrpc"}

	ca2 := generateCert(t, "ca-two", true, nil)
	if err := os.WriteFile(caPath, ca2.certPEM, 0o600); err != nil {
		t.Fatalf("write the second client CA: %v", err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(caPath, later, later)

	c, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{})
	if err != nil {
		t.Fatalf("GetConfigForClient: %v", err)
	}
	if c.MinVersion != tls.VersionTLS13 {
		t.Errorf("the clone's floor is %d, want TLS 1.3 (%d)", c.MinVersion, tls.VersionTLS13)
	}
	if !slices.Equal(c.NextProtos, []string{"sunrpc"}) {
		t.Errorf("the clone's protocols are %q, want [\"sunrpc\"]", c.NextProtos)
	}
	if !c.ClientCAs.Equal(poolOf(t, ca2)) {
		t.Error("the clone carries the pool the file first held, not the current one")
	}
}

// The shared default floor stays what the control plane's API listener takes:
// TLS 1.2 and no protocol. NFS asks for its own floor after the builder
// returns, so the shared builder forcing 1.3 or sunrpc on every caller would
// silently refuse the API's clients.
func TestTheSharedFloorStaysTwelve(t *testing.T) {
	dir := t.TempDir()
	server := generateCert(t, "localhost", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, server)

	cfg, err := ServerConfig(Config{CertFile: certPath, KeyFile: keyPath}, nil, nil)
	if err != nil {
		t.Fatalf("ServerConfig: %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("the default floor is %d, want TLS 1.2 (%d)", cfg.MinVersion, tls.VersionTLS12)
	}
	if len(cfg.NextProtos) != 0 {
		t.Errorf("the default protocols are %q, want none", cfg.NextProtos)
	}

	clone := cfg.Clone()
	if clone.MinVersion != tls.VersionTLS12 {
		t.Errorf("the clone's floor is %d, want TLS 1.2 (%d)", clone.MinVersion, tls.VersionTLS12)
	}
	if len(clone.NextProtos) != 0 {
		t.Errorf("the clone's protocols are %q, want none", clone.NextProtos)
	}
}

// A pair put back under the modification times it loaded with (a rename back,
// a copy that keeps them) is no change to reload, yet it settles what was
// reported: the next deletion is reported again.
func TestAPairRestoredWithItsTimesReportsItsNextDeletion(t *testing.T) {
	dir := t.TempDir()
	first := generateCert(t, "first.example", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, first)

	clk := newManualClock()
	count := &errorCounter{}
	r, err := NewCertReloader(certPath, keyPath, slog.New(count), clk)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	serve := func() {
		t.Helper()
		clk.AdvanceBy(1100 * time.Millisecond)
		if _, err := r.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
			t.Fatalf("GetCertificate: %v", err)
		}
	}

	moved := certPath + ".away"
	if err := os.Rename(certPath, moved); err != nil {
		t.Fatalf("move the certificate away: %v", err)
	}
	serve()
	if count.errors() != 1 {
		t.Fatalf("the first deletion logged %d Error lines, want 1", count.errors())
	}

	if err := os.Rename(moved, certPath); err != nil {
		t.Fatalf("move the certificate back: %v", err)
	}
	serve()

	if err := os.Remove(certPath); err != nil {
		t.Fatalf("remove the certificate again: %v", err)
	}
	serve()
	if count.errors() != 2 {
		t.Errorf("the deletion after the restore made %d Error lines in all, want 2", count.errors())
	}
}

// A client CA bundle restored under its loaded modification time settles what
// was reported, as the pair's does.
func TestACABundleRestoredWithItsTimeReportsItsNextDeletion(t *testing.T) {
	dir := t.TempDir()
	server := generateCert(t, "localhost", false, nil)
	certPath, keyPath := writeCertFiles(t, dir, server)
	ca1 := generateCert(t, "ca-one", true, nil)
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, ca1.certPEM, 0o600); err != nil {
		t.Fatalf("write the client CA: %v", err)
	}

	clk := newManualClock()
	count := &errorCounter{}
	cfg, err := ServerConfig(
		Config{CertFile: certPath, KeyFile: keyPath, ClientCA: caPath}, slog.New(count), clk,
	)
	if err != nil {
		t.Fatalf("ServerConfig: %v", err)
	}
	serve := func() {
		t.Helper()
		clk.AdvanceBy(1100 * time.Millisecond)
		if _, err := cfg.GetConfigForClient(&tls.ClientHelloInfo{}); err != nil {
			t.Fatalf("GetConfigForClient: %v", err)
		}
	}

	moved := caPath + ".away"
	if err := os.Rename(caPath, moved); err != nil {
		t.Fatalf("move the client CA away: %v", err)
	}
	serve()
	if count.errors() != 1 {
		t.Fatalf("the first deletion logged %d Error lines, want 1", count.errors())
	}

	if err := os.Rename(moved, caPath); err != nil {
		t.Fatalf("move the client CA back: %v", err)
	}
	serve()

	if err := os.Remove(caPath); err != nil {
		t.Fatalf("remove the client CA again: %v", err)
	}
	serve()
	if count.errors() != 2 {
		t.Errorf("the deletion after the restore made %d Error lines in all, want 2", count.errors())
	}
}

// slowClock answers one instant and takes a while about it, so handshakes that
// ask whether an attempt is due while no lock keeps them apart all ask before
// any of them has recorded one.
type slowClock struct{}

func (slowClock) Now() time.Time {
	time.Sleep(time.Millisecond)

	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
}

// Handshakes that find a file changed in the same instant get one attempt
// among them: being due and taking the second are one step.
func TestConcurrentHandshakesGetOneAttemptASecond(t *testing.T) {
	cert := &CertReloader{clk: slowClock{}}
	ca := &CAReloader{clk: slowClock{}}

	for name, due := range map[string]func() bool{"the pair": cert.due, "the client CA": ca.due} {
		t.Run(name, func(t *testing.T) {
			var (
				wg      sync.WaitGroup
				granted atomic.Int32
			)

			start := make(chan struct{})

			for range 16 {
				wg.Go(func() {
					<-start

					if due() {
						granted.Add(1)
					}
				})
			}

			close(start)
			wg.Wait()

			if n := granted.Load(); n != 1 {
				t.Errorf("%d of 16 handshakes in one instant were due an attempt, want 1", n)
			}
		})
	}
}
