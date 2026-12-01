// Package tlsconfig provides shared, file-based TLS plumbing for DittoFS
// servers (the control-plane API and the NFS adapter). It loads certificate
// files from disk and hot-reloads them when a platform rotates the files
// (cert-manager, a mounted Secret, certbot, Vault, etc.) without a restart.
//
// DittoFS only consumes cert files — it does not act as a CA, does not
// generate self-signed certificates, and does not do ACME/issuance/rotation.
// That lifecycle is left to the platform.
package tlsconfig

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// Clock reads the time the reloaders space their reparse attempts of a
// failing file on. The zero value of a test's clock starts far in the past,
// so a reloader's first attempt is always due.
type Clock interface {
	Now() time.Time
}

// runtimeClock is the clock a server runs on.
type runtimeClock struct{}

func (runtimeClock) Now() time.Time { return time.Now() }

// newLogger answers a logger that discards when nil, the caller's otherwise.
func newLogger(log *slog.Logger) *slog.Logger {
	if log == nil {
		return slog.New(slog.DiscardHandler)
	}

	return log
}

// newClock answers the runtime's clock when nil, the caller's otherwise.
func newClock(clk Clock) Clock {
	if clk == nil {
		return runtimeClock{}
	}

	return clk
}

// minTLSVersions maps the human-readable values accepted in a min_version
// setting to their crypto/tls constants. Only TLS 1.2 and 1.3 are offered;
// older versions are considered insecure and are not exposed.
var minTLSVersions = map[string]uint16{
	"1.2": tls.VersionTLS12,
	"1.3": tls.VersionTLS13,
}

// ParseMinVersion maps a min_version string ("1.2" or "1.3") to its
// crypto/tls constant, returning an error for unsupported values. The error
// message is field-agnostic; callers may prepend their own config-key path.
func ParseMinVersion(s string) (uint16, error) {
	v, ok := minTLSVersions[s]
	if !ok {
		return 0, fmt.Errorf("min_version %q is not supported (use \"1.2\" or \"1.3\")", s)
	}
	return v, nil
}

// Config is the file-based TLS configuration shared by DittoFS servers.
//
// When CertFile and KeyFile are both set, TLS is enabled. When both are unset,
// the caller falls back to plaintext (back-compat). Setting one without the
// other is a configuration error (see Validate).
type Config struct {
	// CertFile is the path to the PEM-encoded server certificate (or chain).
	CertFile string

	// KeyFile is the path to the PEM-encoded private key for CertFile.
	KeyFile string

	// ClientCA is the path to a PEM bundle of CA certificates. When set, the
	// server requires and verifies a client certificate signed by one of these
	// CAs (mutual TLS). When empty, client certificates are not requested.
	ClientCA string

	// MinVersion is the minimum negotiated TLS version: "1.2" or "1.3".
	// Default (empty): "1.2".
	MinVersion string
}

// Enabled reports whether TLS is configured (both cert and key set). A single
// file set without the other is treated as "not enabled" here; Validate
// rejects that partial configuration with a clear error.
func (c Config) Enabled() bool {
	return c.CertFile != "" && c.KeyFile != ""
}

// Validate checks for internally inconsistent TLS settings. It is fail-fast:
// cert without key (or vice versa), a client CA without a server cert, and an
// unsupported min_version are rejected. It does not read the cert files from
// disk — that happens in ServerConfig. Error messages are field-agnostic so a
// caller can wrap them with its own config-key path.
func (c Config) Validate() error {
	certSet := c.CertFile != ""
	keySet := c.KeyFile != ""
	switch {
	case certSet && !keySet:
		return fmt.Errorf("cert_file is set but key_file is missing; both are required to enable TLS")
	case keySet && !certSet:
		return fmt.Errorf("key_file is set but cert_file is missing; both are required to enable TLS")
	}
	if c.ClientCA != "" && !c.Enabled() {
		return fmt.Errorf("client_ca requires cert_file and key_file (mTLS needs a server certificate)")
	}
	if c.MinVersion != "" {
		if _, err := ParseMinVersion(c.MinVersion); err != nil {
			return err
		}
	}
	return nil
}

