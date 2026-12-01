package s3

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cubbit/dittofs/pkg/remote"
)

// Neither credential prints from a client built the production way, the
// store opened on it, the store as a remote.Store, or the configuration it
// was built from: in no verb, by value or pointer, held in a struct, slice
// or map, under either of slog's handlers or encoding/json. A client built
// from the same configuration signs a request carrying the access key; the
// client printed has sent nothing, since a deep print of one whose
// connections are live races with their goroutines.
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

	cfg := ClientConfig{Endpoint: srv.URL, Bucket: "b", AccessKeyID: key, SecretAccessKey: secret, TrustRoots: roots, Limit: 1, MaxBlockSize: 1}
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

	leaks := func(out string) bool { return strings.Contains(out, key) || strings.Contains(out, secret) }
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
	}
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
		if out, err := json.Marshal(v); err == nil && leaks(string(out)) {
			t.Errorf("json.Marshal of value %d (%T) names a credential: %s", i, v, out)
		}
	}
	for name, h := range map[string]func(io.Writer) slog.Handler{
		"text": func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		"json": func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
	} {
		var b bytes.Buffer
		slog.New(h(&b)).Info("m", "client", c, "store", rs, "config", cfg, "configs", []ClientConfig{cfg})
		if leaks(b.String()) {
			t.Errorf("slog's %s handler wrote %q, want no credential", name, b.String())
		}
	}
}
