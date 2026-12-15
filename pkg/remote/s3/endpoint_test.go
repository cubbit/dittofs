package s3

import (
	"net/url"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/cubbit/dittofs/internal/prof"
)

// A request in a region the SDK's partition table does not list costs what one
// in a region it lists does: the client resolves its configured endpoint
// itself, so no request matches the region against the partitions' patterns.
func TestClientRequestCostIgnoresTheRegion(t *testing.T) {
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
// endpoint addressed by path, with or without a bucket and a base path.
func TestPathEndpointMatchesTheSDKRules(t *testing.T) {
	sdk := s3.NewDefaultEndpointResolverV2()
	for _, endpoint := range []string{"https://h", "https://h:9000", "https://h/base", "https://h/base/"} {
		base, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		for _, bucket := range []*string{nil, aws.String("b"), aws.String("bucket.with.dots")} {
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
				t.Fatalf("the SDK's rules for %s, bucket %v: %v", endpoint, aws.ToString(bucket), err)
			}
			got, _ := pathEndpoint{base}.ResolveEndpoint(t.Context(), p)
			if got.URI.String() != want.URI.String() {
				t.Errorf("endpoint %s, bucket %q: resolved %s, want the SDK's %s", endpoint, aws.ToString(bucket), got.URI.String(), want.URI.String())
			}
		}
	}
}
