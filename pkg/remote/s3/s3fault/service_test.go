package s3fault

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// The variables name a production target only when all six are set, with a
// ledger; none
// set is LocalStack, and some set and some missing is an error naming a
// missing one, never LocalStack.
func TestReadVars(t *testing.T) {
	full := map[string]string{
		envService: "scaleway-fr-par", envEndpoint: "https://s3.fr-par.scw.cloud", envRegion: "fr-par",
		envKeyID: "AKIDFAKE", envSecret: "fake-secret", envBucket: "runner-bucket", envLedger: "/ledger",
	}
	without := func(name string) map[string]string {
		m := map[string]string{}
		for k, v := range full {
			if k != name {
				m[k] = v
			}
		}
		return m
	}
	withEndpoint := func(e string) map[string]string {
		m := without(envEndpoint)
		m[envEndpoint] = e
		return m
	}
	prod := Target{
		Service: "scaleway-fr-par", Endpoint: "https://s3.fr-par.scw.cloud", Region: "fr-par",
		AccessKeyID: newSecret("AKIDFAKE"), SecretAccessKey: newSecret("fake-secret"), Bucket: "runner-bucket", Ledger: "/ledger",
	}

	for _, c := range []struct {
		name    string
		vars    map[string]string
		want    Target
		wantErr string // "" for none
	}{
		{"none set", nil, Target{}, ""},
		{"all but the endpoint", without(envEndpoint), Target{}, envEndpoint + " is not set"},
		{"only the service", map[string]string{envService: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the region", map[string]string{envRegion: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the access key", map[string]string{envKeyID: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the secret", map[string]string{envSecret: "x"}, Target{}, envEndpoint + " is not set"},
		{"only the bucket", map[string]string{envBucket: "x"}, Target{}, envEndpoint + " is not set"},
		{"all six", full, prod, ""},
		{"no service", without(envService), Target{}, envService + " is not"},
		{"no region", without(envRegion), Target{}, envRegion + " is not"},
		{"no access key", without(envKeyID), Target{}, envKeyID + " is not"},
		{"no secret", without(envSecret), Target{}, envSecret + " is not"},
		{"no bucket", without(envBucket), Target{}, envBucket + " is not"},
		{"no ledger", without(envLedger), Target{}, envLedger + " is not set"},
		{"the emulator's name", func() map[string]string { m := without(envService); m[envService] = "localstack"; return m }(),
			Target{}, envService + " is localstack"},
		{"a bucket the sweep reaches", func() map[string]string { m := without(envBucket); m[envBucket] = testPrefix + "runner"; return m }(),
			Target{}, envBucket + ` "` + testPrefix + `runner" starts with`},
		{"a plain http endpoint", func() map[string]string {
			m := without(envEndpoint)
			m[envEndpoint] = "http://s3.fr-par.scw.cloud"
			return m
		}(),
			Target{}, envEndpoint + " is not https"},
		{"an https URL with no host", func() map[string]string { m := without(envEndpoint); m[envEndpoint] = "https:s3.example.com"; return m }(),
			Target{}, envEndpoint + " names no host"},
		{"an https URL with an empty host", func() map[string]string { m := without(envEndpoint); m[envEndpoint] = "https:///"; return m }(),
			Target{}, envEndpoint + " names no host"},
		{"an https URL with a port and no host name", func() map[string]string { m := without(envEndpoint); m[envEndpoint] = "https://:443"; return m }(),
			Target{}, envEndpoint + " names no host"},
		{"an https URL with user info and a port and no host name", func() map[string]string { m := without(envEndpoint); m[envEndpoint] = "https://@:443"; return m }(),
			Target{}, envEndpoint + " names no host"},
		{"an endpoint with credentials as user info", withEndpoint("https://AKIDCANARY:secret-canary@s3.example.com"),
			Target{}, envEndpoint + " holds an @"},
		{"an endpoint with credentials in an IPv6 zone", withEndpoint("https://[fe80::1%25AKIDCANARY:secret-canary]/"),
			Target{}, envEndpoint + " holds a % in its host"},
		{"an endpoint with credentials after an empty port", withEndpoint("https://AKIDCANARY:/secret-canary"),
			Target{}, envEndpoint + " holds an empty port"},
		{"an endpoint with a pre-signed query", withEndpoint("https://s3.example.com/?X-Amz-Credential=AKIDCANARY&X-Amz-Signature=secret-canary"),
			Target{}, envEndpoint + " holds a query"},
		{"an endpoint with credentials in a fragment", withEndpoint("https://s3.example.com/#AKIDCANARY:secret-canary"),
			Target{}, envEndpoint + " holds a fragment"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := readVars(func(k string) string { return c.vars[k] }, time.Hour)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("readVars error %v, want one containing %q", err, c.wantErr)
				}
				// The refusal never echoes a credential the endpoint holds.
				if strings.Contains(err.Error(), "AKIDCANARY") || strings.Contains(err.Error(), "secret-canary") {
					t.Errorf("readVars error %q names a credential the endpoint holds", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("readVars error %v, want none", err)
			}
			// Compared apart, since a target prints with no credential.
			if got.AccessKeyID.Value() != c.want.AccessKeyID.Value() {
				t.Errorf("readVars AccessKeyID differs from %s's value", envKeyID)
			}
			if got.SecretAccessKey.Value() != c.want.SecretAccessKey.Value() {
				t.Errorf("readVars SecretAccessKey differs from %s's value", envSecret)
			}
			got.AccessKeyID, got.SecretAccessKey = c.want.AccessKeyID, c.want.SecretAccessKey
			if got != c.want {
				t.Errorf("readVars target %+v, want %+v", got, c.want)
			}
		})
	}
}

// A time the service left out never counts as old, so a service that sends
// no timestamps has nothing swept.
func TestOlderThan(t *testing.T) {
	cut := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	before, after, zero := cut.Add(-time.Second), cut.Add(time.Second), time.Time{}
	for _, c := range []struct {
		name string
		t    *time.Time
		want bool
	}{
		{"missing", nil, false},
		{"zero", &zero, false},
		{"before the cutoff", &before, true},
		{"at the cutoff", &cut, false},
		{"after the cutoff", &after, false},
	} {
		if got := olderThan(c.t, cut); got != c.want {
			t.Errorf("olderThan(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}

// A target names neither credential in any verb, held in another value or
// not, nor in a log record under either of slog's handlers, and Value gives
// each credential back. The target holds a real admin client that has
// signed a request with them, since fmt reports a verb that does not fit a
// pointer by printing the value again and following the client into its
// options; the client's transport is its own clone of the target's.
func TestATargetPrintsNoCredential(t *testing.T) {
	const key, sec = "AKIDCANARY", "secret-canary-value"
	auth := make(chan string, 1)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case auth <- r.Header.Get("Authorization"):
		default:
		}
	}))
	t.Cleanup(srv.Close)
	tg := Target{Service: "s", Endpoint: srv.URL, Region: "us-east-1", Bucket: "bucket", AccessKeyID: newSecret(key), SecretAccessKey: newSecret(sec),
		Transport: srv.Client().Transport.(*http.Transport)}
	if tg.AccessKeyID.Value() != key || tg.SecretAccessKey.Value() != sec {
		t.Fatalf("Value of the credentials: got %q and %q, want %q and %q", tg.AccessKeyID.Value(), tg.SecretAccessKey.Value(), key, sec)
	}
	tg.Admin = adminClient(t, tg)
	if hc, ok := tg.Admin.Options().HTTPClient.(*http.Client); !ok || hc.Transport == tg.Transport {
		t.Fatalf("the admin client's transport is the target's own, want a clone of it")
	}
	if _, err := tg.Admin.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: &tg.Bucket}); err != nil {
		t.Fatalf("HeadBucket on the test server: %v", err)
	}
	if a := <-auth; !strings.Contains(a, "Credential="+key+"/") {
		t.Fatalf("the signed request's Authorization %q, want it to name the access key", a)
	}
	if out, err := json.Marshal(tg); err != nil || strings.Contains(string(out), key) || strings.Contains(string(out), sec) {
		t.Errorf("json.Marshal of the target = %s, %v; want no error and neither credential", out, err)
	}
	leaks := func(out string) bool { return strings.Contains(out, key) || strings.Contains(out, sec) }
	held := struct{ tg Target }{tg}
	for _, v := range []any{tg, &tg, held, tg.AccessKeyID, tg.SecretAccessKey} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%T", "%t", "%c", "%U", "%e", "%f", "%g", "%z", "%b", "%o"} {
			if out := fmt.Sprintf(verb, v); leaks(out) {
				t.Errorf("Sprintf(%q, %T) = %q, want neither the access key nor the secret", verb, v, out)
			}
		}
	}
	for name, h := range map[string]func(io.Writer) slog.Handler{
		"text": func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		"json": func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
	} {
		var b bytes.Buffer
		slog.New(h(&b)).Info("m", "target", tg, "held", held, "key", tg.AccessKeyID, "secret", tg.SecretAccessKey)
		if leaks(b.String()) {
			t.Errorf("slog's %s handler wrote %q, want neither the access key nor the secret", name, b.String())
		}
	}
}

