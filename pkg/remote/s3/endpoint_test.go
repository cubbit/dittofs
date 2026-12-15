package s3

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyauth "github.com/aws/smithy-go/auth"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/cubbit/dittofs/internal/prof"
)

// A request in a region the SDK's partition table does not list costs what one
// in a region it lists does: the client resolves its configured endpoint
// itself, so no request matches the region against the partitions' patterns.
func TestAllocsOfAGetIgnoreTheRegion(t *testing.T) {
	if prof.RaceEnabled {
		t.Skip("the race detector's allocations make the count meaningless")
	}

	srv := tlsServer(t, ok, false, nil)
	perRequest := func(region string) float64 {
		c, _ := testClient(t, srv, func(cfg *ClientConfig) { cfg.Region = region })
		get := func() {
			if err := call(t.Context(), c.api, opGet); err != nil {
				t.Fatalf("get in %s: %v", region, err)
			}
		}
		get() // the connection in place first

		const runs = 50
		return testing.AllocsPerRun(runs, get)
	}

	// listed is in the SDK's table of AWS regions; unlisted is in none, and
	// matches no partition's pattern.
	const listed, unlisted = "eu-west-1", "fr-par"
	known, unknown := perRequest(listed), perRequest(unlisted)

	// The server's own allocations count too, and vary a little between runs.
	const margin = 1.25
	if unknown > known*margin {
		t.Errorf("a get allocates %.0f times in %s and %.0f in %s, more than %.2f times as many: the region costs per request", unknown, unlisted, known, listed, margin)
	}
	t.Logf("allocations per get: %.0f in %s, %.0f in %s", known, listed, unknown, unlisted)
}

// The client's endpoint is the one the SDK's own rules give for a custom
// endpoint addressed by path, with or without a bucket and a base path, and so
// is its SigV4 option.
func TestPathEndpointMatchesTheSDKRules(t *testing.T) {
	sdk := s3.NewDefaultEndpointResolverV2()
	for _, endpoint := range []string{"https://h", "https://h:9000", "https://h/base", "https://h/base/"} {
		base, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		for _, bucket := range []*string{nil, aws.String("b"), aws.String("bucket.with.dots"), aws.String("a/b"), aws.String("../x"), aws.String("a b"), aws.String("a+b:c@d")} {
			p := s3.EndpointParameters{
				Bucket:                      bucket,
				Region:                      aws.String("fr-par"),
				Endpoint:                    aws.String(endpoint),
				ForcePathStyle:              aws.Bool(true),
				UseFIPS:                     aws.Bool(false),
				UseDualStack:                aws.Bool(false),
				Accelerate:                  aws.Bool(false),
				DisableS3ExpressSessionAuth: aws.Bool(true),
			}
			want, err := sdk.ResolveEndpoint(t.Context(), p)
			if err != nil {
				t.Fatalf("the SDK's rules for %s, bucket %q: %v", endpoint, aws.ToString(bucket), err)
			}
			got, err := pathEndpoint{base}.ResolveEndpoint(t.Context(), p)
			if err != nil {
				t.Fatalf("endpoint %s, bucket %q: %v", endpoint, aws.ToString(bucket), err)
			}
			if got.URI.String() != want.URI.String() {
				t.Errorf("endpoint %s, bucket %q: resolved %s, want the SDK's %s", endpoint, aws.ToString(bucket), got.URI.String(), want.URI.String())
			}
			if g, w := sigV4Option(&got.Properties), sigV4Option(&want.Properties); g != w {
				t.Errorf("endpoint %s, bucket %q: SigV4 option %+v, want the SDK's %+v", endpoint, aws.ToString(bucket), g, w)
			}
		}
	}
}

// signing is what an endpoint's SigV4 option tells the signer.
type signing struct {
	scheme, name, region string
	noDoubleEncoding     bool
}

func sigV4Option(props *smithy.Properties) signing {
	opts, _ := smithyauth.GetAuthOptions(props)
	for _, o := range opts {
		if o.SchemeID == "sigv4" {
			var s signing
			s.scheme = o.SchemeID
			s.name, _ = smithyhttp.GetSigV4SigningName(&o.SignerProperties)
			s.region, _ = smithyhttp.GetSigV4SigningRegion(&o.SignerProperties)
			s.noDoubleEncoding, _ = smithyhttp.GetDisableDoubleEncoding(&o.SignerProperties)
			return s
		}
	}

	return signing{}
}

// A key whose path needs escaping is signed over the path as sent, as S3
// checks it, never over that path escaped again.
func TestClientSignsAnEscapedKeyAsSent(t *testing.T) {
	const region, key = "fr-par", "blocks/a b"
	var (
		mu     sync.Mutex
		probs  []string
		signer = v4.NewSigner()
	)
	srv := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		probs = append(probs, verifySigV4(r, signer, region))
		mu.Unlock()
		ok(w, r)
	}, false, nil)
	c, _ := testClient(t, srv, func(cfg *ClientConfig) { cfg.Region = region })

	out, err := c.api.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("get %q: %v", key, err)
	}
	_ = out.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(probs) != 1 || probs[0] != "" {
		t.Errorf("get %q: the server's signature check gave %q, want one request whose signature matches", key, probs)
	}
}

// verifySigV4 signs r again over its path as received, with the headers its
// Authorization names, and returns "" when the signatures match.
func verifySigV4(r *http.Request, signer *v4.Signer, region string) string {
	auth := r.Header.Get("Authorization")
	_, signed, ok := strings.Cut(auth, "SignedHeaders=")
	if !ok {
		return "no SignedHeaders in " + auth
	}
	signed, _, _ = strings.Cut(signed, ",")
	when, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return err.Error()
	}

	again, err := http.NewRequest(r.Method, "https://"+r.Host+r.URL.EscapedPath(), nil)
	if err != nil {
		return err.Error()
	}
	again.URL.RawQuery = r.URL.RawQuery
	for _, h := range strings.Split(signed, ";") {
		if h != "host" {
			again.Header.Set(h, r.Header.Get(h))
		}
	}
	creds := aws.Credentials{AccessKeyID: "AKIDFAKE", SecretAccessKey: "fake-secret"}
	if err := signer.SignHTTP(context.Background(), creds, again, r.Header.Get("X-Amz-Content-Sha256"), "s3", region, when, func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	}); err != nil {
		return err.Error()
	}
	if got := again.Header.Get("Authorization"); got != auth {
		return "signed " + auth + ", the path as sent signs " + got
	}

	return ""
}
