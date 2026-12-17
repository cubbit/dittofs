package s3

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyauth "github.com/aws/smithy-go/auth"
	smithyendpoints "github.com/aws/smithy-go/endpoints"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/internal/endpoint"
)

// ClientConfig is one store configuration's client (RFC 4 §4.2, §4.10,
// Appendix C.3). Hold it in a named field: a struct that embeds it takes over
// its Format and MarshalJSON, which print none of the outer struct's fields.
type ClientConfig struct {
	Endpoint        string         // https:// only
	Region          string         // the signing region; "" is us-east-1
	Bucket          string         // the bucket every namespace on the client lives in
	StorageClass    string         // the class every object is written in; "" is STANDARD
	AccessKeyID     string         `json:"-"` // the credential's key; prints masked
	SecretAccessKey string         `json:"-"` // the credential's secret; prints masked
	TrustRoots      *x509.CertPool // nil: the system's roots; never a way to skip verification
	Limit           int            // the derived connection limit (RFC 4 §4.10); at least 1
	MaxBlockSize    int64          // the largest block the store is put, the syncer's put limit (RFC 3 §2.2); at least 1
}

// Format prints the configuration with its credentials masked, whatever the
// verb, so a configuration printed into a failure or a log leaks neither.
// Every verb prints as %+v: width and flags are dropped, and %#v is not Go
// syntax.
//
// decision: a configuration held in an unexported field of another value
// still prints its credentials under %v, since fmt calls no method on a value
// it reaches that way. The client keeps its own configuration with the
// credentials cleared, and a builder outside this package must hand its
// result straight to NewClient; withdraw this if a holder keeps a
// configuration with its credentials, by giving them a type that masks
// itself behind a pointer, as the fault package's test targets do.
func (c ClientConfig) Format(f fmt.State, _ rune) {
	type plain ClientConfig // no methods, so printing it does not recurse
	p := plain(c)
	p.AccessKeyID, p.SecretAccessKey = endpoint.Mask(c.AccessKeyID), endpoint.Mask(c.SecretAccessKey)
	p.Endpoint = endpoint.Shown(c.Endpoint)
	_, _ = fmt.Fprintf(f, "%+v", p)
}

// MarshalJSON encodes the configuration with its endpoint as Format prints
// it, for display only. The credentials are left out by their json:"-" tags,
// not by this method, so it does not decode back into a configuration that
// connects; keep the tags.
func (c ClientConfig) MarshalJSON() ([]byte, error) {
	type plain ClientConfig // no methods, so encoding it does not recurse
	p := plain(c)
	p.Endpoint = endpoint.Shown(c.Endpoint)
	return json.Marshal(p)
}