// Only FreshBucket's shape is fresh: testPrefix, then 26 characters of
// lowered base32.
func TestFresh(t *testing.T) {
	for _, c := range []struct {
		name string
		want bool
	}{
		{testPrefix + strings.Repeat("a", freshLen), true},
		{testPrefix + "abcdefghijklmnopqrstuvwxyz", true},
		{testPrefix + "234567abcdefghijklmnopqrst", true},
		{testPrefix + strings.Repeat("a", freshLen-1), false},
		{testPrefix + strings.Repeat("a", freshLen+1), false},
		{testPrefix + "runner", false},
		{testPrefix + strings.Repeat("a", freshLen-1) + "1", false},
		{testPrefix + strings.Repeat("a", freshLen-1) + "-", false},
		{testPrefix + strings.Repeat("A", freshLen), false},
		{"other-" + strings.Repeat("a", freshLen+7), false},
	} {
		if got := Fresh(c.name); got != c.want {
			t.Errorf("Fresh(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// readVars refuses a production target whose run carries no -timeout, or
// one longer than the sweep's age, and takes LocalStack's with either.
func TestReadVarsChecksTheTimeout(t *testing.T) {
	full := map[string]string{
		envService: "scaleway-fr-par", envEndpoint: "https://s3.fr-par.scw.cloud", envRegion: "fr-par",
		envKeyID: "AKIDFAKE", envSecret: "fake-secret", envBucket: "runner-bucket", envLedger: "/ledger",
	}
	for _, c := range []struct {
		vars    map[string]string
		timeout time.Duration
		want    bool // refused
	}{
		{full, 0, true},
		{full, 13 * time.Hour, true},
		{full, time.Hour, false},
		{nil, 0, false},
		{nil, 13 * time.Hour, false},
	} {
		_, err := readVars(func(k string) string { return c.vars[k] }, c.timeout)
		if (err != nil) != c.want {
			t.Errorf("readVars with %d variables set and -timeout %v = %v, want refused %v", len(c.vars), c.timeout, err, c.want)
		}
	}
}

// A run on a production service needs a -timeout, and one no longer than
// the age past which another run's sweep deletes its buckets.
func TestCheckTimeout(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want bool // refused
	}{
		{0, true},
		{-time.Second, true},
		{time.Minute, false},
		{sweepAge - clockMargin, false},
		{sweepAge - clockMargin + time.Second, true},
		{sweepAge, true},
	} {
		if err := checkTimeout(c.d); (err != nil) != c.want {
			t.Errorf("checkTimeout(%v) = %v, want refused %v", c.d, err, c.want)
		}
	}
}

// A target missing either credential is refused when a request would be
// signed, rather than sent unsigned or signed with an empty value.
func TestATargetWithAnEmptyCredentialIsRefused(t *testing.T) {
	for _, c := range []struct {
		name    string
		id, key string
	}{{"no access key ID", "", "k"}, {"no secret access key", "AKIDFAKE", ""}} {
		if _, err := (maskedCredentials{newSecret(c.id), newSecret(c.key)}).Retrieve(t.Context()); err == nil {
			t.Errorf("Retrieve with %s: no error, want a refusal", c.name)
		}
	}
}

// A hand-built target whose endpoint holds a credential prints it masked in
// every verb, by value, pointer or in a slice, under encoding/json and under
// either of slog's handlers. A target held in an unexported field is left
// out: fmt reaches it without its methods (see Target.Format), and readVars
// and LocalStack refuse such an endpoint.
func TestATargetMasksAnEndpointHoldingACredential(t *testing.T) {
	const key, sec = "AKIDCANARY", "secret-canary-value"
	leaks := func(out string) bool { return strings.Contains(out, key) || strings.Contains(out, sec) }
	handlers := map[string]func(io.Writer) slog.Handler{
		"text": func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		"json": func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
	}
	for _, e := range []string{
		"https://" + key + ":" + sec + "@s3.example.com",
		"https://[fe80::1%25" + key + ":" + sec + "]/",
		"https://" + key + ":/" + sec,
		"https://s3.example.com/?X-Amz-Credential=" + key + "&X-Amz-Signature=" + sec,
	} {
		tg := Target{Service: "s", Endpoint: e, Region: "r", Bucket: "bucket"}
		for _, v := range []any{tg, &tg, []Target{tg}} {
			for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%t", "%c", "%U", "%e", "%f", "%g", "%z", "%b", "%o"} {
				if out := fmt.Sprintf(verb, v); leaks(out) {
					t.Errorf("Sprintf(%q, %T) with endpoint %q = %q, want the endpoint masked", verb, v, e, out)
				}
			}
			if out, err := json.Marshal(v); err != nil || leaks(string(out)) {
				t.Errorf("json.Marshal(%T) with endpoint %q = %s, %v; want no error and the endpoint masked", v, e, out, err)
			}
		}
		for name, h := range handlers {
			var b bytes.Buffer
			slog.New(h(&b)).Info("m", "target", tg, "targets", []Target{tg})
			if leaks(b.String()) {
				t.Errorf("slog's %s handler with endpoint %q wrote %q, want the endpoint masked", name, e, b.String())
			}
		}
	}
}

// A secret prints whether it is set, never its value: [masked] when set and
// [unset] when empty, in every verb and as a log value.
func TestASecretPrintsOnlyWhetherItIsSet(t *testing.T) {
	for want, s := range map[string]secret{"[masked]": newSecret("secret-canary"), "[unset]": newSecret("")} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x"} {
			if got := fmt.Sprintf(verb, s); got != want {
				t.Errorf("Sprintf(%q) of a secret = %q, want %q", verb, got, want)
			}
		}
		if got := s.LogValue().String(); got != want {
			t.Errorf("LogValue of a secret = %q, want %q", got, want)
		}
	}
}