// CertReloader holds a server certificate and re-reads the cert/key files from
// disk when they change, so a platform rotating the files (cert-manager, a
// mounted Secret, etc.) does not require a server restart.
//
// Reload is lazy and triggered from GetCertificate (the tls.Config callback
// invoked once per handshake): on each call it stats the files and, if either
// mtime advanced since the last successful load, re-parses the pair. There is
// no background goroutine — handshakes are infrequent relative to a stat(2),
// and a failed reload keeps serving the last good certificate rather than
// breaking new connections.
type CertReloader struct {
	certFile string
	keyFile  string

	log *slog.Logger
	clk Clock

	mu      sync.RWMutex
	cert    *tls.Certificate
	certMod time.Time
	keyMod  time.Time
	// lastTry is when the last reparse attempt ran, the pair parsed or not:
	// a failing pair is attempted at most once a second, so a truncated file
	// a platform is mid-copy into burns no parse on every handshake.
	lastTry time.Time
	// loggedCert and loggedKey are the modification times whose failed reload
	// was last reported, each at Error, so one broken pair logs one line, not
	// one per attempt; the zero times pair with a missing file, whose stat
	// answers nothing to key on, so a deletion reports once too, and loggedSet
	// tells the first report from none.
	loggedSet  bool
	loggedCert time.Time
	loggedKey  time.Time
}

// NewCertReloader loads the initial cert/key pair, failing fast if the files
// are missing or do not parse, and returns a reloader primed with that pair.
// log is where a failing reload is reported at Error; nil discards. clk is
// the time a failing pair's reparse attempts are spaced on; nil is the
// runtime's clock.
func NewCertReloader(certFile, keyFile string, log *slog.Logger, clk Clock) (*CertReloader, error) {
	r := &CertReloader{
		certFile: certFile,
		keyFile:  keyFile,
		log:      newLogger(log),
		clk:      newClock(clk),
	}
	if _, _, err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// reload re-reads and parses the cert/key pair, answers the modification
// times it sampled (zero for a file whose stat failed), and atomically swaps
// the pair in only when everything parsed.
//
// The mtimes are sampled BEFORE the file contents are read. If a rotation
// races this reload, the recorded mtime is the pre-rotation one, so the next
// changed() check still sees the newer mtime and reloads again — the reloader
// can never latch a stale cert against a newer recorded mtime. Sampling the
// mtime after the read would risk recording the new mtime while having read
// the old bytes, permanently masking the rotation. A failure records the
// sampled times only on the report it logs, never as loaded.
func (r *CertReloader) reload() (certMod, keyMod time.Time, err error) {
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("stat TLS cert file %s: %w", r.certFile, err)
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("stat TLS key file %s: %w", r.keyFile, err)
	}
	certMod, keyMod = certInfo.ModTime(), keyInfo.ModTime()

	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return certMod, keyMod, fmt.Errorf(
			"load TLS key pair (cert=%s key=%s): %w",
			r.certFile,
			r.keyFile,
			err,
		)
	}

	r.mu.Lock()
	r.cert = &cert
	r.certMod = certMod
	r.keyMod = keyMod
	r.mu.Unlock()

	return certMod, keyMod, nil
}

// GetCertificate is the tls.Config.GetCertificate callback. It reloads the
// pair when either file's modification time differs from the last successful
// load and returns the current certificate. A reload failure is non-fatal:
// the last good certificate keeps being served, the failure is reported at
// Error once per the modification times that failed, and a failing pair is
// reparsed at most once a second, so neither a file a platform is mid-copy
// into (whose tick the finished file can share) nor a deleted one burns a
// parse and a log line on every handshake.
//
// decision: the once-a-second cap applies to a parse that would succeed
// too, so a rotation lands on the pair a later handshake inside that second
// still holds: the old pair verifies against every client that has not
// rotated with it, and the cap is what keeps a mid-copy file from burning a
// parse on every handshake. Overturned if a rotation must reach the first
// handshake after it with no window: then a changed pair is parsed on every
// handshake, and the mid-copy cost comes back with it.
func (r *CertReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if !r.changed() {
		// The files hold the times the pair loaded with again, a restore with
		// its modification time kept among them: what was reported is
		// settled, so the next deletion is reported again.
		r.clearLogged()
	} else if r.due() {
		r.attempt()
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.cert, nil
}

// attempt reparse the pair once more and reports a failure once per the pair
// of modification times the files hold, so one broken pair logs one Error
// line, not one per attempt.
func (r *CertReloader) attempt() {
	certMod, keyMod, err := r.reload()
	if err == nil {
		// A pair that loads clears what was reported, so a later failure
		// at the same modification times, a second deletion among them, is
		// reported again.
		r.clearLogged()

		return
	}

	r.mu.Lock()
	known := r.loggedSet && certMod.Equal(r.loggedCert) && keyMod.Equal(r.loggedKey)
	if !known {
		r.loggedSet, r.loggedCert, r.loggedKey = true, certMod, keyMod
	}
	r.mu.Unlock()
	if known {
		return
	}

	r.log.Error(
		"tls config kept the last good certificate, the pair did not parse",
		"cert_file", r.certFile,
		"key_file", r.keyFile,
		"err", err,
	)
}

// due reports whether a reparse attempt is allowed now: a failing pair is
// attempted at most once a second.
// A true answer takes the second for its caller, under the one lock it was
// read under, so handshakes that arrive together get one attempt among them.
func (r *CertReloader) due() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.clk.Now()
	if now.Sub(r.lastTry) < time.Second {
		return false
	}
	r.lastTry = now

	return true
}