// Deps are what the root injects (RFC 25 §8.1).
type Deps struct {
	Logger   *slog.Logger
	Recorder Recorder
	// Transport wraps the client's real transport; nil in production. The
	// fault transport is passed here by every test that runs a fault row
	// (RFC 4 §7.2).
	Transport func(http.RoundTripper) http.RoundTripper
	// Dial opens the TCP connection under each TLS connection, and bounds
	// its own connect time; nil in production, where the client dials the
	// endpoint's address itself. A test passes one pinned to the address it
	// trusts.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Client is the S3 client one store configuration shares across the
// namespaces opened on it: HTTPS and HTTP/1.1 only, SDK retries off, and at
// most Limit connections to the service.
type Client struct {
	cfg ClientConfig
	log *slog.Logger
	rec Recorder
	tr  *http.Transport
	api *s3.Client

	clock clock     // what the capability check's re-list waits on; a test sets its own
	rand  io.Reader // what the check namespace is drawn from; a test seeds its own

	// rawDial opens the TCP connection a TLS connection runs over.
	rawDial func(ctx context.Context, network, addr string) (net.Conn, error)

	// peerClosed counts the connections the service closed, each once: a reply
	// carrying Connection: close, or a read or write that saw the service end
	// the connection before the client closed it itself. No metric reads it;
	// the steady-load test bounds the connections opened by it.
	peerClosed atomic.Int64

	// proof is a one-slot lock holding the choice put integrity was proved
	// with, nil until proved (see provedIntegrity); a channel rather than a
	// mutex, so an open waiting on another's proof still honours its context.
	proof chan *choice
}

// Dial bounds, net/http's DefaultTransport's: the context a dial gets is
// detached from the request's, so without them a service that accepts and
// never answers would hold a connection slot for good.
const (
	dialTimeout      = 30 * time.Second
	handshakeTimeout = 10 * time.Second
)

// NewClient builds the client of cfg. It refuses an endpoint endpoint.Check
// refuses, a bucket checkBucket refuses, an empty access key or secret, a
// limit below 1, a storage class whose gets may need a restore, a largest
// block below 1, and a nil logger or recorder with ErrInvalid, before any
// connection is opened.
func NewClient(cfg ClientConfig, d Deps) (*Client, error) {
	if err := endpoint.Check(cfg.Endpoint); err != nil {
		return nil, fmt.Errorf("remote/s3: endpoint %v: %w", err, remote.ErrInvalid)
	}
	if err := checkBucket(cfg.Bucket); err != nil {
		return nil, fmt.Errorf("remote/s3: bucket %v: %w", err, remote.ErrInvalid)
	}
	switch {
	case cfg.AccessKeyID == "" || cfg.SecretAccessKey == "":
		// The SDK would fail every call before sending it, which reads as
		// ErrTransient: a configuration mistake retried for ever.
		return nil, fmt.Errorf("remote/s3: the access key or the secret is empty: %w", remote.ErrInvalid)
	case cfg.Limit < 1:
		return nil, fmt.Errorf("remote/s3: limit %d is below 1: %w", cfg.Limit, remote.ErrInvalid)
	case cfg.StorageClass != "" && !restoreFree(cfg.StorageClass):
		// The gets of such a class would fail 403 InvalidObjectState, read as
		// ErrDenied of cause access rather than a configuration mistake.
		return nil, fmt.Errorf("remote/s3: storage class %q is not one whose gets need no restore: %w", cfg.StorageClass, remote.ErrInvalid)
	case cfg.MaxBlockSize < 1:
		return nil, fmt.Errorf("remote/s3: largest block %d is below 1: %w", cfg.MaxBlockSize, remote.ErrInvalid)
	case d.Logger == nil || d.Recorder == nil:
		return nil, fmt.Errorf("remote/s3: a logger and a recorder are required: %w", remote.ErrInvalid)
	}

	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}

	if cfg.StorageClass == "" {
		cfg.StorageClass = "STANDARD"
	}

	// The credentials live only in the provider's closure, which fmt and
	// encoding/json cannot reach: the client keeps its configuration without
	// them, and the SDK, which at this version does not cache the provider,
	// reaches them only through pointers fmt does not follow.
	key, secret := cfg.AccessKeyID, cfg.SecretAccessKey
	creds := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: key, SecretAccessKey: secret}, nil
	})
	cfg.AccessKeyID, cfg.SecretAccessKey = "", ""

	c := &Client{cfg: cfg, log: d.Logger.With("component", "remote"), rec: d.Recorder, clock: realClock{}, rand: rand.Reader, rawDial: d.Dial, proof: make(chan *choice, 1)}
	c.proof <- nil
	if c.rawDial == nil {
		c.rawDial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}

	// decision: one attempt per call holds above net/http only. Its transport
	// resends a request by itself, for as long as each attempt fails on a
	// reused connection the service closed before any byte of the reply: a
	// GET, and a bodyless DELETE when nothing of it was written. With L stale
	// connections in the pool, a Get, GetControl, List or Delete can reach the
	// service up to L+1 times. No setting turns that off short of disabling
	// keep-alives, which the connection caps need; GET and DELETE are
	// idempotent, so a resend repeats only what the first did. Withdraw it if
	// a profile ever shows a resend that is not on an idle connection the
	// service dropped.
	//
	// decision: no forward proxy (Proxy is nil, so HTTPS_PROXY is not read):
	// net/http skips DialTLSContext on a proxied connection, which would drop
	// the trust roots, the counting and the HTTP/1.1 pin together. Withdraw it
	// when an endpoint is reachable only through a forward proxy: the dial
	// then has to tunnel CONNECT itself.
	c.tr = &http.Transport{
		DialTLSContext:      c.dial,
		MaxConnsPerHost:     cfg.Limit,
		MaxIdleConnsPerHost: cfg.Limit,
		MaxIdleConns:        cfg.Limit,
		// HTTP/1.1 only: the caps bind no HTTP/2 stream.
		ForceAttemptHTTP2: false,
		TLSNextProto:      map[string]func(string, *tls.Conn) http.RoundTripper{},
	}

	var rt http.RoundTripper = closeCounter{c.tr, &c.peerClosed}
	if d.Transport != nil {
		rt = d.Transport(rt)
	}

	base, _ := endpoint.Shape(cfg.Endpoint) // Check accepted it above

	c.api = s3.New(s3.Options{
		EndpointResolverV2: pathEndpoint{base},
		Region:             cfg.Region,
		UsePathStyle:       true,
		Credentials:        creds,
		HTTPClient: &http.Client{
			Transport: rt,
			// A 3xx reaches the table as cause access, and the signed request
			// never reaches the host it names.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Retryer: aws.NopRetryer{},
		// Pinned rather than left to the SDK, whose defaults have changed
		// between releases: the store sends exactly the integrity header its
		// profile chose.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		// An S3 Express-shaped bucket name would make the SDK send a
		// CreateSession request of its own before the call.
		DisableS3ExpressSessionAuth: aws.Bool(true),
		APIOptions:                  []func(*middleware.Stack) error{v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware},
	})

	if err := checkDeleteStack(c.api, contentMD5); err != nil {
		return nil, fmt.Errorf("remote/s3: this SDK's DeleteObjects cannot be made to carry Content-MD5 alone: %v: %w", err, remote.ErrInvalid)
	}

	return c, nil
}

