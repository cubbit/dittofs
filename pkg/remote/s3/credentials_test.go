package s3

import (
	"bytes"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
	"github.com/cubbit/dittofs/pkg/remote/s3/internal/endpoint"
)

// Neither credential prints from a client built the production way, the
// store opened on it, the store as a remote.Store, or the configuration it
// was built from: in no verb, by value or pointer, held in a struct, slice
// or map, under either of slog's handlers or encoding/json, as itself or hex
// encoded; nor do the SDK client's options. A client built from the same
// configuration sends a request carrying the access key; the client printed
// has sent nothing, since a deep print of one whose connections are live
// races with their goroutines.
func TestTheCredentialsNeverPrint(t *testing.T) {
	const key, secret = "AKIDCANARYKEY", "canary-secret-value"
	auth := make(chan string, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case auth <- r.Header.Get("Authorization"):
		default:
		}
		ok(w, r)
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())

	cfg := ClientConfig{Endpoint: srv.URL, Bucket: "bucket", AccessKeyID: key, SecretAccessKey: secret, TrustRoots: roots, Limit: 1, MaxBlockSize: 1}
	newClient := func() *Client {
		c, err := NewClient(cfg, Deps{Logger: slog.New(slog.DiscardHandler), Recorder: &sink{}})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	if err := call(t.Context(), newClient().api, opGet); err != nil {
		t.Fatalf("a signed get: %v", err)
	}
	if a := <-auth; !strings.Contains(a, "Credential="+key+"/") {
		t.Fatalf("the signed request's Authorization %q, want it to name the access key", a)
	}
	c := newClient()
	s, err := open(c, "ns/", remote.Mutable, choice{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	var rs remote.Store = s

	leaks := func(out string) bool {
		for _, v := range []string{key, secret} {
			h := hex.EncodeToString([]byte(v))
			if strings.Contains(out, v) || strings.Contains(out, h) || strings.Contains(out, strings.ToUpper(h)) {
				return true
			}
		}
		return false
	}
	// The configuration is held in an exported field: fmt calls no method on
	// a value it reaches through an unexported one (see ClientConfig).
	type holder struct {
		c   *Client
		s   remote.Store
		Cfg ClientConfig
	}
	values := []any{
		c, s, rs, cfg, &cfg,
		holder{c, rs, cfg}, &holder{c, rs, cfg},
		[]*Client{c}, []ClientConfig{cfg}, map[string]remote.Store{"s": rs}, map[string]ClientConfig{"c": cfg},
		c.api.Options(), c.api.Options().Credentials,
	}
	firstOptions := len(values) - 2
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%t", "%c", "%U", "%e", "%f", "%g", "%z", "%b", "%o", "% x", "%+q"}
	for i, v := range values {
		for _, verb := range verbs {
			if out := fmt.Sprintf(verb, v); leaks(out) {
				t.Errorf("Sprintf(%q) of value %d (%T) names a credential: %q", verb, i, v, out)
			}
		}
		if out := fmt.Sprint(v) + fmt.Sprintln(v); leaks(out) {
			t.Errorf("Sprint of value %d (%T) names a credential: %q", i, v, out)
		}
		// The SDK's options hold functions, which encoding/json refuses.
		if out, err := json.Marshal(v); err != nil && i < firstOptions {
			t.Errorf("json.Marshal of value %d (%T): %v, want it encoded", i, v, err)
		} else if leaks(string(out)) {
			t.Errorf("json.Marshal of value %d (%T) names a credential: %s", i, v, out)
		}
	}
	// An endpoint carrying the credentials as user info, a pre-signed query
	// or a fragment, each of which NewClient refuses, prints redacted, whether
	// or not url.Parse accepts it, and so does one with no host, where the
	// credentials parse as an opaque part or a path, and one whose secret
	// starts with a slash, which parses as a host and a path, and one whose
	// credentials sit in an IPv6 zone or before an empty port, or around an
	// escaped or a full-width @, or a full-width @ escaped, or before a port out of
	// range.
	handlers := map[string]func(io.Writer) slog.Handler{
		"text": func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		"json": func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
	}
	for name, ep := range map[string]string{
		"user info":                           "https://" + key + ":" + secret + "@s3.example.test",
		"user info, bad escape":               "https://" + key + ":" + secret + "@s3.example.test/%zz",
		"user info, bad port":                 "https://" + key + ":" + secret + "@s3.example.test:port",
		"pre-signed query":                    "https://s3.example.test/b?X-Amz-Credential=" + key + "%2F20261202&X-Amz-Signature=" + secret,
		"fragment":                            "https://s3.example.test/b#" + key + ":" + secret,
		"query and fragment":                  "https://s3.example.test/b?X-Amz-Credential=" + key + "#" + secret,
		"an opaque part":                      "https:" + key + ":" + secret + "@s3.example.test",
		"a rooted path":                       "https:/" + key + ":" + secret + "@s3.example.test",
		"an empty host":                       "https:///" + key + ":" + secret + "@s3.example.test",
		"a secret after a /":                  "https://" + key + ":/" + secret + "@s3.example.test",
		"a port before a /":                   "https://" + key + ":1234/" + secret + "@s3.example.test",
		"a port, no host name":                "https://:443/" + key + ":" + secret,
		"an IPv6 zone":                        "https://[fe80::1%25" + key + ":" + secret + "]/",
		"an empty port, no @":                 "https://" + key + ":/" + secret,
		"an escaped @":                        "https://s3.example.test/" + key + "%3A" + secret + "%40b",
		"a full-width @":                      "https://" + key + "：" + secret + "＠s3.example.test",
		"an escaped full-width @":             "https://" + key + "%EF%BC%9A" + secret + "%EF%BC%A0s3.example.test",
		"an all-digit port":                   "https://" + key + ":123456789012/",
		"an escaped full-width @ in the path": "https://s3.example.test/" + key + "%EF%BC%9A" + secret + "%EF%BC%A0b",
	} {
		cfg := ClientConfig{Endpoint: ep}
		for _, verb := range verbs {
			if out := fmt.Sprintf(verb, cfg); leaks(out) {
				t.Errorf("Sprintf(%q) of a configuration whose endpoint has %s names a credential: %q", verb, name, out)
			}
		}
		if out, err := json.Marshal(cfg); err != nil {
			t.Errorf("json.Marshal of a configuration whose endpoint has %s: %v, want it encoded", name, err)
		} else if leaks(string(out)) {
			t.Errorf("json.Marshal of a configuration whose endpoint has %s names a credential: %s", name, out)
		}
		for hname, h := range handlers {
			var b bytes.Buffer
			slog.New(h(&b)).Info("m", "config", cfg, "configs", []ClientConfig{cfg})
			if leaks(b.String()) {
				t.Errorf("slog's %s handler, given a configuration whose endpoint has %s, wrote %q, want no credential", hname, name, b.String())
			}
		}
	}
	for name, h := range handlers {
		var b bytes.Buffer
		slog.New(h(&b)).Info("m", "client", c, "store", rs, "config", cfg, "configs", []ClientConfig{cfg})
		if leaks(b.String()) {
			t.Errorf("slog's %s handler wrote %q, want no credential", name, b.String())
		}
	}
}

// endpoint.Shown masks exactly the endpoints endpoint.Shape refuses, over
// every shape the endpoint rules judge, and endpoint.Check refuses each of
// them too.
func TestShownMasksWhatCheckRefuses(t *testing.T) {
	for _, e := range endpointCases {
		_, shapeErr := endpoint.Shape(e)
		err, got, mask := endpoint.Check(e), endpoint.Shown(e), endpoint.Mask(e)
		switch {
		case shapeErr != nil && (err == nil || got != mask):
			t.Errorf("%q: endpoint.Shape = %v, endpoint.Check = %v, endpoint.Shown = %q; want refused and masked", e, shapeErr, err, got)
		case shapeErr == nil && got == mask:
			t.Errorf("%q: endpoint.Shape accepts it, but endpoint.Shown = %q", e, got)
		}
	}
}