// clearLogged forgets what was reported once the files hold the times the pair
// loaded with, so the next deletion is reported again. It takes the write lock
// only when something was reported, so a handshake with nothing to clear stays
// on the read lock. A failure another handshake reports after this one looked
// at the files, and before it clears, is forgotten too and can be logged a
// second time: one extra line, accepted.
func (r *CertReloader) clearLogged() {
	r.mu.RLock()
	set := r.loggedSet
	r.mu.RUnlock()

	if !set {
		return
	}

	r.mu.Lock()
	r.loggedSet = false
	r.mu.Unlock()
}

// changed reports whether either file's modification time differs from the
// one the pair last loaded whole, earlier or later, so a replacement copied
// with an older timestamp loads the same (a cp -p copy). A file gone from
// its path answers changed, so the deletion is reported once and the last
// good pair keeps serving.
func (r *CertReloader) changed() bool {
	certInfo, err := os.Stat(r.certFile)
	if err != nil {
		return true
	}
	keyInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	return !certInfo.ModTime().Equal(r.certMod) || !keyInfo.ModTime().Equal(r.keyMod)
}

// CAReloader re-reads a client CA bundle when its file changes, so a rotated
// CA applies to handshakes begun afterwards. It is reached through the
// configuration's GetConfigForClient, once per handshake, the same lazy point
// CertReloader reloads from.
//
// decision: a CA withdrawn by an unparsable or deleted file stays trusted
// until a loadable one lands, the last good pool serving behind one Error
// line per modification time. Overturned if an operator needs a withdrawal
// to refuse every handshake at once: then the pool must be droppable rather
// than keepable.
type CAReloader struct {
	caFile string

	log *slog.Logger
	clk Clock

	mu    sync.RWMutex
	pool  *x509.CertPool
	caMod time.Time
	// lastTry is when the last reload attempt ran, the bundle parsed or not:
	// a failing file is attempted at most once a second.
	lastTry time.Time
	// logged is the modification time whose failed reload was last reported,
	// so a broken or deleted bundle logs one Error line, not one per
	// handshake; the zero time pairs with a missing file, and loggedSet
	// tells the first report from none.
	loggedSet bool
	logged    time.Time
}

// NewCAReloader loads the initial CA bundle, failing fast when the file is
// missing or holds no certificate, and returns a reloader primed with it.
// log is where a failing reload is reported at Error; nil discards. clk is
// the time a failing bundle's reparse attempts are spaced on; nil is the
// runtime's clock.
func NewCAReloader(caFile string, log *slog.Logger, clk Clock) (*CAReloader, error) {
	r := &CAReloader{
		caFile: caFile,
		log:    newLogger(log),
		clk:    newClock(clk),
	}
	if err := r.load(); err != nil {
		return nil, err
	}

	return r, nil
}