// pathEndpoint resolves every request to the configured endpoint with the
// bucket on its path, and the SigV4 option the SDK's own rules give for it:
// service s3 in the request's region, the path signed as sent. Those rules
// match the region against every AWS partition's pattern on each request when
// no partition lists it.
//
// decision: FIPS, dual-stack and accelerate are not honoured: the client sets
// none of them, and each names an AWS host that the configured endpoint
// replaces. Withdraw it if the client ever addresses AWS by region rather than
// by a configured endpoint.
type pathEndpoint struct{ base *url.URL }

func (e pathEndpoint) ResolveEndpoint(_ context.Context, p s3.EndpointParameters) (smithyendpoints.Endpoint, error) {
	u := e.base
	if b := aws.ToString(p.Bucket); b != "" {
		var err error
		if u, err = url.Parse(strings.TrimSuffix(e.base.String(), "/") + "/" + uriEncode(b)); err != nil {
			return smithyendpoints.Endpoint{}, err
		}
	}

	// A fresh option each request: the SDK merges its own properties into it.
	var sp, props smithy.Properties
	smithyhttp.SetDisableDoubleEncoding(&sp, true)
	smithyhttp.SetSigV4SigningName(&sp, "s3")
	smithyhttp.SetSigV4SigningRegion(&sp, aws.ToString(p.Region))
	smithyauth.SetAuthOptions(&props, []*smithyauth.Option{{SchemeID: "sigv4", SignerProperties: sp}})

	return smithyendpoints.Endpoint{URI: *u, Properties: props}, nil
}

// uriEncode escapes every byte of s but the unreserved ones, as the SDK's rules
// escape a bucket on the path, but always in two hex digits, which the SDK's
// rules drop below 0x10.
func uriEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}

	return b.String()
}

// Close closes the client's idle connections. Its holder calls it once, after
// every store opened on it has closed.
func (c *Client) Close() error {
	c.tr.CloseIdleConnections()

	return nil
}

// dial opens one TLS connection to addr, verified against the trust roots or
// the system's, and counts it once its handshake succeeds, so a refused
// certificate opens nothing the pool could reuse.
func (c *Client) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	raw, err := c.rawDial(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	tc := tls.Client(raw, &tls.Config{RootCAs: c.cfg.TrustRoots, ServerName: host})
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, err
	}

	c.rec.ConnOpened()

	return &countedConn{Conn: tc, peer: &c.peerClosed}, nil
}

// closeCounter counts a reply carrying Connection: close, after which the
// transport closes the connection itself without reading its end. It counts
// on the connection the reply came on, so a close the connection's own reads
// saw too is counted once.
type closeCounter struct {
	next http.RoundTripper
	peer *atomic.Int64
}

func (cc closeCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	var conn *countedConn
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) { conn, _ = i.Conn.(*countedConn) },
	}))

	resp, err := cc.next.RoundTrip(r)
	// No connection carried a reply a wrapper made itself, so it closed none.
	if resp != nil && resp.Close && conn != nil {
		conn.serviceClosed()
	}

	return resp, err
}

// countedConn counts the service closing it, once, and never from a read or
// write once the client has started closing it.
type countedConn struct {
	net.Conn
	peer    *atomic.Int64
	counted atomic.Bool
	closing atomic.Bool
}

// serviceClosed counts the connection as closed by the service, unless it
// already is.
func (k *countedConn) serviceClosed() {
	if k.counted.CompareAndSwap(false, true) {
		k.peer.Add(1)
	}
}

// decision: the ends counted are a FIN (io.EOF, or io.ErrUnexpectedEOF mid
// TLS record), a reset or a broken pipe, and a TLS alert the service sent. A
// timeout or a local error is the client's, not the service's, and is not
// counted. Widen the set if a profile shows the steady-load bound failing on
// a close none of these names.
func peerEnded(err error) bool {
	var oe *net.OpError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		(errors.As(err, &oe) && oe.Op == "remote error")
}

func (k *countedConn) Read(p []byte) (int, error) {
	n, err := k.Conn.Read(p)
	if err != nil && !k.closing.Load() && peerEnded(err) {
		k.serviceClosed()
	}

	return n, err
}

func (k *countedConn) Write(p []byte) (int, error) {
	n, err := k.Conn.Write(p)
	if err != nil && !k.closing.Load() && peerEnded(err) {
		k.serviceClosed()
	}

	return n, err
}

func (k *countedConn) Close() error {
	k.closing.Store(true)

	return k.Conn.Close()
}