// load reads the bundle at the path and swaps the pool in, recording the
// file's modification time only when the read parses. It answers the time it
// sampled, zero for a file it could not stat.
func (r *CAReloader) load() error {
	info, err := os.Stat(r.caFile)
	if err != nil {
		return fmt.Errorf("stat client CA file %s: %w", r.caFile, err)
	}
	caMod := info.ModTime()

	caPEM, err := os.ReadFile(r.caFile)
	if err != nil {
		return fmt.Errorf("read client CA file %s: %w", r.caFile, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return fmt.Errorf("client CA file %s contains no valid PEM certificate", r.caFile)
	}

	r.mu.Lock()
	r.pool = pool
	r.caMod = caMod
	r.mu.Unlock()

	return nil
}

// refresh re-reads the bundle when its modification time differs from the one
// last loaded whole, earlier or later, spacing failing attempts once a
// second and reporting a failure once per modification time, the same
// treatment the certificate pair gets.
func (r *CAReloader) refresh() {
	if !r.changed() {
		// The file holds the time the pool loaded with again: what was
		// reported is settled, so the next deletion is reported again.
		r.clearLogged()

		return
	}

	if !r.due() {
		return
	}

	if err := r.load(); err != nil {
		r.report(err)

		return
	}

	// A bundle that loads clears what was reported, as the pair's does.
	r.mu.Lock()
	r.loggedSet = false
	r.mu.Unlock()
}

// report names a failed reload at Error once per the modification time the
// file holds, zero for a missing one, so one broken or deleted bundle logs
// one line.
func (r *CAReloader) report(err error) {
	caMod := time.Time{}
	if info, stat := os.Stat(r.caFile); stat == nil {
		caMod = info.ModTime()
	}

	r.mu.Lock()
	known := r.loggedSet && caMod.Equal(r.logged)
	if !known {
		r.loggedSet, r.logged = true, caMod
	}
	r.mu.Unlock()
	if known {
		return
	}

	r.log.Error(
		"tls config kept the last good client CA pool, the bundle did not load",
		"client_ca", r.caFile,
		"err", err,
	)
}

// due reports whether a reload attempt is allowed now, at most once a second
// for a failing file.
// A true answer takes the second for its caller, under the one lock it was
// read under, so handshakes that arrive together get one attempt among them.
func (r *CAReloader) due() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.clk.Now()
	if now.Sub(r.lastTry) < time.Second {
		return false
	}
	r.lastTry = now

	return true
}

// clearLogged forgets what was reported once the file holds the time the pool
// loaded with, so the next deletion is reported again. It takes the write lock
// only when something was reported, so a handshake with nothing to clear stays
// on the read lock. A failure another handshake reports after this one looked
// at the files, and before it clears, is forgotten too and can be logged a
// second time: one extra line, accepted.
func (r *CAReloader) clearLogged() {
	r.mu.RLock()
	set := r.loggedSet
	r.mu.RUnlock()

	if !set {
		return
	}

	r.mu.Lock()
	r.loggedSet = false
	r.mu.Unlock()
}

// changed reports whether the file's modification time differs from the one
// the pool last loaded whole, earlier or later, or the file is gone.
func (r *CAReloader) changed() bool {
	info, err := os.Stat(r.caFile)
	if err != nil {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	return !info.ModTime().Equal(r.caMod)
}

// current answers the pool the file last loaded whole.
func (r *CAReloader) current() *x509.CertPool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.pool
}

// ServerConfig assembles a *tls.Config from the TLS configuration. It returns
// nil (and no error) when TLS is not configured, so callers fall back to
// plaintext. The returned config uses GetCertificate for hot-reload and, when
// a client CA is set, requires and verifies client certificates (mTLS).
//
// log is where a failing reload is reported at Error; nil discards. clk is
// the time a failing file's reparse attempts are spaced on; nil is the
// runtime's clock.
func ServerConfig(cfg Config, log *slog.Logger, clk Clock) (*tls.Config, error) {
	// Validate first so an inconsistent partial config (e.g. cert_file without
	// key_file, or a client CA without a server cert) is reported loudly rather
	// than silently treated as "TLS disabled" by the Enabled() check below.
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled() {
		return nil, nil
	}

	reloader, err := NewCertReloader(cfg.CertFile, cfg.KeyFile, log, clk)
	if err != nil {
		return nil, err
	}

	minVersion := uint16(tls.VersionTLS12)
	if cfg.MinVersion != "" {
		v, err := ParseMinVersion(cfg.MinVersion)
		if err != nil {
			return nil, err
		}
		minVersion = v
	}

	tlsCfg := &tls.Config{
		GetCertificate: reloader.GetCertificate,
		MinVersion:     minVersion,
	}

	if cfg.ClientCA != "" {
		ca, err := NewCAReloader(cfg.ClientCA, log, clk)
		if err != nil {
			return nil, err
		}
		tlsCfg.ClientCAs = ca.current()
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
		// GetConfigForClient hands each handshake a clone of this
		// configuration with the pool the CA file currently holds, so a
		// rotated bundle applies to handshakes begun afterwards while a
		// connection already upgraded keeps its session. The clone carries
		// the floor and protocols the caller set on the configuration it
		// keeps, so an adapter asking for its own reaches every handshake.
		tlsCfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
			ca.refresh()
			c := tlsCfg.Clone()
			c.ClientCAs = ca.current()

			return c, nil
		}
	}

	return tlsCfg, nil
}
